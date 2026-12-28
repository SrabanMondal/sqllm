// Package config defines persisted application configuration.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

const defaultDirPerm = 0755

// Models stores model names used by runtime flows.
type Models struct {
	Intent    string `yaml:"intent" json:"intent"`
	SQL       string `yaml:"sql" json:"sql"`
	Embedding string `yaml:"embedding" json:"embedding"`
}

// OpenAIProfile configures any OpenAI-compatible chat endpoint: OpenRouter
// (https://openrouter.ai/api/v1), a local router, or a local server such as
// Ollama (http://localhost:11434/v1). The API key is never stored in the
// profile: it is read from the environment variable named by APIKeyEnv, which
// may come from a .env file. When APIKeyEnv is empty, SQLLM_API_KEY is used if
// set, and otherwise no key is sent (local servers).
type OpenAIProfile struct {
	BaseURL   string `yaml:"base_url" json:"base_url"`
	APIKeyEnv string `yaml:"api_key_env,omitempty" json:"api_key_env,omitempty"`
}

// AnthropicProfile configures Claude through Anthropic's native API. The key
// is read from the environment variable named by APIKeyEnv (default
// ANTHROPIC_API_KEY), which may come from a .env file.
type AnthropicProfile struct {
	APIKeyEnv string `yaml:"api_key_env,omitempty" json:"api_key_env,omitempty"`
	// Effort: "", low, medium, high, xhigh or max ("" = model default).
	Effort string `yaml:"effort,omitempty" json:"effort,omitempty"`
}

// EmbeddingProfile configures the embedding endpoint, separately from chat.
// It is required. Provider must be "openai" (any OpenAI-compatible
// /embeddings endpoint). APIKeyEnv names the variable holding its key; empty
// means no key (local servers such as Ollama).
type EmbeddingProfile struct {
	Provider  string `yaml:"provider" json:"provider"`
	BaseURL   string `yaml:"base_url" json:"base_url"`
	APIKeyEnv string `yaml:"api_key_env" json:"api_key_env"`
	// Server, when set, makes sqllm start a local embedding server (llama.cpp's
	// llama-server) at base_url the first time it needs embeddings, and stop it
	// at exit. A server already answering there is used as it is.
	Server *EmbeddingServerProfile `yaml:"server,omitempty" json:"server,omitempty"`
}

// EmbeddingServerProfile names the server program and model to start.
type EmbeddingServerProfile struct {
	Command             string   `yaml:"command" json:"command"`                                                 // path to llama-server(.exe)
	Model               string   `yaml:"model" json:"model"`                                                     // path to the GGUF model
	Args                []string `yaml:"args,omitempty" json:"args,omitempty"`                                   // default: --pooling last -c 8192
	Log                 string   `yaml:"log,omitempty" json:"log,omitempty"`                                     // default ~/.sqllm/logs/embedding-server.log
	StartTimeoutSeconds int      `yaml:"start_timeout_seconds,omitempty" json:"start_timeout_seconds,omitempty"` // default 120
}

// Profile holds database-bound configuration. Provider is the chat provider:
// "openai" (configured by OpenAI) or "anthropic" (configured by Anthropic).
type Profile struct {
	Name        string `yaml:"name" json:"name"`
	DatabaseURL string `yaml:"database_url" json:"database_url"`
	// DatabaseURLEnv names the variable holding the database URL, for URLs
	// with a password. Set this or DatabaseURL, not both.
	DatabaseURLEnv string `yaml:"database_url_env,omitempty" json:"database_url_env,omitempty"`
	// MetadataPath is the schema store file. Empty: a file under
	// ~/.sqllm/metadata named after the database URL.
	MetadataPath string           `yaml:"metadata_path,omitempty" json:"metadata_path,omitempty"`
	Provider     string           `yaml:"provider" json:"provider"`
	OpenAI       OpenAIProfile    `yaml:"openai,omitempty" json:"openai,omitempty"`
	Anthropic    AnthropicProfile `yaml:"anthropic,omitempty" json:"anthropic,omitempty"`
	Embedding    EmbeddingProfile `yaml:"embedding" json:"embedding"`
	Models       Models           `yaml:"models" json:"models"`
	// Privacy decides how much real data column profiles hold and so how
	// much can reach a model: samples (default when empty), shape or schema.
	Privacy string `yaml:"privacy,omitempty" json:"privacy,omitempty"`
	// Pricing gives prices for models outside sqllm's built-in price table,
	// keyed by model id, so cost estimates and spend caps work for them.
	// Built-in models keep their built-in price.
	Pricing map[string]ModelPrice `yaml:"pricing,omitempty" json:"pricing,omitempty"`
	// ListPricing gives the paid price of models used on a free tier, keyed by
	// model id. It is only shown (what a question would cost); spend caps and
	// cost_usd keep using Pricing.
	ListPricing map[string]ModelPrice `yaml:"list_pricing,omitempty" json:"list_pricing,omitempty"`
}

