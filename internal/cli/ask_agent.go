package cli

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/llm"
)

// Agent budget defaults (PLAN.md "New default pipeline" step 4).
const (
	DefaultAgentMaxCostUSD = 0.02
	DefaultAgentMaxWall    = 90 * time.Second
	DefaultAgentMaxTurns   = 15

	// agentNudgeShare is the share of any budget after which the model is
	// told to submit.
	agentNudgeShare = 0.8
	// agentFinalCallTimeout bounds the one extra call made after a budget
	// runs out.
	agentFinalCallTimeout = 60 * time.Second
)

const (
	agentNudgeText = "Budget nearly used: call submit_sql now with your best query."
	agentFinalText = "No budget left for more tools. Call submit_sql now with your final query."
)

// AgentBudget limits one question of the agent mode. Zero fields use the
// defaults.
type AgentBudget struct {
	MaxCostUSD float64
	MaxWall    time.Duration
	MaxTurns   int
	// NoResultChecks turns off the result checks on submit_sql (empty
	// result, NULL group, all-NULL column). The zero value keeps them on, so
	// callers that do not set it get the default.
	NoResultChecks bool
	// Folder, when set, is a schema folder made by 'sqllm compile': its map
	// joins the start context and the folder tools (ls, read, grep, search)
	// join the others (ask_agent_folder.go). Empty: off.
	Folder string
	// FolderFirst (needs Folder) starts from the folder map alone: no routed
	// tables in the first message, so the model must navigate the folder to
	// find its tables. An experiment against the default "map on top of the
	// routed context" (PLAN.md, folder decisions).
	FolderFirst bool
	// SQLGuide adds a short SQL crash course (agentSQLGuide) to the system
	// prompt. An experiment; off by default.
	SQLGuide bool
}

func (b AgentBudget) withDefaults() AgentBudget {
	if b.MaxCostUSD <= 0 {
		b.MaxCostUSD = DefaultAgentMaxCostUSD
	}
	if b.MaxWall <= 0 {
		b.MaxWall = DefaultAgentMaxWall
	}
	if b.MaxTurns <= 0 {
		b.MaxTurns = DefaultAgentMaxTurns
	}
	return b
}

func agentSystemPrompt(dbType string) string {
	dialect, rules := "SQLite", ""
	if dbType == "postgres" {
		dialect, rules = "PostgreSQL", postgresRules
	}
	return `You write one ` + dialect + ` query that answers the user's question. The first message holds the database schema (every table, or the tables most relevant to the question) and then the question.

Work like this:
1. Read the schema in the message. If a table or column you need is not there, find it with search_tables and read it with describe_table.
2. When a filter depends on how values are written (names, codes, categories, dates, letter case), check the real values with sample_values before you write the filter.
3. When you are unsure about a join, a filter or the result, try the query with run_query.
4. Call submit_sql with the final query. Your answer counts only through submit_sql: SQL written as plain text is not used.

Rules:
- Read-only: one SELECT (or WITH ... SELECT) query.
- Return only the columns the question asks for.` + rules + `
- Be quick. When the schema in the message is enough, call submit_sql right away; a few tool calls are usually enough otherwise.`
}

// agentFolderFirstPrompt is the system prompt when the agent starts from the
// folder map alone (AgentBudget.FolderFirst).
func agentFolderFirstPrompt(dbType string) string {
	dialect, rules := "SQLite", ""
	if dbType == "postgres" {
		dialect, rules = "PostgreSQL", postgresRules
	}
	return `You write one ` + dialect + ` query that answers the user's question. The database schema is a folder of markdown laid out like a code repository. The first message holds only its map, README.md (one line per area: tables linked by foreign keys; each area is a folder), and then the question. No table details are in the message: find the tables you need in the folder.

Work like this:
1. From the map, pick the likely area and open it with read <area>/_area.md, then the table pages you need with read <area>/<table>.md. When the map does not point to an area, use search (ranked files for a description) or grep (exact names or words). _joins.md has join paths and _glossary.md codes and terms. describe_table gives one table's facts when you already know its name.
2. Some tables are archive, backup, staging or snapshot copies of others; a table page lists them under "Similar tables". Use the original table unless the question asks for a copy.
3. When a filter depends on how values are written (names, codes, categories, dates, letter case), check the real values with sample_values before you write the filter.
4. When you are unsure about a join, a filter or the result, try the query with run_query.
5. Call submit_sql with the final query. Your answer counts only through submit_sql: SQL written as plain text is not used.

Rules:
- Read-only: one SELECT (or WITH ... SELECT) query.
- Return only the columns the question asks for.` + rules + `
- Be quick: open only the files you need; a few tool calls are usually enough.`
}

