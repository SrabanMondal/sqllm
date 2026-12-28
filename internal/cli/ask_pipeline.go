package cli

import (
	"context"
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
	Query        string
	Runtime      *runtimecfg.Runtime
	Store        db.Store
	AskClient    llm.Client
	RepairClient llm.Client
	// PlainClient serves the no-tool modes (legacy_single_shot,
	// legacy_no_agent, full_schema, routed) with a system prompt that does not
	// mention tools. Falls back to AskClient when nil.
	PlainClient     llm.Client
	EnableExecution bool
	Trace           *AskPipelineTrace
	Log             *slog.Logger
	// Mode selects the strategy; empty means DefaultAskMode. Deprecated
	// names are accepted.
	Mode AskPipelineMode
	// ContextBudget is the schema-context budget in estimated tokens for the
	// routed mode; 0 means DefaultContextBudget.
	ContextBudget int
	// RenderProfiles adds column profiles (values, ranges, NULL shares) to
	// the schema context of the routed and full_schema modes.
	RenderProfiles bool
	// TargetDB is the read-only connection to the user's database, used by
	// the agent's tools. RunAskPipeline sets it (and DBType) before calling
	// the strategy.
	TargetDB *sql.DB
	DBType   string
	// Privacy is the privacy mode the agent's value tools obey (db.Privacy*);
	// empty means Runtime.Privacy, then samples.
	Privacy string
	// Agent holds the agent mode's per-question budgets; zero fields use the
	// defaults.
	Agent AgentBudget
	// Ctx cancels the run where that is cheap (agent model calls and tools,
	// execution); nil means context.Background().
	Ctx context.Context
	// OnEvent, when set, receives the run's steps (AskEvent). nil changes
	// nothing.
	OnEvent func(AskEvent)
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
	// ContextTokens is the estimated size of the schema context sent (0 when
	// the mode does not report it).
	ContextTokens int
	// ResultChecks is Generation.ResultChecks (agent mode).
	ResultChecks []string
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

	strategy, err := lookupStrategy(input.Mode)
	if err != nil {
		return nil, err
	}

	dbType := detectDBType(input.Runtime.DatabaseURL)
	targetDB, err := openReadOnlyTarget(dbType, input.Runtime.DatabaseURL)
	if err != nil {
		return nil, err
	}
	defer targetDB.Close()
	input.TargetDB = targetDB
	input.DBType = dbType

	generationModel := input.Runtime.Models.SQL
	log.Info("received query", "query", input.Query, "mode", strategy.Name())

	var gen Generation
	if input.OnEvent != nil {
		// Count tool calls on the way through, and end every run with done.
		hook, toolCalls := input.OnEvent, 0
		input.OnEvent = func(e AskEvent) {
			if _, ok := e.(AskToolEvent); ok {
				toolCalls++
			}
			hook(e)
		}
		defer func() {
			cost, usage := runCost(input, generationModel, gen)
			hook(AskDoneEvent{
				Turns:             gen.Iterations,
				ToolCalls:         toolCalls,
				CostUSD:           cost,
				InputTokens:       usage.TotalInput(),
				OutputTokens:      usage.OutputTokens,
				CachedInputTokens: usage.CacheReadTokens,
				LatencyMs:         time.Since(start).Milliseconds(),
			})
		}()
	}
	ctx := input.ctx()

	gen, err = strategy.Generate(input, generationModel, log)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	finalSQL, err := repairSQLIfNeeded(llm.WithContext(ctx, repairClient), targetDB, dbType, input.Query, cleanSQL(gen.SQL), log)
	if err != nil {
		return nil, err
	}
	input.emit(AskSQLEvent{SQL: finalSQL, Repaired: finalSQL != cleanSQL(gen.SQL)})

	result := &AskPipelineResult{
		FinalSQL:        finalSQL,
		IterationCount:  gen.Iterations,
		DBType:          dbType,
		RetrievedTables: gen.RetrievedTables,
		ContextTokens:   gen.ContextTokens,
		ResultChecks:    gen.ResultChecks,
	}

	if !input.EnableExecution {
		return result, nil
	}

	if err := isSafeQuery(finalSQL); err != nil {
		return nil, err
	}

	execResult, execErr := executeQueryContext(ctx, targetDB, finalSQL)
	result.ExecutionResult = execResult
	result.ExecutionErr = execErr
	if execErr == nil && execResult != nil {
		input.emit(AskResultEvent{Columns: execResult.Columns, Rows: execResult.Rows, Truncated: execResult.Truncated})
	}
	return result, nil
}

func appendAskIterationTrace(trace *AskPipelineTrace, iteration AskIterationTrace) {
	if trace == nil {
		return
	}
	trace.Iterations = append(trace.Iterations, iteration)
}

// legacyAgentStrategy is the original tool-calling agent (was full_agent).
type legacyAgentStrategy struct{}

func (legacyAgentStrategy) Name() AskPipelineMode { return AskModeLegacyAgent }

func (legacyAgentStrategy) Generate(input AskPipelineInput, generationModel string, log *slog.Logger) (Generation, error) {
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
			return Generation{}, fmt.Errorf("ask reasoning failed at iteration %d: %w", iterationNo, err)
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
					return Generation{}, fmt.Errorf("unsupported tool call: %s", tc.Name)
				}

				if err != nil {
					appendAskIterationTrace(input.Trace, iterTrace)
					return Generation{}, fmt.Errorf("tool %q failed: %w", tc.Name, err)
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

		finalSQL := cleanSQL(resp.Content)
		if finalSQL == "" {
			appendAskIterationTrace(input.Trace, iterTrace)
			return Generation{}, fmt.Errorf("LLM returned empty response without tool calls")
		}
		log.Info("iteration generated SQL", "iteration", iterationNo, "sql", finalSQL)

		iterTrace.ProducedSQL = true
		appendAskIterationTrace(input.Trace, iterTrace)
		return Generation{SQL: finalSQL, Iterations: iterationNo, RetrievedTables: collectRetrievedTables(fullTables, partialTables)}, nil
	}

	return Generation{}, fmt.Errorf("LLM failed to produce SQL within %d iterations", maxAgentIterations)
}

