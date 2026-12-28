package runtime

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
)

// DefaultAPIKeyEnv is read for the openai chat provider's key when the
// profile names no variable. If it is unset too, no key is sent.
const DefaultAPIKeyEnv = "SQLLM_API_KEY"

// DefaultAnthropicKeyEnv is read for the anthropic provider's key when the
// profile names no variable.
const DefaultAnthropicKeyEnv = "ANTHROPIC_API_KEY"

// Models aliases config model settings for runtime consumption.
type Models = config.Models

// Runtime is the resolved execution configuration used by commands.
type Runtime struct {
	DatabaseURL  string
	MetadataPath string
	Provider     string // chat provider: "openai" or "anthropic"
	Models       Models

	OpenAIBaseURL   string
	OpenAIKey       string
	OpenAIKeySource string // env var the key came from; "" = no key

	AnthropicKey       string
	AnthropicKeySource string
	AnthropicEffort    string

	EmbeddingProvider  string // always "openai"
	EmbeddingBaseURL   string
	EmbeddingKey       string
	EmbeddingKeySource string // env var the key came from; "" = no key
	// EmbeddingServer is the local server sqllm starts on demand (nil: none).
	EmbeddingServer *llm.EmbeddingServer

	// Privacy is the column-profile privacy mode: db.PrivacySamples (default),
	// db.PrivacyShape or db.PrivacySchema.
	Privacy string

	// Pricing is the profile's pricing block, keyed by model id. ResolveRuntime
	// registers it with llm (llm.RegisterPrice), so llm.PriceKnown answers for
	// these models too.
	Pricing map[string]llm.Price
	// WildcardPrice is the pricing block's "*" entry: the price of any model
	// used with this profile that has no price of its own (nil: none). It is
	// added to Pricing, and registered, for each chat model the runtime uses.
	WildcardPrice *llm.Price
	// ListPricing is the paid price of models used for free, for display only.
	ListPricing map[string]llm.Price

	// Meter and Pacer are passed to every client built by ClientConfig.
	// nil means llm.DefaultMeter / llm.DefaultPacer.
	Meter *llm.Meter
	Pacer *llm.Pacer
}

// readKeyEnv returns the value of the named variable, or an error when a
// named variable is empty.
func readKeyEnv(profile, field, envName string) (string, error) {
	v := strings.TrimSpace(os.Getenv(envName))
	if v == "" {
		return "", fmt.Errorf("profile %q: environment variable %s (from %s) is empty; set it, put it in a .env file, or clear %s for a server that needs no key",
			profile, envName, field, field)
	}
	return v, nil
}

