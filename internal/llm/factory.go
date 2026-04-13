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
}

// NewClient builds a provider-specific client that satisfies the shared Client interface.
func NewClient(cfg Config) (Client, error) {
	provider := Provider(strings.TrimSpace(string(cfg.Provider)))
	switch provider {
	case ProviderOllama:
		if strings.TrimSpace(cfg.BaseURL) == "" {
			return nil, fmt.Errorf("invalid LLM config: base URL is required for provider %q", ProviderOllama)
		}
		return &OllamaClient{
			BaseURL:      cfg.BaseURL,
			Model:        cfg.Model,
			SystemPrompt: cfg.SystemPrompt,
			HTTPClient:   cfg.HTTPClient,
			Log:          cfg.Log,
		}, nil

	case ProviderOpenRouter:
		if strings.TrimSpace(cfg.APIKey) == "" {
			return nil, fmt.Errorf("invalid LLM config: API key is required for provider %q", ProviderOpenRouter)
		}
		if strings.TrimSpace(cfg.Model) == "" {
			return nil, fmt.Errorf("invalid LLM config: model is required for provider %q", ProviderOpenRouter)
		}
		return &OpenRouterClient{
			APIKey:       cfg.APIKey,
			Model:        cfg.Model,
			SystemPrompt: cfg.SystemPrompt,
			HTTPClient:   cfg.HTTPClient,
			Log:          cfg.Log,
		}, nil
	default:
		return nil, fmt.Errorf("invalid LLM config: unsupported provider %q", cfg.Provider)
	}
}
