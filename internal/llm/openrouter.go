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

const (
	openRouterChatCompletionsURL = "https://openrouter.ai/api/v1/chat/completions"
	openRouterEmbeddingsURL      = "https://openrouter.ai/api/v1/embeddings"
)

// OpenRouterClient implements Client using OpenRouter APIs.
type OpenRouterClient struct {
	APIKey       string
	Model        string
	SystemPrompt string
	HTTPClient   *http.Client
	Log          *slog.Logger
}

type openRouterChatRequest struct {
	Model    string           `json:"model"`
	Messages []chatMessage    `json:"messages"`
	Tools    []ToolDefinition `json:"tools,omitempty"`
}

type openRouterChatResponse struct {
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

type openRouterEmbeddingsResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

// Generate executes a non-streaming chat completions request against OpenRouter.
func (c *OpenRouterClient) Generate(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return nil, errors.New("OpenRouter API request failed: APIKey is missing or invalid")
	}

	resolvedModel := strings.TrimSpace(model)
	if resolvedModel == "" {
		resolvedModel = strings.TrimSpace(c.Model)
	}
	if resolvedModel == "" {
		return nil, errors.New("OpenRouter API request failed: model is missing or invalid")
	}

	log := resolveLogger(c.Log)
	reqBody := openRouterChatRequest{
		Model: resolvedModel,
		Messages: []chatMessage{
			{Role: "system", Content: c.SystemPrompt},
			{Role: "user", Content: prompt},
		},
		Tools: tools,
	}

	log.Info(
		"sending OpenRouter chat request",
		"model",
		resolvedModel,
		"tools_count",
		len(tools),
		"system_prompt",
		c.SystemPrompt,
	)

	b, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("OpenRouter API request failed: %w", err)
	}

	req, err := http.NewRequest("POST", openRouterChatCompletionsURL, bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("OpenRouter API request failed: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := resolveHTTPClient(c.HTTPClient).Do(req)
	if err != nil {
		log.Error("OpenRouter API request failed (network error)", "error", err)
		return nil, fmt.Errorf("OpenRouter API request failed: network error: %w", err)
	}
	defer resp.Body.Close()

	bodyText, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Error("OpenRouter API request failed (read body)", "error", err)
		return nil, fmt.Errorf("OpenRouter API request failed: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		log.Error("OpenRouter API request failed (non-200)", "status", resp.StatusCode, "body", string(bodyText))
		return nil, fmt.Errorf("OpenRouter API request failed: HTTP %d", resp.StatusCode)
	}

	var parsed openRouterChatResponse
	if err := json.Unmarshal(bodyText, &parsed); err != nil {
		log.Error("OpenRouter API request failed (json parse)", "error", err, "body", string(bodyText))
		return nil, fmt.Errorf("OpenRouter API request failed: invalid JSON response: %w", err)
	}

	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("OpenRouter API request failed: empty choices")
	}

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

	log.Info(
		"received OpenRouter chat response",
		"content_length",
		len(strings.TrimSpace(result.Content)),
		"tool_calls",
		len(result.ToolCalls),
	)

	return result, nil
}

// GenerateWithRetry wraps Generate with provider-aware transient retry and backoff.
func (c *OpenRouterClient) GenerateWithRetry(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	return generateWithRetry("openrouter", c.Log, func() (*LLMResponse, error) {
		return c.Generate(model, prompt, tools...)
	})
}

