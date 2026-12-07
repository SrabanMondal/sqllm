package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
)

// Role is who wrote a conversation message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// BlockType is the kind of a content block.
type BlockType string

const (
	BlockText       BlockType = "text"
	BlockToolUse    BlockType = "tool_use"
	BlockToolResult BlockType = "tool_result"
	// BlockThinking is a provider's reasoning block (Anthropic: thinking or
	// redacted_thinking). It is opaque: keep it in the history exactly as
	// returned, in its original position, and never edit it. Providers that
	// cannot accept it skip it.
	BlockThinking BlockType = "thinking"
)

// Provider-neutral stop reasons. Anthropic's values pass through unchanged;
// OpenAI-compatible finish reasons are mapped onto these.
const (
	StopEndTurn   = "end_turn"
	StopToolUse   = "tool_use"
	StopMaxTokens = "max_tokens"
)

// ContentBlock is one piece of a message. Which fields are used depends on
// Type:
//   - text: Text
//   - tool_use (assistant): ID, Name, Input
//   - tool_result (user): ToolUseID, Content, IsError
//   - thinking (assistant): Raw
//
// Raw on an assistant text or tool_use block holds provider fields that
// sqllm does not model (OpenAI-compatible: the message's or tool call's
// extra_content, where Gemini keeps thought signatures). Keep it with the
// block; providers that do not know it ignore it.
type ContentBlock struct {
	Type BlockType

	Text string

	ID    string
	Name  string
	Input map[string]any

	ToolUseID string
	Content   string
	IsError   bool

	// Raw is the provider's own JSON for an opaque block (thinking), or the
	// unmodeled fields of a text or tool_use block: sent back unchanged so
	// signatures stay valid. Do not inspect or modify it.
	Raw json.RawMessage
}

// TextBlock builds a text block.
func TextBlock(text string) ContentBlock { return ContentBlock{Type: BlockText, Text: text} }

// ToolUseBlock builds an assistant tool call.
func ToolUseBlock(id, name string, input map[string]any) ContentBlock {
	return ContentBlock{Type: BlockToolUse, ID: id, Name: name, Input: input}
}

// ToolResultBlock builds the result of the tool call with id toolUseID.
func ToolResultBlock(toolUseID, content string, isError bool) ContentBlock {
	return ContentBlock{Type: BlockToolResult, ToolUseID: toolUseID, Content: content, IsError: isError}
}

// Message is one conversation turn.
type Message struct {
	Role    Role
	Content []ContentBlock
}

// UserText is a user message holding one text block.
func UserText(text string) Message {
	return Message{Role: RoleUser, Content: []ContentBlock{TextBlock(text)}}
}

// ConverseRequest is a whole conversation sent to a chat model. Empty Model
// or System fall back to the client's configured model and system prompt.
// MaxTokens <= 0 uses the provider default. Cache asks the provider to cache
// the conversation prefix (Anthropic: top-level cache_control; ignored by
// OpenAI-compatible endpoints, which cache automatically if at all).
type ConverseRequest struct {
	Model     string
	System    string
	Messages  []Message
	Tools     []ToolDefinition
	MaxTokens int
	Cache     bool
}

// ConverseResponse is the next assistant turn.
type ConverseResponse struct {
	Content    []ContentBlock
	StopReason string
	Usage      Usage
}

// Message returns the response as an assistant message, ready to append to
// the conversation history.
func (r *ConverseResponse) Message() Message {
	return Message{Role: RoleAssistant, Content: r.Content}
}

// Text joins the response's text blocks.
func (r *ConverseResponse) Text() string {
	var texts []string
	for _, b := range r.Content {
		if b.Type == BlockText {
			texts = append(texts, b.Text)
		}
	}
	return strings.TrimSpace(strings.Join(texts, "\n"))
}

// ToolUses returns the response's tool_use blocks.
func (r *ConverseResponse) ToolUses() []ContentBlock {
	var out []ContentBlock
	for _, b := range r.Content {
		if b.Type == BlockToolUse {
			out = append(out, b)
		}
	}
	return out
}

// Converser is the one call each provider implements; the single-turn
// methods are built on it. Every ChatModel is a Converser.
type Converser interface {
	Converse(ctx context.Context, req ConverseRequest) (*ConverseResponse, error)
}

// ConverseWithRetry is c.Converse with the same transient-error retry and
// backoff as GenerateWithRetry (HTTP 429, 5xx including 529 overloaded,
// timeouts). It stops early when ctx is done. log may be nil.
func ConverseWithRetry(ctx context.Context, c Converser, req ConverseRequest, log *slog.Logger) (*ConverseResponse, error) {
	return withRetry(ctx, "converse", log, func(cctx context.Context) (*ConverseResponse, error) {
		return c.Converse(cctx, req)
	})
}

// singleTurn sends one system + user turn and returns sqllm's normalized
// response (text joined, tool_use blocks as tool calls).
func singleTurn(c Converser, model, system, prompt string, tools []ToolDefinition) (*LLMResponse, error) {
	return singleTurnContext(context.Background(), c, model, system, prompt, tools)
}

func singleTurnContext(ctx context.Context, c Converser, model, system, prompt string, tools []ToolDefinition) (*LLMResponse, error) {
	resp, err := c.Converse(ctx, ConverseRequest{
		Model:    model,
		System:   system,
		Messages: []Message{UserText(prompt)},
		Tools:    tools,
	})
	if err != nil {
		return nil, err
	}
	out := &LLMResponse{Content: resp.Text(), ToolCalls: []ToolCall{}}
	for _, b := range resp.ToolUses() {
		out.ToolCalls = append(out.ToolCalls, ToolCall{Name: b.Name, Arguments: b.Input})
	}
	return out, nil
}

// singleTurnIntent sends prompt under the intent system prompt and parses
// intent + confidence.
func singleTurnIntent(c Converser, model, prompt string) (string, float64, error) {
	resp, err := singleTurn(c, model, IntentSystemPrompt, prompt, nil)
	if err != nil {
		return "", 0, err
	}
	if resp.Content == "" {
		return "", 0, fmt.Errorf("LLM intent response is missing content")
	}
	intent, confidence, err := parseIntentResponse(resp.Content)
	if err != nil {
		return "", 0, fmt.Errorf("LLM intent response parse failed: %w", err)
	}
	return intent, confidence, nil
}
