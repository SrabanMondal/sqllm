package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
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
	dialect := "SQLite"
	if dbType == "postgres" {
		dialect = "PostgreSQL"
	}
	return `You write one ` + dialect + ` query that answers the user's question. The first message holds the database schema (every table, or the tables most relevant to the question) and then the question.

Work like this:
1. Read the schema in the message. If a table or column you need is not there, find it with search_tables and read it with describe_table.
2. When a filter depends on how values are written (names, codes, categories, dates, letter case), check the real values with sample_values before you write the filter.
3. When you are unsure about a join, a filter or the result, try the query with run_query.
4. Call submit_sql with the final query. Your answer counts only through submit_sql: SQL written as plain text is not used.

Rules:
- Read-only: one SELECT (or WITH ... SELECT) query.
- Return only the columns the question asks for.
- Be quick. When the schema in the message is enough, call submit_sql right away; a few tool calls are usually enough otherwise.`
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
	rc, err := buildRoutedContext(input, log)
	if err != nil {
		return Generation{}, err
	}
	tables, err := input.Store.GetTables()
	if err != nil {
		return Generation{}, fmt.Errorf("failed to load schema for agent mode: %w", err)
	}

	r := &agentRun{
		input:  input,
		model:  model,
		log:    log,
		client: input.AskClient,
		budget: input.Agent.withDefaults(),
		env:    newAgentEnv(input, tables, rc.Tables, log),
		routed: rc,
		system: agentSystemPrompt(input.DBType),
		tools:  agentTools(),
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

	msgs     []llm.Message // sent history, append-only
	start    time.Time
	costUSD  float64
	turns    int
	nudged   bool
	lastText string // text of the latest assistant turn
	// lastSubmitted is the latest submit_sql query, even a failed one: the
	// last resort when the conversation ends without an accepted answer.
	lastSubmitted string
}

func (r *agentRun) loop() (Generation, error) {
	r.start = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), r.budget.MaxWall)
	defer cancel()

	firstText := r.routed.Text + "\nQuestion: " + r.input.Query
	pending := llm.UserText(firstText)

	for {
		if why := r.exhausted(); why != "" {
			return r.finish(&pending, why)
		}
		resp, err := r.send(ctx, pending)
		if err != nil {
			if ctx.Err() != nil {
				return r.finish(&pending, "time budget used")
			}
			return Generation{}, fmt.Errorf("agent turn %d failed: %w", r.turns, err)
		}
		uses := resp.ToolUses()
		iter := AskIterationTrace{Iteration: r.turns, FullTables: r.knownTables()}
		if r.turns == 1 {
			iter.PromptChars = len(firstText)
		}

		if len(uses) == 0 {
			appendAskIterationTrace(r.input.Trace, iter)
			return r.finish(nil, "model ended its turn without submit_sql")
		}

		results := make([]llm.ContentBlock, 0, len(uses)+1)
		final := ""
		for _, u := range uses {
			iter.ToolCalls = append(iter.ToolCalls, u.Name)
			r.log.Info("agent tool call", "turn", r.turns, "tool", u.Name, "input", u.Input)
			out := r.env.run(u)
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
	ctx, cancel := context.WithTimeout(context.Background(), agentFinalCallTimeout)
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
			if out := r.env.submitSQL(s); out.FinalSQL != "" {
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
	return Generation{SQL: sql, Iterations: r.turns, RetrievedTables: r.retrievedTables(), ContextTokens: r.routed.Tokens}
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

// agentRetryDelay is the first wait before retrying a transient error; it
// doubles on each retry. A variable so tests can shorten it.
var agentRetryDelay = time.Second

const agentMaxRetries = 3

// converseWithRetry calls Converse and retries transient provider errors.
// TODO(merge): switch to llm.ConverseWithRetry from the p2/thinking slice;
// this local copy exists because the llm package's retry classification is
// not exported.
func converseWithRetry(ctx context.Context, c llm.ChatModel, req llm.ConverseRequest, log *slog.Logger) (*llm.ConverseResponse, error) {
	delay := agentRetryDelay
	for attempt := 0; ; attempt++ {
		resp, err := c.Converse(ctx, req)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil || attempt >= agentMaxRetries || !isTransientConverseError(err) {
			return nil, err
		}
		log.Warn("transient LLM error; retrying", "attempt", attempt+1, "delay_ms", delay.Milliseconds(), "error", err)
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// isTransientConverseError mirrors llm's (unexported) retry classification:
// timeouts, 429, 5xx and overload or connection messages.
func isTransientConverseError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "no candidate model") || strings.Contains(msg, "not in the catalog") {
		return false
	}
	if strings.Contains(msg, "http 429") || httpStatus5xxRe.MatchString(msg) {
		return true
	}
	for _, hint := range []string{"rate limit", "too many requests", "temporarily unavailable", "service unavailable",
		"bad gateway", "gateway timeout", "timeout", "connection reset", "connection refused", "broken pipe",
		"unexpected eof", "eof", "overloaded", "try again"} {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	return false
}

var httpStatus5xxRe = regexp.MustCompile(`http 5\d\d`)
