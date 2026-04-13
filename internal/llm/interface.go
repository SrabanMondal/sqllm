// Package llm wraps communication with model providers and exposes a normalized client interface.
package llm

// Client describes the minimal model operations used by ask/enrich flows.
type Client interface {
	Generate(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error)
	GenerateWithRetry(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error)
	Embed(model string, input string) ([]float32, error)
	GenerateIntent(model string, prompt string) (string, float64, error)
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

// chatMessage is shared across provider chat payloads.
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// embeddingRequest is shared across provider embedding payloads.
type embeddingRequest struct {
	Model string `json:"model"`
	Input string `json:"input"`
}