// agentStrategy is the new agent (PLAN.md "New default pipeline" steps 2-5):
// the routed context as a cached prefix, read-only tools, budgets, and an
// answer through submit_sql.
type agentStrategy struct{}

func (agentStrategy) Name() AskPipelineMode { return AskModeAgent }

func (agentStrategy) Generate(input AskPipelineInput, model string, log *slog.Logger) (Generation, error) {
	if log == nil {
		log = slog.Default()
	}
	if input.AskClient == nil {
		return Generation{}, fmt.Errorf("agent mode needs a chat client")
	}
	folderFirst := input.Agent.FolderFirst
	if folderFirst && strings.TrimSpace(input.Agent.Folder) == "" {
		return Generation{}, fmt.Errorf("folder-first agent needs a schema folder")
	}
	// Folder-first sends no routed tables, so it skips routing (and its
	// question embedding) altogether.
	var rc routedContext
	var err error
	if !folderFirst {
		if rc, err = buildRoutedContext(input, log); err != nil {
			return Generation{}, err
		}
	}
	tables, err := input.Store.GetTables()
	if err != nil {
		return Generation{}, fmt.Errorf("failed to load schema for agent mode: %w", err)
	}
	var fold *agentFolder
	if strings.TrimSpace(input.Agent.Folder) != "" {
		if fold, err = openAgentFolder(input.Agent.Folder, agentPrivacy(input)); err != nil {
			return Generation{}, err
		}
		defer fold.Close()
	}
	mapTokens := 0
	if fold != nil {
		mapTokens = estimateTokens(fold.Map)
	}
	input.emit(AskContextEvent{Whole: rc.All, Tables: rc.Tables, Tokens: rc.Tokens + mapTokens})

	r := &agentRun{
		input:  input,
		model:  model,
		log:    log,
		client: input.AskClient,
		budget: input.Agent.withDefaults(),
		env:    newAgentEnv(input, tables, rc.Tables, log),
		routed: rc,
		system: agentSystemPrompt(input.DBType),
		tools:  agentTools(!input.Agent.NoResultChecks, fold != nil),
	}
	if fold != nil {
		r.env.folder = fold
		if folderFirst {
			r.system = agentFolderFirstPrompt(input.DBType)
		} else {
			r.system += agentFolderPrompt
		}
		r.mapTokens = mapTokens
		log.Info("agent: schema folder on", "folder", fold.dir, "map_tokens", mapTokens)
	}
	if input.Agent.SQLGuide {
		r.system += agentSQLGuide
	}
	return r.loop()
}

// agentRun is one question's conversation.
type agentRun struct {
	input  AskPipelineInput
	model  string
	log    *slog.Logger
	client llm.ChatModel
	budget AgentBudget
	env    *agentEnv
	routed routedContext
	system string
	tools  []llm.ToolDefinition
	// mapTokens is the estimate of the folder map in the start context (0
	// when the folder is off).
	mapTokens int

	msgs     []llm.Message // sent history, append-only
	start    time.Time
	base     context.Context // the caller's context; its end stops the run
	costUSD  float64
	usage    llm.Usage
	turns    int
	nudged   bool
	lastText string // text of the latest assistant turn
	// lastSubmitted is the latest submit_sql query, even a failed one: the
	// last resort when the conversation ends without an accepted answer.
	lastSubmitted string
}

