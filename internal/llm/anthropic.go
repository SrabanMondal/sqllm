package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// ProviderAnthropic calls Claude through Anthropic's native Messages API.
const ProviderAnthropic Provider = "anthropic"

const anthropicMaxTokens = 16000

// AnthropicClient is a ChatModel (and BatchGenerator) for Claude models.
// Embeddings are not offered by Anthropic: NewClient pairs it with an
// OpenAI-compatible embedder. The fields are read-only after construction,
// so one client may be used from several goroutines.
type AnthropicClient struct {
	client       anthropic.Client
	Model        string
	SystemPrompt string
	// Effort is "", "low", "medium", "high", "xhigh" or "max". Empty keeps
	// the model's default.
	Effort string
	Log    *slog.Logger
	// Meter and Pacer: nil means DefaultMeter / DefaultPacer.
	Meter *Meter
	Pacer *Pacer
}

// NewAnthropicClient builds a client. An empty apiKey lets the SDK resolve
// credentials itself (ANTHROPIC_API_KEY and friends).
func NewAnthropicClient(apiKey, model, systemPrompt, effort string, httpClient *http.Client, log *slog.Logger) *AnthropicClient {
	opts := []option.RequestOption{}
	if strings.TrimSpace(apiKey) != "" {
		opts = append(opts, option.WithAPIKey(apiKey))
	}
	if httpClient != nil {
		opts = append(opts, option.WithHTTPClient(httpClient))
	}
	return &AnthropicClient{
		client:       anthropic.NewClient(opts...),
		Model:        model,
		SystemPrompt: systemPrompt,
		Effort:       strings.ToLower(strings.TrimSpace(effort)),
		Log:          log,
	}
}

// params builds the request. system is passed per call (never read from a
// mutable field), so concurrent calls with different prompts are safe.
func (c *AnthropicClient) params(model, system string, messages []anthropic.MessageParam, tools []ToolDefinition, maxTokens int) anthropic.MessageNewParams {
	if maxTokens <= 0 {
		maxTokens = anthropicMaxTokens
	}
	p := anthropic.MessageNewParams{
		Model:     anthropic.Model(model),
		MaxTokens: int64(maxTokens),
		Messages:  messages,
	}
	if strings.TrimSpace(system) != "" {
		p.System = []anthropic.TextBlockParam{{Text: system}}
	}
	if c.Effort != "" {
		p.OutputConfig = anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffort(c.Effort)}
	}
	for _, t := range tools {
		tp := anthropic.ToolParam{
			Name:        t.Function.Name,
			Description: anthropic.String(t.Function.Description),
			InputSchema: toolInputSchema(t.Function.Parameters),
		}
		p.Tools = append(p.Tools, anthropic.ToolUnionParam{OfTool: &tp})
	}
	return p
}

func toolInputSchema(params map[string]any) anthropic.ToolInputSchemaParam {
	schema := anthropic.ToolInputSchemaParam{}
	if props, ok := params["properties"].(map[string]any); ok {
		schema.Properties = props
	}
	if req, ok := params["required"].([]string); ok {
		schema.Required = req
	}
	return schema
}

// toAnthropicMessages converts provider-neutral messages to SDK params.
func toAnthropicMessages(msgs []Message) ([]anthropic.MessageParam, error) {
	out := make([]anthropic.MessageParam, 0, len(msgs))
	for i, m := range msgs {
		blocks := make([]anthropic.ContentBlockParamUnion, 0, len(m.Content))
		for _, b := range m.Content {
			switch b.Type {
			case BlockText:
				if b.Text == "" && len(b.Raw) > 0 {
					continue // only carries another provider's message fields
				}
				blocks = append(blocks, anthropic.NewTextBlock(b.Text))
			case BlockToolUse:
				input := b.Input
				if input == nil {
					input = map[string]any{}
				}
				blocks = append(blocks, anthropic.NewToolUseBlock(b.ID, input, b.Name))
			case BlockToolResult:
				blocks = append(blocks, anthropic.NewToolResultBlock(b.ToolUseID, b.Content, b.IsError))
			case BlockThinking:
				p, err := thinkingParam(b.Raw)
				if err != nil {
					return nil, fmt.Errorf("message %d: %w", i, err)
				}
				blocks = append(blocks, p)
			default:
				return nil, fmt.Errorf("message %d: unsupported content block type %q", i, b.Type)
			}
		}
		switch m.Role {
		case RoleUser:
			out = append(out, anthropic.NewUserMessage(blocks...))
		case RoleAssistant:
			out = append(out, anthropic.NewAssistantMessage(blocks...))
		default:
			return nil, fmt.Errorf("message %d: unsupported role %q", i, m.Role)
		}
	}
	return out, nil
}

func (c *AnthropicClient) resolveModel(model string) (string, error) {
	m := strings.TrimSpace(model)
	if m == "" {
		m = strings.TrimSpace(c.Model)
	}
	if m == "" {
		return "", errors.New("LLM API request failed: model is missing")
	}
	return m, nil
}

