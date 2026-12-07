package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
)

// OpenRouterBaseURL is OpenRouter's OpenAI-compatible endpoint, for profiles
// that used the removed "openrouter" provider.
const OpenRouterBaseURL = "https://openrouter.ai/api/v1"

// OpenAICompatClient is a ChatModel and an Embedder for any OpenAI-compatible
// API (/chat/completions and /embeddings): OpenRouter, a local router, or a
// local server such as Ollama (http://localhost:11434/v1), llama.cpp or vLLM.
// An empty APIKey sends no Authorization header (local servers). The fields
// are read-only after construction.
type OpenAICompatClient struct {
	BaseURL      string
	APIKey       string
	Model        string
	SystemPrompt string
	HTTPClient   *http.Client
	Log          *slog.Logger
	// Meter and Pacer: nil means DefaultMeter / DefaultPacer.
	Meter *Meter
	Pacer *Pacer
}

// openAIMessage is one chat message. Content is a pointer so an assistant
// message that only calls tools sends "content": null. Extra holds the
// message's passthrough fields (see openAIPassthroughKeys).
type openAIMessage struct {
	Role       string           `json:"role"`
	Content    *string          `json:"content"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	Extra      json.RawMessage  `json:"-"`
}

// openAIToolCall is one tool call. Extra holds its passthrough fields.
type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
	Extra json.RawMessage `json:"-"`
}

// openAIPassthroughKeys are fields of an assistant message or tool call that
// sqllm does not model but must send back unchanged when the history is
// replayed. Gemini's OpenAI-compatible endpoint puts thought signatures in
// tool_calls[N].extra_content.google.thought_signature and rejects the next
// turn (HTTP 400) when they are missing. This is an allowlist on purpose:
// other servers return response-only fields (index, refusal, reasoning_content)
// that some of them reject as input, so unknown fields are not echoed.
var openAIPassthroughKeys = []string{"extra_content"}

// pickPassthrough returns a JSON object holding only the passthrough fields
// of the JSON object data, with their values byte-for-byte as received, or
// nil when there are none.
func pickPassthrough(data []byte) (json.RawMessage, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	for _, k := range openAIPassthroughKeys {
		v, ok := all[k]
		if !ok || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			continue
		}
		if buf.Len() == 0 {
			buf.WriteByte('{')
		} else {
			buf.WriteByte(',')
		}
		key, _ := json.Marshal(k)
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(v)
	}
	if buf.Len() == 0 {
		return nil, nil
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// withPassthrough appends the fields of the JSON object extra to the JSON
// object base. With no extra, base is returned unchanged.
func withPassthrough(base []byte, extra json.RawMessage) ([]byte, error) {
	extra = bytes.TrimSpace(extra)
	if len(extra) == 0 {
		return base, nil
	}
	if extra[0] != '{' || extra[len(extra)-1] != '}' {
		return nil, errors.New("passthrough fields must be a JSON object")
	}
	inner := bytes.TrimSpace(extra[1 : len(extra)-1])
	if len(inner) == 0 {
		return base, nil
	}
	out := make([]byte, 0, len(base)+len(inner)+1)
	out = append(out, base[:len(base)-1]...)
	out = append(out, ',')
	out = append(out, inner...)
	out = append(out, '}')
	return out, nil
}

func (m openAIMessage) MarshalJSON() ([]byte, error) {
	type plain openAIMessage
	base, err := json.Marshal(plain(m))
	if err != nil {
		return nil, err
	}
	return withPassthrough(base, m.Extra)
}

func (m *openAIMessage) UnmarshalJSON(data []byte) error {
	type plain openAIMessage
	if err := json.Unmarshal(data, (*plain)(m)); err != nil {
		return err
	}
	extra, err := pickPassthrough(data)
	m.Extra = extra
	return err
}

func (tc openAIToolCall) MarshalJSON() ([]byte, error) {
	type plain openAIToolCall
	base, err := json.Marshal(plain(tc))
	if err != nil {
		return nil, err
	}
	return withPassthrough(base, tc.Extra)
}

func (tc *openAIToolCall) UnmarshalJSON(data []byte) error {
	type plain openAIToolCall
	if err := json.Unmarshal(data, (*plain)(tc)); err != nil {
		return err
	}
	extra, err := pickPassthrough(data)
	tc.Extra = extra
	return err
}

type openAIChatRequest struct {
	Model     string           `json:"model"`
	Messages  []openAIMessage  `json:"messages"`
	Tools     []ToolDefinition `json:"tools,omitempty"`
	MaxTokens int              `json:"max_tokens,omitempty"`
}

type openAIChatResponse struct {
	Usage struct {
		PromptTokens        int64 `json:"prompt_tokens"`
		CompletionTokens    int64 `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Choices []struct {
		FinishReason string        `json:"finish_reason"`
		Message      openAIMessage `json:"message"`
	} `json:"choices"`
}

