package cli

import (
	"database/sql"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
	"github.com/SrabanMondal/text2sql/pkg/logger"
	"github.com/spf13/cobra"
)

const maxQueryResultRows = 100

var forbiddenSQLKeywordRe = regexp.MustCompile(`\b(insert|update|delete|drop|truncate|alter|create|replace)\b`)

func newAskCommand() *cobra.Command {
	var runFlag bool

	cmd := &cobra.Command{
		Use:   "ask [question]",
		Short: "Generate SQL from natural language",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			profile, err := config.LoadActiveProfile()
			if err != nil {
				return err
			}

			rt, err := runtimecfg.ResolveRuntime(profile)
			if err != nil {
				return fmt.Errorf("failed to resolve runtime from active profile: %w", err)
			}

			log := logger.New(true)
			query := args[0]

			// --- init store ---
			storeDB, err := sql.Open("sqlite3", rt.MetadataPath)
			if err != nil {
				return fmt.Errorf("failed to open schema store: %w", err)
			}
			defer storeDB.Close()

			_, _ = storeDB.Exec("SELECT load_extension('vec0')") // best-effort

			store := db.NewSQLiteStore(storeDB, log)

			provider := llm.Provider(rt.Provider)
			httpClient := &http.Client{Timeout: 120 * time.Second}

			llmClient, err := llm.NewClient(llm.Config{
				Provider:     provider,
				BaseURL:      rt.OllamaBaseURL,
				APIKey:       rt.OpenRouterKey,
				Model:        rt.Models.SQL,
				SystemPrompt: llm.AskSystemPrompt,
				HTTPClient:   httpClient,
				Log:          log,
			})
			if err != nil {
				return err
			}

			repairClient, err := llm.NewClient(llm.Config{
				Provider:     provider,
				BaseURL:      rt.OllamaBaseURL,
				APIKey:       rt.OpenRouterKey,
				Model:        rt.Models.SQL,
				SystemPrompt: llm.RepairSystemPrompt,
				HTTPClient:   httpClient,
				Log:          log,
			})
			if err != nil {
				return fmt.Errorf("failed to initialize repair LLM client: %w", err)
			}

			result, err := RunAskPipeline(AskPipelineInput{
				Query:           query,
				Runtime:         rt,
				Store:           store,
				AskClient:       llmClient,
				RepairClient:    repairClient,
				EnableExecution: runFlag,
				Log:             log,
			})
			if err != nil {
				return err
			}

			fmt.Println(result.FinalSQL)

			if runFlag {
				if result.ExecutionErr != nil {
					return fmt.Errorf("failed to execute query: %w", result.ExecutionErr)
				}
				fmt.Printf("Executing SQL (%s)...\n", result.DBType)
				printExecutionResult(result.ExecutionResult)
			}

			return nil
		},
	}

	cmd.Flags().BoolVar(&runFlag, "run", false, "Execute generated SQL safely against configured database")

	return cmd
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

func detectDBType(databaseURL string) string {
	url := strings.ToLower(strings.TrimSpace(databaseURL))
	if strings.HasPrefix(url, "postgres://") || strings.HasPrefix(url, "postgresql://") {
		return "postgres"
	}
	if strings.HasPrefix(url, "file:") || strings.Contains(url, "sqlite") || strings.Contains(url, ".db") {
		return "sqlite"
	}
	return "sqlite"
}

func isSafeQuery(query string) error {
	normalized := strings.ToLower(strings.TrimSpace(query))
	if normalized == "" {
		return fmt.Errorf("unsafe query detected: only SELECT queries are allowed with --run")
	}

	if !strings.HasPrefix(normalized, "select") {
		return fmt.Errorf("unsafe query detected: only SELECT queries are allowed with --run")
	}

	if forbiddenSQLKeywordRe.MatchString(normalized) {
		return fmt.Errorf("unsafe query detected: only SELECT queries are allowed with --run")
	}

	return nil
}

func runExplain(db *sql.DB, dbType string, query string) error {
	explainSQL := "EXPLAIN QUERY PLAN " + query
	if dbType == "postgres" {
		explainSQL = "EXPLAIN " + query
	}

	rows, err := db.Query(explainSQL)
	if err != nil {
		return fmt.Errorf("query validation failed: %w", err)
	}
	defer rows.Close()

	if err := rows.Err(); err != nil {
		return fmt.Errorf("query validation failed: %w", err)
	}

	return nil
}

func executeQuery(db *sql.DB, query string) (*QueryExecutionResult, error) {
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to read result columns: %w", err)
	}

	widths := make([]int, len(columns))
	for i, col := range columns {
		widths[i] = len(col)
	}

	resultRows := make([][]string, 0)
	for rows.Next() {
		if len(resultRows) >= maxQueryResultRows {
			break
		}

		values := make([]any, len(columns))
		valuePtrs := make([]any, len(columns))
		for i := range values {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		formatted := make([]string, len(columns))
		for i, v := range values {
			formatted[i] = formatQueryValue(v)
			if len(formatted[i]) > widths[i] {
				widths[i] = len(formatted[i])
			}
		}
		resultRows = append(resultRows, formatted)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed while reading rows: %w", err)
	}

	return &QueryExecutionResult{
		Columns:   columns,
		Rows:      resultRows,
		Widths:    widths,
		Truncated: len(resultRows) == maxQueryResultRows,
	}, nil
}

func formatQueryValue(v any) string {
	if v == nil {
		return "NULL"
	}

	switch typed := v.(type) {
	case []byte:
		return string(typed)
	case time.Time:
		return typed.Format(time.RFC3339)
	default:
		return fmt.Sprint(v)
	}
}

func printQueryTable(columns []string, rows [][]string, widths []int) {
	printParts := make([]string, len(columns))
	for i, col := range columns {
		printParts[i] = padRight(col, widths[i])
	}
	fmt.Println(strings.Join(printParts, " | "))

	dividerParts := make([]string, len(columns))
	for i := range columns {
		dividerParts[i] = strings.Repeat("-", widths[i])
	}
	fmt.Println(strings.Join(dividerParts, "-+-"))

	for _, row := range rows {
		lineParts := make([]string, len(columns))
		for i := range columns {
			value := ""
			if i < len(row) {
				value = row[i]
			}
			lineParts[i] = padRight(value, widths[i])
		}
		fmt.Println(strings.Join(lineParts, " | "))
	}

	if len(rows) == 0 {
		fmt.Println("(no rows)")
	}
}

func padRight(value string, width int) string {
	if len(value) >= width {
		return value
	}
	return value + strings.Repeat(" ", width-len(value))
}

func printExecutionResult(result *QueryExecutionResult) {
	if result == nil {
		return
	}

	if len(result.Columns) == 0 {
		fmt.Println("(query returned no columns)")
		return
	}

	printQueryTable(result.Columns, result.Rows, result.Widths)
	if result.Truncated {
		fmt.Printf("\n(showing first %d rows)\n", maxQueryResultRows)
	}
}
