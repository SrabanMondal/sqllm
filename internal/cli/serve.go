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
	// Profiles is an ordered, comma-separated provider chain (--profiles);
	// an entry may be name@model.
	Profiles         string
	ProviderCooldown time.Duration
	// CallTimeout bounds each model call (--call-timeout). In chain mode it
	// always applies; with one profile only when CallTimeoutSet.
	CallTimeout    time.Duration
	CallTimeoutSet bool
	// ChainRetries is the retries per provider in chain mode.
	ChainRetries int
	// MaxAttempts caps the providers tried per question in chain mode.
	MaxAttempts int
	// Folder is a schema folder made by 'sqllm compile' that the agent
	// navigates on top of its usual context and tools (empty: off).
	Folder string
}

// Defaults of serve's time and attempt flags.
const (
	// DefaultQuestionTimeout is the hard deadline of one served question.
	DefaultQuestionTimeout = 120 * time.Second
	// DefaultCallTimeout bounds one model call in chain mode.
	DefaultCallTimeout = 20 * time.Second
)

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
failing (HTTP 429/5xx, timeouts) stops the question early with a "busy" error.

--profiles a,b,c (instead of --profile) is an ordered chain of model
providers. An entry may be name@model, which uses that model instead of the
profile's models.sql (split at the first @, so model ids may hold ':' and
'/'); one profile may appear many times with different models. A profile's
pricing block may hold "*", the price of any model used with it. All entries
must use the same database and the same embedding model and endpoint.

A question goes to the first healthy entry; when it fails as busy,
rate-limited, slow or refused before any SQL was sent, the whole question
starts again on the next one, at most --max-attempts entries per question.
In chain mode each model call has --call-timeout and --chain-retries retries
(default 0: the next entry is the retry), and a provider that refuses a
request no retry can fix (HTTP 413, 401/403, 400/404, a used-up quota) is
left at once. A failed entry is skipped for a while: 1h for a used-up quota
or refused key (every entry of that profile), 1h for an unknown model, 10m
for a request too large or refused, else --provider-cooldown.
--question-timeout covers the whole chain. --fallback-replay stays the last
resort.

With one profile, a busy provider is retried 4 times with backoff, and calls
have no time limit unless --call-timeout is given.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts.CallTimeoutSet = cmd.Flags().Changed("call-timeout")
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
	f.DurationVar(&opts.QuestionTimeout, "question-timeout", DefaultQuestionTimeout, "Hard deadline for one question (routing, agent, repair and execution), over all providers")
	f.StringVar(&opts.Profiles, "profiles", "", "Ordered provider chain, comma-separated entries name or name@model (instead of --profile)")
	f.DurationVar(&opts.ProviderCooldown, "provider-cooldown", server.DefaultProviderCooldown, "How long --profiles skips a provider after it was busy, rate-limited or slow")
	f.DurationVar(&opts.CallTimeout, "call-timeout", DefaultCallTimeout, "Time limit of one model call; with --profiles a call past it moves to the next entry (single profile: only when set)")
	f.IntVar(&opts.ChainRetries, "chain-retries", 0, "Retries of a busy provider in --profiles mode before moving on")
	f.IntVar(&opts.MaxAttempts, "max-attempts", server.DefaultMaxAttempts, "Most --profiles entries tried for one question")
	f.StringVar(&opts.Folder, "folder", "", "Experimental: schema folder made by 'sqllm compile': the agent gets its map and the ls/read/grep/search tools (off when empty)")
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
	chainNames, err := parseProfileList(opts.Profiles)
	if err != nil {
		return err
	}
	if len(chainNames) > 0 && strings.TrimSpace(opts.Profile) != "" {
		return errors.New("--profile and --profiles cannot be used together (put the profile first in --profiles)")
	}
	if opts.ProviderCooldown < 0 {
		return errors.New("--provider-cooldown cannot be negative")
	}
	if opts.CallTimeout < 0 || opts.ChainRetries < 0 || opts.MaxAttempts < 0 {
		return errors.New("--call-timeout, --chain-retries and --max-attempts cannot be negative")
	}
	policy := serveCallPolicy(opts, len(chainNames) > 0)
	var fallback *server.Replay
	if strings.TrimSpace(opts.FallbackReplay) != "" {
		if fallback, err = server.LoadReplay(opts.FallbackReplay); err != nil {
			return err
		}
	}
	links, err := loadServeLinks(opts.Profile, chainNames)
	if err != nil {
		return err
	}
	if strings.TrimSpace(opts.Privacy) != "" {
		for _, l := range links {
			if l.rt.Privacy, err = db.ParsePrivacy(opts.Privacy); err != nil {
				return err
			}
		}
	}
	if err := checkServeLinks(links, opts.DailyBudgetUSD); err != nil {
		return err
	}
	rt := links[0].rt

	log := logger.NewServer()
	// The pipeline logs questions and SQL at Info; the server logs one line
	// per question instead, so the pipeline only reports warnings.
	pipeLog := logger.NewServerWarnings()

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
	if dir := strings.TrimSpace(opts.Folder); dir != "" {
		// Fail at start, not per question: a missing folder, or one compiled
		// under a looser privacy mode than any provider's, is refused.
		for _, l := range links {
			f, err := openAgentFolder(dir, l.rt.Privacy)
			if err != nil {
				return err
			}
			f.Close()
		}
		budget.Folder = dir
	}
	httpClient := &http.Client{Timeout: 120 * time.Second}
	askers := make([]*pipelineAsker, len(links))
	for i, l := range links {
		askers[i] = &pipelineAsker{
			name:    l.name,
			rt:      l.rt,
			store:   store,
			budget:  budget,
			log:     pipeLog,
			clients: liveClients(httpClient, pipeLog),
			timeout: opts.QuestionTimeout,
			policy:  policy,
		}
	}
	var asker server.Asker = askers[0]
	if len(chainNames) > 0 {
		chainLinks := make([]server.ChainLink, len(links))
		for i, l := range links {
			chainLinks[i] = server.ChainLink{Name: l.name, Model: l.rt.Models.SQL, Label: providerLabel(l.rt), Asker: askers[i]}
		}
		if asker, err = server.NewChain(server.ChainConfig{
			Links: chainLinks, Timeout: opts.QuestionTimeout, Cooldown: opts.ProviderCooldown, MaxAttempts: opts.MaxAttempts,
		}); err != nil {
			return err
		}
	}
	info := staticInfo{server.Info{
		Database:  databaseName(rt.DatabaseURL),
		Tables:    len(tables),
		Model:     rt.Models.SQL,
		Privacy:   rt.Privacy,
		Providers: providerInfos(links),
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
		"fallback_replay", opts.FallbackReplay, "question_timeout", opts.QuestionTimeout, "profiles", linkNames(links),
		"call_policy", describePolicy(policy), "folder", budget.Folder)
}

