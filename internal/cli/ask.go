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

			// --- init store ---
			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("failed to get user home dir: %w", err)
			}

			storeDB, err := sql.Open("sqlite3", filepath.Join(home, ".sqllm", "schema.db"))
			if err != nil {
				return fmt.Errorf("failed to open schema store: %w", err)
			}
			defer storeDB.Close()

			_, _ = storeDB.Exec("SELECT load_extension('vec0')") // best-effort

			store := db.NewSQLiteStore(storeDB, log)

			// --- init LLM client ---
			llmClient := &llm.OllamaClient{
				BaseURL:      cfg.OllamaBaseURL,
				SystemPrompt: llm.AskSystemPrompt,
				Log:          log,
				HTTPClient:   &http.Client{Timeout: 120 * time.Second},
			}

			log.Info("received query", "query", query)

			// --- step 1: initial auto-retrieval ---
			fullTables := make(map[string]db.TableSchema)
			partialTables := make(map[string]db.TableSchema)
			systemNote := performInitialRetrieval(query, store, llmClient, cfg, fullTables, partialTables, log)

			// --- step 2: agent loop ---
			seenToolCalls := make(map[string]bool)

			for i := 0; i < maxAgentIterations; i++ {
				log.Info("agent iteration", "iteration", i+1, "full_tables", len(fullTables), "partial_tables", len(partialTables))

				prompt := buildPrompt(query, fullTables, partialTables, store, systemNote)
				systemNote = "" // consumed

				resp, err := llmClient.Generate(cfg.Models.SQL, prompt, llm.AskTools()...)
				if err != nil {
					return fmt.Errorf("ask reasoning failed at iteration %d: %w", i+1, err)
				}

				// --- branch: tool calls ---
				if len(resp.ToolCalls) > 0 {
					newTablesTotal := 0

					for _, tc := range resp.ToolCalls {
						key := toolCallKey(tc.Name, tc.Arguments)
						if seenToolCalls[key] {
							log.Info("duplicate tool call, skipping", "tool", tc.Name, "key", key)
							continue
						}
						seenToolCalls[key] = true

						var added int
						switch tc.Name {
						case "find_relevant_tables":
							added, err = handleFindRelevantTables(tc.Arguments, store, llmClient, cfg, fullTables, partialTables, log)
						case "fetch_table_by_name":
							added, err = handleFetchTableByName(tc.Arguments, store, fullTables, log)
						case "search_by_label":
							added, err = handleSearchByLabel(tc.Arguments, store, partialTables, fullTables, log)
						default:
							return fmt.Errorf("unsupported tool call: %s", tc.Name)
						}

						if err != nil {
							return fmt.Errorf("tool %q failed: %w", tc.Name, err)
						}
						newTablesTotal += added
					}

					// stop condition: no new information gained
					if newTablesTotal == 0 {
						log.Info("no new tables added, injecting note for next iteration")
						systemNote = "\nSystem Note: The last tool call returned no new tables. Generate SQL using the available context or try different search terms."
					}

					continue
				}

				// --- branch: final SQL ---
				finalSQL := strings.TrimSpace(resp.Content)
				if finalSQL == "" {
					return fmt.Errorf("LLM returned empty response without tool calls")
				}

				fmt.Println(finalSQL)
				return nil
			}

			return fmt.Errorf("LLM failed to produce SQL within %d iterations", maxAgentIterations)
		},
	}
}

// splitToolQuery splits comma-separated terms in a tool query arg.
func splitToolQuery(query string) []string {
	rawNames := strings.Split(query, ",")
	names := make([]string, 0, len(rawNames))
	for _, raw := range rawNames {
		name := strings.TrimSpace(raw)
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}
