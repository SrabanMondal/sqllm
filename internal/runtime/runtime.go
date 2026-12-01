package runtime

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/llm"
)

// DefaultAPIKeyEnv is the environment variable read for the openai provider's
// key when the profile does not name one.
const DefaultAPIKeyEnv = "SQLLM_API_KEY"

// Models aliases config model settings for runtime consumption.
type Models = config.Models

// Runtime is the resolved execution configuration used by commands.
type Runtime struct {
	DatabaseURL   string
	MetadataPath  string
	Provider      string
	Models        Models
	OllamaBaseURL string
	OpenRouterKey string

	OpenAIBaseURL   string
	OpenAIKey       string
	OpenAIKeySource string // name of the env var the key came from

	AnthropicKey       string
	AnthropicKeySource string
	AnthropicEffort    string

	EmbeddingProvider string // empty = same as Provider
	EmbeddingBaseURL  string
}

// ResolveRuntime converts a profile into runtime-ready settings.
func ResolveRuntime(p *config.Profile) (*Runtime, error) {
	if p == nil {
		return nil, fmt.Errorf("profile is nil")
	}
	name := strings.TrimSpace(p.Name)

	dbURL := strings.TrimSpace(p.DatabaseURL)
	if dbURL == "" {
		return nil, fmt.Errorf("profile %q has empty database_url", name)
	}

	provider := strings.ToLower(strings.TrimSpace(p.Provider))
	switch provider {
	case "ollama", "openrouter", "openai", "anthropic":
	default:
		return nil, fmt.Errorf("profile %q has unsupported provider %q", name, p.Provider)
	}

	models := Models{
		Intent:    strings.TrimSpace(p.Models.Intent),
		SQL:       strings.TrimSpace(p.Models.SQL),
		Embedding: strings.TrimSpace(p.Models.Embedding),
	}
	if models.Intent == "" || models.SQL == "" || models.Embedding == "" {
		return nil, fmt.Errorf("profile %q must define models.intent, models.sql, and models.embedding", name)
	}

	metadataPath, err := config.MetadataDBPath(dbURL)
	if err != nil {
		return nil, err
	}

	rt := &Runtime{
		DatabaseURL:       dbURL,
		MetadataPath:      metadataPath,
		Provider:          provider,
		Models:            models,
		OllamaBaseURL:     strings.TrimSpace(p.Ollama.BaseURL),
		OpenRouterKey:     strings.TrimSpace(p.OpenRouter.APIKey),
		OpenAIBaseURL:     strings.TrimSpace(p.OpenAI.BaseURL),
		EmbeddingProvider: strings.ToLower(strings.TrimSpace(p.Embedding.Provider)),
		EmbeddingBaseURL:  strings.TrimSpace(p.Embedding.BaseURL),
	}

	switch provider {
	case "ollama":
		if rt.OllamaBaseURL == "" {
			return nil, fmt.Errorf("profile %q requires ollama.base_url for provider ollama", name)
		}
	case "openrouter":
		if rt.OpenRouterKey == "" {
			return nil, fmt.Errorf("profile %q requires openrouter.api_key for provider openrouter", name)
		}
	case "openai":
		if rt.OpenAIBaseURL == "" {
			return nil, fmt.Errorf("profile %q requires openai.base_url for provider openai", name)
		}
		envName := strings.TrimSpace(p.OpenAI.APIKeyEnv)
		if envName == "" {
			envName = DefaultAPIKeyEnv
		}
		rt.OpenAIKeySource = envName
		rt.OpenAIKey = strings.TrimSpace(os.Getenv(envName))
		if rt.OpenAIKey == "" {
			return nil, fmt.Errorf("profile %q: environment variable %s is empty; set it or put it in a .env file", name, envName)
		}
	case "anthropic":
		envName := strings.TrimSpace(p.Anthropic.APIKeyEnv)
		if envName == "" {
			envName = "ANTHROPIC_API_KEY"
		}
		rt.AnthropicKeySource = envName
		rt.AnthropicKey = strings.TrimSpace(os.Getenv(envName))
		if rt.AnthropicKey == "" {
			return nil, fmt.Errorf("profile %q: environment variable %s is empty; set it or put it in a .env file", name, envName)
		}
		rt.AnthropicEffort = strings.ToLower(strings.TrimSpace(p.Anthropic.Effort))
		switch rt.AnthropicEffort {
		case "", "low", "medium", "high", "xhigh", "max":
		default:
			return nil, fmt.Errorf("profile %q has unsupported anthropic.effort %q", name, p.Anthropic.Effort)
		}
		if rt.EmbeddingProvider == "" || rt.EmbeddingProvider == "anthropic" {
			return nil, fmt.Errorf("profile %q: the anthropic provider has no embeddings; set embedding.provider (for example ollama)", name)
		}
	}

	switch rt.EmbeddingProvider {
	case "", provider:
		rt.EmbeddingProvider = ""
	case "ollama":
		if rt.EmbeddingBaseURL == "" {
			rt.EmbeddingBaseURL = rt.OllamaBaseURL
		}
		if rt.EmbeddingBaseURL == "" {
			return nil, fmt.Errorf("profile %q requires embedding.base_url for embedding provider ollama", name)
		}
	default:
		return nil, fmt.Errorf("profile %q has unsupported embedding provider %q", name, p.Embedding.Provider)
	}

	return rt, nil
}

// ClientConfig builds the llm.Config for one model and system prompt, with
// the provider, endpoint, key and embedding routing taken from the runtime.
func (rt *Runtime) ClientConfig(model, systemPrompt string, httpClient *http.Client, log *slog.Logger) llm.Config {
	cfg := llm.Config{
		Provider:          llm.Provider(rt.Provider),
		Model:             model,
		SystemPrompt:      systemPrompt,
		HTTPClient:        httpClient,
		Log:               log,
		EmbeddingProvider: llm.Provider(rt.EmbeddingProvider),
		EmbeddingBaseURL:  rt.EmbeddingBaseURL,
	}
	switch rt.Provider {
	case "ollama":
		cfg.BaseURL = rt.OllamaBaseURL
	case "openrouter":
		cfg.APIKey = rt.OpenRouterKey
	case "openai":
		cfg.BaseURL = rt.OpenAIBaseURL
		cfg.APIKey = rt.OpenAIKey
	case "anthropic":
		cfg.APIKey = rt.AnthropicKey
		cfg.Effort = rt.AnthropicEffort
	}
	return cfg
}
