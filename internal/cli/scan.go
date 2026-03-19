package cli

import (
	"fmt"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
	"github.com/SrabanMondal/text2sql/pkg/logger"
	"github.com/spf13/cobra"
)

func newScanCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "scan",
		Short: "Extract schema and build local graph index",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}

			log := logger.New(true)

			log.Info("starting scan pipeline")
			log.Info("using database url", "url", cfg.DatabaseURL)
			log.Info("using ollama base url", "url", cfg.OllamaBaseURL)
			log.Info("selected models", "intent", cfg.Models.Intent, "embedding", cfg.Models.Embedding, "sql", cfg.Models.SQL)

			log.Info("connecting to database (stub)")

			ext := &db.StubExtractor{Log: log}
			llmClient := &llm.StubClient{Log: log}
			store := &db.StubVectorStore{Log: log}

			_, _ = ext.ExtractDDL()
			_, _ = ext.ExtractForeignKeys()

			log.Info("building DAG (stub)")
			
			// Generate intent and embedding for one table as a stub
			log.Info(fmt.Sprintf("generating intents using model: %s", cfg.Models.Intent))
			_, _ = llmClient.Generate(cfg.Models.Intent, "users")

			log.Info(fmt.Sprintf("generating embeddings using model: %s", cfg.Models.Embedding))
			_, _ = llmClient.Embed(cfg.Models.Embedding, "table intent")

			_ = store.InitSchema()
			_ = store.InsertGraph(nil, nil, nil)

			log.Info("scan completed successfully")

			return nil
		},
	}
}