func (r *agentRun) loop() (Generation, error) {
	r.start = time.Now()
	r.base = r.input.ctx()
	ctx, cancel := context.WithTimeout(r.base, r.budget.MaxWall)
	defer cancel()

	firstText := r.routed.Text + "\nQuestion: " + r.input.Query
	if r.input.Agent.FolderFirst {
		firstText = "Question: " + r.input.Query
	}
	pending := llm.UserText(firstText)
	promptChars := len(firstText)
	if f := r.env.folder; f != nil {
		// The map is the same for every question on this database: its own
		// block, before the routed tables and the question, keeps it in the
		// shared prefix.
		mapText := folderMapHeader + f.Map
		pending = llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock(mapText), llm.TextBlock(firstText)}}
		promptChars += len(mapText)
	}

	for {
		if err := r.base.Err(); err != nil {
			return Generation{}, fmt.Errorf("agent stopped: %w", err)
		}
		if why := r.exhausted(); why != "" {
			return r.finish(&pending, why)
		}
		resp, err := r.send(ctx, pending)
		if err != nil {
			// A provider that is still failing after its retries, or that
			// refuses the request outright, will not answer a final call
			// either: stop now.
			if llm.IsBusy(err) || llm.IsUnavailable(err) {
				r.log.Warn("agent stopping: the model provider is busy", "turns", r.turns, "error", err)
				return Generation{}, fmt.Errorf("agent turn %d failed: %w", r.turns+1, err)
			}
			if r.base.Err() != nil {
				return Generation{}, fmt.Errorf("agent stopped: %w", r.base.Err())
			}
			if ctx.Err() != nil {
				return r.finish(&pending, "time budget used")
			}
			return Generation{}, fmt.Errorf("agent turn %d failed: %w", r.turns, err)
		}
		uses := resp.ToolUses()
		iter := AskIterationTrace{Iteration: r.turns, FullTables: r.knownTables()}
		if r.turns == 1 {
			iter.PromptChars = promptChars
		}

		if len(uses) == 0 {
			appendAskIterationTrace(r.input.Trace, iter)
			return r.finish(nil, "model ended its turn without submit_sql")
		}

		results := make([]llm.ContentBlock, 0, len(uses)+1)
		final := ""
		// Once the nudge is due or given, submissions are accepted without
		// result checks, so the run always ends with an answer.
		r.env.checksOn = !r.nudged && !r.nearBudget()
		for _, u := range uses {
			iter.ToolCalls = append(iter.ToolCalls, u.Name)
			r.log.Info("agent tool call", "turn", r.turns, "tool", u.Name, "input", u.Input)
			t0 := time.Now()
			out := r.env.run(u)
			r.emitTool(u, out, t0)
			if u.Name == toolSubmitSQL {
				if s := cleanSQL(argString(u.Input, "sql")); s != "" {
					r.lastSubmitted = s
				}
			}
			if out.FinalSQL != "" && final == "" {
				final = out.FinalSQL
			}
			r.log.Info("agent tool result", "turn", r.turns, "tool", u.Name, "error", out.IsError, "chars", len(out.Content))
			results = append(results, llm.ToolResultBlock(u.ID, out.Content, out.IsError))
		}
		iter.FullTables = r.knownTables()
		if final != "" {
			iter.ProducedSQL = true
			appendAskIterationTrace(r.input.Trace, iter)
			r.log.Info("agent submitted SQL", "turns", r.turns, "cost_usd", r.costUSD, "sql", final)
			return r.generation(final), nil
		}
		appendAskIterationTrace(r.input.Trace, iter)

		// The nudge rides after the tool results in the same user message.
		if !r.nudged && r.nearBudget() {
			results = append(results, llm.TextBlock(agentNudgeText))
			r.nudged = true
			r.log.Info("agent budget nudge", "turns", r.turns, "cost_usd", r.costUSD, "elapsed", time.Since(r.start))
		}
		pending = llm.Message{Role: llm.RoleUser, Content: results}
	}
}

// send appends msg to the history, calls the model and appends its reply
// exactly as returned. On error the history is left unchanged, so msg can
// still be sent later.
func (r *agentRun) send(ctx context.Context, msg llm.Message) (*llm.ConverseResponse, error) {
	msgs := append(r.msgs[:len(r.msgs):len(r.msgs)], msg)
	resp, err := converseWithRetry(ctx, r.client, llm.ConverseRequest{
		Model:    r.model,
		System:   r.system,
		Messages: msgs,
		Tools:    r.tools,
		Cache:    true,
	}, r.log)
	if err != nil {
		return nil, err
	}
	r.turns++
	r.costUSD += llm.EstimateUsageCost(r.model, resp.Usage, false)
	r.usage = r.usage.Add(resp.Usage)
	r.msgs = msgs
	if len(resp.Content) > 0 {
		r.msgs = append(r.msgs, resp.Message())
	}
	r.lastText = resp.Text()
	return resp, nil
}

// exhausted names the budget that ran out, or "".
func (r *agentRun) exhausted() string {
	switch {
	case r.turns >= r.budget.MaxTurns:
		return fmt.Sprintf("turn budget used (%d turns)", r.turns)
	case r.costUSD >= r.budget.MaxCostUSD:
		return fmt.Sprintf("cost budget used ($%.4f)", r.costUSD)
	case time.Since(r.start) >= r.budget.MaxWall:
		return "time budget used"
	}
	return ""
}

// nearBudget reports whether about 80% of any budget is used.
func (r *agentRun) nearBudget() bool {
	return float64(r.turns) >= agentNudgeShare*float64(r.budget.MaxTurns) ||
		r.costUSD >= agentNudgeShare*r.budget.MaxCostUSD ||
		float64(time.Since(r.start)) >= agentNudgeShare*float64(r.budget.MaxWall)
}

