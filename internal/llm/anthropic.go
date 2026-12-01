package llm

import (
	"context"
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

// AnthropicClient implements Client for Claude models. Every sqllm call is a
// single system + user turn (the agent loop rebuilds its prompt each
// iteration), so no tool results are ever sent back. Embeddings are not
// offered by Anthropic: pair this client with an embedding provider.
type AnthropicClient struct {
	client       anthropic.Client
	Model        string
	SystemPrompt string
	// Effort is "", "low", "medium", "high", "xhigh" or "max". Empty keeps
	// the model's default.
	Effort string
	Log    *slog.Logger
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

func (c *AnthropicClient) params(model, prompt string, tools []ToolDefinition) anthropic.MessageNewParams {
	p := anthropic.MessageNewParams{
		Model:     anthropic.Model(model),
		MaxTokens: anthropicMaxTokens,
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(prompt)),
		},
	}
	if strings.TrimSpace(c.SystemPrompt) != "" {
		p.System = []anthropic.TextBlockParam{{Text: c.SystemPrompt}}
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

// responseToLLM turns a Claude message into sqllm's normalized response:
// text blocks joined, tool_use blocks as tool calls, thinking ignored.
func responseToLLM(msg *anthropic.Message) (*LLMResponse, error) {
	if msg.StopReason == anthropic.StopReasonRefusal {
		return nil, fmt.Errorf("model refused the request (category %q)", msg.StopDetails.Category)
	}
	out := &LLMResponse{}
	var texts []string
	for _, block := range msg.Content {
		switch b := block.AsAny().(type) {
		case anthropic.TextBlock:
			texts = append(texts, b.Text)
		case anthropic.ToolUseBlock:
			args, err := decodeToolArguments([]byte(b.JSON.Input.Raw()))
			if err != nil {
				return nil, fmt.Errorf("invalid tool arguments for %q: %w", b.Name, err)
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{Name: b.Name, Arguments: args})
		}
	}
	out.Content = strings.TrimSpace(strings.Join(texts, "\n"))
	return out, nil
}

// Generate sends one system + user turn, optionally with tools.
func (c *AnthropicClient) Generate(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	m, err := c.resolveModel(model)
	if err != nil {
		return nil, err
	}
	log := resolveLogger(c.Log)
	log.Info("sending Anthropic request", "model", m, "tools_count", len(tools))

	requestCount.Add(1)
	msg, err := c.client.Messages.New(context.Background(), c.params(m, prompt, tools))
	if err != nil {
		return nil, wrapAnthropicError(err)
	}
	addTokenUsage(msg.Usage.InputTokens+msg.Usage.CacheCreationInputTokens+msg.Usage.CacheReadInputTokens, msg.Usage.OutputTokens)
	addCost(m, msg.Usage.InputTokens+msg.Usage.CacheCreationInputTokens+msg.Usage.CacheReadInputTokens, msg.Usage.OutputTokens, false)
	log.Info("token usage", "prompt_tokens", msg.Usage.InputTokens, "completion_tokens", msg.Usage.OutputTokens, "stop_reason", msg.StopReason)

	return responseToLLM(msg)
}

// GenerateWithRetry adds sqllm's transient-error retry on top of the SDK's own.
func (c *AnthropicClient) GenerateWithRetry(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	return generateWithRetry("anthropic", c.Log, func() (*LLMResponse, error) {
		return c.Generate(model, prompt, tools...)
	})
}

// GenerateIntent uses the intent system prompt and parses intent + confidence.
func (c *AnthropicClient) GenerateIntent(model string, prompt string) (string, float64, error) {
	saved := c.SystemPrompt
	c.SystemPrompt = IntentSystemPrompt
	defer func() { c.SystemPrompt = saved }()

	resp, err := c.Generate(model, prompt)
	if err != nil {
		return "", 0, err
	}
	if resp.Content == "" {
		return "", 0, errors.New("LLM intent response is missing content")
	}
	return parseIntentResponse(resp.Content)
}

// Embed is not available from Anthropic; configure an embedding provider.
func (c *AnthropicClient) Embed(model string, input string) ([]float32, error) {
	return nil, errors.New("the anthropic provider has no embeddings: set embedding.provider (for example ollama) in the profile")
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

// BatchGenerator is implemented by clients that support asynchronous batches.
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
		p := c.params(m, it.Prompt, nil)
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
			in := msg.Usage.InputTokens + msg.Usage.CacheCreationInputTokens + msg.Usage.CacheReadInputTokens
			addTokenUsage(in, msg.Usage.OutputTokens)
			cost := addCost(model, in, msg.Usage.OutputTokens, true)
			resp, err := responseToLLM(&msg)
			results[item.CustomID] = BatchResult{Response: resp, Err: err, InputTokens: in, OutputTokens: msg.Usage.OutputTokens, CostUSD: cost}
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