// ModelPrice is one model's price in USD per million tokens. Input and
// output are required. CachedInputPerMTok prices cached input tokens; when
// omitted they are priced as input (never underestimates).
type ModelPrice struct {
	InputPerMTok       *float64 `yaml:"input_per_mtok" json:"input_per_mtok"`
	OutputPerMTok      *float64 `yaml:"output_per_mtok" json:"output_per_mtok"`
	CachedInputPerMTok *float64 `yaml:"cached_input_per_mtok,omitempty" json:"cached_input_per_mtok,omitempty"`
}

type globalConfig struct {
	ActiveProfile string `yaml:"active_profile" json:"active_profile"`
}

func sqllmDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to resolve user home dir: %w", err)
	}

	dir := filepath.Join(home, ".sqllm")
	if err := os.MkdirAll(dir, defaultDirPerm); err != nil {
		return "", fmt.Errorf("failed to create config directory: %w", err)
	}

	return dir, nil
}

func globalConfigPath() (string, error) {
	dir, err := sqllmDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, "config.yaml"), nil
}

func profilesDir() (string, error) {
	dir, err := sqllmDir()
	if err != nil {
		return "", err
	}

	profiles := filepath.Join(dir, "profiles")
	if err := os.MkdirAll(profiles, defaultDirPerm); err != nil {
		return "", fmt.Errorf("failed to create profiles directory: %w", err)
	}

	return profiles, nil
}

func validateProfileName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return errors.New("profile name cannot be empty")
	}
	if strings.Contains(trimmed, "/") || strings.Contains(trimmed, "\\") {
		return errors.New("profile name cannot contain path separators")
	}
	return nil
}

func profilePath(name string) (string, error) {
	if err := validateProfileName(name); err != nil {
		return "", err
	}

	profiles, err := profilesDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(profiles, strings.TrimSpace(name)+".yaml"), nil
}

func loadGlobalConfig() (*globalConfig, error) {
	path, err := globalConfigPath()
	if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &globalConfig{}, nil
		}
		return nil, fmt.Errorf("failed to read global config: %w", err)
	}

	var cfg globalConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse global config: %w", err)
	}

	return &cfg, nil
}

func saveGlobalConfig(cfg *globalConfig) error {
	if cfg == nil {
		return errors.New("global config is nil")
	}

	path, err := globalConfigPath()
	if err != nil {
		return err
	}

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("failed to serialize global config: %w", err)
	}

	if err := os.WriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("failed to write global config: %w", err)
	}

	return nil
}

// LoadActiveProfile loads the profile selected in ~/.sqllm/config.yaml.
func LoadActiveProfile() (*Profile, error) {
	cfg, err := loadGlobalConfig()
	if err != nil {
		return nil, err
	}

	active := strings.TrimSpace(cfg.ActiveProfile)
	if active == "" {
		return nil, errors.New("no active profile found; run 'sqllm init' or 'sqllm profile use <name>'")
	}

	profile, err := LoadProfile(active)
	if err != nil {
		return nil, err
	}

	return profile, nil
}

// SaveProfile writes one profile under ~/.sqllm/profiles/<name>.yaml.
func SaveProfile(p *Profile) error {
	if p == nil {
		return errors.New("profile is nil")
	}

	p.Name = strings.TrimSpace(p.Name)
	if err := validateProfileName(p.Name); err != nil {
		return err
	}

	path, err := profilePath(p.Name)
	if err != nil {
		return err
	}

	data, err := yaml.Marshal(p)
	if err != nil {
		return fmt.Errorf("failed to serialize profile %q: %w", p.Name, err)
	}

	if err := os.WriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("failed to write profile %q: %w", p.Name, err)
	}

	return nil
}

// LoadProfile reads one named profile from ~/.sqllm/profiles.
func LoadProfile(name string) (*Profile, error) {
	path, err := profilePath(name)
	if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("profile %q not found", strings.TrimSpace(name))
		}
		return nil, fmt.Errorf("failed to read profile %q: %w", strings.TrimSpace(name), err)
	}

	var p Profile
	if err := yaml.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("failed to parse profile %q: %w", strings.TrimSpace(name), err)
	}

	if strings.TrimSpace(p.Name) == "" {
		p.Name = strings.TrimSpace(name)
	}

	return &p, nil
}

// ListProfiles returns profile names from ~/.sqllm/profiles.
func ListProfiles() ([]string, error) {
	dir, err := profilesDir()
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to read profiles directory: %w", err)
	}

	names := make([]string, 0)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := entry.Name()
		if !strings.HasSuffix(name, ".yaml") {
			continue
		}

		names = append(names, strings.TrimSuffix(name, ".yaml"))
	}

	sort.Strings(names)
	return names, nil
}

// SetActiveProfile updates ~/.sqllm/config.yaml active_profile.
func SetActiveProfile(name string) error {
	trimmed := strings.TrimSpace(name)
	if err := validateProfileName(trimmed); err != nil {
		return err
	}

	if _, err := LoadProfile(trimmed); err != nil {
		return err
	}

	cfg, err := loadGlobalConfig()
	if err != nil {
		return err
	}

	cfg.ActiveProfile = trimmed
	if err := saveGlobalConfig(cfg); err != nil {
		return err
	}

	return nil
}
