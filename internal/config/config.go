// Package config defines persisted application configuration.
// This file exists in internal/config because config loading and saving is an internal concern of the CLI.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Models stores the model configuration.
type Models struct {
	Intent    string `yaml:"intent" json:"intent"`
	SQL       string `yaml:"sql" json:"sql"`
	Embedding string `yaml:"embedding" json:"embedding"`
}

// Config stores runtime settings for target database and local Ollama endpoints.
type Config struct {
	DatabaseURL   string `yaml:"database_url" json:"database_url"`
	OllamaBaseURL string `yaml:"ollama_base_url" json:"ollama_base_url"`
	Models        Models `yaml:"models" json:"models"`
}

func configPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".sqllm", "config.yaml"), nil
}

// Load reads the configuration from ~/.sqllm/config.yaml
func Load() (*Config, error) {
	path, err := configPath()
	if err != nil {
		return nil, fmt.Errorf("failed to get config path: %w", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errors.New("config file not found, please run 'sqllm config set'")
		}
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}

	return &cfg, nil
}

// Save writes the configuration to ~/.sqllm/config.yaml
func Save(cfg *Config) error {
	path, err := configPath()
	if err != nil {
		return fmt.Errorf("failed to get config path: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("failed to serialize config: %w", err)
	}

	if err := os.WriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}

	return nil
}
