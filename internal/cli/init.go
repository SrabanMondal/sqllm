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

	dbType := detectProfileDBType(profile.DatabaseURL)
	fmt.Printf("Detected database type: %s\n", dbType)

	provider, err := promptProvider(strings.TrimSpace(profile.Provider))
	if err != nil {
		return nil, err
	}
	profile.Provider = provider

	if provider == "ollama" {
		baseURLDefault := strings.TrimSpace(profile.Ollama.BaseURL)
		if baseURLDefault == "" {
			baseURLDefault = "http://localhost:11434"
		}
		baseURL, err := promptRequired("Ollama base URL", baseURLDefault)
		if err != nil {
			return nil, err
		}
		profile.Ollama.BaseURL = baseURL
		profile.OpenRouter.APIKey = ""
	} else {
		apiKey, err := promptRequired("OpenRouter API key", strings.TrimSpace(profile.OpenRouter.APIKey))
		if err != nil {
			return nil, err
		}
		profile.OpenRouter.APIKey = apiKey
	}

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
	providers := []string{"ollama", "openrouter"}
	if strings.EqualFold(strings.TrimSpace(current), "openrouter") {
		providers = []string{"openrouter", "ollama"}
	}

	prompt := promptui.Select{
		Label: "Provider",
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