// legacySingleShotStrategy does the agent's initial retrieval, then one call
// with no tools (was single_shot).
type legacySingleShotStrategy struct{}

func (legacySingleShotStrategy) Name() AskPipelineMode { return AskModeLegacySingleShot }

func (legacySingleShotStrategy) Generate(input AskPipelineInput, generationModel string, log *slog.Logger) (Generation, error) {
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
		return Generation{}, fmt.Errorf("single-shot SQL generation failed: %w", err)
	}

	finalSQL := cleanSQL(resp.Content)
	if finalSQL == "" {
		appendAskIterationTrace(input.Trace, iterTrace)
		return Generation{}, fmt.Errorf("LLM returned empty response in legacy_single_shot mode")
	}
	log.Info("iteration generated SQL", "iteration", 1, "sql", finalSQL)

	iterTrace.ProducedSQL = true
	appendAskIterationTrace(input.Trace, iterTrace)
	return Generation{SQL: finalSQL, Iterations: 1, RetrievedTables: collectRetrievedTables(fullTables, partialTables)}, nil
}

// legacyNoAgentStrategy sends a minimal schema overview with no retrieval
// (was no_agent).
type legacyNoAgentStrategy struct{}

func (legacyNoAgentStrategy) Name() AskPipelineMode { return AskModeLegacyNoAgent }

func (legacyNoAgentStrategy) Generate(input AskPipelineInput, generationModel string, log *slog.Logger) (Generation, error) {
	prompt, err := buildNoAgentPrompt(input.Query, input.Store)
	if err != nil {
		return Generation{}, err
	}

	iterTrace := AskIterationTrace{Iteration: 1, PromptChars: len(prompt)}
	resp, err := input.plainClient().GenerateWithRetry(generationModel, prompt)
	if err != nil {
		appendAskIterationTrace(input.Trace, iterTrace)
		return Generation{}, fmt.Errorf("no-agent SQL generation failed: %w", err)
	}

	finalSQL := cleanSQL(resp.Content)
	if finalSQL == "" {
		appendAskIterationTrace(input.Trace, iterTrace)
		return Generation{}, fmt.Errorf("LLM returned empty response in legacy_no_agent mode")
	}
	log.Info("iteration generated SQL", "iteration", 1, "sql", finalSQL)

	iterTrace.ProducedSQL = true
	appendAskIterationTrace(input.Trace, iterTrace)
	return Generation{SQL: finalSQL, Iterations: 1}, nil
}

// buildFullSchemaPrompt puts the question and every table's full schema in
// one prompt. Shared by full_schema mode and the batch path of bird-eval.
// renderProfiles adds column profiles; dbType decides how names are quoted. It also returns the sorted table names
// and the estimated tokens of the schema context (everything after the
// question).
func buildFullSchemaPrompt(query string, store db.Store, renderProfiles bool, dbType string) (string, []string, int, error) {
	tables, err := store.GetTables()
	if err != nil {
		return "", nil, 0, fmt.Errorf("failed to load schema for full_schema mode: %w", err)
	}

	intentOf := intentsFromTables(tables)
	opt := tableRenderOptions{Profiles: renderProfiles, DBType: dbType}
	var ctx strings.Builder
	ctx.WriteString("Database schema (all tables):\n")
	names := make([]string, 0, len(tables))
	for _, t := range tables {
		ctx.WriteString(renderTableContext(t, intentOf, opt))
		ctx.WriteString("\n")
		names = append(names, strings.ToLower(strings.TrimSpace(t.TableName)))
	}
	sort.Strings(names)
	schema := ctx.String()
	return query + "\n\n" + schema, names, estimateTokens(schema), nil
}

// fullSchemaStrategy puts every table's full schema in one prompt: the eval
// baseline.
type fullSchemaStrategy struct{}

func (fullSchemaStrategy) Name() AskPipelineMode { return AskModeFullSchema }

func (fullSchemaStrategy) Generate(input AskPipelineInput, generationModel string, _ *slog.Logger) (Generation, error) {
	prompt, names, ctxTokens, err := buildFullSchemaPrompt(input.Query, input.Store, input.RenderProfiles, input.DBType)
	if err != nil {
		return Generation{}, err
	}

	iterTrace := AskIterationTrace{Iteration: 1, FullTables: len(names), PromptChars: len(prompt)}
	resp, err := input.plainClient().GenerateWithRetry(generationModel, prompt)
	if err != nil {
		appendAskIterationTrace(input.Trace, iterTrace)
		return Generation{}, fmt.Errorf("full-schema SQL generation failed: %w", err)
	}

	finalSQL := cleanSQL(resp.Content)
	if finalSQL == "" {
		appendAskIterationTrace(input.Trace, iterTrace)
		return Generation{}, fmt.Errorf("LLM returned empty response in full_schema mode")
	}
	iterTrace.ProducedSQL = true
	appendAskIterationTrace(input.Trace, iterTrace)
	return Generation{SQL: finalSQL, Iterations: 1, RetrievedTables: names, ContextTokens: ctxTokens}, nil
}

func buildNoAgentPrompt(query string, store db.Store) (string, error) {
	tables, err := store.GetTables()
	if err != nil {
		return "", fmt.Errorf("failed to load schema overview for legacy_no_agent mode: %w", err)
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