// wrapAnthropicError keeps the HTTP status in the message so retry and eval
// error classification work the same as for the other providers.
func wrapAnthropicError(err error) error {
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		return fmt.Errorf("LLM API request failed: HTTP %d: %s", apiErr.StatusCode, truncateErr(apiErr.Error()))
	}
	return fmt.Errorf("LLM API request failed: network error: %w", err)
}

func truncateErr(s string) string {
	if len(s) > 300 {
		return s[:300] + "..."
	}
	return s
}

func anthropicUsage(u anthropic.Usage) Usage {
	return Usage{
		InputTokens:      u.InputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadInputTokens,
		CacheWriteTokens: u.CacheCreationInputTokens,
	}
}

// thinkingParam rebuilds a thinking or redacted_thinking block from the raw
// JSON the API returned, through the SDK's own response-to-param conversion,
// so the signature (or redacted data) and the thinking text, even when
// empty, go back unchanged.
func thinkingParam(raw []byte) (anthropic.ContentBlockParamUnion, error) {
	var block anthropic.ContentBlockUnion
	if err := json.Unmarshal(raw, &block); err != nil {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("invalid thinking block: %w", err)
	}
	switch block.AsAny().(type) {
	case anthropic.ThinkingBlock, anthropic.RedactedThinkingBlock:
		return block.ToParam(), nil
	default:
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("thinking block holds type %q", block.Type)
	}
}

// fromAnthropicMessage turns a Claude message into a provider-neutral
// response: text, tool_use and thinking / redacted_thinking blocks kept in
// their original order (thinking as opaque raw JSON), refusal an error.
func fromAnthropicMessage(msg *anthropic.Message) (*ConverseResponse, error) {
	if msg.StopReason == anthropic.StopReasonRefusal {
		return nil, fmt.Errorf("model refused the request (category %q)", msg.StopDetails.Category)
	}
	out := &ConverseResponse{StopReason: string(msg.StopReason), Usage: anthropicUsage(msg.Usage)}
	for _, block := range msg.Content {
		switch b := block.AsAny().(type) {
		case anthropic.ThinkingBlock, anthropic.RedactedThinkingBlock:
			raw := block.RawJSON()
			if raw == "" {
				return nil, fmt.Errorf("thinking block of type %q has no raw JSON", block.Type)
			}
			out.Content = append(out.Content, ContentBlock{Type: BlockThinking, Raw: json.RawMessage(raw)})
		case anthropic.TextBlock:
			out.Content = append(out.Content, TextBlock(b.Text))
		case anthropic.ToolUseBlock:
			args, err := decodeToolArguments([]byte(b.JSON.Input.Raw()))
			if err != nil {
				return nil, fmt.Errorf("invalid tool arguments for %q: %w", b.Name, err)
			}
			out.Content = append(out.Content, ToolUseBlock(b.ID, b.Name, args))
		}
	}
	return out, nil
}

// responseToLLM turns a Claude message into sqllm's single-turn response.
func responseToLLM(msg *anthropic.Message) (*LLMResponse, error) {
	resp, err := fromAnthropicMessage(msg)
	if err != nil {
		return nil, err
	}
	out := &LLMResponse{Content: resp.Text()}
	for _, b := range resp.ToolUses() {
		out.ToolCalls = append(out.ToolCalls, ToolCall{Name: b.Name, Arguments: b.Input})
	}
	return out, nil
}

// Converse sends the conversation with native tool_use / tool_result blocks.
// With req.Cache, top-level cache_control caches the prefix up to the last
// cacheable block.
func (c *AnthropicClient) Converse(ctx context.Context, req ConverseRequest) (*ConverseResponse, error) {
	m, err := c.resolveModel(req.Model)
	if err != nil {
		return nil, err
	}
	system := req.System
	if strings.TrimSpace(system) == "" {
		system = c.SystemPrompt
	}
	msgs, err := toAnthropicMessages(req.Messages)
	if err != nil {
		return nil, fmt.Errorf("LLM API request failed: %w", err)
	}
	p := c.params(m, system, msgs, req.Tools, req.MaxTokens)
	if req.Cache {
		p.CacheControl = anthropic.NewCacheControlEphemeralParam()
	}

	log := resolveLogger(c.Log)
	log.Info("sending Anthropic request", "model", m, "messages", len(msgs), "tools_count", len(req.Tools), "cache", req.Cache)

	pacerOrDefault(c.Pacer).Wait()
	meter := meterOrDefault(c.Meter)
	meter.CountRequest()
	var reqOpts []option.RequestOption
	if pol, ok := callPolicyOf(ctx); ok && pol.Retries == 0 {
		// The next provider is the retry: no SDK retries either.
		reqOpts = append(reqOpts, option.WithMaxRetries(0))
	}
	msg, err := c.client.Messages.New(ctx, p, reqOpts...)
	if err != nil {
		return nil, wrapAnthropicError(err)
	}
	usage := anthropicUsage(msg.Usage)
	meter.Record(m, usage, false)
	log.Info("token usage", "input_tokens", usage.InputTokens, "cache_read_tokens", usage.CacheReadTokens,
		"cache_write_tokens", usage.CacheWriteTokens, "output_tokens", usage.OutputTokens, "stop_reason", msg.StopReason)

	return fromAnthropicMessage(msg)
}

