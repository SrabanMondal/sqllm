package cli

import (
	"fmt"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
	"github.com/SrabanMondal/text2sql/pkg/logger"
	"github.com/spf13/cobra"
)

func newAskCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "ask [question]",
		Short: "Generate SQL from natural language",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}

			log := logger.New(true)
			query := args[0]

			log.Info("received query", "query", query)
			log.Info(fmt.Sprintf("calling SQL generation model: %s", cfg.Models.SQL))

			llmClient := &llm.StubClient{Log: log}
			store := &db.StubVectorStore{Log: log}

			// Simulate reasoning loop
			req, _ := llmClient.Generate(cfg.Models.SQL, query)
			if req == "SEARCH users FROM schema;" {
				_, _ = store.SearchByEmbedding(nil, 5)
				log.Info("injecting schema context (stub)")
				log.Info("generating final SQL (stub)")
				_, _ = llmClient.Generate(cfg.Models.SQL, "final prompt")
			}

			fmt.Println("SELECT 'stub';")
			return nil
		},
	}
}
