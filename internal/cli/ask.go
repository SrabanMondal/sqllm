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

func newAskCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "ask [question]",
		Short: "Generate SQL from natural language",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}

			log := logger.New(true)
			query := args[0]

			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("failed to get user home dir: %w", err)
			}
			storePath := filepath.Join(home, ".sqllm", "schema.db")

			storeDB, err := sql.Open("sqlite3", storePath)
			_, err = storeDB.Exec("SELECT load_extension('vec0')")
			if err != nil {
				return fmt.Errorf("failed to open schema store: %w", err)
			}
			defer storeDB.Close()

			store := db.NewSQLiteStore(storeDB, log)

			log.Info("received query", "query", query)
			llmClient := &llm.OllamaClient{
				BaseURL:      cfg.OllamaBaseURL,
				SystemPrompt: llm.AskSystemPrompt,
				Log:          log,
				HTTPClient:   &http.Client{Timeout: 120 * time.Second},
			}

			retrievedTables := make(map[string]db.TableSchema)
			var searchFailedMsg string

			for i := 0; i < 3; i++ {
				var promptBuilder strings.Builder
				promptBuilder.WriteString(query)

				if len(retrievedTables) > 0 {
					promptBuilder.WriteString("\n\nRetrieved Context:\n")
					for _, t := range retrievedTables {
						promptBuilder.WriteString(fmt.Sprintf("-- Table: %s\n", t.TableName))
						promptBuilder.WriteString(fmt.Sprintf("Schema Intent: %s\n", strings.ReplaceAll(t.Intent, "\n", " ")))
						promptBuilder.WriteString("Columns:\n")
						for _, col := range t.Columns {
							pk := ""
							if col.PrimaryKey {
								pk = " PK"
							}
							promptBuilder.WriteString(fmt.Sprintf("  - %s (%s)%s\n", col.Name, col.Type, pk))
						}

						if len(t.ForeignKeys) > 0 {
							promptBuilder.WriteString("Foreign Keys:\n")
							for _, fk := range t.ForeignKeys {
								refIntent := "unknown"
								if refTbl, err := store.GetTableByName(fk.ToTable); err == nil && refTbl != nil {
									refIntent = strings.ReplaceAll(refTbl.Intent, "\n", " ")
								}
								promptBuilder.WriteString(fmt.Sprintf("  - %s references %s.%s (Intent: %s)\n", fk.FromColumn, fk.ToTable, fk.ToColumn, refIntent))
							}
						}
						promptBuilder.WriteString("\n")
					}
				}

				if searchFailedMsg != "" {
					promptBuilder.WriteString(searchFailedMsg)
					searchFailedMsg = "" // Clear it for next iteration
				}

				resp, err := llmClient.Generate(cfg.Models.SQL, promptBuilder.String())
				if err != nil {
					return fmt.Errorf("ask reasoning failed: %w", err)
				}

				trimmed := strings.TrimSpace(resp)
				if strings.HasPrefix(strings.ToUpper(trimmed), "SEARCH") {
					tableNames := parseSearchTableNames(trimmed)
					if len(tableNames) == 0 {
						return fmt.Errorf("invalid SEARCH response format: %q", trimmed)
					}

					log.Info("LLM requested schema search", "tables", tableNames)
					var tables []db.TableSchema
					for _, tableName := range tableNames {
						matched, err := store.FindRelevantTables(tableName, 2, llmClient, cfg.Models.Embedding)
						if err != nil {
							return fmt.Errorf("vector search failed for table %q: %w", tableName, err)
						}
						tables = append(tables, matched...)
					}

					if len(tables) == 0 {
						log.Info("no tables met the 0.75 similarity threshold")
						searchFailedMsg = fmt.Sprintf("\n\nSystem Note: The SEARCH for %v returned no tables matching the minimum relevance threshold. Please infer or try alternate keywords.", tableNames)
					} else {
						for _, t := range tables {
							retrievedTables[t.TableName] = t
						}
					}
					continue
				}

				fmt.Println(resp)
				return nil
			}

			return fmt.Errorf("LLM failed to produce a final SQL query within iteration limits")
		},
	}
}

func parseSearchTableNames(output string) []string {
	rest := strings.TrimSpace(output)
	if len(rest) < len("SEARCH") || strings.ToUpper(rest[:len("SEARCH")]) != "SEARCH" {
		return []string{}
	}

	rest = strings.TrimSpace(rest[len("SEARCH"):])
	upperRest := strings.ToUpper(rest)
	if idx := strings.Index(upperRest, "FROM SCHEMA"); idx != -1 {
		rest = strings.TrimSpace(rest[:idx])
	}

	rest = strings.TrimSpace(strings.TrimSuffix(rest, ";"))
	if rest == "" {
		return []string{}
	}

	rawNames := strings.Split(rest, ",")
	names := make([]string, 0, len(rawNames))
	for _, raw := range rawNames {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		names = append(names, name)
	}

	return names
}
