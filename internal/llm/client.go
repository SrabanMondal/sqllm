// Package llm wraps communication with local Ollama-compatible models.
// This file exists in internal/llm to define model client contracts independent of CLI orchestration.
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

// Client describes the minimal model operations used by scan and ask flows.
type Client interface {
	Generate(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error)
	Embed(model string, input string) ([]float32, error)
}

// LLMResponse is the normalized response shape consumed by ask orchestration.
type LLMResponse struct {
	Content   string
	ToolCalls []ToolCall
}

// ToolCall represents one function invocation requested by the model.
type ToolCall struct {
	Name      string
	Arguments map[string]any
}

// ToolDefinition describes one Ollama function tool.
type ToolDefinition struct {
	Type     string                 `json:"type"`
	Function ToolFunctionDefinition `json:"function"`
}

// ToolFunctionDefinition contains metadata for a callable tool.
type ToolFunctionDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

// OllamaClient implements Client using the Ollama HTTP API.
type OllamaClient struct {
	BaseURL      string
	SystemPrompt string
	HTTPClient   *http.Client
	Log          *slog.Logger
}

type generateRequest struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
	System string `json:"system,omitempty"`
	Stream bool   `json:"stream"`
	Format any    `json:"format,omitempty"`
}

type generateResponse struct {
	Response string `json:"response"`
	Error    string `json:"error,omitempty"`
}

type chatRequest struct {
	Model    string           `json:"model"`
	Messages []chatMessage    `json:"messages"`
	Stream   bool             `json:"stream"`
	Tools    []ToolDefinition `json:"tools,omitempty"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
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

type embedRequest struct {
	Model string `json:"model"`
	Input string `json:"input"`
}

type embedResponse struct {
	Embeddings [][]float32 `json:"embeddings"`
	Error      string      `json:"error,omitempty"`
}

// Generate executes a non-streaming text generation request against the Ollama /api/generate endpoint.
func (c *OllamaClient) Generate(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	if strings.TrimSpace(c.BaseURL) == "" {
		return nil, errors.New("LLM API request failed: BaseURL is missing or invalid")
	}

	reqBody := chatRequest{
		Model:  model,
		Stream: false,
		Messages: []chatMessage{
			{Role: "system", Content: c.SystemPrompt},
			{Role: "user", Content: prompt},
		},
		Tools: tools,
	}

	c.Log.Info(
		"sending LLM chat request",
		"model",
		model,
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

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		c.Log.Error("LLM API request failed (network error)", "error", err)
		return nil, fmt.Errorf("LLM API request failed: network error: %w", err)
	}
	defer resp.Body.Close()

	bodyText, err := io.ReadAll(resp.Body)
	if err != nil {
		c.Log.Error("LLM API request failed (read body)", "error", err)
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		c.Log.Error("LLM API request failed (non-200)", "status", resp.StatusCode, "body", string(bodyText))
		return nil, fmt.Errorf("LLM API request failed: HTTP %d", resp.StatusCode)
	}

	var parsed chatResponse
	if err := json.Unmarshal(bodyText, &parsed); err != nil {
		c.Log.Error("LLM API request failed (json parse)", "error", err, "body", string(bodyText))
		return nil, fmt.Errorf("LLM API request failed: invalid JSON response: %w", err)
	}

	if parsed.Error != "" {
		c.Log.Error("LLM API request failed (API error)", "error", parsed.Error)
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

	c.Log.Info(
		"received LLM chat response",
		"content_length",
		len(strings.TrimSpace(result.Content)),
		"tool_calls",
		len(result.ToolCalls),
	)

	return result, nil
}

func decodeToolArguments(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return map[string]any{}, nil
	}

	var args map[string]any
	if err := json.Unmarshal(raw, &args); err == nil {
		return args, nil
	}

	var argsText string
	if err := json.Unmarshal(raw, &argsText); err == nil {
		trimmed := strings.TrimSpace(argsText)
		if trimmed == "" {
			return map[string]any{}, nil
		}
		if err := json.Unmarshal([]byte(trimmed), &args); err == nil {
			return args, nil
		}
		return nil, fmt.Errorf("tool arguments string is not valid JSON object")
	}

	return nil, fmt.Errorf("unsupported tool arguments format")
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

	reqBody := generateRequest{
		Model:  model,
		Prompt: prompt,
		System: c.SystemPrompt,
		Stream: false,
		Format: format,
	}

	c.Log.Info("sending LLM generate request",
		"model", model,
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

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		c.Log.Error("LLM API request failed (network error)", "error", err)
		return "", fmt.Errorf("LLM API request failed: network error: %w", err)
	}
	defer resp.Body.Close()

	bodyText, err := io.ReadAll(resp.Body)
	if err != nil {
		c.Log.Error("LLM API request failed (read body)", "error", err)
		return "", fmt.Errorf("LLM API request failed: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		c.Log.Error("LLM API request failed (non-200)", "status", resp.StatusCode, "body", string(bodyText))
		return "", fmt.Errorf("LLM API request failed: HTTP %d", resp.StatusCode)
	}

	var parsed generateResponse
	if err := json.Unmarshal(bodyText, &parsed); err != nil {
		c.Log.Error("LLM API request failed (json parse)", "error", err, "body", string(bodyText))
		return "", fmt.Errorf("LLM API request failed: invalid JSON response: %w", err)
	}

	if parsed.Error != "" {
		c.Log.Error("LLM API request failed (API error)", "error", parsed.Error)
		return "", fmt.Errorf("LLM API request failed: %s", parsed.Error)
	}

	c.Log.Info("received LLM generate response", "response", parsed.Response)
	return parsed.Response, nil
}

// Embed executes an embedding generation request against the Ollama /api/embeddings endpoint.
func (c *OllamaClient) Embed(model string, input string) ([]float32, error) {
	if strings.TrimSpace(c.BaseURL) == "" {
		return nil, errors.New("LLM API request failed: BaseURL is missing or invalid")
	}

	reqBody := embedRequest{
		Model: model,
		Input: input,
	}

	c.Log.Info("sending LLM embed request", "model", model, "input", input)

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

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		c.Log.Error("LLM API request failed (network error)", "error", err)
		return nil, fmt.Errorf("LLM API request failed: network error: %w", err)
	}
	defer resp.Body.Close()

	bodyText, err := io.ReadAll(resp.Body)
	if err != nil {
		c.Log.Error("LLM API request failed (read body)", "error", err)
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		c.Log.Error("LLM API request failed (non-200)", "status", resp.StatusCode, "body", string(bodyText))
		return nil, fmt.Errorf("LLM API request failed: HTTP %d", resp.StatusCode)
	}

	var parsed embedResponse
	if err := json.Unmarshal(bodyText, &parsed); err != nil {
		c.Log.Error("LLM API request failed (json parse)", "error", err, "body", string(bodyText))
		return nil, fmt.Errorf("LLM API request failed: invalid JSON response: %w", err)
	}

	if parsed.Error != "" {
		c.Log.Error("LLM API request failed (API error)", "error", parsed.Error)
		return nil, fmt.Errorf("LLM API request failed: %s", parsed.Error)
	}

	if len(parsed.Embeddings) == 0 || len(parsed.Embeddings[0]) == 0 {
		return nil, fmt.Errorf("empty embedding returned")
	}

	embedding := parsed.Embeddings[0]

	c.Log.Info("received LLM embed response", "dimensions", len(embedding))
	if len(embedding) == 0 {
		return nil, fmt.Errorf("LLM API request failed: empty embedding returned")
	}
	return embedding, nil
}
