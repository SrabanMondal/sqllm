// Package llm wraps communication with local Ollama-compatible models.
// This file exists in internal/llm to define model client contracts independent of CLI orchestration.
package llm

import (
	"fmt"
	"log/slog"
	"math/rand"
)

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
	// If it's the ask loop searching, return the original stub
	if prompt == "list all users" {
		return "SEARCH users FROM schema;", nil
	}
	return fmt.Sprintf("this table name is %s", prompt), nil
}

// Embed mock.
func (c *StubClient) Embed(model string, input string) ([]float32, error) {
	vec := make([]float32, 8)
	for i := range vec {
		vec[i] = rand.Float32()
	}
	return vec, nil
}
