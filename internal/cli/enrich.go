package cli

import (
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
	"github.com/SrabanMondal/text2sql/pkg/logger"
	"github.com/spf13/cobra"
)

func newEnrichCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "enrich",
		Short: "Auto-generate schema intent semantics using LLMs",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}

			log := logger.New(true)
			log.Info("starting enrichment pipeline")

			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("failed to get user home dir: %w", err)
			}
			storePath := filepath.Join(home, ".sqllm", "schema.db")

			storeDB, err := sql.Open("sqlite3", storePath)
			if err != nil {
				return fmt.Errorf("failed to open schema store: %w", err)
			}
			defer storeDB.Close()

			store := db.NewSQLiteStore(storeDB, log)
			tables, err := store.GetTables()
			if err != nil {
				return fmt.Errorf("failed to load SQLite tables: %w", err)
			}

			log.Info("processing tables", "count", len(tables))
			llmClient := &llm.OllamaClient{
				BaseURL:      cfg.OllamaBaseURL,
				SystemPrompt: llm.IntentSystemPrompt,
				Log:          log,
				HTTPClient:   &http.Client{Timeout: 180 * time.Second},
			}

			generatedCount := 0
			totalConfidence := 0.0

			for _, table := range tables {
				existingIntent := strings.TrimSpace(table.Intent)
				if existingIntent != "" {
					log.Info("skipping table with existing intent", "table", table.TableName)
					continue
				}

				var promptBuilder strings.Builder
				_, _ = fmt.Fprintf(&promptBuilder, "Table: %s\nColumns:\n", table.TableName)
				for _, col := range table.Columns {
					_, _ = fmt.Fprintf(&promptBuilder, "- %s (%s)", col.Name, col.Type)
					if col.PrimaryKey {
						promptBuilder.WriteString(" PK")
					}
					if col.IsForeignKey {
						_, _ = fmt.Fprintf(&promptBuilder, " -> %s.%s", col.RefTable, col.RefColumn)
					}
					promptBuilder.WriteString("\n")
				}

				log.Info("generating intent", "table", table.TableName)
				intent, confidence, err := llmClient.GenerateIntent(cfg.Models.Intent, promptBuilder.String())
				if err != nil {
					return fmt.Errorf("failed to generate intent: %w", err)
				}

				if err := store.UpdateIntent(table.TableName, intent, "auto", confidence); err != nil {
					return fmt.Errorf("failed to save intent to store: %w", err)
				}

				generatedCount++
				totalConfidence += confidence
				log.Info("saved intent", "table", table.TableName, "confidence", confidence)
			}

			averageConfidence := 0.0
			if generatedCount > 0 {
				averageConfidence = totalConfidence / float64(generatedCount)
			}

			log.Info(
				"enrichment pipeline completed successfully",
				"tables_processed",
				len(tables),
				"intents_generated",
				generatedCount,
				"average_confidence",
				averageConfidence,
			)
			return nil
		},
	}
}