// serveCallPolicy is the call policy of served questions: in chain mode
// --chain-retries and --call-timeout; with one profile the default retries,
// and --call-timeout only when it was given (nil: the llm defaults).
func serveCallPolicy(opts serveOptions, chain bool) *llm.CallPolicy {
	if chain {
		return &llm.CallPolicy{Retries: opts.ChainRetries, CallTimeout: opts.CallTimeout}
	}
	if opts.CallTimeoutSet && opts.CallTimeout > 0 {
		return &llm.CallPolicy{Retries: llm.DefaultRetries, CallTimeout: opts.CallTimeout}
	}
	return nil
}

func describePolicy(p *llm.CallPolicy) string {
	if p == nil {
		return "default"
	}
	return fmt.Sprintf("retries=%d call_timeout=%s", p.Retries, p.CallTimeout)
}

// serveLink is one resolved entry of the served provider chain.
type serveLink struct {
	name string
	rt   *runtimecfg.Runtime
}

// profileEntry is one --profiles entry: a profile name and, from
// "name@model", the model that replaces the profile's chat model.
type profileEntry struct {
	name, model string
}

func (e profileEntry) String() string {
	if e.model == "" {
		return e.name
	}
	return e.name + "@" + e.model
}

// parseProfileList splits --profiles: comma-separated entries, trimmed, no
// blanks, no repeats. An entry is a profile name or name@model, split at the
// first @ (model ids may hold ':', '/' and '@'). One profile may appear many
// times with different models.
func parseProfileList(s string) ([]profileEntry, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []profileEntry
	seen := map[profileEntry]bool{}
	for _, raw := range strings.Split(s, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		e := profileEntry{name: raw}
		if name, model, ok := strings.Cut(raw, "@"); ok {
			e = profileEntry{name: strings.TrimSpace(name), model: strings.TrimSpace(model)}
			if e.name == "" || e.model == "" {
				return nil, fmt.Errorf("--profiles entry %q: write name@model, with both parts", raw)
			}
		}
		if seen[e] {
			return nil, fmt.Errorf("--profiles names %q twice", e)
		}
		seen[e] = true
		out = append(out, e)
	}
	if len(out) == 0 {
		return nil, errors.New("--profiles names no profile")
	}
	return out, nil
}

