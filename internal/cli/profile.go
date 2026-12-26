package cli

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/config"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
	"github.com/spf13/cobra"
)

func newProfileCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "profile",
		Short: "Manage profiles",
	}

	cmd.AddCommand(
		newProfileUseCommand(),
		newProfileListCommand(),
		newProfileCurrentCommand(),
		newProfileUpdateCommand(),
	)

	return cmd
}

func newProfileUseCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "use <name>",
		Short: "Set the active profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if err := config.SetActiveProfile(name); err != nil {
				return fmt.Errorf("failed to switch profile: %w", err)
			}

			fmt.Printf("Active profile set to %q.\n", name)
			return nil
		},
	}
}

func newProfileListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List available profiles",
		RunE: func(_ *cobra.Command, _ []string) error {
			names, err := config.ListProfiles()
			if err != nil {
				return fmt.Errorf("failed to list profiles: %w", err)
			}
			if len(names) == 0 {
				fmt.Println("No profiles found. Run 'sqllm init' to create one.")
				return nil
			}

			activeName := ""
			if active, err := config.LoadActiveProfile(); err == nil && active != nil {
				activeName = strings.TrimSpace(active.Name)
			}

			for _, name := range names {
				prefix := "  "
				if name == activeName {
					prefix = "* "
				}
				fmt.Printf("%s%s\n", prefix, name)
			}

			return nil
		},
	}
}

func newProfileCurrentCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "current",
		Short: "Show the active profile",
		RunE: func(_ *cobra.Command, _ []string) error {
			profile, err := config.LoadActiveProfile()
			if err != nil {
				return err
			}

			rt, err := runtimecfg.ResolveRuntime(profile)
			if err != nil {
				return fmt.Errorf("failed to resolve runtime: %w", err)
			}

			fmt.Println("Active Profile")
			fmt.Println("--------------")
			fmt.Printf("Name           : %s\n", profile.Name)
			fmt.Printf("Database URL   : %s\n", hidePassword(rt.DatabaseURL))
			fmt.Printf("Metadata DB    : %s\n", rt.MetadataPath)
			fmt.Printf("Provider       : %s\n", rt.Provider)
			fmt.Printf("Intent Model   : %s\n", rt.Models.Intent)
			fmt.Printf("SQL Model      : %s\n", rt.Models.SQL)
			fmt.Printf("Embedding Model: %s\n", rt.Models.Embedding)
			switch rt.Provider {
			case "openai":
				fmt.Printf("Chat URL       : %s\n", rt.OpenAIBaseURL)
				fmt.Printf("Chat API Key   : %s\n", keySourceLabel(rt.OpenAIKeySource))
			case "anthropic":
				fmt.Printf("Chat API Key   : %s\n", keySourceLabel(rt.AnthropicKeySource))
				effort := rt.AnthropicEffort
				if effort == "" {
					effort = "model default"
				}
				fmt.Printf("Effort         : %s\n", effort)
			}
			fmt.Printf("Embeddings     : %s at %s\n", rt.EmbeddingProvider, rt.EmbeddingBaseURL)
			fmt.Printf("Embeddings Key : %s\n", keySourceLabel(rt.EmbeddingKeySource))

			return nil
		},
	}
}

func keySourceLabel(envName string) string {
	if strings.TrimSpace(envName) == "" {
		return "[none]"
	}
	return "[set from " + envName + "]"
}

func newProfileUpdateCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "update <name>",
		Short: "Update an existing profile interactively",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			profile, err := config.LoadProfile(args[0])
			if err != nil {
				return err
			}

			updated, err := promptProfileSetup(profile)
			if err != nil {
				return err
			}

			updated.Name = profile.Name
			if err := config.SaveProfile(updated); err != nil {
				return fmt.Errorf("failed to save updated profile: %w", err)
			}

			fmt.Printf("Profile %q updated.\n", profile.Name)
			return nil
		},
	}
}

// hidePassword replaces the password in a database URL with xxxxx.
func hidePassword(raw string) string {
	if detectDBType(raw) != "postgres" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "(unreadable URL)"
	}
	return u.Redacted()
}
