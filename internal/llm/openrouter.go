package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
)

const openRouterBaseURL = "https://openrouter.ai/api/v1"

// OpenAICompatClient implements Client against any OpenAI-compatible API
// (/chat/completions and /embeddings). An empty BaseURL means OpenRouter.
type OpenAICompatClient struct {
	BaseURL      string
	APIKey       string
	Model        string
	SystemPrompt string
	HTTPClient   *http.Client
	Log          *slog.Logger
}

type openAIChatRequest struct {
	Model    string           `json:"model"`
	Messages []chatMessage    `json:"messages"`
	Tools    []ToolDefinition `json:"tools,omitempty"`
}

type openAIChatResponse struct {
	Usage struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Role      string  `json:"role"`
			Content   *string `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
}

type openAIEmbeddingsResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

func (c *OpenAICompatClient) baseURL() string {
	if strings.TrimSpace(c.BaseURL) == "" {
		return openRouterBaseURL
	}
	return strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
}

func (c *OpenAICompatClient) resolveModel(model string) (string, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return "", errors.New("LLM API request failed: API key is missing")
	}
	resolved := strings.TrimSpace(model)
	if resolved == "" {
		resolved = strings.TrimSpace(c.Model)
	}
	if resolved == "" {
		return "", errors.New("LLM API request failed: model is missing")
	}
	return resolved, nil
}

// httpError keeps the status code (used by retry classification) plus a
// short slice of the body for diagnosis.
func httpError(status int, body []byte) error {
	text := strings.TrimSpace(string(body))
	if len(text) > 300 {
		text = text[:300] + "..."
	}
	return fmt.Errorf("LLM API request failed: HTTP %d: %s", status, text)
}

// post sends a JSON body to path and returns the response body of a 200 reply.
func (c *OpenAICompatClient) post(path string, payload any, log *slog.Logger) ([]byte, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}

	req, err := http.NewRequest("POST", c.baseURL()+path, bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Content-Type", "application/json")

	if path == "/chat/completions" {
		waitForTurn()
	}

	resp, err := resolveHTTPClient(c.HTTPClient).Do(req)
	if err != nil {
		log.Error("LLM API request failed (network error)", "path", path, "error", err)
		return nil, fmt.Errorf("LLM API request failed: network error: %w", err)
	}
	defer resp.Body.Close()

	bodyText, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Error("LLM API request failed (read body)", "path", path, "error", err)
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}

	if routed := resp.Header.Get("x-routed-via"); routed != "" {
		log.Info("LLM request routed", "via", routed)
	}

	if resp.StatusCode != http.StatusOK {
		log.Error("LLM API request failed (non-200)", "path", path, "status", resp.StatusCode, "body", string(bodyText))
		return nil, httpError(resp.StatusCode, bodyText)
	}
	return bodyText, nil
}

// Generate executes a non-streaming chat completions request.
func (c *OpenAICompatClient) Generate(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	resolvedModel, err := c.resolveModel(model)
	if err != nil {
		return nil, err
	}

	log := resolveLogger(c.Log)
	log.Info("sending chat request", "base_url", c.baseURL(), "model", resolvedModel, "tools_count", len(tools))

	bodyText, err := c.post("/chat/completions", openAIChatRequest{
		Model: resolvedModel,
		Messages: []chatMessage{
			{Role: "system", Content: c.SystemPrompt},
			{Role: "user", Content: prompt},
		},
		Tools: tools,
	}, log)
	if err != nil {
		return nil, err
	}

	var parsed openAIChatResponse
	if err := json.Unmarshal(bodyText, &parsed); err != nil {
		log.Error("LLM API request failed (json parse)", "error", err, "body", string(bodyText))
		return nil, fmt.Errorf("LLM API request failed: invalid JSON response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("LLM API request failed: empty choices")
	}
	addTokenUsage(parsed.Usage.PromptTokens, parsed.Usage.CompletionTokens)
	log.Info("token usage", "prompt_tokens", parsed.Usage.PromptTokens, "completion_tokens", parsed.Usage.CompletionTokens)

	choice := parsed.Choices[0]
	result := &LLMResponse{
		ToolCalls: make([]ToolCall, 0, len(choice.Message.ToolCalls)),
	}
	if choice.Message.Content != nil {
		result.Content = strings.TrimSpace(*choice.Message.Content)
	}

	for _, toolCall := range choice.Message.ToolCalls {
		if toolCall.Function.Name == "" {
			return nil, fmt.Errorf("invalid tool call: missing function name")
		}
		args, err := decodeToolArguments(toolCall.Function.Arguments)
		if err != nil {
			return nil, fmt.Errorf("invalid tool arguments for %q: %w", toolCall.Function.Name, err)
		}
		result.ToolCalls = append(result.ToolCalls, ToolCall{
			Name:      toolCall.Function.Name,
			Arguments: args,
		})
	}

	log.Info("received chat response", "content_length", len(result.Content), "tool_calls", len(result.ToolCalls))
	return result, nil
}

// GenerateWithRetry wraps Generate with provider-aware transient retry and backoff.
func (c *OpenAICompatClient) GenerateWithRetry(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	return generateWithRetry("openai-compatible", c.Log, func() (*LLMResponse, error) {
		return c.Generate(model, prompt, tools...)
	})
}

// GenerateIntent requests a strict JSON payload with intent text and confidence score.
func (c *OpenAICompatClient) GenerateIntent(model string, prompt string) (string, float64, error) {
	resolvedModel, err := c.resolveModel(model)
	if err != nil {
		return "", 0, err
	}

	log := resolveLogger(c.Log)
	log.Info("sending intent request", "base_url", c.baseURL(), "model", resolvedModel)

	bodyText, err := c.post("/chat/completions", openAIChatRequest{
		Model: resolvedModel,
		Messages: []chatMessage{
			{Role: "system", Content: IntentSystemPrompt},
			{Role: "user", Content: prompt},
		},
	}, log)
	if err != nil {
		return "", 0, err
	}

	var parsed openAIChatResponse
	if err := json.Unmarshal(bodyText, &parsed); err != nil {
		log.Error("intent request failed (json parse)", "error", err, "body", string(bodyText))
		return "", 0, fmt.Errorf("LLM API request failed: invalid JSON response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", 0, fmt.Errorf("LLM API request failed: empty choices")
	}
	if parsed.Choices[0].Message.Content == nil || strings.TrimSpace(*parsed.Choices[0].Message.Content) == "" {
		return "", 0, errors.New("LLM intent response is missing content")
	}

	intent, confidence, err := parseIntentResponse(strings.TrimSpace(*parsed.Choices[0].Message.Content))
	if err != nil {
		return "", 0, fmt.Errorf("LLM intent response parse failed: %w", err)
	}

	log.Info("received intent response", "intent_length", len(intent), "confidence", confidence)
	return intent, confidence, nil
}

// Embed executes an embedding request against /embeddings.
func (c *OpenAICompatClient) Embed(model string, input string) ([]float32, error) {
	resolvedModel, err := c.resolveModel(model)
	if err != nil {
		return nil, err
	}

	log := resolveLogger(c.Log)
	log.Info("sending embedding request", "base_url", c.baseURL(), "model", resolvedModel)

	bodyText, err := c.post("/embeddings", embeddingRequest{Model: resolvedModel, Input: input}, log)
	if err != nil {
		return nil, err
	}

	var parsed openAIEmbeddingsResponse
	if err := json.Unmarshal(bodyText, &parsed); err != nil {
		log.Error("embedding request failed (json parse)", "error", err, "body", string(bodyText))
		return nil, fmt.Errorf("LLM API request failed: invalid JSON response: %w", err)
	}
	if len(parsed.Data) == 0 || len(parsed.Data[0].Embedding) == 0 {
		return nil, fmt.Errorf("empty embedding returned")
	}

	embedding := parsed.Data[0].Embedding
	log.Info("received embedding response", "dimensions", len(embedding))
	return embedding, nil
}
