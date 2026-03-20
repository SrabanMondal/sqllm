package cli

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/graph"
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

			graphMgr := graph.NewSchemaGraph()
			for _, t := range tables {
				_ = graphMgr.AddNode(t.TableName, t.Columns)
			}
			for _, t := range tables {
				for _, fk := range t.ForeignKeys {
					_ = graphMgr.AddEdge(fk.FromTable, fk.ToTable)
				}
			}

			nodes, err := graphMgr.TopologicalSort()
			if err != nil {
				return fmt.Errorf("topological sort failed: %w", err)
			}

			log.Info("processing nodes", "count", len(nodes))
			llmClient := &llm.StubClient{Log: log}

			for _, n := range nodes {
				var intentSource, existingIntent string
				for _, t := range tables {
					if t.TableName == n.TableName {
						intentSource = t.IntentSource
						existingIntent = t.Intent
						break
					}
				}

				if intentSource == "manual" {
					log.Info("skipping manual intent", "table", n.TableName)
					continue
				}

				var b strings.Builder
				b.WriteString(fmt.Sprintf("Table: %s\nColumns:\n", n.TableName))
				for _, c := range n.Columns {
					b.WriteString(fmt.Sprintf("- %s (%s)", c.Name, c.Type))
					if c.PrimaryKey {
						b.WriteString(" PK")
					}
					if c.IsForeignKey {
						b.WriteString(fmt.Sprintf(" -> %s.%s", c.RefTable, c.RefColumn))
					}
					b.WriteString("\n")
				}

				if existingIntent != "" {
					b.WriteString(fmt.Sprintf("\nReferenced Intent Context: %s\n", existingIntent))
				}

				log.Info("generating intent", "table", n.TableName)
				intent, err := llmClient.Generate(cfg.Models.Intent, b.String())
				if err != nil {
					return fmt.Errorf("failed to generate intent: %w", err)
				}

				if err := store.UpdateIntent(n.TableName, intent, "auto", 0.6); err != nil {
					return fmt.Errorf("failed to save intent to store: %w", err)
				}
				log.Info("saved intent", "table", n.TableName, "intent", intent)
			}

			log.Info("enrichment pipeline completed successfully")
			return nil
		},
	}
}
