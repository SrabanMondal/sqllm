package cli

import (
	"fmt"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/manifoldco/promptui"
	"github.com/spf13/cobra"
)

func newInitCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "Initialize a profile interactively",
		RunE: func(_ *cobra.Command, _ []string) error {
			profile, err := promptProfileSetup(nil)
			if err != nil {
				return err
			}

			if err := config.SaveProfile(profile); err != nil {
				return fmt.Errorf("failed to save profile: %w", err)
			}
			if err := config.SetActiveProfile(profile.Name); err != nil {
				return fmt.Errorf("failed to activate profile: %w", err)
			}

			fmt.Printf("Profile %q created and set as active.\n", profile.Name)
			return nil
		},
	}
}

func promptProfileSetup(existing *config.Profile) (*config.Profile, error) {
	profile := &config.Profile{}
	if existing != nil {
		*profile = *existing
	}

	name, err := promptRequired("Profile name", strings.TrimSpace(profile.Name))
	if err != nil {
		return nil, err
	}
	profile.Name = name

	databaseURL, err := promptRequired("Database URL", strings.TrimSpace(profile.DatabaseURL))
	if err != nil {
		return nil, err
	}
	profile.DatabaseURL = databaseURL
	profile.DatabaseURLEnv = ""

	dbType := detectProfileDBType(profile.DatabaseURL)
	fmt.Printf("Detected database type: %s\n", dbType)

	provider, err := promptProvider(strings.TrimSpace(profile.Provider))
	if err != nil {
		return nil, err
	}
	profile.Provider = provider

	switch provider {
	case "openai":
		baseURLDefault := strings.TrimSpace(profile.OpenAI.BaseURL)
		if baseURLDefault == "" {
			baseURLDefault = "http://127.0.0.1:31415/v1"
		}
		baseURL, err := promptRequired("OpenAI-compatible chat base URL (OpenRouter: https://openrouter.ai/api/v1)", baseURLDefault)
		if err != nil {
			return nil, err
		}
		keyEnv, err := promptOptional("Env var holding the chat API key (.env is read; empty = SQLLM_API_KEY if set, else no key)",
			strings.TrimSpace(profile.OpenAI.APIKeyEnv))
		if err != nil {
			return nil, err
		}
		profile.OpenAI = config.OpenAIProfile{BaseURL: baseURL, APIKeyEnv: keyEnv}
		profile.Anthropic = config.AnthropicProfile{}
	case "anthropic":
		keyEnvDefault := strings.TrimSpace(profile.Anthropic.APIKeyEnv)
		if keyEnvDefault == "" {
			keyEnvDefault = "ANTHROPIC_API_KEY"
		}
		keyEnv, err := promptRequired("Env var holding the Anthropic API key (.env is read)", keyEnvDefault)
		if err != nil {
			return nil, err
		}
		effort, err := promptOptional("Effort (low, medium, high, xhigh, max; empty = model default)", strings.TrimSpace(profile.Anthropic.Effort))
		if err != nil {
			return nil, err
		}
		profile.Anthropic = config.AnthropicProfile{APIKeyEnv: keyEnv, Effort: effort}
		profile.OpenAI = config.OpenAIProfile{}
	}

	embedBaseDefault := strings.TrimSpace(profile.Embedding.BaseURL)
	if embedBaseDefault == "" || strings.ToLower(strings.TrimSpace(profile.Embedding.Provider)) == "ollama" {
		embedBaseDefault = "http://127.0.0.1:8081/v1" // llama.cpp's llama-server (see README, Local embeddings)
	}
	embedBase, err := promptRequired("OpenAI-compatible embeddings base URL", embedBaseDefault)
	if err != nil {
		return nil, err
	}
	embedKeyEnv, err := promptOptional("Env var holding the embeddings API key (empty = no key)", strings.TrimSpace(profile.Embedding.APIKeyEnv))
	if err != nil {
		return nil, err
	}
	profile.Embedding = config.EmbeddingProfile{Provider: "openai", BaseURL: embedBase, APIKeyEnv: embedKeyEnv}

	intentModel, err := promptRequired("Intent model", strings.TrimSpace(profile.Models.Intent))
	if err != nil {
		return nil, err
	}
	sqlModel, err := promptRequired("SQL model", strings.TrimSpace(profile.Models.SQL))
	if err != nil {
		return nil, err
	}
	embeddingModel, err := promptRequired("Embedding model", strings.TrimSpace(profile.Models.Embedding))
	if err != nil {
		return nil, err
	}

	profile.Models.Intent = intentModel
	profile.Models.SQL = sqlModel
	profile.Models.Embedding = embeddingModel

	return profile, nil
}

func detectProfileDBType(databaseURL string) string {
	url := strings.ToLower(strings.TrimSpace(databaseURL))
	if strings.HasPrefix(url, "postgres://") || strings.HasPrefix(url, "postgresql://") {
		return "postgres"
	}
	return "sqlite"
}

func promptProvider(current string) (string, error) {
	providers := []string{"openai", "anthropic"}
	if strings.ToLower(strings.TrimSpace(current)) == "anthropic" {
		providers = []string{"anthropic", "openai"}
	}

	prompt := promptui.Select{
		Label: "Chat provider (openai = any OpenAI-compatible endpoint)",
		Items: providers,
		Size:  len(providers),
	}

	_, selected, err := prompt.Run()
	if err != nil {
		return "", fmt.Errorf("provider selection cancelled: %w", err)
	}

	return selected, nil
}

func promptRequired(label string, defaultValue string) (string, error) {
	prompt := promptui.Prompt{
		Label:   label,
		Default: defaultValue,
		Validate: func(input string) error {
			if strings.TrimSpace(input) == "" {
				return fmt.Errorf("value cannot be empty")
			}
			return nil
		},
	}

	value, err := prompt.Run()
	if err != nil {
		return "", fmt.Errorf("prompt %q cancelled: %w", label, err)
	}

	return strings.TrimSpace(value), nil
}

// promptOptional accepts an empty answer.
func promptOptional(label string, defaultValue string) (string, error) {
	prompt := promptui.Prompt{Label: label, Default: defaultValue}
	value, err := prompt.Run()
	if err != nil {
		return "", fmt.Errorf("prompt %q cancelled: %w", label, err)
	}
	return strings.TrimSpace(value), nil
}
