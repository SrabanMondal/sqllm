package cli

import (
	"database/sql"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
)

// AskPipelineInput captures all dependencies and options required by the core ask pipeline.
type AskPipelineInput struct {
	Query           string
	Runtime         *runtimecfg.Runtime
	Store           db.Store
	AskClient       llm.Client
	RepairClient    llm.Client
	// PlainClient serves the no-tool modes (single_shot, no_agent,
	// full_schema) with a system prompt that does not mention tools.
	// Falls back to AskClient when nil.
	PlainClient     llm.Client
	EnableExecution bool
	Trace           *AskPipelineTrace
	Log             *slog.Logger
	Mode            AskPipelineMode
}

// AskPipelineMode controls generation strategy used by RunAskPipeline.
type AskPipelineMode string

const (
	AskModeFullAgent  AskPipelineMode = "full_agent"
	AskModeSingleShot AskPipelineMode = "single_shot"
	AskModeNoAgent    AskPipelineMode = "no_agent"
	// AskModeFullSchema puts every table's full schema in one prompt, with
	// no retrieval and no tools: the standard baseline for small schemas.
	AskModeFullSchema AskPipelineMode = "full_schema"
)

// ParseAskPipelineMode validates a mode name.
func ParseAskPipelineMode(s string) (AskPipelineMode, error) {
	switch m := AskPipelineMode(strings.TrimSpace(s)); m {
	case AskModeFullAgent, AskModeSingleShot, AskModeNoAgent, AskModeFullSchema:
		return m, nil
	default:
		return "", fmt.Errorf("unknown mode %q (want full_agent, single_shot, no_agent or full_schema)", s)
	}
}

func (in AskPipelineInput) plainClient() llm.Client {
	if in.PlainClient != nil {
		return in.PlainClient
	}
	return in.AskClient
}

// QueryExecutionResult holds tabular query results for optional execution mode.
type QueryExecutionResult struct {
	Columns   []string
	Rows      [][]string
	Widths    []int
	Truncated bool
}

// AskPipelineResult is the structured output of RunAskPipeline.
type AskPipelineResult struct {
	FinalSQL        string
	ExecutionResult *QueryExecutionResult
	ExecutionErr    error
	IterationCount  int
	DBType          string
	RetrievedTables []string
}

// AskIterationTrace captures one ask loop iteration for optional evaluation.
type AskIterationTrace struct {
	Iteration     int
	ToolCalls     []string
	FullTables    int
	PartialTables int
	NewTables     int
	PromptChars   int
	ProducedSQL   bool
}

// AskPipelineTrace captures optional observability details without changing behavior.
type AskPipelineTrace struct {
	Iterations     []AskIterationTrace
	TotalLatencyMs int64
	StartedAt      time.Time
	FinishedAt     time.Time
}

// RunAskPipeline executes the full ask workflow:
// retrieval + iterative tool loop + SQL generation + explain/repair + optional execution.
func RunAskPipeline(input AskPipelineInput) (*AskPipelineResult, error) {
	if strings.TrimSpace(input.Query) == "" {
		return nil, fmt.Errorf("query cannot be empty")
	}
	if input.Runtime == nil {
		return nil, fmt.Errorf("runtime is required")
	}
	if input.Store == nil {
		return nil, fmt.Errorf("store is required")
	}
	if input.AskClient == nil {
		return nil, fmt.Errorf("ask client is required")
	}

	repairClient := input.RepairClient
	if repairClient == nil {
		repairClient = input.AskClient
	}

	start := time.Now()
	if input.Trace != nil {
		input.Trace.StartedAt = start
		defer func() {
			input.Trace.FinishedAt = time.Now()
			input.Trace.TotalLatencyMs = input.Trace.FinishedAt.Sub(start).Milliseconds()
		}()
	}

	log := input.Log
	if log == nil {
		log = slog.Default()
	}

	mode := input.Mode
	if strings.TrimSpace(string(mode)) == "" {
		mode = AskModeFullAgent
	}

	dbType := detectDBType(input.Runtime.DatabaseURL)
	driver := "sqlite3"
	if dbType == "postgres" {
		driver = "postgres"
	}

	targetDB, err := sql.Open(driver, input.Runtime.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("failed to open target database: %w", err)
	}
	defer targetDB.Close()

	generationModel := input.Runtime.Models.SQL
	if llm.Provider(input.Runtime.Provider) == llm.ProviderOpenRouter {
		log.Info("using OpenRouter for SQL generation", "model", generationModel)
	}
	log.Info("received query", "query", input.Query, "mode", mode)

	finalSQL, iterationCount, retrievedTables, err := generateSQLForMode(mode, input, generationModel, log)
	if err != nil {
		return nil, err
	}

	finalSQL, err = repairSQLIfNeeded(repairClient, targetDB, dbType, input.Query, finalSQL, log)
	if err != nil {
		return nil, err
	}

	result := &AskPipelineResult{
		FinalSQL:        finalSQL,
		IterationCount:  iterationCount,
		DBType:          dbType,
		RetrievedTables: retrievedTables,
	}

	if !input.EnableExecution {
		return result, nil
	}

	if err := isSafeQuery(finalSQL); err != nil {
		return nil, err
	}

	execResult, execErr := executeQuery(targetDB, finalSQL)
	result.ExecutionResult = execResult
	result.ExecutionErr = execErr
	return result, nil
}

