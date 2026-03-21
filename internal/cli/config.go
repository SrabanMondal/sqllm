package cli

import (
	"fmt"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/spf13/cobra"
)

func newConfigCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Manage local CLI configuration",
	}

	var dbUrl, ollamaUrl, intentModel, sqlModel, embeddingModel string

	setCmd := &cobra.Command{
		Use:   "set",
		Short: "Set configuration",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				// If not found, start fresh
				cfg = &config.Config{}
			}

			if dbUrl != "" {
				cfg.DatabaseURL = dbUrl
			}
			if ollamaUrl != "" {
				cfg.OllamaBaseURL = ollamaUrl
			}
			if intentModel != "" {
				cfg.Models.Intent = intentModel
			}
			if sqlModel != "" {
				cfg.Models.SQL = sqlModel
			}
			if embeddingModel != "" {
				cfg.Models.Embedding = embeddingModel
			}

			if err := config.Save(cfg); err != nil {
				return fmt.Errorf("failed to save config: %w", err)
			}

			fmt.Println("Configuration saved to ~/.sqllm/config.yaml")
			return nil
		},
	}

	setCmd.Flags().StringVar(&dbUrl, "db-url", "", "Target database URL")
	setCmd.Flags().StringVar(&ollamaUrl, "ollama-url", "http://localhost:11434", "Ollama API Base URL")
	setCmd.Flags().StringVar(&intentModel, "intent-model", "llama3.1", "Model for intent generation")
	setCmd.Flags().StringVar(&sqlModel, "sql-model", "qwen3:0.5b", "Model for SQL generation")
	setCmd.Flags().StringVar(&embeddingModel, "embedding-model", "nomic-embed-text", "Model for embeddings")

	showCmd := &cobra.Command{
		Use:   "show",
		Short: "Show saved configuration",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}

			fmt.Println("Saved Configuration")
			fmt.Println("-------------------")
			fmt.Printf("Database URL   : %s\n", cfg.DatabaseURL)
			fmt.Printf("Ollama URL     : %s\n", cfg.OllamaBaseURL)
			fmt.Printf("Intent Model   : %s\n", cfg.Models.Intent)
			fmt.Printf("SQL Model      : %s\n", cfg.Models.SQL)
			fmt.Printf("Embedding Model: %s\n", cfg.Models.Embedding)
			return nil
		},
	}

	cmd.AddCommand(setCmd)
	cmd.AddCommand(showCmd)
	return cmd
}
