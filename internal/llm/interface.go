// Package llm wraps communication with model providers and exposes a normalized client interface.
package llm

import "context"

// ChatModel is the chat capability of a provider: single-turn calls used by
// the ask/enrich pipeline, and a multi-turn conversation call with tools.
type ChatModel interface {
	// Generate sends one system + user turn, optionally with tools.
	Generate(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error)
	// GenerateWithRetry is Generate with retry on transient errors.
	GenerateWithRetry(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error)
	// GenerateIntent uses the intent system prompt and parses intent + confidence.
	GenerateIntent(model string, prompt string) (string, float64, error)
	// Converse sends a whole conversation (with tool calls and tool results)
	// and returns the next assistant turn.
	Converse(ctx context.Context, req ConverseRequest) (*ConverseResponse, error)
}

// Embedder turns text into an embedding vector.
type Embedder interface {
	Embed(model string, input string) ([]float32, error)
}

// Client is the composite the rest of sqllm uses: a chat model plus an
// embedder, which may live at different endpoints. NewClient builds it.
type Client interface {
	ChatModel
	Embedder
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

// ToolDefinition describes one function tool.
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