// loadServeLinks loads and resolves the chain's profiles; with no chain, the
// --profile one or the active one. A name@model entry gets its profile's
// runtime with that model (and the profile's wildcard price for it).
func loadServeLinks(profile string, chain []profileEntry) ([]serveLink, error) {
	load := func(name string) (serveLink, error) {
		var p *config.Profile
		var err error
		if name != "" {
			p, err = config.LoadProfile(name)
		} else {
			p, err = config.LoadActiveProfile()
		}
		if err != nil {
			return serveLink{}, err
		}
		rt, err := runtimecfg.ResolveRuntime(p)
		if err != nil {
			return serveLink{}, fmt.Errorf("failed to resolve runtime from profile: %w", err)
		}
		if strings.TrimSpace(p.Name) != "" {
			name = strings.TrimSpace(p.Name)
		}
		return serveLink{name: name, rt: rt}, nil
	}
	if len(chain) == 0 {
		l, err := load(strings.TrimSpace(profile))
		if err != nil {
			return nil, err
		}
		return []serveLink{l}, nil
	}
	links := make([]serveLink, 0, len(chain))
	loaded := map[string]serveLink{}
	for _, e := range chain {
		l, ok := loaded[e.name]
		if !ok {
			var err error
			if l, err = load(e.name); err != nil {
				return nil, err
			}
			loaded[e.name] = l
		}
		if e.model != "" {
			l = serveLink{name: l.name, rt: l.rt.WithChatModel(e.model)}
		}
		links = append(links, l)
	}
	return links, nil
}

// checkServeLinks refuses a chain whose profiles do not share one metadata
// store (same database, same embedding model and endpoint), whose pricing
// blocks disagree on a model, or with a model that has no price under a
// daily cap. A pricing block with zero prices counts as a known price.
func checkServeLinks(links []serveLink, dailyBudgetUSD float64) error {
	first := links[0]
	prices := map[string]llm.Price{}
	priceFrom := map[string]string{}
	for _, l := range links {
		if l != first {
			switch {
			case strings.TrimSpace(l.rt.DatabaseURL) != strings.TrimSpace(first.rt.DatabaseURL):
				return fmt.Errorf("profiles %q and %q use different databases; every profile in --profiles must have the same database_url", first.name, l.name)
			case l.rt.Models.Embedding != first.rt.Models.Embedding:
				return fmt.Errorf("profiles %q and %q use different embedding models (%q, %q); every profile in --profiles shares one metadata store, so the embedding model must match", first.name, l.name, first.rt.Models.Embedding, l.rt.Models.Embedding)
			case strings.TrimRight(l.rt.EmbeddingBaseURL, "/") != strings.TrimRight(first.rt.EmbeddingBaseURL, "/"):
				return fmt.Errorf("profiles %q and %q use different embedding endpoints; every profile in --profiles shares one metadata store, so embedding.base_url must match", first.name, l.name)
			}
		}
		for model, p := range l.rt.Pricing {
			if old, ok := prices[model]; ok && old != p {
				return fmt.Errorf("profiles %q and %q price model %q differently; prices are kept per model id, so make them agree", priceFrom[model], l.name, model)
			}
			prices[model], priceFrom[model] = p, l.name
		}
		// An unpriced model counts as $0, so the daily cap would never hold.
		if dailyBudgetUSD > 0 && !llm.PriceKnown(l.rt.Models.SQL) {
			return fmt.Errorf("profile %q: model %q has no known price, so --daily-budget-usd cannot be enforced: add it to the profile's pricing block (zero prices for a free model)", l.name, l.rt.Models.SQL)
		}
	}
	return nil
}

func linkNames(links []serveLink) string {
	names := make([]string, len(links))
	for i, l := range links {
		names[i] = l.name + "@" + l.rt.Models.SQL
	}
	return strings.Join(names, ",")
}

// providerInfos describes the links for /api/info.
func providerInfos(links []serveLink) []server.ProviderInfo {
	out := make([]server.ProviderInfo, len(links))
	for i, l := range links {
		in, outP, ok := llm.PriceFor(l.rt.Models.SQL)
		out[i] = server.ProviderInfo{
			Name: l.name, Model: l.rt.Models.SQL, Label: providerLabel(l.rt),
			Free: ok && in == 0 && outP == 0,
		}
	}
	return out
}

// knownProviders maps a piece of an endpoint's host to a short label.
var knownProviders = []struct{ part, label string }{
	{"groq", "Groq"},
	{"nvidia", "NVIDIA"},
	{"openrouter", "OpenRouter"},
	{"generativelanguage.googleapis", "Gemini"},
	{"gemini", "Gemini"},
	{"anyapi", "AnyAPI"},
	{"xkiro", "xKiro"},
	{"anthropic", "Anthropic"},
	{"openai.com", "OpenAI"},
}

