package llm

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
)

// Provider names a provider kind.
type Provider string

// ProviderOpenAI is any OpenAI-compatible endpoint (/chat/completions,
// /embeddings): OpenRouter, a local router, Ollama, llama.cpp, vLLM.
// ProviderAnthropic (anthropic.go) is Anthropic's native SDK.
const ProviderOpenAI Provider = "openai"

// RemovedProviderHint explains how to rewrite a profile that names a removed
// provider kind ("ollama" or "openrouter"). It returns "" for other names.
func RemovedProviderHint(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "ollama":
		return `the "ollama" provider was removed; use provider "openai" with Ollama's OpenAI-compatible endpoint, ` +
			`for example base_url: http://localhost:11434/v1 and an empty api_key_env`
	case "openrouter":
		return `the "openrouter" provider was removed; use provider "openai" with base_url: ` + OpenRouterBaseURL +
			` and api_key_env naming the variable that holds your OpenRouter key (the key no longer lives in the profile)`
	}
	return ""
}

// Config defines provider-agnostic client construction options.
type Config struct {
	// Chat side.
	Provider     Provider // "openai" or "anthropic"
	BaseURL      string   // openai only
	APIKey       string   // empty: no key (openai) or SDK default resolution (anthropic)
	Model        string
	SystemPrompt string
	// Effort applies to the anthropic provider only ("" = model default).
	Effort string

	// Embedding side: always an OpenAI-compatible endpoint. An empty
	// EmbeddingProvider means "same endpoint as chat" when chat is openai,
	// and "no embeddings" when chat is anthropic.
	EmbeddingProvider Provider
	EmbeddingBaseURL  string
	EmbeddingAPIKey   string
	// EmbeddingServer, when set, is a local server sqllm starts on demand
	// behind EmbeddingBaseURL (embedserver.go).
	EmbeddingServer *EmbeddingServer

	HTTPClient *http.Client
	Log        *slog.Logger

	// Meter and Pacer: nil means DefaultMeter / DefaultPacer.
	Meter *Meter
	Pacer *Pacer
}

// NewClient builds the Client the rest of sqllm uses by composing a chat
// model with an embedder.
func NewClient(cfg Config) (Client, error) {
	chat, err := NewChatModel(cfg)
	if err != nil {
		return nil, err
	}
	embedder, err := NewEmbedder(cfg)
	if err != nil {
		return nil, fmt.Errorf("embedding client: %w", err)
	}
	return &composedClient{ChatModel: chat, Embedder: embedder}, nil
}

// NewChatModel builds the chat side of cfg.
func NewChatModel(cfg Config) (ChatModel, error) {
	provider := Provider(strings.ToLower(strings.TrimSpace(string(cfg.Provider))))
	if hint := RemovedProviderHint(string(provider)); hint != "" {
		return nil, fmt.Errorf("invalid LLM config: %s", hint)
	}
	switch provider {
	case ProviderOpenAI:
		if strings.TrimSpace(cfg.BaseURL) == "" {
			return nil, fmt.Errorf("invalid LLM config: base URL is required for provider %q", provider)
		}
		return &OpenAICompatClient{
			BaseURL:      cfg.BaseURL,
			APIKey:       cfg.APIKey,
			Model:        cfg.Model,
			SystemPrompt: cfg.SystemPrompt,
			HTTPClient:   cfg.HTTPClient,
			Log:          cfg.Log,
			Meter:        cfg.Meter,
			Pacer:        cfg.Pacer,
		}, nil

	case ProviderAnthropic:
		if strings.TrimSpace(cfg.Model) == "" {
			return nil, fmt.Errorf("invalid LLM config: model is required for provider %q", provider)
		}
		c := NewAnthropicClient(cfg.APIKey, cfg.Model, cfg.SystemPrompt, cfg.Effort, cfg.HTTPClient, cfg.Log)
		c.Meter, c.Pacer = cfg.Meter, cfg.Pacer
		return c, nil

	default:
		return nil, fmt.Errorf("invalid LLM config: unsupported provider %q (use %q or %q)", provider, ProviderOpenAI, ProviderAnthropic)
	}
}

// NewEmbedder builds the embedding side of cfg.
func NewEmbedder(cfg Config) (Embedder, error) {
	provider := Provider(strings.ToLower(strings.TrimSpace(string(cfg.EmbeddingProvider))))
	baseURL, key := cfg.EmbeddingBaseURL, cfg.EmbeddingAPIKey
	if provider == "" {
		if Provider(strings.ToLower(strings.TrimSpace(string(cfg.Provider)))) != ProviderOpenAI {
			return noEmbedder{}, nil
		}
		provider, baseURL, key = ProviderOpenAI, cfg.BaseURL, cfg.APIKey
	}
	if hint := RemovedProviderHint(string(provider)); hint != "" {
		return nil, fmt.Errorf("invalid LLM config: embedding: %s", hint)
	}
	if provider != ProviderOpenAI {
		return nil, fmt.Errorf("invalid LLM config: unsupported embedding provider %q (only %q)", provider, ProviderOpenAI)
	}
	if strings.TrimSpace(baseURL) == "" {
		return nil, fmt.Errorf("invalid LLM config: embedding base URL is required")
	}
	client := &OpenAICompatClient{
		BaseURL:    baseURL,
		APIKey:     key,
		HTTPClient: cfg.HTTPClient,
		Log:        cfg.Log,
		Meter:      cfg.Meter,
		Pacer:      cfg.Pacer,
	}
	if cfg.EmbeddingServer != nil {
		return &managedEmbedder{inner: client, baseURL: baseURL, spec: *cfg.EmbeddingServer, log: cfg.Log}, nil
	}
	return client, nil
}

// composedClient is a Client made of a chat model and an embedder.
type composedClient struct {
	ChatModel
	Embedder
}

// noEmbedder stands in when no embedding endpoint is configured.
type noEmbedder struct{}

func (noEmbedder) Embed(string, string) ([]float32, error) {
	return nil, errors.New("no embedding endpoint configured: set embedding.provider: openai and embedding.base_url in the profile")
}

// AsBatchGenerator returns the batch-capable chat model behind c, if any.
func AsBatchGenerator(c Client) (BatchGenerator, bool) {
	if cc, ok := c.(*composedClient); ok {
		b, ok := cc.ChatModel.(BatchGenerator)
		return b, ok
	}
	b, ok := c.(BatchGenerator)
	return b, ok
}
