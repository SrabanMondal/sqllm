// Package llm wraps communication with local Ollama-compatible models.
// This file exists in internal/llm to define model client contracts independent of CLI orchestration.
package llm

import "log/slog"

// Client describes the minimal model operations used by scan and ask flows.
type Client interface {
	Generate(model string, prompt string) (string, error)
	Embed(model string, input string) ([]float32, error)
}

// StubClient is a mock implementation of Client for Phase 1.
type StubClient struct {
	Log *slog.Logger
}

// Generate mock.
func (c *StubClient) Generate(model string, prompt string) (string, error) {
	c.Log.Info("generating text (stub)", "model", model)
	// Naive check if this is a "first pass" generating SEARCH
	if prompt == "list all users" {
		c.Log.Info("model requested schema search (stub)")
		return "SEARCH users FROM schema;", nil
	}
	return "SELECT 'stub';", nil
}

// Embed mock.
func (c *StubClient) Embed(model string, input string) ([]float32, error) {
	c.Log.Info("generating embeddings (stub)", "model", model)
	return []float32{0.1, 0.2, 0.3}, nil
}
