package cli

import (
	"context"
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

// Statement keywords that write or change the database. REPLACE is only
// forbidden as "REPLACE INTO": REPLACE() is also a read-only string function.
var forbiddenSQLKeywordRe = regexp.MustCompile(`\b(insert|update|delete|drop|truncate|alter|create|attach|detach|pragma|vacuum|reindex|replace\s+into)\b`)

func newAskCommand() *cobra.Command {
	var runFlag bool
	var modeFlag string
	var profilesFlag bool
	var folderFlag string

	cmd := &cobra.Command{
		Use:   "ask [question]",
		Short: "Generate SQL from natural language",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			mode, err := ParseAskPipelineMode(modeFlag)
			if err != nil {
				return err
			}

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

			store := db.NewSQLiteStore(storeDB, log)

			httpClient := &http.Client{Timeout: 120 * time.Second}

			llmClient, err := llm.NewClient(rt.ClientConfig(rt.Models.SQL, llm.AskSystemPrompt, httpClient, log))
			if err != nil {
				return err
			}

			repairClient, err := llm.NewClient(rt.ClientConfig(rt.Models.SQL, llm.RepairSystemPrompt, httpClient, log))
			if err != nil {
				return fmt.Errorf("failed to initialize repair LLM client: %w", err)
			}

			plainClient, err := llm.NewClient(rt.ClientConfig(rt.Models.SQL, llm.PlainSQLSystemPrompt, httpClient, log))
			if err != nil {
				return fmt.Errorf("failed to initialize plain LLM client: %w", err)
			}

			result, err := RunAskPipeline(AskPipelineInput{
				Query:           query,
				Runtime:         rt,
				Store:           store,
				AskClient:       llmClient,
				PlainClient:     plainClient,
				RepairClient:    repairClient,
				EnableExecution: runFlag,
				Log:             log,
				Mode:            mode,
				RenderProfiles:  profilesFlag,
				Privacy:         rt.Privacy,
				Agent:           AgentBudget{Folder: folderFlag},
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

	cmd.Flags().BoolVar(&runFlag, "run", false, "Execute generated SQL on a read-only connection to the configured database")
	cmd.Flags().StringVar(&modeFlag, "mode", string(DefaultAskMode), "Generation mode: "+strings.Join(AskModeNames(), ", "))
	cmd.Flags().BoolVar(&profilesFlag, "profiles", true, "Show column profiles from scan (values, ranges, NULL shares) in the schema context of agent, routed and full_schema")
	cmd.Flags().StringVar(&folderFlag, "folder", "", "agent mode, experimental: schema folder made by 'sqllm compile' (its map in context, ls/read/grep/search tools)")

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

// isSafeQuery accepts a single read-only query: SELECT or WITH ... SELECT
// (optionally inside parentheses), with no write or schema statement anywhere.
// Keywords are matched on the SQL with string literals, quoted identifiers and
// comments blanked out, so a column named "Update" or the REPLACE() function
// do not trip it. This is a guard, not a parser: run generated SQL on a
// read-only connection as well.
func isSafeQuery(query string) error {
	code := strings.ToLower(strings.TrimSpace(stripSQLLiteralsAndComments(query)))
	code = strings.TrimSpace(strings.TrimSuffix(code, ";"))
	if code == "" {
		return fmt.Errorf("unsafe query detected: empty query")
	}
	if strings.Contains(code, ";") {
		return fmt.Errorf("unsafe query detected: only a single statement is allowed")
	}

	first := strings.TrimLeft(code, "( \t\r\n")
	if !strings.HasPrefix(first, "select") && !strings.HasPrefix(first, "with") {
		return fmt.Errorf("unsafe query detected: only SELECT or WITH ... SELECT queries are allowed")
	}

	if m := forbiddenSQLKeywordRe.FindString(code); m != "" {
		return fmt.Errorf("unsafe query detected: %q is not allowed in a read-only query", strings.Join(strings.Fields(m), " "))
	}
	return nil
}

// stripSQLLiteralsAndComments replaces string literals ('...'), quoted
// identifiers ("...", `...`, [...]) and comments with spaces.
func stripSQLLiteralsAndComments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			for i < len(s) && s[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			i += 2
			for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			i++
			b.WriteByte(' ')
		case c == '\'' || c == '"' || c == '`' || c == '[':
			closer := c
			if c == '[' {
				closer = ']'
			}
			i++
			for i < len(s) {
				if s[i] == closer {
					// a doubled quote ('' or "") is an escaped quote, not the end
					if closer != ']' && i+1 < len(s) && s[i+1] == closer {
						i += 2
						continue
					}
					break
				}
				i++
			}
			b.WriteByte(' ')
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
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
	return executeQueryContext(context.Background(), db, query)
}

func executeQueryContext(ctx context.Context, db *sql.DB, query string) (*QueryExecutionResult, error) {
	rows, err := db.QueryContext(ctx, query)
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