func appendAskIterationTrace(trace *AskPipelineTrace, iteration AskIterationTrace) {
	if trace == nil {
		return
	}
	trace.Iterations = append(trace.Iterations, iteration)
}

func generateSQLForMode(mode AskPipelineMode, input AskPipelineInput, generationModel string, log *slog.Logger) (string, int, []string, error) {
	switch mode {
	case AskModeFullAgent:
		return runFullAgentMode(input, generationModel, log)
	case AskModeSingleShot:
		return runSingleShotMode(input, generationModel, log)
	case AskModeNoAgent:
		return runNoAgentMode(input, generationModel)
	case AskModeFullSchema:
		return runFullSchemaMode(input, generationModel)
	default:
		return "", 0, nil, fmt.Errorf("unsupported ask pipeline mode: %s", mode)
	}
}

func runFullAgentMode(input AskPipelineInput, generationModel string, log *slog.Logger) (string, int, []string, error) {
	fullTables := make(map[string]db.TableSchema)
	partialTables := make(map[string]db.TableSchema)
	systemNote := performInitialRetrieval(input.Query, input.Store, input.AskClient, input.Runtime.Models.Embedding, fullTables, partialTables, log)
	log.Info(
		"initial schema context",
		"initial_retrieved_tables",
		collectRetrievedTables(fullTables, partialTables),
		"full_tables",
		sortedTableNames(fullTables),
		"partial_tables",
		sortedTableNames(partialTables),
	)

	seenToolCalls := make(map[string]bool)

	for i := 0; i < maxAgentIterations; i++ {
		iterationNo := i + 1
		log.Info("agent iteration", "iteration", iterationNo, "full_tables", len(fullTables), "partial_tables", len(partialTables))

		prompt := buildPrompt(input.Query, fullTables, partialTables, input.Store, systemNote)
		systemNote = ""

		iterTrace := AskIterationTrace{
			Iteration:     iterationNo,
			FullTables:    len(fullTables),
			PartialTables: len(partialTables),
			PromptChars:   len(prompt),
		}
		log.Info(
			"iteration schema context",
			"iteration",
			iterationNo,
			"full_tables",
			sortedTableNames(fullTables),
			"partial_tables",
			sortedTableNames(partialTables),
		)

		resp, err := input.AskClient.GenerateWithRetry(generationModel, prompt, llm.AskTools()...)
		if err != nil {
			appendAskIterationTrace(input.Trace, iterTrace)
			return "", 0, nil, fmt.Errorf("ask reasoning failed at iteration %d: %w", iterationNo, err)
		}

		if len(resp.ToolCalls) > 0 {
			newTablesTotal := 0
			toolNames := make([]string, 0, len(resp.ToolCalls))

			for _, tc := range resp.ToolCalls {
				toolNames = append(toolNames, tc.Name)
				log.Info("tool called", "iteration", iterationNo, "tool", tc.Name, "arguments", tc.Arguments)
				beforeTables := collectRetrievedTables(fullTables, partialTables)

				key := toolCallKey(tc.Name, tc.Arguments)
				if seenToolCalls[key] {
					log.Info("duplicate tool call, skipping", "tool", tc.Name, "key", key)
					continue
				}
				seenToolCalls[key] = true

				var added int
				switch tc.Name {
				case "find_relevant_tables":
					added, err = handleFindRelevantTables(tc.Arguments, input.Store, input.AskClient, input.Runtime.Models.Embedding, fullTables, partialTables, log)
				case "fetch_table_by_name":
					added, err = handleFetchTableByName(tc.Arguments, input.Store, fullTables, log)
				case "search_by_label":
					added, err = handleSearchByLabel(tc.Arguments, input.Store, partialTables, fullTables, log)
				default:
					appendAskIterationTrace(input.Trace, iterTrace)
					return "", 0, nil, fmt.Errorf("unsupported tool call: %s", tc.Name)
				}

				if err != nil {
					appendAskIterationTrace(input.Trace, iterTrace)
					return "", 0, nil, fmt.Errorf("tool %q failed: %w", tc.Name, err)
				}

				afterTables := collectRetrievedTables(fullTables, partialTables)
				log.Info(
					"tool result",
					"iteration",
					iterationNo,
					"tool",
					tc.Name,
					"retrieved_tables",
					diffStringSets(afterTables, beforeTables),
					"full_tables",
					sortedTableNames(fullTables),
					"partial_tables",
					sortedTableNames(partialTables),
				)
				newTablesTotal += added
			}

			iterTrace.ToolCalls = toolNames
			iterTrace.NewTables = newTablesTotal
			appendAskIterationTrace(input.Trace, iterTrace)

			if newTablesTotal == 0 {
				log.Info("no new tables added, injecting note for next iteration")
				systemNote = "\nSystem Note: The last tool call returned no new tables. Generate SQL using the available context or try different search terms."
			}
			continue
		}

		finalSQL := strings.TrimSpace(resp.Content)
		if finalSQL == "" {
			appendAskIterationTrace(input.Trace, iterTrace)
			return "", 0, nil, fmt.Errorf("LLM returned empty response without tool calls")
		}
		log.Info("iteration generated SQL", "iteration", iterationNo, "sql", finalSQL)

		iterTrace.ProducedSQL = true
		appendAskIterationTrace(input.Trace, iterTrace)
		return finalSQL, iterationNo, collectRetrievedTables(fullTables, partialTables), nil
	}

	return "", 0, nil, fmt.Errorf("LLM failed to produce SQL within %d iterations", maxAgentIterations)
}

