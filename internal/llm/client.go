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
	Generate(model string, prompt string) (string, error)
	Embed(model string, input string) ([]float32, error)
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
}

type generateResponse struct {
	Response string `json:"response"`
	Error    string `json:"error,omitempty"`
}

type embedRequest struct {
	Model  string `json:"model"`
	Input string `json:"input"`
}

type embedResponse struct {
	Embeddings [][]float32 `json:"embeddings"`
	Error     string    `json:"error,omitempty"`
}

// Generate executes a non-streaming text generation request against the Ollama /api/generate endpoint.
func (c *OllamaClient) Generate(model string, prompt string) (string, error) {
	if strings.TrimSpace(c.BaseURL) == "" {
		return "", errors.New("LLM API request failed: BaseURL is missing or invalid")
	}

	reqBody := generateRequest{
		Model:  model,
		Prompt: prompt,
		System: c.SystemPrompt,
		Stream: false,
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
		Model:  model,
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