// providerLabel is a short provider name for people, taken from the chat
// endpoint's host: "Groq" for api.groq.com, "Local" for localhost, else the
// host's main name.
func providerLabel(rt *runtimecfg.Runtime) string {
	if rt.Provider == "anthropic" {
		return "Anthropic"
	}
	u, err := url.Parse(strings.TrimSpace(rt.OpenAIBaseURL))
	if err != nil || u.Hostname() == "" {
		return "the model provider"
	}
	host := strings.ToLower(u.Hostname())
	for _, k := range knownProviders {
		if strings.Contains(host, k.part) {
			return k.label
		}
	}
	if host == "localhost" || host == "::1" || strings.HasPrefix(host, "127.") {
		return "Local"
	}
	parts := strings.Split(host, ".")
	name := parts[0]
	if len(parts) >= 2 {
		name = parts[len(parts)-2]
	}
	if name == "" {
		return host
	}
	return strings.ToUpper(name[:1]) + name[1:]
}

// runServeReplay serves a replay file: no profile, database, model or spend
// ledger; the other guards stay on.
func runServeReplay(ctx context.Context, opts serveOptions) error {
	replay, err := server.LoadReplay(opts.Replay)
	if err != nil {
		return err
	}
	log := logger.NewServer()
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

// listCost prices the question's tokens at its model's paid list price, or
// nil when the profile gives none.
func listCost(rt *runtimecfg.Runtime) *float64 {
	price, ok := rt.ListPricing[strings.TrimSpace(rt.Models.SQL)]
	if !ok || rt.Meter == nil {
		return nil
	}
	cost := price.Cost(rt.Meter.Usage())
	return &cost
}

// pipelineAsker adapts RunAskPipeline (agent mode, profiles rendered,
// execution on the read-only connection) to server.Asker. Each question gets
// its own llm.Meter, so the costs of concurrent questions never mix.
type pipelineAsker struct {
	// name is the profile name, sent as done.provider.
	name    string
	rt      *runtimecfg.Runtime
	store   db.Store
	budget  AgentBudget
	log     *slog.Logger
	clients func(*runtimecfg.Runtime) (askClients, error)
	// timeout is the hard deadline of one question (0: none).
	timeout time.Duration
	// policy, when set, is the retries and per-call time limit of the
	// question's model calls, passed in its context (nil: llm defaults).
	policy *llm.CallPolicy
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
	if a.policy != nil {
		qctx = llm.WithCallPolicy(qctx, *a.policy)
	}

	doneSent := false
	sendDone := func() {
		if doneSent {
			return
		}
		cost, usage := runCost(AskPipelineInput{Runtime: &rt}, rt.Models.SQL, Generation{})
		emit(server.Event{Type: server.EventDone, Data: server.DoneData{
			CostUSD: cost, InputTokens: usage.TotalInput(), OutputTokens: usage.OutputTokens,
			CachedInputTokens: usage.CacheReadTokens, ListCostUSD: listCost(&rt),
			LatencyMs: time.Since(start).Milliseconds(), Provider: a.name, Model: rt.Models.SQL,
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
			if d, ok := se.Data.(server.DoneData); ok {
				d.Provider, d.Model, d.ListCostUSD = a.name, rt.Models.SQL, listCost(&rt)
				se.Data = d
				doneSent = true
			}
			emit(se)
		},
	})
	sendDone()
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err() // the client is gone
	}
	// A deadline of ctx (a provider chain's share of the time) is handled
	// below like the question's own deadline: qctx carries it too.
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

// QuotaMessage is the busy error of a provider whose quota is used up.
const QuotaMessage = "The model provider's free quota is used up for now. Try again later, or pick a recorded example."

// classifyAskError maps a pipeline error to an error kind with a message
// that is safe to show.
func classifyAskError(err error) error {
	var u *llm.UnavailableError
	if errors.As(err, &u) {
		switch u.Reason {
		case llm.UnavailableQuota:
			return server.NewError(server.KindBusy, QuotaMessage, err)
		case llm.UnavailableTooLarge:
			return server.NewError(server.KindProvider, "The question needs a larger request than the model provider accepts right now. Try a simpler question.", err)
		}
		return server.NewError(server.KindProvider, "The model provider refused the request. Please try again later.", err)
	}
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
			CachedInputTokens: v.CachedInputTokens,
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