func runSingleShotMode(input AskPipelineInput, generationModel string, log *slog.Logger) (string, int, []string, error) {
	fullTables := make(map[string]db.TableSchema)
	partialTables := make(map[string]db.TableSchema)
	systemNote := performInitialRetrieval(input.Query, input.Store, input.AskClient, input.Runtime.Models.Embedding, fullTables, partialTables, log)
	log.Info(
		"initial schema context",
		"initial_retrieved_tables",
		collectRetrievedTables(fullTables, partialTables),
		"full_tables",
		sortedTableNames(fullTables),
		"partial_tables",
		sortedTableNames(partialTables),
	)

	prompt := buildPrompt(input.Query, fullTables, partialTables, input.Store, systemNote)
	iterTrace := AskIterationTrace{
		Iteration:     1,
		FullTables:    len(fullTables),
		PartialTables: len(partialTables),
		PromptChars:   len(prompt),
	}

	resp, err := input.plainClient().GenerateWithRetry(generationModel, prompt)
	if err != nil {
		appendAskIterationTrace(input.Trace, iterTrace)
		return "", 0, nil, fmt.Errorf("single-shot SQL generation failed: %w", err)
	}

	finalSQL := strings.TrimSpace(resp.Content)
	if finalSQL == "" {
		appendAskIterationTrace(input.Trace, iterTrace)
		return "", 0, nil, fmt.Errorf("LLM returned empty response in single_shot mode")
	}
	log.Info("iteration generated SQL", "iteration", 1, "sql", finalSQL)

	iterTrace.ProducedSQL = true
	appendAskIterationTrace(input.Trace, iterTrace)
	return finalSQL, 1, collectRetrievedTables(fullTables, partialTables), nil
}

