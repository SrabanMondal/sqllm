package cli

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
	"github.com/SrabanMondal/text2sql/pkg/logger"
	"github.com/spf13/cobra"
)

func newEnrichCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "enrich",
		Short: "Auto-generate schema intent semantics using LLMs",
		RunE: func(_ *cobra.Command, _ []string) error {
			profile, err := config.LoadActiveProfile()
			if err != nil {
				return err
			}

			rt, err := runtimecfg.ResolveRuntime(profile)
			if err != nil {
				return fmt.Errorf("failed to resolve runtime from active profile: %w", err)
			}

			log := logger.New(true)
			log.Info("starting enrichment pipeline")

			provider := llm.Provider(rt.Provider)
			llmClient, err := llm.NewClient(llm.Config{
				Provider:     provider,
				BaseURL:      rt.OllamaBaseURL,
				APIKey:       rt.OpenRouterKey,
				Model:        rt.Models.Intent,
				SystemPrompt: llm.IntentSystemPrompt,
				HTTPClient:   &http.Client{Timeout: 180 * time.Second},
				Log:          log,
			})
			if err != nil {
				return fmt.Errorf("failed to initialize LLM client: %w", err)
			}

			storeDB, err := sql.Open("sqlite3", rt.MetadataPath)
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
				intent, confidence, err := llmClient.GenerateIntent(rt.Models.Intent, promptBuilder.String())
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