// ResolveRuntime converts a profile into runtime-ready settings.
func ResolveRuntime(p *config.Profile) (*Runtime, error) {
	if p == nil {
		return nil, fmt.Errorf("profile is nil")
	}
	name := strings.TrimSpace(p.Name)

	dbURL := strings.TrimSpace(p.DatabaseURL)
	if envName := strings.TrimSpace(p.DatabaseURLEnv); envName != "" {
		if dbURL != "" {
			return nil, fmt.Errorf("profile %q sets both database_url and database_url_env; keep one", name)
		}
		if dbURL = strings.TrimSpace(os.Getenv(envName)); dbURL == "" {
			return nil, fmt.Errorf("profile %q: environment variable %s (from database_url_env) is empty; set it or put it in a .env file", name, envName)
		}
	}
	if dbURL == "" {
		return nil, fmt.Errorf("profile %q has empty database_url", name)
	}

	provider := strings.ToLower(strings.TrimSpace(p.Provider))
	if hint := llm.RemovedProviderHint(provider); hint != "" {
		return nil, fmt.Errorf("profile %q: %s; edit the profile file or run 'sqllm profile update %s'", name, hint, name)
	}
	switch provider {
	case "openai", "anthropic":
	default:
		return nil, fmt.Errorf("profile %q has unsupported provider %q (use openai or anthropic)", name, p.Provider)
	}

	models := Models{
		Intent:    strings.TrimSpace(p.Models.Intent),
		SQL:       strings.TrimSpace(p.Models.SQL),
		Embedding: strings.TrimSpace(p.Models.Embedding),
	}
	if models.Intent == "" || models.SQL == "" || models.Embedding == "" {
		return nil, fmt.Errorf("profile %q must define models.intent, models.sql, and models.embedding", name)
	}

	metadataPath := strings.TrimSpace(p.MetadataPath)
	if metadataPath == "" {
		var err error
		if metadataPath, err = config.MetadataDBPath(dbURL); err != nil {
			return nil, err
		}
	}

	privacy, err := db.ParsePrivacy(p.Privacy)
	if err != nil {
		return nil, fmt.Errorf("profile %q: %w", name, err)
	}

	rt := &Runtime{
		DatabaseURL:  dbURL,
		MetadataPath: metadataPath,
		Provider:     provider,
		Models:       models,
		Privacy:      privacy,
	}

	switch provider {
	case "openai":
		rt.OpenAIBaseURL = strings.TrimSpace(p.OpenAI.BaseURL)
		if rt.OpenAIBaseURL == "" {
			return nil, fmt.Errorf("profile %q requires openai.base_url for provider openai (for example %s, or http://localhost:11434/v1 for Ollama)", name, llm.OpenRouterBaseURL)
		}
		if envName := strings.TrimSpace(p.OpenAI.APIKeyEnv); envName != "" {
			key, err := readKeyEnv(name, "openai.api_key_env", envName)
			if err != nil {
				return nil, err
			}
			rt.OpenAIKey, rt.OpenAIKeySource = key, envName
		} else if key := strings.TrimSpace(os.Getenv(DefaultAPIKeyEnv)); key != "" {
			rt.OpenAIKey, rt.OpenAIKeySource = key, DefaultAPIKeyEnv
		}
	case "anthropic":
		envName := strings.TrimSpace(p.Anthropic.APIKeyEnv)
		if envName == "" {
			envName = DefaultAnthropicKeyEnv
		}
		key, err := readKeyEnv(name, "anthropic.api_key_env", envName)
		if err != nil {
			return nil, err
		}
		rt.AnthropicKey, rt.AnthropicKeySource = key, envName
		rt.AnthropicEffort = strings.ToLower(strings.TrimSpace(p.Anthropic.Effort))
		switch rt.AnthropicEffort {
		case "", "low", "medium", "high", "xhigh", "max":
		default:
			return nil, fmt.Errorf("profile %q has unsupported anthropic.effort %q", name, p.Anthropic.Effort)
		}
	}

	if err := resolveEmbedding(rt, p, name); err != nil {
		return nil, err
	}
	if err := resolvePricing(rt, p, name); err != nil {
		return nil, err
	}
	if err := resolveListPricing(rt, p, name); err != nil {
		return nil, err
	}
	return rt, nil
}

// WildcardModel is the pricing block key that prices any model of the
// profile.
const WildcardModel = "*"

// WithChatModel returns a copy of rt whose SQL and intent model is model (a
// --profiles entry "name@model"), with the profile's wildcard price applied
// to it.
func (rt *Runtime) WithChatModel(model string) *Runtime {
	c := *rt
	c.Models.SQL, c.Models.Intent = model, model
	if rt.Pricing != nil {
		c.Pricing = make(map[string]llm.Price, len(rt.Pricing)+1)
		for k, v := range rt.Pricing {
			c.Pricing[k] = v
		}
	}
	c.applyWildcardPrice(model)
	return &c
}

// applyWildcardPrice prices model with the wildcard price when it has
// neither a built-in price nor its own entry in the pricing block.
func (rt *Runtime) applyWildcardPrice(model string) {
	model = strings.TrimSpace(model)
	if rt.WildcardPrice == nil || model == "" || llm.HasBuiltinPrice(model) {
		return
	}
	if _, ok := rt.Pricing[model]; ok {
		return
	}
	if rt.Pricing == nil {
		rt.Pricing = map[string]llm.Price{}
	}
	rt.Pricing[model] = *rt.WildcardPrice
	llm.RegisterPrice(model, *rt.WildcardPrice)
}

// resolvePricing validates the profile's pricing block and registers each
// price with llm, so llm.EstimateUsageCost, the Meter and llm.PriceKnown see
// it. A "*" entry is the wildcard price (applied to the profile's own chat
// models here, and to an overriding model by WithChatModel).
func resolvePricing(rt *Runtime, p *config.Profile, name string) error {
	if len(p.Pricing) == 0 {
		return nil
	}
	rt.Pricing = make(map[string]llm.Price, len(p.Pricing))
	for model, mp := range p.Pricing {
		model = strings.TrimSpace(model)
		if model == "" {
			return fmt.Errorf("profile %q: pricing has an empty model id", name)
		}
		price, err := toPrice(mp, name, "pricing."+model)
		if err != nil {
			return err
		}
		if model == WildcardModel {
			rt.WildcardPrice = &price
			continue
		}
		rt.Pricing[model] = price
	}
	for model, price := range rt.Pricing {
		llm.RegisterPrice(model, price)
	}
	rt.applyWildcardPrice(rt.Models.SQL)
	rt.applyWildcardPrice(rt.Models.Intent)
	return nil
}

