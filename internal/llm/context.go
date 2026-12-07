package llm

import "context"

// ContextGenerator is a chat model whose retrying single-turn call takes a
// context, so cancellation and the retry observer reach it.
type ContextGenerator interface {
	GenerateWithRetryContext(ctx context.Context, model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error)
}

// ContextEmbedder is an embedder whose call takes a context.
type ContextEmbedder interface {
	EmbedContext(ctx context.Context, model string, input string) ([]float32, error)
}

// GenerateWithRetryContext calls c's context-aware single-turn call when it
// has one, and plain GenerateWithRetry otherwise.
func GenerateWithRetryContext(ctx context.Context, c ChatModel, model, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	if g, ok := c.(ContextGenerator); ok {
		return g.GenerateWithRetryContext(ctx, model, prompt, tools...)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.GenerateWithRetry(model, prompt, tools...)
}

// EmbedContext calls e's context-aware embedding call when it has one, and
// plain Embed otherwise.
func EmbedContext(ctx context.Context, e Embedder, model, input string) ([]float32, error) {
	if ce, ok := e.(ContextEmbedder); ok {
		return ce.EmbedContext(ctx, model, input)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return e.Embed(model, input)
}

// WithContext binds ctx to c's calls that take no context (Generate,
// GenerateWithRetry, Embed), so code written against Client, such as the
// schema store's search or the SQL repair step, stops with ctx and reports
// retries to its observer. Converse keeps the context it is given.
func WithContext(ctx context.Context, c Client) Client {
	if c == nil {
		return nil
	}
	return &boundClient{Client: c, ctx: ctx}
}

type boundClient struct {
	Client
	ctx context.Context
}

func (b *boundClient) Generate(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	return singleTurnContext(b.ctx, b.Client, model, "", prompt, tools)
}

func (b *boundClient) GenerateWithRetry(model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	return GenerateWithRetryContext(b.ctx, b.Client, model, prompt, tools...)
}

func (b *boundClient) Embed(model string, input string) ([]float32, error) {
	return EmbedContext(b.ctx, b.Client, model, input)
}

func (c *composedClient) GenerateWithRetryContext(ctx context.Context, model, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	return GenerateWithRetryContext(ctx, c.ChatModel, model, prompt, tools...)
}

func (c *composedClient) EmbedContext(ctx context.Context, model, input string) ([]float32, error) {
	return EmbedContext(ctx, c.Embedder, model, input)
}

// GenerateWithRetryContext is GenerateWithRetry under ctx.
func (c *OpenAICompatClient) GenerateWithRetryContext(ctx context.Context, model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	return withRetry(ctx, "openai-compatible", c.Log, func(cctx context.Context) (*LLMResponse, error) {
		return singleTurnContext(cctx, c, model, c.SystemPrompt, prompt, tools)
	})
}

// GenerateWithRetryContext is GenerateWithRetry under ctx.
func (c *AnthropicClient) GenerateWithRetryContext(ctx context.Context, model string, prompt string, tools ...ToolDefinition) (*LLMResponse, error) {
	return withRetry(ctx, "anthropic", c.Log, func(cctx context.Context) (*LLMResponse, error) {
		return singleTurnContext(cctx, c, model, c.SystemPrompt, prompt, tools)
	})
}