// GenerateIntent requests a strict JSON payload with intent text and confidence score.
func (c *OpenRouterClient) GenerateIntent(model string, prompt string) (string, float64, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return "", 0, errors.New("OpenRouter API request failed: APIKey is missing or invalid")
	}

	resolvedModel := strings.TrimSpace(model)
	if resolvedModel == "" {
		resolvedModel = strings.TrimSpace(c.Model)
	}
	if resolvedModel == "" {
		return "", 0, errors.New("OpenRouter API request failed: model is missing or invalid")
	}

	log := resolveLogger(c.Log)
	reqBody := openRouterChatRequest{
		Model: resolvedModel,
		Messages: []chatMessage{
			{Role: "system", Content: IntentSystemPrompt},
			{Role: "user", Content: prompt},
		},
	}

	log.Info(
		"sending OpenRouter intent request",
		"model",
		resolvedModel,
	)

	b, err := json.Marshal(reqBody)
	if err != nil {
		return "", 0, fmt.Errorf("OpenRouter API request failed: %w", err)
	}

	req, err := http.NewRequest("POST", openRouterChatCompletionsURL, bytes.NewReader(b))
	if err != nil {
		return "", 0, fmt.Errorf("OpenRouter API request failed: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := resolveHTTPClient(c.HTTPClient).Do(req)
	if err != nil {
		log.Error("OpenRouter intent request failed (network error)", "error", err)
		return "", 0, fmt.Errorf("OpenRouter API request failed: network error: %w", err)
	}
	defer resp.Body.Close()

	bodyText, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Error("OpenRouter intent request failed (read body)", "error", err)
		return "", 0, fmt.Errorf("OpenRouter API request failed: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		log.Error("OpenRouter intent request failed (non-200)", "status", resp.StatusCode, "body", string(bodyText))
		return "", 0, fmt.Errorf("OpenRouter API request failed: HTTP %d", resp.StatusCode)
	}

	var parsed openRouterChatResponse
	if err := json.Unmarshal(bodyText, &parsed); err != nil {
		log.Error("OpenRouter intent request failed (json parse)", "error", err, "body", string(bodyText))
		return "", 0, fmt.Errorf("OpenRouter API request failed: invalid JSON response: %w", err)
	}

	if len(parsed.Choices) == 0 {
		return "", 0, fmt.Errorf("OpenRouter API request failed: empty choices")
	}

	if parsed.Choices[0].Message.Content == nil || strings.TrimSpace(*parsed.Choices[0].Message.Content) == "" {
		return "", 0, errors.New("LLM intent response is missing content")
	}

	responseText := strings.TrimSpace(*parsed.Choices[0].Message.Content)
	var payload struct {
		Intent    *string  `json:"intent"`
		ConfScore *float64 `json:"conf_score"`
	}

	if err := json.Unmarshal([]byte(responseText), &payload); err != nil {
		return "", 0, fmt.Errorf("LLM intent response parse failed: %w", err)
	}
	if payload.Intent == nil || strings.TrimSpace(*payload.Intent) == "" {
		return "", 0, errors.New("LLM intent response is missing field intent")
	}
	if payload.ConfScore == nil {
		return "", 0, errors.New("LLM intent response is missing field conf_score")
	}

	confidence := *payload.ConfScore
	if confidence < 0 {
		confidence = 0
	}
	if confidence > 1 {
		confidence = 1
	}

	intent := strings.TrimSpace(*payload.Intent)
	log.Info("received OpenRouter intent response", "intent_length", len(intent), "confidence", confidence)

	return intent, confidence, nil
}

// Embed executes an embedding request against OpenRouter /api/v1/embeddings.
func (c *OpenRouterClient) Embed(model string, input string) ([]float32, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return nil, errors.New("OpenRouter API request failed: APIKey is missing or invalid")
	}

	resolvedModel := strings.TrimSpace(model)
	if resolvedModel == "" {
		resolvedModel = strings.TrimSpace(c.Model)
	}
	if resolvedModel == "" {
		return nil, errors.New("OpenRouter API request failed: model is missing or invalid")
	}

	log := resolveLogger(c.Log)
	reqBody := embeddingRequest{
		Model: resolvedModel,
		Input: input,
	}

	log.Info("sending OpenRouter embedding request", "model", resolvedModel)

	b, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("OpenRouter API request failed: %w", err)
	}

	req, err := http.NewRequest("POST", openRouterEmbeddingsURL, bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("OpenRouter API request failed: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := resolveHTTPClient(c.HTTPClient).Do(req)
	if err != nil {
		log.Error("OpenRouter embedding request failed (network error)", "error", err)
		return nil, fmt.Errorf("OpenRouter API request failed: network error: %w", err)
	}
	defer resp.Body.Close()

	bodyText, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Error("OpenRouter embedding request failed (read body)", "error", err)
		return nil, fmt.Errorf("OpenRouter API request failed: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		log.Error("OpenRouter embedding request failed (non-200)", "status", resp.StatusCode, "body", string(bodyText))
		return nil, fmt.Errorf("OpenRouter API request failed: HTTP %d", resp.StatusCode)
	}

	var parsed openRouterEmbeddingsResponse
	if err := json.Unmarshal(bodyText, &parsed); err != nil {
		log.Error("OpenRouter embedding request failed (json parse)", "error", err, "body", string(bodyText))
		return nil, fmt.Errorf("OpenRouter API request failed: invalid JSON response: %w", err)
	}

	if len(parsed.Data) == 0 || len(parsed.Data[0].Embedding) == 0 {
		return nil, fmt.Errorf("empty embedding returned")
	}

	embedding := parsed.Data[0].Embedding
	log.Info("received OpenRouter embedding response", "dimensions", len(embedding))
	return embedding, nil
}