// Generate sends one system + user turn, optionally with tools.
func (c *AnthropicClient) Generate(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	return singleTurn(c, model, c.SystemPrompt, prompt, tools)
}

// GenerateWithRetry adds sqllm's transient-error retry on top of the SDK's own.
func (c *AnthropicClient) GenerateWithRetry(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	return generateWithRetry("anthropic", c.Log, func() (*LLMResponse, error) {
		return c.Generate(model, prompt, tools...)
	})
}

// GenerateIntent uses the intent system prompt (passed per call) and parses
// intent + confidence.
func (c *AnthropicClient) GenerateIntent(model string, prompt string) (string, float64, error) {
	return singleTurnIntent(c, model, prompt)
}

// BatchItem is one prompt in a Message Batch.
type BatchItem struct {
	ID     string // custom_id: letters, digits, _ and -, at most 64 chars
	Prompt string
}

// BatchResult is the outcome of one batch item.
type BatchResult struct {
	Response     *LLMResponse
	Err          error
	InputTokens  int64
	OutputTokens int64
	CostUSD      float64 // at batch (half) price
}

// BatchGenerator is implemented by chat models that support asynchronous
// batches. Discover it with AsBatchGenerator.
type BatchGenerator interface {
	SubmitBatch(model string, items []BatchItem) (string, error)
	WaitBatch(batchID string, pollEvery time.Duration, timeout time.Duration) (map[string]BatchResult, error)
}

// SubmitBatch sends all items as one Message Batch (no tools) and returns its id.
func (c *AnthropicClient) SubmitBatch(model string, items []BatchItem) (string, error) {
	m, err := c.resolveModel(model)
	if err != nil {
		return "", err
	}
	reqs := make([]anthropic.MessageBatchNewParamsRequest, 0, len(items))
	for _, it := range items {
		p := c.params(m, c.SystemPrompt, []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(it.Prompt)),
		}, nil, 0)
		reqs = append(reqs, anthropic.MessageBatchNewParamsRequest{
			CustomID: it.ID,
			Params: anthropic.MessageBatchNewParamsRequestParams{
				Model:        p.Model,
				MaxTokens:    p.MaxTokens,
				Messages:     p.Messages,
				System:       p.System,
				OutputConfig: p.OutputConfig,
			},
		})
	}
	batch, err := c.client.Messages.Batches.New(context.Background(), anthropic.MessageBatchNewParams{Requests: reqs})
	if err != nil {
		return "", wrapAnthropicError(err)
	}
	resolveLogger(c.Log).Info("submitted message batch", "batch_id", batch.ID, "requests", len(items))
	return batch.ID, nil
}

// WaitBatch polls until the batch ends, then returns results keyed by custom_id.
// Results arrive in any order, so they are matched by id, never by position.
func (c *AnthropicClient) WaitBatch(batchID string, pollEvery time.Duration, timeout time.Duration) (map[string]BatchResult, error) {
	log := resolveLogger(c.Log)
	deadline := time.Now().Add(timeout)
	ctx := context.Background()
	model := c.Model
	meter := meterOrDefault(c.Meter)

	for {
		batch, err := c.client.Messages.Batches.Get(ctx, batchID, anthropic.MessageBatchGetParams{})
		if err != nil {
			return nil, wrapAnthropicError(err)
		}
		if batch.ProcessingStatus == anthropic.MessageBatchProcessingStatusEnded {
			break
		}
		log.Info("waiting for message batch", "batch_id", batchID, "status", batch.ProcessingStatus,
			"processing", batch.RequestCounts.Processing, "succeeded", batch.RequestCounts.Succeeded)
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("batch %s did not finish within %s", batchID, timeout)
		}
		time.Sleep(pollEvery)
	}

	results := map[string]BatchResult{}
	stream := c.client.Messages.Batches.ResultsStreaming(ctx, batchID, anthropic.MessageBatchResultsParams{})
	for stream.Next() {
		item := stream.Current()
		switch r := item.Result.AsAny().(type) {
		case anthropic.MessageBatchSucceededResult:
			msg := r.Message
			usage := anthropicUsage(msg.Usage)
			cost := meter.Record(model, usage, true)
			resp, err := responseToLLM(&msg)
			results[item.CustomID] = BatchResult{Response: resp, Err: err, InputTokens: usage.TotalInput(), OutputTokens: usage.OutputTokens, CostUSD: cost}
		case anthropic.MessageBatchErroredResult:
			results[item.CustomID] = BatchResult{Err: fmt.Errorf("LLM API request failed: batch item errored: %s", r.Error.Error.Message)}
		default:
			results[item.CustomID] = BatchResult{Err: fmt.Errorf("LLM API request failed: batch item %s", item.Result.Type)}
		}
	}
	if err := stream.Err(); err != nil {
		return nil, wrapAnthropicError(err)
	}
	return results, nil
}