func resolveEmbedding(rt *Runtime, p *config.Profile, name string) error {
	provider := strings.ToLower(strings.TrimSpace(p.Embedding.Provider))
	baseURL := strings.TrimSpace(p.Embedding.BaseURL)
	if hint := llm.RemovedProviderHint(provider); hint != "" {
		return fmt.Errorf("profile %q: embedding: %s (the base_url needs the /v1 suffix)", name, hint)
	}
	if provider == "" && baseURL != "" {
		provider = "openai"
	}
	switch provider {
	case "openai":
	case "":
		return fmt.Errorf("profile %q requires an embedding section: embedding.provider: openai and embedding.base_url (for example http://localhost:11434/v1 for Ollama)", name)
	default:
		return fmt.Errorf("profile %q has unsupported embedding.provider %q (only openai, an OpenAI-compatible /embeddings endpoint)", name, p.Embedding.Provider)
	}
	if baseURL == "" {
		return fmt.Errorf("profile %q requires embedding.base_url (for example http://localhost:11434/v1 for Ollama)", name)
	}
	rt.EmbeddingProvider, rt.EmbeddingBaseURL = provider, baseURL
	if envName := strings.TrimSpace(p.Embedding.APIKeyEnv); envName != "" {
		key, err := readKeyEnv(name, "embedding.api_key_env", envName)
		if err != nil {
			return err
		}
		rt.EmbeddingKey, rt.EmbeddingKeySource = key, envName
	}
	if s := p.Embedding.Server; s != nil {
		if strings.TrimSpace(s.Command) == "" || strings.TrimSpace(s.Model) == "" {
			return fmt.Errorf("profile %q: embedding.server needs command (llama-server) and model (GGUF file)", name)
		}
		rt.EmbeddingServer = &llm.EmbeddingServer{
			Command: s.Command, Model: s.Model, Args: s.Args, LogPath: s.Log,
			StartTimeout: time.Duration(s.StartTimeoutSeconds) * time.Second,
		}
	}
	return nil
}

// ClientConfig builds the llm.Config for one model and system prompt, with
// the provider, endpoints, keys, meter and pacer taken from the runtime.
func (rt *Runtime) ClientConfig(model, systemPrompt string, httpClient *http.Client, log *slog.Logger) llm.Config {
	cfg := llm.Config{
		Provider:          llm.Provider(rt.Provider),
		Model:             model,
		SystemPrompt:      systemPrompt,
		HTTPClient:        httpClient,
		Log:               log,
		EmbeddingProvider: llm.Provider(rt.EmbeddingProvider),
		EmbeddingBaseURL:  rt.EmbeddingBaseURL,
		EmbeddingAPIKey:   rt.EmbeddingKey,
		EmbeddingServer:   rt.EmbeddingServer,
		Meter:             rt.Meter,
		Pacer:             rt.Pacer,
	}
	switch rt.Provider {
	case "openai":
		cfg.BaseURL = rt.OpenAIBaseURL
		cfg.APIKey = rt.OpenAIKey
	case "anthropic":
		cfg.APIKey = rt.AnthropicKey
		cfg.Effort = rt.AnthropicEffort
	}
	return cfg
}

// resolveListPricing reads the list_pricing block. Its prices are not
// registered with llm: they must not count toward spend caps.
func resolveListPricing(rt *Runtime, p *config.Profile, name string) error {
	for model, mp := range p.ListPricing {
		model = strings.TrimSpace(model)
		price, err := toPrice(mp, name, "list_pricing."+model)
		if err != nil {
			return err
		}
		if rt.ListPricing == nil {
			rt.ListPricing = map[string]llm.Price{}
		}
		rt.ListPricing[model] = price
	}
	return nil
}

func toPrice(mp config.ModelPrice, profile, field string) (llm.Price, error) {
	if mp.InputPerMTok == nil || mp.OutputPerMTok == nil {
		return llm.Price{}, fmt.Errorf("profile %q: %s needs input_per_mtok and output_per_mtok", profile, field)
	}
	price := llm.Price{InputPerMTok: *mp.InputPerMTok, OutputPerMTok: *mp.OutputPerMTok, CachedInputPerMTok: *mp.InputPerMTok}
	if mp.CachedInputPerMTok != nil {
		price.CachedInputPerMTok = *mp.CachedInputPerMTok
	}
	if price.InputPerMTok < 0 || price.OutputPerMTok < 0 || price.CachedInputPerMTok < 0 {
		return llm.Price{}, fmt.Errorf("profile %q: %s has a negative price", profile, field)
	}
	return price, nil
}