// finish ends a conversation that has no accepted submit_sql: SQL in the
// model's last text is used; otherwise one final call asks for submit_sql
// (pending, when not nil, holds tool results still owed to the model and
// gets the request appended). The last submitted query, even a failed one,
// is the last resort, left to the pipeline's repair step.
func (r *agentRun) finish(pending *llm.Message, why string) (Generation, error) {
	r.log.Info("agent stopping", "reason", why, "turns", r.turns, "cost_usd", r.costUSD)
	r.env.checksOn = false // the final answer is taken as it is
	if err := r.base.Err(); err != nil {
		return Generation{}, fmt.Errorf("agent stopped: %w", err)
	}
	if s := sqlFromText(r.lastText); s != "" {
		r.log.Info("agent: using SQL from the model's last text", "sql", s)
		return r.generation(s), nil
	}

	var msg llm.Message
	if pending != nil {
		msg = llm.Message{Role: llm.RoleUser, Content: append(append([]llm.ContentBlock(nil), pending.Content...), llm.TextBlock(agentFinalText))}
	} else {
		msg = llm.UserText(agentFinalText)
	}
	ctx, cancel := context.WithTimeout(r.base, agentFinalCallTimeout)
	defer cancel()
	resp, err := r.send(ctx, msg)
	if err == nil {
		iter := AskIterationTrace{Iteration: r.turns, FullTables: r.knownTables()}
		var submitted string
		for _, u := range resp.ToolUses() {
			iter.ToolCalls = append(iter.ToolCalls, u.Name)
			if u.Name != toolSubmitSQL {
				continue
			}
			s := cleanSQL(argString(u.Input, "sql"))
			if s == "" {
				continue
			}
			r.lastSubmitted = s
			t0 := time.Now()
			out := r.env.submitSQL(s)
			r.emitTool(u, out, t0)
			if out.FinalSQL != "" {
				submitted = out.FinalSQL
				break
			}
			submitted = s // failed check: still the model's answer; repair may fix it
		}
		if submitted == "" {
			submitted = sqlFromText(resp.Text())
		}
		iter.ProducedSQL = submitted != ""
		appendAskIterationTrace(r.input.Trace, iter)
		if submitted != "" {
			return r.generation(submitted), nil
		}
	} else {
		r.log.Warn("agent final call failed", "error", err)
	}

	if r.lastSubmitted != "" {
		r.log.Warn("agent: falling back to the last submitted query, which failed its check", "sql", r.lastSubmitted)
		return r.generation(r.lastSubmitted), nil
	}
	if err != nil {
		return Generation{}, fmt.Errorf("agent produced no SQL (%s) and the final call failed: %w", why, err)
	}
	return Generation{}, fmt.Errorf("agent produced no SQL: %s, and the final request for submit_sql got none", why)
}

func (r *agentRun) knownTables() int {
	return len(r.retrievedTables())
}

func (r *agentRun) retrievedTables() []string {
	set := map[string]bool{}
	for _, n := range r.routed.Tables {
		set[n] = true
	}
	for _, n := range r.env.describedTables() {
		set[n] = true
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (r *agentRun) generation(sql string) Generation {
	return Generation{SQL: sql, Iterations: r.turns, RetrievedTables: r.retrievedTables(), ContextTokens: r.routed.Tokens + r.mapTokens,
		CostUSD: r.costUSD, Usage: r.usage, ResultChecks: r.env.checks.record(sql)}
}

// emitTool reports one tool call to the pipeline's event hook.
func (r *agentRun) emitTool(u llm.ContentBlock, out toolOutcome, started time.Time) {
	if r.input.OnEvent == nil {
		return
	}
	r.input.emit(AskToolEvent{
		Turn:       r.turns,
		Name:       u.Name,
		Input:      toolInputSummary(u.Input),
		Summary:    toolResultSummary(out),
		IsError:    out.IsError,
		DurationMs: time.Since(started).Milliseconds(),
	})
}

var sqlStartRe = regexp.MustCompile(`(?i)\b(select|with)\b`)

// sqlFromText finds a read-only query in free text: the first fenced code
// block, the whole text, or the text from the first SELECT/WITH, cut at the
// first semicolon. It returns "" when none passes isSafeQuery.
func sqlFromText(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	var cands []string
	if i := strings.Index(text, "```"); i >= 0 {
		rest := text[i:]
		if j := strings.Index(rest[3:], "```"); j >= 0 {
			rest = rest[:3+j+3]
		}
		cands = append(cands, cleanSQL(rest))
	}
	cands = append(cands, cleanSQL(text))
	if loc := sqlStartRe.FindStringIndex(text); loc != nil {
		s := text[loc[0]:]
		if k := strings.Index(s, ";"); k >= 0 {
			s = s[:k]
		}
		cands = append(cands, strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "```")))
	}
	for _, c := range cands {
		if c != "" && isSafeQuery(c) == nil {
			return c
		}
	}
	return ""
}

// converseWithRetry calls Converse with the shared llm retry policy
// (transient 429/5xx/network errors, backoff, stops when ctx is done).
func converseWithRetry(ctx context.Context, c llm.ChatModel, req llm.ConverseRequest, log *slog.Logger) (*llm.ConverseResponse, error) {
	return llm.ConverseWithRetry(ctx, c, req, log)
}
