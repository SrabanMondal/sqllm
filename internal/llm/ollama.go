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

// OllamaClient implements Client using the Ollama HTTP API.
type OllamaClient struct {
	BaseURL      string
	Model        string
	SystemPrompt string
	HTTPClient   *http.Client
	Log          *slog.Logger
}

type ollamaGenerateRequest struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
	System string `json:"system,omitempty"`
	Stream bool   `json:"stream"`
	Format any    `json:"format,omitempty"`
}

type ollamaGenerateResponse struct {
	Response string `json:"response"`
	Error    string `json:"error,omitempty"`
}

type ollamaChatRequest struct {
	Model    string           `json:"model"`
	Messages []chatMessage    `json:"messages"`
	Stream   bool             `json:"stream"`
	Tools    []ToolDefinition `json:"tools,omitempty"`
}

type ollamaChatResponse struct {
	Message struct {
		Content   string `json:"content"`
		ToolCalls []struct {
			Function struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"message"`
	Error string `json:"error,omitempty"`
}

type ollamaEmbedResponse struct {
	Embeddings [][]float32 `json:"embeddings"`
	Error      string      `json:"error,omitempty"`
}

// Generate executes a non-streaming chat request against Ollama /api/chat.
func (c *OllamaClient) Generate(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	if strings.TrimSpace(c.BaseURL) == "" {
		return nil, errors.New("LLM API request failed: BaseURL is missing or invalid")
	}

	resolvedModel := strings.TrimSpace(model)
	if resolvedModel == "" {
		resolvedModel = strings.TrimSpace(c.Model)
	}
	if resolvedModel == "" {
		return nil, errors.New("LLM API request failed: model is missing or invalid")
	}

	log := resolveLogger(c.Log)
	reqBody := ollamaChatRequest{
		Model:  resolvedModel,
		Stream: false,
		Messages: []chatMessage{
			{Role: "system", Content: c.SystemPrompt},
			{Role: "user", Content: prompt},
		},
		Tools: tools,
	}

	log.Info(
		"sending LLM chat request",
		"model",
		resolvedModel,
		"tools_count",
		len(tools),
		"system_prompt",
		c.SystemPrompt,
	)

	b, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}

	url := fmt.Sprintf("%s/api/chat", strings.TrimRight(c.BaseURL, "/"))
	req, err := http.NewRequest("POST", url, bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := resolveHTTPClient(c.HTTPClient).Do(req)
	if err != nil {
		log.Error("LLM API request failed (network error)", "error", err)
		return nil, fmt.Errorf("LLM API request failed: network error: %w", err)
	}
	defer resp.Body.Close()

	bodyText, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Error("LLM API request failed (read body)", "error", err)
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		log.Error("LLM API request failed (non-200)", "status", resp.StatusCode, "body", string(bodyText))
		return nil, fmt.Errorf("LLM API request failed: HTTP %d", resp.StatusCode)
	}

	var parsed ollamaChatResponse
	if err := json.Unmarshal(bodyText, &parsed); err != nil {
		log.Error("LLM API request failed (json parse)", "error", err, "body", string(bodyText))
		return nil, fmt.Errorf("LLM API request failed: invalid JSON response: %w", err)
	}

	if parsed.Error != "" {
		log.Error("LLM API request failed (API error)", "error", parsed.Error)
		return nil, fmt.Errorf("LLM API request failed: %s", parsed.Error)
	}

	result := &LLMResponse{
		Content:   parsed.Message.Content,
		ToolCalls: make([]ToolCall, 0, len(parsed.Message.ToolCalls)),
	}

	for _, toolCall := range parsed.Message.ToolCalls {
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
		"received LLM chat response",
		"content_length",
		len(strings.TrimSpace(result.Content)),
		"tool_calls",
		len(result.ToolCalls),
	)

	return result, nil
}

// GenerateWithRetry wraps Generate with provider-aware transient retry and backoff.
func (c *OllamaClient) GenerateWithRetry(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	return generateWithRetry("ollama", c.Log, func() (*LLMResponse, error) {
		return c.Generate(model, prompt, tools...)
	})
}

// GenerateIntent requests a strict JSON payload with intent text and confidence score.
func (c *OllamaClient) GenerateIntent(model string, prompt string) (string, float64, error) {
	format := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"intent": map[string]any{"type": "string"},
			"conf_score": map[string]any{
				"type":    "number",
				"minimum": 0,
				"maximum": 1,
			},
		},
		"required": []string{"intent", "conf_score"},
	}

	responseText, err := c.generateRaw(model, prompt, format)
	if err != nil {
		return "", 0, err
	}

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

	return strings.TrimSpace(*payload.Intent), confidence, nil
}

func (c *OllamaClient) generateRaw(model string, prompt string, format any) (string, error) {
	if strings.TrimSpace(c.BaseURL) == "" {
		return "", errors.New("LLM API request failed: BaseURL is missing or invalid")
	}

	resolvedModel := strings.TrimSpace(model)
	if resolvedModel == "" {
		resolvedModel = strings.TrimSpace(c.Model)
	}
	if resolvedModel == "" {
		return "", errors.New("LLM API request failed: model is missing or invalid")
	}

	log := resolveLogger(c.Log)
	reqBody := ollamaGenerateRequest{
		Model:  resolvedModel,
		Prompt: prompt,
		System: c.SystemPrompt,
		Stream: false,
		Format: format,
	}

	log.Info("sending LLM generate request",
		"model", resolvedModel,
		"prompt", prompt,
		"system_prompt", c.SystemPrompt,
	)

	b, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("LLM API request failed: %w", err)
	}

	url := fmt.Sprintf("%s/api/generate", strings.TrimRight(c.BaseURL, "/"))
	req, err := http.NewRequest("POST", url, bytes.NewReader(b))
	if err != nil {
		return "", fmt.Errorf("LLM API request failed: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := resolveHTTPClient(c.HTTPClient).Do(req)
	if err != nil {
		log.Error("LLM API request failed (network error)", "error", err)
		return "", fmt.Errorf("LLM API request failed: network error: %w", err)
	}
	defer resp.Body.Close()

	bodyText, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Error("LLM API request failed (read body)", "error", err)
		return "", fmt.Errorf("LLM API request failed: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		log.Error("LLM API request failed (non-200)", "status", resp.StatusCode, "body", string(bodyText))
		return "", fmt.Errorf("LLM API request failed: HTTP %d", resp.StatusCode)
	}

	var parsed ollamaGenerateResponse
	if err := json.Unmarshal(bodyText, &parsed); err != nil {
		log.Error("LLM API request failed (json parse)", "error", err, "body", string(bodyText))
		return "", fmt.Errorf("LLM API request failed: invalid JSON response: %w", err)
	}

	if parsed.Error != "" {
		log.Error("LLM API request failed (API error)", "error", parsed.Error)
		return "", fmt.Errorf("LLM API request failed: %s", parsed.Error)
	}

	log.Info("received LLM generate response", "response", parsed.Response)
	return parsed.Response, nil
}

// Embed executes an embedding generation request against the Ollama /api/embed endpoint.
func (c *OllamaClient) Embed(model string, input string) ([]float32, error) {
	if strings.TrimSpace(c.BaseURL) == "" {
		return nil, errors.New("LLM API request failed: BaseURL is missing or invalid")
	}

	log := resolveLogger(c.Log)
	reqBody := embeddingRequest{
		Model: model,
		Input: input,
	}

	log.Info("sending LLM embed request", "model", model, "input", input)

	b, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}

	url := fmt.Sprintf("%s/api/embed", strings.TrimRight(c.BaseURL, "/"))
	req, err := http.NewRequest("POST", url, bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := resolveHTTPClient(c.HTTPClient).Do(req)
	if err != nil {
		log.Error("LLM API request failed (network error)", "error", err)
		return nil, fmt.Errorf("LLM API request failed: network error: %w", err)
	}
	defer resp.Body.Close()

	bodyText, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Error("LLM API request failed (read body)", "error", err)
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		log.Error("LLM API request failed (non-200)", "status", resp.StatusCode, "body", string(bodyText))
		return nil, fmt.Errorf("LLM API request failed: HTTP %d", resp.StatusCode)
	}

	var parsed ollamaEmbedResponse
	if err := json.Unmarshal(bodyText, &parsed); err != nil {
		log.Error("LLM API request failed (json parse)", "error", err, "body", string(bodyText))
		return nil, fmt.Errorf("LLM API request failed: invalid JSON response: %w", err)
	}

	if parsed.Error != "" {
		log.Error("LLM API request failed (API error)", "error", parsed.Error)
		return nil, fmt.Errorf("LLM API request failed: %s", parsed.Error)
	}

	if len(parsed.Embeddings) == 0 || len(parsed.Embeddings[0]) == 0 {
		return nil, fmt.Errorf("empty embedding returned")
	}

	embedding := parsed.Embeddings[0]
	log.Info("received LLM embed response", "dimensions", len(embedding))
	return embedding, nil
}