func runNoAgentMode(input AskPipelineInput, generationModel string) (string, int, []string, error) {
	prompt, err := buildNoAgentPrompt(input.Query, input.Store)
	if err != nil {
		return "", 0, nil, err
	}

	iterTrace := AskIterationTrace{Iteration: 1, PromptChars: len(prompt)}
	resp, err := input.plainClient().GenerateWithRetry(generationModel, prompt)
	if err != nil {
		appendAskIterationTrace(input.Trace, iterTrace)
		return "", 0, nil, fmt.Errorf("no-agent SQL generation failed: %w", err)
	}

	finalSQL := strings.TrimSpace(resp.Content)
	if finalSQL == "" {
		appendAskIterationTrace(input.Trace, iterTrace)
		return "", 0, nil, fmt.Errorf("LLM returned empty response in no_agent mode")
	}
	log := input.Log
	if log == nil {
		log = slog.Default()
	}
	log.Info("iteration generated SQL", "iteration", 1, "sql", finalSQL)

	iterTrace.ProducedSQL = true
	appendAskIterationTrace(input.Trace, iterTrace)
	return finalSQL, 1, nil, nil
}

// buildFullSchemaPrompt puts the question and every table's full schema in
// one prompt. Shared by full_schema mode and the batch path of bird-eval.
func buildFullSchemaPrompt(query string, store db.Store) (string, []string, error) {
	tables, err := store.GetTables()
	if err != nil {
		return "", nil, fmt.Errorf("failed to load schema for full_schema mode: %w", err)
	}

	var b strings.Builder
	b.WriteString(query)
	b.WriteString("\n\nDatabase schema (all tables):\n")
	names := make([]string, 0, len(tables))
	for _, t := range tables {
		b.WriteString(buildFullTableContext(t, store))
		b.WriteString("\n")
		names = append(names, strings.ToLower(strings.TrimSpace(t.TableName)))
	}
	sort.Strings(names)
	return b.String(), names, nil
}

func runFullSchemaMode(input AskPipelineInput, generationModel string) (string, int, []string, error) {
	prompt, names, err := buildFullSchemaPrompt(input.Query, input.Store)
	if err != nil {
		return "", 0, nil, err
	}

	iterTrace := AskIterationTrace{Iteration: 1, FullTables: len(names), PromptChars: len(prompt)}
	resp, err := input.plainClient().GenerateWithRetry(generationModel, prompt)
	if err != nil {
		appendAskIterationTrace(input.Trace, iterTrace)
		return "", 0, nil, fmt.Errorf("full-schema SQL generation failed: %w", err)
	}

	finalSQL := strings.TrimSpace(resp.Content)
	if finalSQL == "" {
		appendAskIterationTrace(input.Trace, iterTrace)
		return "", 0, nil, fmt.Errorf("LLM returned empty response in full_schema mode")
	}
	iterTrace.ProducedSQL = true
	appendAskIterationTrace(input.Trace, iterTrace)
	return finalSQL, 1, names, nil
}

func buildNoAgentPrompt(query string, store db.Store) (string, error) {
	tables, err := store.GetTables()
	if err != nil {
		return "", fmt.Errorf("failed to load schema overview for no_agent mode: %w", err)
	}

	const maxOverviewTables = 20
	var b strings.Builder
	b.WriteString(query)
	b.WriteString("\n\nSchema Overview (minimal):\n")

	for i, t := range tables {
		if i >= maxOverviewTables {
			break
		}
		b.WriteString("- ")
		b.WriteString(t.TableName)
		if strings.TrimSpace(t.Intent) != "" {
			b.WriteString(": ")
			b.WriteString(oneLine(t.Intent))
		}
		b.WriteString("\n")
	}

	b.WriteString("\nNo tool calls are available in this mode. Return only SQL.")
	return b.String(), nil
}

func collectRetrievedTables(fullTables, partialTables map[string]db.TableSchema) []string {
	set := make(map[string]struct{}, len(fullTables)+len(partialTables))
	for name := range fullTables {
		set[strings.ToLower(strings.TrimSpace(name))] = struct{}{}
	}
	for name := range partialTables {
		set[strings.ToLower(strings.TrimSpace(name))] = struct{}{}
	}

	tables := make([]string, 0, len(set))
	for table := range set {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	return tables
}

func sortedTableNames(tables map[string]db.TableSchema) []string {
	names := make([]string, 0, len(tables))
	for name := range tables {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func diffStringSets(after, before []string) []string {
	beforeSet := make(map[string]struct{}, len(before))
	for _, v := range before {
		beforeSet[v] = struct{}{}
	}

	delta := make([]string, 0)
	for _, v := range after {
		if _, exists := beforeSet[v]; !exists {
			delta = append(delta, v)
		}
	}
	sort.Strings(delta)
	return delta
}
