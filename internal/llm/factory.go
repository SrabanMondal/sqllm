package llm

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
)

type Provider string

const (
	ProviderOllama     Provider = "ollama"
	ProviderOpenRouter Provider = "openrouter"
	// ProviderOpenAI is any OpenAI-compatible endpoint, such as a local router.
	ProviderOpenAI Provider = "openai"
)

// Config defines provider-agnostic client construction options.
type Config struct {
	Provider     Provider
	BaseURL      string
	APIKey       string
	Model        string
	SystemPrompt string
	HTTPClient   *http.Client
	Log          *slog.Logger
	// Effort applies to the anthropic provider only ("" = model default).
	Effort string

	// Optional: send Embed calls to a different provider (for example local
	// Ollama) while chat goes to Provider. Empty means same as Provider.
	EmbeddingProvider Provider
	EmbeddingBaseURL  string
}

// NewClient builds a provider-specific client that satisfies the shared Client interface.
func NewClient(cfg Config) (Client, error) {
	chat, err := newSingleClient(cfg.Provider, cfg.BaseURL, cfg)
	if err != nil {
		return nil, err
	}

	embedProvider := Provider(strings.TrimSpace(string(cfg.EmbeddingProvider)))
	if embedProvider == "" || embedProvider == cfg.Provider {
		return chat, nil
	}

	embedder, err := newSingleClient(embedProvider, cfg.EmbeddingBaseURL, cfg)
	if err != nil {
		return nil, fmt.Errorf("embedding client: %w", err)
	}
	return &splitClient{Client: chat, embedder: embedder}, nil
}

func newSingleClient(provider Provider, baseURL string, cfg Config) (Client, error) {
	provider = Provider(strings.TrimSpace(string(provider)))
	switch provider {
	case ProviderOllama:
		if strings.TrimSpace(baseURL) == "" {
			return nil, fmt.Errorf("invalid LLM config: base URL is required for provider %q", ProviderOllama)
		}
		return &OllamaClient{
			BaseURL:      baseURL,
			Model:        cfg.Model,
			SystemPrompt: cfg.SystemPrompt,
			HTTPClient:   cfg.HTTPClient,
			Log:          cfg.Log,
		}, nil

	case ProviderOpenRouter, ProviderOpenAI:
		if strings.TrimSpace(cfg.APIKey) == "" {
			return nil, fmt.Errorf("invalid LLM config: API key is required for provider %q", provider)
		}
		if provider == ProviderOpenAI && strings.TrimSpace(baseURL) == "" {
			return nil, fmt.Errorf("invalid LLM config: base URL is required for provider %q", provider)
		}
		if provider == ProviderOpenRouter {
			baseURL = "" // OpenRouter's fixed endpoint
		}
		return &OpenAICompatClient{
			BaseURL:      baseURL,
			APIKey:       cfg.APIKey,
			Model:        cfg.Model,
			SystemPrompt: cfg.SystemPrompt,
			HTTPClient:   cfg.HTTPClient,
			Log:          cfg.Log,
		}, nil

	case ProviderAnthropic:
		if strings.TrimSpace(cfg.Model) == "" {
			return nil, fmt.Errorf("invalid LLM config: model is required for provider %q", provider)
		}
		return NewAnthropicClient(cfg.APIKey, cfg.Model, cfg.SystemPrompt, cfg.Effort, cfg.HTTPClient, cfg.Log), nil

	default:
		return nil, fmt.Errorf("invalid LLM config: unsupported provider %q", provider)
	}
}

// AsBatchGenerator returns the batch-capable client behind c, if any.
func AsBatchGenerator(c Client) (BatchGenerator, bool) {
	if s, ok := c.(*splitClient); ok {
		c = s.Client
	}
	b, ok := c.(BatchGenerator)
	return b, ok
}

// splitClient sends chat calls to one client and Embed calls to another.
type splitClient struct {
	Client
	embedder Client
}

func (s *splitClient) Embed(model string, input string) ([]float32, error) {
	return s.embedder.Embed(model, input)
}
