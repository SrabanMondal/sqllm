package runtime

import (
	"fmt"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/config"
)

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
}

// ResolveRuntime converts a profile into runtime-ready settings.
func ResolveRuntime(p *config.Profile) (*Runtime, error) {
	if p == nil {
		return nil, fmt.Errorf("profile is nil")
	}

	dbURL := strings.TrimSpace(p.DatabaseURL)
	if dbURL == "" {
		return nil, fmt.Errorf("profile %q has empty database_url", strings.TrimSpace(p.Name))
	}

	provider := strings.ToLower(strings.TrimSpace(p.Provider))
	if provider != "ollama" && provider != "openrouter" {
		return nil, fmt.Errorf("profile %q has unsupported provider %q", strings.TrimSpace(p.Name), p.Provider)
	}

	models := Models{
		Intent:    strings.TrimSpace(p.Models.Intent),
		SQL:       strings.TrimSpace(p.Models.SQL),
		Embedding: strings.TrimSpace(p.Models.Embedding),
	}
	if models.Intent == "" || models.SQL == "" || models.Embedding == "" {
		return nil, fmt.Errorf("profile %q must define models.intent, models.sql, and models.embedding", strings.TrimSpace(p.Name))
	}

	metadataPath, err := config.MetadataDBPath(dbURL)
	if err != nil {
		return nil, err
	}

	rt := &Runtime{
		DatabaseURL:   dbURL,
		MetadataPath:  metadataPath,
		Provider:      provider,
		Models:        models,
		OllamaBaseURL: strings.TrimSpace(p.Ollama.BaseURL),
		OpenRouterKey: strings.TrimSpace(p.OpenRouter.APIKey),
	}

	if provider == "ollama" {
		if rt.OllamaBaseURL == "" {
			return nil, fmt.Errorf("profile %q requires ollama.base_url for provider ollama", strings.TrimSpace(p.Name))
		}
	}

	if provider == "openrouter" {
		if rt.OpenRouterKey == "" {
			return nil, fmt.Errorf("profile %q requires openrouter.api_key for provider openrouter", strings.TrimSpace(p.Name))
		}
	}

	return rt, nil
}