type openAIEmbeddingRequest struct {
	Model string `json:"model"`
	Input string `json:"input"`
}

type openAIEmbeddingsResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

func (c *OpenAICompatClient) baseURL() string {
	return strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
}

func (c *OpenAICompatClient) resolveModel(model string) (string, error) {
	if c.baseURL() == "" {
		return "", errors.New("LLM API request failed: base URL is missing")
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

// HTTPError is a non-200 reply of an OpenAI-compatible endpoint. Its text
// keeps the status (used by retry classification) and a short slice of the
// body; the classification of errors no retry can fix reads more of the body
// (a "retryable": false may come late in it).
type HTTPError struct {
	Status int
	// Text is the start of the body, safe to log.
	Text string
	body string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("LLM API request failed: HTTP %d: %s", e.Status, e.Text)
}

// httpError builds the error of a non-200 reply.
func httpError(status int, body []byte) *HTTPError {
	text := strings.TrimSpace(string(body))
	full := text
	if len(full) > 16<<10 {
		full = full[:16<<10]
	}
	if len(text) > 300 {
		text = text[:300] + "..."
	}
	return &HTTPError{Status: status, Text: text, body: full}
}

// post sends a JSON body to path and returns the response body of a 200 reply.
func (c *OpenAICompatClient) post(ctx context.Context, path string, payload any, log *slog.Logger) ([]byte, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL()+path, bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}
	if key := strings.TrimSpace(c.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Content-Type", "application/json")

	if path == "/chat/completions" {
		pacerOrDefault(c.Pacer).Wait()
		meterOrDefault(c.Meter).CountRequest()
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

func strPtr(s string) *string { return &s }

// toOpenAIMessages converts provider-neutral messages. Tool results become
// role "tool" messages (sent before any user text of the same turn, so they
// directly follow the assistant's tool_calls); tool_use blocks become the
// assistant's tool_calls with their ids preserved.
func toOpenAIMessages(system string, msgs []Message) ([]openAIMessage, error) {
	out := make([]openAIMessage, 0, len(msgs)+1)
	if strings.TrimSpace(system) != "" {
		out = append(out, openAIMessage{Role: "system", Content: strPtr(system)})
	}
	for i, m := range msgs {
		var texts []string
		switch m.Role {
		case RoleUser:
			for _, b := range m.Content {
				switch b.Type {
				case BlockText:
					texts = append(texts, b.Text)
				case BlockToolResult:
					content := b.Content
					if b.IsError {
						content = "Error: " + content
					}
					out = append(out, openAIMessage{Role: "tool", Content: strPtr(content), ToolCallID: b.ToolUseID})
				default:
					return nil, fmt.Errorf("message %d: block type %q is not allowed in a user message", i, b.Type)
				}
			}
			if len(texts) > 0 {
				out = append(out, openAIMessage{Role: "user", Content: strPtr(strings.Join(texts, "\n"))})
			}
		case RoleAssistant:
			msg := openAIMessage{Role: "assistant"}
			for _, b := range m.Content {
				switch b.Type {
				case BlockText:
					// A text block's Raw is the assistant message's own
					// passthrough fields; an empty text with Raw exists only
					// to carry them.
					if len(b.Raw) > 0 && msg.Extra == nil {
						msg.Extra = b.Raw
					}
					if b.Text != "" || len(b.Raw) == 0 {
						texts = append(texts, b.Text)
					}
				case BlockToolUse:
					input := b.Input
					if input == nil {
						input = map[string]any{}
					}
					args, err := json.Marshal(input)
					if err != nil {
						return nil, fmt.Errorf("message %d: tool %q input: %w", i, b.Name, err)
					}
					// OpenAI sends arguments as a JSON-encoded string.
					argsText, _ := json.Marshal(string(args))
					tc := openAIToolCall{ID: b.ID, Type: "function", Extra: b.Raw}
					tc.Function.Name = b.Name
					tc.Function.Arguments = argsText
					msg.ToolCalls = append(msg.ToolCalls, tc)
				case BlockThinking:
					// Another provider's opaque reasoning: chat completions
					// has no place for it.
				default:
					return nil, fmt.Errorf("message %d: block type %q is not allowed in an assistant message", i, b.Type)
				}
			}
			if len(texts) > 0 {
				msg.Content = strPtr(strings.Join(texts, "\n"))
			}
			out = append(out, msg)
		default:
			return nil, fmt.Errorf("message %d: unsupported role %q", i, m.Role)
		}
	}
	return out, nil
}

func openAIStopReason(finish string) string {
	switch finish {
	case "stop":
		return StopEndTurn
	case "tool_calls", "function_call":
		return StopToolUse
	case "length":
		return StopMaxTokens
	default:
		return finish
	}
}

// Converse sends the conversation to /chat/completions. req.Cache is ignored.
func (c *OpenAICompatClient) Converse(ctx context.Context, req ConverseRequest) (*ConverseResponse, error) {
	resolvedModel, err := c.resolveModel(req.Model)
	if err != nil {
		return nil, err
	}
	system := req.System
	if strings.TrimSpace(system) == "" {
		system = c.SystemPrompt
	}
	msgs, err := toOpenAIMessages(system, req.Messages)
	if err != nil {
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}

	log := resolveLogger(c.Log)
	log.Info("sending chat request", "base_url", c.baseURL(), "model", resolvedModel, "messages", len(msgs), "tools_count", len(req.Tools))

	bodyText, err := c.post(ctx, "/chat/completions", openAIChatRequest{
		Model:     resolvedModel,
		Messages:  msgs,
		Tools:     req.Tools,
		MaxTokens: req.MaxTokens,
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

	cached := parsed.Usage.PromptTokensDetails.CachedTokens
	usage := Usage{
		InputTokens:     parsed.Usage.PromptTokens - cached,
		CacheReadTokens: cached,
		OutputTokens:    parsed.Usage.CompletionTokens,
	}
	// Priced from the built-in table or the profile's pricing; a model with
	// no known price (router, local server) counts tokens at $0.
	meterOrDefault(c.Meter).Record(resolvedModel, usage, false)
	log.Info("token usage", "prompt_tokens", parsed.Usage.PromptTokens, "cached_tokens", cached, "completion_tokens", parsed.Usage.CompletionTokens)

	choice := parsed.Choices[0]
	out := &ConverseResponse{StopReason: openAIStopReason(choice.FinishReason), Usage: usage}
	text := ""
	if choice.Message.Content != nil {
		text = strings.TrimSpace(*choice.Message.Content)
	}
	if text != "" || len(choice.Message.Extra) > 0 {
		// The message's passthrough fields ride on its text block (an empty
		// one when the message has no text).
		b := TextBlock(text)
		b.Raw = choice.Message.Extra
		out.Content = append(out.Content, b)
	}
	for i, tc := range choice.Message.ToolCalls {
		if tc.Function.Name == "" {
			return nil, fmt.Errorf("invalid tool call: missing function name")
		}
		args, err := decodeToolArguments(tc.Function.Arguments)
		if err != nil {
			return nil, fmt.Errorf("invalid tool arguments for %q: %w", tc.Function.Name, err)
		}
		id := tc.ID
		if id == "" {
			id = fmt.Sprintf("call_%d", i) // some local servers omit ids
		}
		b := ToolUseBlock(id, tc.Function.Name, args)
		b.Raw = tc.Extra // e.g. Gemini's thought signature; sent back unchanged
		out.Content = append(out.Content, b)
	}
	if len(choice.Message.ToolCalls) > 0 && out.StopReason == StopEndTurn {
		out.StopReason = StopToolUse // some servers report "stop" with tool calls
	}

	log.Info("received chat response", "content_blocks", len(out.Content), "stop_reason", out.StopReason)
	return out, nil
}

// Generate executes one non-streaming chat completions request.
func (c *OpenAICompatClient) Generate(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	return singleTurn(c, model, c.SystemPrompt, prompt, tools)
}

// GenerateWithRetry wraps Generate with provider-aware transient retry and backoff.
func (c *OpenAICompatClient) GenerateWithRetry(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	return generateWithRetry("openai-compatible", c.Log, func() (*LLMResponse, error) {
		return c.Generate(model, prompt, tools...)
	})
}

// GenerateIntent uses the intent system prompt (passed per call) and parses
// intent + confidence.
func (c *OpenAICompatClient) GenerateIntent(model string, prompt string) (string, float64, error) {
	return singleTurnIntent(c, model, prompt)
}

// Embed executes an embedding request against /embeddings.
func (c *OpenAICompatClient) Embed(model string, input string) ([]float32, error) {
	return c.EmbedContext(context.Background(), model, input)
}

// EmbedContext is Embed under ctx.
func (c *OpenAICompatClient) EmbedContext(ctx context.Context, model string, input string) ([]float32, error) {
	resolvedModel, err := c.resolveModel(model)
	if err != nil {
		return nil, err
	}

	log := resolveLogger(c.Log)
	log.Info("sending embedding request", "base_url", c.baseURL(), "model", resolvedModel)

	cctx, cancel := callContext(ctx)
	defer cancel()
	bodyText, err := c.post(cctx, "/embeddings", openAIEmbeddingRequest{Model: resolvedModel, Input: input}, log)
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
