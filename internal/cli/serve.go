package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
	"github.com/SrabanMondal/text2sql/internal/server"
	"github.com/SrabanMondal/text2sql/pkg/logger"
	"github.com/spf13/cobra"
)

type serveOptions struct {
	Addr             string
	Profile          string
	DailyBudgetUSD   float64
	PerIPHour        int
	MaxConcurrent    int
	MaxQuestionChars int
	Ledger           string
	Examples         string
	TrustProxy       bool
	Privacy          string
	AgentMaxCostUSD  float64
	Replay           string
	Record           string
	FallbackReplay   string
	QuestionTimeout  time.Duration
}

// DefaultQuestionTimeout is the hard deadline of one served question.
const DefaultQuestionTimeout = 120 * time.Second

func newServeCommand() *cobra.Command {
	var opts serveOptions
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the agent over HTTP (JSON info, streamed answers, web page)",
		Long: `Runs the agent mode behind an HTTP API:
  GET  /api/info  database, table count, model, privacy, examples, budget
  POST /api/ask   {"question": "..."} answered as text/event-stream
  GET  /          the web page
Guards: a daily spend cap kept in a ledger file, a per-IP hourly limit, a
concurrency limit and a question length cap.

--replay <file> serves recorded answers instead: no profile, database or
model is used, and the spend ledger is off. --record <file> (live mode) adds
each answered question to such a file, so it can be replayed later for $0.
--fallback-replay <file> (live mode) plays a question's recorded answer, marked
as recorded, when the live model is busy, the daily budget is used up or a
limit is hit, before any SQL was sent.

Each question has a hard deadline (--question-timeout). A provider that keeps
failing (HTTP 429/5xx, timeouts) stops the question early with a "busy" error.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServe(cmd.Context(), opts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.Addr, "addr", "127.0.0.1:8080", "Address to listen on")
	f.StringVar(&opts.Profile, "profile", "", "Profile to use instead of the active one")
	f.Float64Var(&opts.DailyBudgetUSD, "daily-budget-usd", server.DefaultDailyBudgetUSD, "Spend cap per UTC day, in USD")
	f.IntVar(&opts.PerIPHour, "per-ip-hour", server.DefaultPerIPPerHour, "Questions per client IP per hour (negative: no limit)")
	f.IntVar(&opts.MaxConcurrent, "max-concurrent", server.DefaultMaxConcurrent, "Questions answered at once; more are refused, not queued")
	f.IntVar(&opts.MaxQuestionChars, "max-question-chars", server.DefaultMaxQuestionChars, "Longest question accepted, in characters")
	f.StringVar(&opts.Ledger, "ledger", "", "Spend ledger (JSONL); default ~/.sqllm/serve-ledger.jsonl")
	f.StringVar(&opts.Examples, "examples", "", "JSON file with example questions (an array of strings)")
	f.BoolVar(&opts.TrustProxy, "trust-proxy", false, "Take the client IP from X-Forwarded-For (only behind a proxy you run)")
	f.StringVar(&opts.Privacy, "privacy", "", "Privacy mode override: samples, shape, schema or samples-unmasked (public data only)")
	f.Float64Var(&opts.AgentMaxCostUSD, "agent-max-cost-usd", DefaultAgentMaxCostUSD, "Agent cost budget per question; also the amount reserved from the daily budget")
	f.StringVar(&opts.Replay, "replay", "", "Serve the recorded answers of this replay file (no profile, database or model calls)")
	f.StringVar(&opts.Record, "record", "", "Add each answered question and its events to this replay file")
	f.StringVar(&opts.FallbackReplay, "fallback-replay", "", "Replay file whose recorded answers stand in when the live model is busy or a budget or limit refuses a question")
	f.DurationVar(&opts.QuestionTimeout, "question-timeout", DefaultQuestionTimeout, "Hard deadline for one question (routing, agent, repair and execution)")
	return cmd
}

func runServe(ctx context.Context, opts serveOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(opts.Replay) != "" {
		if strings.TrimSpace(opts.Record) != "" {
			return errors.New("--replay and --record cannot be used together")
		}
		if strings.TrimSpace(opts.FallbackReplay) != "" {
			return errors.New("--replay and --fallback-replay cannot be used together (--replay already answers from recordings only)")
		}
		return runServeReplay(ctx, opts)
	}
	if opts.QuestionTimeout <= 0 {
		return errors.New("--question-timeout must be greater than zero")
	}
	var fallback *server.Replay
	if strings.TrimSpace(opts.FallbackReplay) != "" {
		var err error
		if fallback, err = server.LoadReplay(opts.FallbackReplay); err != nil {
			return err
		}
	}
	var profile *config.Profile
	var err error
	if strings.TrimSpace(opts.Profile) != "" {
		profile, err = config.LoadProfile(opts.Profile)
	} else {
		profile, err = config.LoadActiveProfile()
	}
	if err != nil {
		return err
	}
	rt, err := runtimecfg.ResolveRuntime(profile)
	if err != nil {
		return fmt.Errorf("failed to resolve runtime from profile: %w", err)
	}
	if strings.TrimSpace(opts.Privacy) != "" {
		if rt.Privacy, err = db.ParsePrivacy(opts.Privacy); err != nil {
			return err
		}
	}
	// An unpriced model counts as $0, so the daily cap would never hold.
	if opts.DailyBudgetUSD > 0 && !llm.PriceKnown(rt.Models.SQL) {
		return fmt.Errorf("model %q has no known price, so --daily-budget-usd cannot be enforced: add it to the profile's pricing block", rt.Models.SQL)
	}

	log := logger.New(false)
	// The pipeline logs questions and SQL at Info; the server logs one line
	// per question instead, so the pipeline only reports warnings.
	pipeLog := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	storeDB, err := sql.Open("sqlite3", rt.MetadataPath)
	if err != nil {
		return fmt.Errorf("failed to open schema store: %w", err)
	}
	defer storeDB.Close()
	store := db.NewSQLiteStore(storeDB, pipeLog)
	tables, err := store.GetTables()
	if err != nil {
		return fmt.Errorf("failed to read the schema store (run 'sqllm scan' first): %w", err)
	}

	examples, err := loadServeExamples(opts.Examples)
	if err != nil {
		return err
	}

	ledgerPath := opts.Ledger
	if ledgerPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("find home directory for the ledger: %w", err)
		}
		ledgerPath = filepath.Join(home, ".sqllm", "serve-ledger.jsonl")
	}
	ledger, err := server.OpenLedger(ledgerPath, opts.DailyBudgetUSD, nil)
	if err != nil {
		return err
	}

	budget := AgentBudget{MaxCostUSD: opts.AgentMaxCostUSD}.withDefaults()
	var asker server.Asker = &pipelineAsker{
		rt:      rt,
		store:   store,
		budget:  budget,
		log:     pipeLog,
		clients: liveClients(&http.Client{Timeout: 120 * time.Second}, pipeLog),
		timeout: opts.QuestionTimeout,
	}
	info := staticInfo{server.Info{
		Database: databaseName(rt.DatabaseURL),
		Tables:   len(tables),
		Model:    rt.Models.SQL,
		Privacy:  rt.Privacy,
	}}
	if strings.TrimSpace(opts.Record) != "" {
		if asker, err = server.NewRecorder(asker, info, opts.Record, log); err != nil {
			return err
		}
	}
	// Outside the recorder, so fallback answers are never recorded.
	if fallback != nil {
		if asker, err = server.NewFallback(asker, fallback); err != nil {
			return err
		}
		if len(examples) == 0 {
			examples = fallback.Questions()
		}
	}

	srv, err := server.New(server.Config{
		Asker:            asker,
		Info:             info,
		Ledger:           ledger,
		ReserveUSD:       budget.MaxCostUSD,
		PerIPPerHour:     opts.PerIPHour,
		MaxConcurrent:    opts.MaxConcurrent,
		MaxQuestionChars: opts.MaxQuestionChars,
		TrustProxy:       opts.TrustProxy,
		Examples:         examples,
		Log:              log,
	})
	if err != nil {
		return err
	}

	spent, capUSD := ledger.Status()
	return listenAndServe(ctx, opts.Addr, srv.Handler(), log, "database", info.info.Database, "tables", info.info.Tables,
		"model", rt.Models.SQL, "privacy", rt.Privacy, "spent_today_usd", spent, "daily_cap_usd", capUSD, "record", opts.Record,
		"fallback_replay", opts.FallbackReplay, "question_timeout", opts.QuestionTimeout)
}

// runServeReplay serves a replay file: no profile, database, model or spend
// ledger; the other guards stay on.
func runServeReplay(ctx context.Context, opts serveOptions) error {
	replay, err := server.LoadReplay(opts.Replay)
	if err != nil {
		return err
	}
	log := logger.New(false)
	srv, err := server.New(server.Config{
		Asker:            replay,
		Info:             replay,
		PerIPPerHour:     opts.PerIPHour,
		MaxConcurrent:    opts.MaxConcurrent,
		MaxQuestionChars: opts.MaxQuestionChars,
		TrustProxy:       opts.TrustProxy,
		Examples:         replay.Questions(),
		Log:              log,
	})
	if err != nil {
		return err
	}
	in := replay.Info()
	return listenAndServe(ctx, opts.Addr, srv.Handler(), log, "replay", opts.Replay, "database", in.Database,
		"tables", in.Tables, "answers", len(replay.Questions()))
}

// listenAndServe serves handler on addr until ctx ends or an interrupt,
// then shuts down gracefully. logArgs go on the "serving" line.
func listenAndServe(ctx context.Context, addr string, handler http.Handler, log *slog.Logger, logArgs ...any) error {
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
		// No WriteTimeout: answers stream for up to the agent's wall budget.
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- httpSrv.ListenAndServe() }()

	log.Info("serving", append([]any{"addr", "http://" + addr}, logArgs...)...)

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		_ = httpSrv.Close()
	}
	return nil
}

// loadServeExamples reads a JSON array of example questions; "" means none.
func loadServeExamples(path string) ([]string, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read examples: %w", err)
	}
	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("examples file must be a JSON array of strings: %w", err)
	}
	out := list[:0]
	for _, q := range list {
		if q = strings.TrimSpace(q); q != "" {
			out = append(out, q)
		}
	}
	return out, nil
}

// databaseName is a display name for the database that never shows a path
// or credentials: the file name without extension, or the PostgreSQL
// database name.
func databaseName(databaseURL string) string {
	s := strings.TrimSpace(databaseURL)
	if detectDBType(s) == "postgres" {
		if u, err := url.Parse(s); err == nil {
			if name := strings.Trim(u.Path, "/"); name != "" {
				return name
			}
		}
		return "postgres"
	}
	s = strings.TrimPrefix(s, "file:")
	if i := strings.IndexByte(s, '?'); i >= 0 {
		s = s[:i]
	}
	base := filepath.Base(filepath.FromSlash(strings.ReplaceAll(s, `\`, "/")))
	return strings.TrimSuffix(base, filepath.Ext(base))
}

type staticInfo struct{ info server.Info }

func (s staticInfo) Info() server.Info { return s.info }

// askClients are the chat clients of one question.
type askClients struct {
	ask, plain, repair llm.Client
}

// liveClients builds real provider clients from a runtime (whose Meter is
// the question's own).
func liveClients(httpClient *http.Client, log *slog.Logger) func(*runtimecfg.Runtime) (askClients, error) {
	return func(rt *runtimecfg.Runtime) (askClients, error) {
		var c askClients
		var err error
		if c.ask, err = llm.NewClient(rt.ClientConfig(rt.Models.SQL, llm.AskSystemPrompt, httpClient, log)); err != nil {
			return c, err
		}
		if c.plain, err = llm.NewClient(rt.ClientConfig(rt.Models.SQL, llm.PlainSQLSystemPrompt, httpClient, log)); err != nil {
			return c, err
		}
		if c.repair, err = llm.NewClient(rt.ClientConfig(rt.Models.SQL, llm.RepairSystemPrompt, httpClient, log)); err != nil {
			return c, err
		}
		return c, nil
	}
}

// pipelineAsker adapts RunAskPipeline (agent mode, profiles rendered,
// execution on the read-only connection) to server.Asker. Each question gets
// its own llm.Meter, so the costs of concurrent questions never mix.
type pipelineAsker struct {
	rt      *runtimecfg.Runtime
	store   db.Store
	budget  AgentBudget
	log     *slog.Logger
	clients func(*runtimecfg.Runtime) (askClients, error)
	// timeout is the hard deadline of one question (0: none).
	timeout time.Duration
}

func (a *pipelineAsker) Ask(ctx context.Context, question string, emit func(server.Event)) error {
	rt := *a.rt
	rt.Meter = llm.NewMeter()
	start := time.Now()

	// One deadline over the whole question: routing, agent, repair and
	// execution all run under qctx, so nothing outlives it.
	qctx, cancel := ctx, context.CancelFunc(func() {})
	if a.timeout > 0 {
		qctx, cancel = context.WithTimeout(ctx, a.timeout)
	}
	defer cancel()
	retries := &retryStatus{emit: emit, minGap: retryStatusGap}
	qctx = llm.WithRetryObserver(qctx, retries.observe)

	doneSent := false
	sendDone := func() {
		if doneSent {
			return
		}
		cost, usage := runCost(AskPipelineInput{Runtime: &rt}, rt.Models.SQL, Generation{})
		emit(server.Event{Type: server.EventDone, Data: server.DoneData{
			CostUSD: cost, InputTokens: usage.TotalInput(), OutputTokens: usage.OutputTokens,
			LatencyMs: time.Since(start).Milliseconds(),
		}})
		doneSent = true
	}

	clients, err := a.clients(&rt)
	if err != nil {
		sendDone()
		return server.NewError(server.KindProvider, "The model provider is not configured correctly.", err)
	}
	res, err := RunAskPipeline(AskPipelineInput{
		Query:           question,
		Runtime:         &rt,
		Store:           a.store,
		AskClient:       clients.ask,
		PlainClient:     clients.plain,
		RepairClient:    clients.repair,
		EnableExecution: true,
		Log:             a.log,
		Mode:            AskModeAgent,
		RenderProfiles:  true,
		Privacy:         rt.Privacy,
		Agent:           a.budget,
		Ctx:             qctx,
		OnEvent: func(e AskEvent) {
			se, ok := toServerEvent(e)
			if !ok {
				return
			}
			if se.Type == server.EventDone {
				doneSent = true
			}
			emit(se)
		},
	})
	sendDone()
	if ctx.Err() != nil {
		return ctx.Err() // the client is gone
	}
	if err == nil && res.ExecutionErr == nil {
		return nil
	}
	if errors.Is(qctx.Err(), context.DeadlineExceeded) {
		cause := err
		if cause == nil {
			cause = res.ExecutionErr
		}
		if llm.IsBusy(cause) || retries.seen() {
			return server.NewError(server.KindBusy, server.BusyMessage, cause)
		}
		return server.NewError(server.KindTimeout, fmt.Sprintf(
			"The question took longer than %s and was stopped. Try again, or ask a simpler question.", humanDuration(a.timeout)), cause)
	}
	if err != nil {
		return classifyAskError(err)
	}
	return server.NewError(server.KindQuery, "The query failed: "+server.SafeMessage(res.ExecutionErr.Error()), res.ExecutionErr)
}

// retryStatusGap is the least time between two retrying status events.
const retryStatusGap = time.Second

// retryStatus turns the retry observer's reports into throttled status
// events.
type retryStatus struct {
	emit   func(server.Event)
	minGap time.Duration

	mu    sync.Mutex
	count int
	last  time.Time
}

func (s *retryStatus) observe(ri llm.RetryInfo) {
	s.mu.Lock()
	s.count++
	now := time.Now()
	if !s.last.IsZero() && now.Sub(s.last) < s.minGap {
		s.mu.Unlock()
		return
	}
	s.last = now
	s.mu.Unlock()
	msg := "The model is busy; retrying"
	if ri.Reason == "timeout" {
		msg = "The model did not answer in time; retrying"
	}
	s.emit(server.Event{Type: server.EventStatus, Data: server.StatusData{
		Kind:    server.StatusRetrying,
		Message: fmt.Sprintf("%s (%d of %d)…", msg, ri.Attempt, ri.MaxAttempts),
	}})
}

// seen reports whether any retry happened.
func (s *retryStatus) seen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.count > 0
}

// humanDuration writes d as "2 minutes" or "90 seconds".
func humanDuration(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		if d == time.Minute {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", int(d/time.Minute))
	}
	return fmt.Sprintf("%d seconds", int(d.Round(time.Second)/time.Second))
}

// classifyAskError maps a pipeline error to an error kind with a message
// that is safe to show.
func classifyAskError(err error) error {
	if llm.IsBusy(err) {
		return server.NewError(server.KindBusy, server.BusyMessage, err)
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "query validation failed"), strings.Contains(msg, "unsafe query"):
		return server.NewError(server.KindQuery, "The generated SQL did not pass the database's checks. Try rephrasing the question.", err)
	case strings.Contains(msg, "agent produced no SQL"):
		return server.NewError(server.KindProvider, "The model did not produce a query. Try rephrasing the question.", err)
	}
	return server.NewError(server.KindProvider, "", err)
}

// toServerEvent converts a pipeline event to its wire form; ok is false for
// an event type it does not know.
func toServerEvent(e AskEvent) (ev server.Event, ok bool) {
	ev = wireEvent(e)
	return ev, ev.Type != ""
}

func wireEvent(e AskEvent) server.Event {
	switch v := e.(type) {
	case AskContextEvent:
		mode := "routed"
		if v.Whole {
			mode = "whole"
		}
		return server.Event{Type: server.EventContext, Data: server.ContextData{Mode: mode, Tables: nonNil(v.Tables), Tokens: v.Tokens}}
	case AskToolEvent:
		return server.Event{Type: server.EventTool, Data: server.ToolData{
			Turn: v.Turn, Name: v.Name, Input: v.Input, Summary: v.Summary, Error: v.IsError, Ms: v.DurationMs,
		}}
	case AskSQLEvent:
		return server.Event{Type: server.EventSQL, Data: server.SQLData{SQL: v.SQL, Repaired: v.Repaired}}
	case AskResultEvent:
		rows := v.Rows
		if rows == nil {
			rows = [][]string{}
		}
		return server.Event{Type: server.EventResult, Data: server.ResultData{Columns: nonNil(v.Columns), Rows: rows, Truncated: v.Truncated}}
	case AskDoneEvent:
		return server.Event{Type: server.EventDone, Data: server.DoneData{
			Turns: v.Turns, ToolCalls: v.ToolCalls, CostUSD: v.CostUSD,
			InputTokens: v.InputTokens, OutputTokens: v.OutputTokens, LatencyMs: v.LatencyMs,
		}}
	}
	return server.Event{}
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
