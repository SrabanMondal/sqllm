package cli

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/bench"
	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/folder"
	"github.com/SrabanMondal/text2sql/internal/llm"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
	"github.com/lmittmann/tint"
	"github.com/spf13/cobra"
)

// Result statuses. Only correct and incorrect count toward accuracy:
// "errored" means the LLM provider failed (rate limit, network), and
// "gold_error" means the reference SQL itself could not be run.
const (
	birdCorrect   = "correct"
	birdIncorrect = "incorrect"
	birdErrored   = "errored"
	birdGoldError = "gold_error"
)

type birdCaseResult struct {
	QuestionID int    `json:"question_id"`
	DBID       string `json:"db_id"`
	Difficulty string `json:"difficulty"`
	Mode       string `json:"mode"`
	Evidence   bool   `json:"evidence"`
	Model      string `json:"model"`
	// Variant lists the non-default settings the mode ran with (see
	// birdEvalOptions.variant); empty for default settings.
	Variant          string   `json:"variant,omitempty"`
	Status           string   `json:"status"`
	PredSQL          string   `json:"pred_sql,omitempty"`
	GoldSQL          string   `json:"gold_sql"`
	Error            string   `json:"error,omitempty"`
	LatencyMs        int64    `json:"latency_ms"`
	Iterations       int      `json:"iterations"`
	ToolCalls        []string `json:"tool_calls,omitempty"`
	RetrievedTables  []string `json:"retrieved_tables,omitempty"`
	ContextTokens    int      `json:"context_tokens,omitempty"` // estimated schema-context tokens (routed, full_schema)
	LLMRequests      int64    `json:"llm_requests"`
	PromptTokens     int64    `json:"prompt_tokens"`
	CompletionTokens int64    `json:"completion_tokens"`
	CostUSD          float64  `json:"cost_usd"`
	Batched          bool     `json:"batched,omitempty"`
	Checks           []string `json:"checks,omitempty"` // agent result checks that fired, then "changed"/"unchanged"
	// Table finding (spider2-snow): the gold tables of the task's own
	// database, the tables the predicted SQL reads, recall and precision of
	// those, and the share of gold tables the routed start context held.
	GoldTables     []string `json:"gold_tables,omitempty"`
	PredTables     []string `json:"pred_tables,omitempty"`
	TableRecall    *float64 `json:"table_recall,omitempty"`
	TablePrecision *float64 `json:"table_precision,omitempty"`
	ContextRecall  *float64 `json:"context_recall,omitempty"`
	FinishedAt     string   `json:"finished_at"`
}

func (r birdCaseResult) key() string {
	k := fmt.Sprintf("%s|%d|%t|%s", canonicalModeName(r.Mode), r.QuestionID, r.Evidence, r.Model)
	if r.Variant != "" {
		k += "|" + r.Variant
	}
	return k
}

// variant names the settings that change a mode's answers, so results run
// with different settings in one --out file never stand in for each other
// on resume or in the summary. Default values are left out, so the keys of
// default runs (and of files written before variants existed) are unchanged.
func (o birdEvalOptions) variant(mode AskPipelineMode) string {
	var parts []string
	if o.Dataset != "" && o.Dataset != "bird" {
		// Other datasets reuse BIRD's integer ids (local002 → 2): the dataset
		// keeps their keys apart from BIRD questions with the same number.
		parts = append(parts, "dataset="+o.Dataset)
	}
	switch mode {
	case AskModeRouted, AskModeFullSchema, AskModeAgent:
		if !o.Profiles {
			parts = append(parts, "profiles=off")
		}
		if p := strings.TrimSpace(o.Privacy); p != "" && p != db.PrivacySamples {
			parts = append(parts, "privacy="+p)
		}
	}
	if (mode == AskModeRouted || mode == AskModeAgent) && o.ContextBudget > 0 && o.ContextBudget != DefaultContextBudget {
		parts = append(parts, fmt.Sprintf("context=%d", o.ContextBudget))
	}
	if mode == AskModeAgent {
		if o.Agent.MaxTurns > 0 && o.Agent.MaxTurns != DefaultAgentMaxTurns {
			parts = append(parts, fmt.Sprintf("turns=%d", o.Agent.MaxTurns))
		}
		if o.Agent.MaxCostUSD > 0 && o.Agent.MaxCostUSD != DefaultAgentMaxCostUSD {
			parts = append(parts, fmt.Sprintf("usd=%g", o.Agent.MaxCostUSD))
		}
		if o.Agent.MaxWall > 0 && o.Agent.MaxWall != DefaultAgentMaxWall {
			parts = append(parts, "wall="+o.Agent.MaxWall.String())
		}
		if o.Agent.NoResultChecks {
			parts = append(parts, "checks=off")
		}
		if o.Folder && o.Agent.FolderFirst {
			parts = append(parts, "folder=first")
		} else if o.Folder {
			parts = append(parts, "folder=on")
		}
		if o.Agent.SQLGuide {
			parts = append(parts, "guide=on")
		}
	}
	return strings.Join(parts, ",")
}

// caseKey is the resume key of one question under one mode in this run.
func (o birdEvalOptions) caseKey(mode AskPipelineMode, qid int, model string) string {
	return birdCaseResult{Mode: string(mode), QuestionID: qid, Evidence: o.Evidence, Model: model, Variant: o.variant(mode)}.key()
}

type birdEvalOptions struct {
	QuestionsPath string
	DBRoot        string
	DescRoot      string
	WorkDir       string
	OutPath       string
	LogPath       string
	Sample        int
	Seed          int64
	Evidence      bool
	Modes         []AskPipelineMode
	MaxPerHour    int
	QueryTimeout  time.Duration
	IDs           []int
	Profile       string
	Redo          bool
	Batch         bool
	BudgetUSD     float64
	LedgerPath    string
	Profiles      bool
	ContextBudget int
	Privacy       string // column profile privacy mode
	Agent         AgentBudget
	// Folder gives agent mode each database's schema folder, compiled next
	// to its store (birdFolderPath) without the LLM pass when missing or stale.
	Folder bool
	// Dataset is "bird" (default) or "spider2-lite" (its SQLite tasks, scored
	// with the official Spider 2.0 rules). Spider2Root is the spider2-lite
	// folder of the Spider2 repository; --db-root then holds <db>/<db>.sqlite.
	Dataset     string
	Spider2Root string
	// spider2-snow only. PrepareOnly builds samples, stores and folders (no
	// LLM), prints a summary per database and stops before the eval.
	// FolderLLM runs the folder LLM pass (purposes and grouping, batch) for
	// each database before the eval, within --budget-usd, then re-embeds the
	// tables with their purposes.
	PrepareOnly bool
	FolderLLM   bool
}

// dataset builds the benchmark adapter the options name.
func (o birdEvalOptions) dataset() (bench.Dataset, error) {
	switch o.Dataset {
	case "", "bird":
		if strings.TrimSpace(o.QuestionsPath) == "" {
			return nil, fmt.Errorf("--questions is required for BIRD")
		}
		return bench.BIRD{QuestionsPath: o.QuestionsPath, DBRoot: o.DBRoot, DescRoot: o.DescRoot}, nil
	case "spider2-lite":
		if strings.TrimSpace(o.Spider2Root) == "" {
			return nil, fmt.Errorf("--spider2-root is required for spider2-lite")
		}
		return bench.Spider2Lite{Root: o.Spider2Root, DBRoot: o.DBRoot}, nil
	case "spider2-snow":
		if strings.TrimSpace(o.Spider2Root) == "" {
			return nil, fmt.Errorf("--spider2-root (the spider2-snow folder) is required for spider2-snow")
		}
		gold := filepath.Join(o.Spider2Root, "..", "methods", "gold-tables", "spider2-snow-gold-tables.jsonl")
		return bench.Spider2Snow{Root: o.Spider2Root, GoldTablesPath: gold, DBRoot: o.DBRoot}, nil
	}
	return nil, fmt.Errorf("unknown --dataset %q (bird, spider2-lite, spider2-snow)", o.Dataset)
}

// caseLabel is how a question is shown in progress lines and the ledger.
func caseLabel(ds bench.Dataset, q bench.Question) string {
	switch ds.(type) {
	case bench.Spider2Lite:
		return bench.Spider2InstanceID(q.ID)
	case bench.Spider2Snow:
		return bench.SnowInstanceID(q.ID)
	}
	return "q" + q.ID
}

// tableScores is recall and precision of pred against gold (both lower-cased).
func tableScores(gold, pred []string) (recall, precision float64) {
	g := map[string]bool{}
	for _, t := range gold {
		g[t] = true
	}
	hit := 0
	for _, t := range pred {
		if g[t] {
			hit++
		}
	}
	if len(gold) > 0 {
		recall = float64(hit) / float64(len(gold))
	}
	if len(pred) > 0 {
		precision = float64(hit) / float64(len(pred))
	}
	return recall, precision
}

func lowerAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = strings.ToLower(s)
	}
	return out
}

func newBirdEvalCommand() *cobra.Command {
	var opts birdEvalOptions
	var modes string
	var resultChecks bool

	cmd := &cobra.Command{
		Use:   "bird-eval",
		Short: "Evaluate on BIRD Mini-Dev (SQLite) with a fixed stratified sample",
		Long: `Runs the ask pipeline on BIRD Mini-Dev questions against the real BIRD SQLite
databases (opened read-only) and scores with BIRD's execution accuracy: the set
of result rows must match the gold query's.

Results are appended to a JSONL file one case at a time, so an interrupted run
resumes where it stopped. Provider failures are recorded as "errored" and are
excluded from accuracy instead of being counted as wrong answers.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			for _, m := range strings.Split(modes, ",") {
				if strings.TrimSpace(m) == "" {
					continue
				}
				mode, err := ParseAskPipelineMode(m)
				if err != nil {
					return err
				}
				opts.Modes = append(opts.Modes, mode)
			}
			if len(opts.Modes) == 0 {
				return fmt.Errorf("no modes given")
			}
			opts.Agent.NoResultChecks = !resultChecks
			if opts.Agent.FolderFirst {
				opts.Folder = true // folder-first implies the folder
			}
			return runBirdEval(opts)
		},
	}

	home, _ := os.UserHomeDir()
	cmd.Flags().StringVar(&opts.QuestionsPath, "questions", "", "Path to mini_dev_sqlite.jsonl (required for BIRD)")
	cmd.Flags().StringVar(&opts.DBRoot, "db-root", "", "Path to BIRD dev_databases folder (required)")
	cmd.Flags().StringVar(&opts.WorkDir, "work-dir", filepath.Join(home, ".sqllm", "eval", "bird"), "Folder for cached per-database metadata stores")
	cmd.Flags().StringVar(&opts.OutPath, "out", "bird-results.jsonl", "JSONL file results are appended to (also used to resume)")
	cmd.Flags().StringVar(&opts.LogPath, "log", "", "Write the detailed pipeline log to this file instead of the terminal")
	cmd.Flags().IntVar(&opts.Sample, "sample", 60, "Number of questions, stratified by database (0 = all)")
	cmd.Flags().Int64Var(&opts.Seed, "seed", 42, "Random seed for the sample")
	cmd.Flags().BoolVar(&opts.Evidence, "evidence", true, "Append BIRD's evidence (business definitions) to each question")
	cmd.Flags().StringVar(&modes, "modes", string(AskModeAgent),
		"Comma-separated modes: "+strings.Join(AskModeNames(), ", ")+" (old names full_agent, single_shot, no_agent still accepted)")
	cmd.Flags().IntVar(&opts.MaxPerHour, "max-per-hour", 0, "Pace chat requests to at most this many per hour (0 = no pacing)")
	cmd.Flags().DurationVar(&opts.QueryTimeout, "query-timeout", 60*time.Second, "Timeout for running each gold or predicted query")
	cmd.Flags().IntSliceVar(&opts.IDs, "ids", nil, "Only these question_ids (overrides --sample)")
	cmd.Flags().StringVar(&opts.Profile, "profile", "", "Profile to use instead of the active one")
	cmd.Flags().StringVar(&opts.DescRoot, "desc-root", "", "Folder with BIRD's database_description CSVs (default: --db-root); set it to the original BIRD folder when --db-root is a padded benchmark level")
	cmd.Flags().BoolVar(&opts.Redo, "redo", false, "Run selected cases again even if already in --out (the newest result wins in the summary)")
	cmd.Flags().BoolVar(&opts.Batch, "batch", true, "Send full_schema questions as one Message Batch (half price) when the provider supports it")
	cmd.Flags().Float64Var(&opts.BudgetUSD, "budget-usd", 5, "Stop before total spend in the ledger passes this many dollars (0 = no limit)")
	cmd.Flags().StringVar(&opts.LedgerPath, "ledger", "", "Spend ledger shared by all runs (default: spend-ledger.jsonl next to --out)")
	cmd.Flags().BoolVar(&opts.Profiles, "profiles", true, "Show column profiles (values, ranges, NULL shares) in the schema context of routed and full_schema")
	cmd.Flags().IntVar(&opts.ContextBudget, "context-budget", DefaultContextBudget, "Schema-context budget in estimated tokens for routed mode: the whole schema when it fits, else the most relevant tables")
	cmd.Flags().StringVar(&opts.Privacy, "privacy", "samples", "Column profile privacy mode: samples, shape, schema or samples-unmasked (public data only)")
	cmd.Flags().IntVar(&opts.Agent.MaxTurns, "agent-max-turns", DefaultAgentMaxTurns, "agent mode: most model turns per question")
	cmd.Flags().Float64Var(&opts.Agent.MaxCostUSD, "agent-budget-usd", DefaultAgentMaxCostUSD, "agent mode: cost budget per question in USD (the model is told to submit at 80%)")
	cmd.Flags().DurationVar(&opts.Agent.MaxWall, "agent-timeout", DefaultAgentMaxWall, "agent mode: wall-time budget per question")
	cmd.Flags().BoolVar(&resultChecks, "result-checks", true, "agent mode: check submit_sql results (empty, NULL group, all-NULL column) and ask the model to re-check, at most 2 rounds")
	cmd.Flags().BoolVar(&opts.Folder, "folder", false, "agent mode, experimental: add the schema folder (map in context, ls/read/grep/search tools); each database's folder sits next to its store as <db>-<hash>.folder and is compiled without the LLM pass ($0) when missing or stale")
	cmd.Flags().BoolVar(&opts.Agent.FolderFirst, "folder-first", false, "agent mode, experiment: start from the folder map alone, with no routed tables in the first message (implies --folder)")
	cmd.Flags().BoolVar(&opts.Agent.SQLGuide, "sql-guide", false, "agent mode, experiment: add a short SQL crash course (NULLs, joins, ties, SQLite traps, checking) to the system prompt")
	cmd.Flags().StringVar(&opts.Dataset, "dataset", "bird", "Benchmark: bird (BIRD Mini-Dev, --questions) or spider2-lite (its 135 SQLite tasks, --spider2-root; --db-root holds <db>/<db>.sqlite; scored with the official Spider 2.0 rules)")
	cmd.Flags().StringVar(&opts.Spider2Root, "spider2-root", "", "spider2-lite folder of the Spider2 repository (spider2-lite.jsonl, evaluation_suite/gold, resource/documents)")
	cmd.Flags().BoolVar(&opts.PrepareOnly, "prepare-only", false, "spider2-snow: build the sample copies, stores (schema, profiles, embeddings) and schema folders (no LLM), print a summary per database, and stop before the eval")
	cmd.Flags().BoolVar(&opts.FolderLLM, "folder-llm", false, "spider2-snow, paid: before the eval, run the folder LLM pass (table purposes, then area grouping; batch) for each database within --budget-usd, record it in the spend ledger, and re-embed the tables with their purposes")
	_ = cmd.MarkFlagRequired("db-root")
	return cmd
}

func runBirdEval(opts birdEvalOptions) error {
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
		return fmt.Errorf("failed to resolve runtime from active profile: %w", err)
	}

	log, closeLog, err := birdLogger(opts.LogPath)
	if err != nil {
		return err
	}
	defer closeLog()

	llm.SetMaxRequestsPerHour(opts.MaxPerHour)

	ds, err := opts.dataset()
	if err != nil {
		return err
	}
	spider2, isSpider2 := ds.(bench.Spider2Lite)
	snow, isSnow := ds.(bench.Spider2Snow)
	questions, err := selectBirdQuestions(ds, opts)
	if err != nil {
		return err
	}
	if isSnow {
		// Local sample copies of the Snowflake databases, built once from
		// the metadata ($0).
		built := map[string]bool{}
		for _, q := range questions {
			if built[q.DBID] {
				continue
			}
			built[q.DBID] = true
			n, err := snow.BuildSnowSample(q.DBID)
			if err != nil {
				return err
			}
			if n >= 0 {
				fmt.Printf("Built sample copy of %s: %d tables\n", q.DBID, n)
			}
		}
	}

	if (opts.PrepareOnly || opts.FolderLLM) && !isSnow {
		return fmt.Errorf("--prepare-only and --folder-llm work with --dataset spider2-snow only")
	}

	done, err := readBirdResults(opts.OutPath)
	if err != nil {
		return err
	}
	doneKeys := map[string]bool{}
	if !opts.Redo {
		for _, r := range done {
			doneKeys[r.key()] = true
		}
	}

	httpClient := &http.Client{Timeout: 180 * time.Second}
	askClient, err := llm.NewClient(rt.ClientConfig(rt.Models.SQL, llm.AskSystemPrompt, httpClient, log))
	if err != nil {
		return err
	}
	plainClient, err := llm.NewClient(rt.ClientConfig(rt.Models.SQL, llm.PlainSQLSystemPrompt, httpClient, log))
	if err != nil {
		return err
	}
	repairClient, err := llm.NewClient(rt.ClientConfig(rt.Models.SQL, llm.RepairSystemPrompt, httpClient, log))
	if err != nil {
		return err
	}

	ledgerPath := opts.LedgerPath
	if ledgerPath == "" {
		ledgerPath = filepath.Join(filepath.Dir(opts.OutPath), "spend-ledger.jsonl")
	}
	spentBefore, err := ledgerTotal(ledgerPath)
	if err != nil {
		return err
	}
	guard := budgetGuard{budget: opts.BudgetUSD, atStart: spentBefore, sessionUSD: llm.CostUSD}
	runName := filepath.Base(opts.OutPath)

	if opts.PrepareOnly || opts.FolderLLM {
		prep := &benchPrepare{ds: ds, dbIDs: questionDBs(questions), workDir: opts.WorkDir, privacy: opts.Privacy,
			embedder: askClient, embeddingModel: rt.Models.Embedding, log: log, w: os.Stdout,
			ledgerPath: ledgerPath, runName: runName, guard: guard, sessionCost: llm.CostUSD}
		if opts.FolderLLM {
			model := rt.Models.Intent
			if model == "" {
				model = rt.Models.SQL
			}
			prep.describer, prep.batch, err = newFolderDescriber(rt.ClientConfig(model, folder.DescribeSystemPrompt, httpClient, log), model, log)
			if err != nil {
				return err
			}
			prep.model = model
		}
		if err := prep.run(); err != nil {
			return err
		}
		if opts.PrepareOnly {
			return nil
		}
	}

	out, err := os.OpenFile(opts.OutPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("open results file: %w", err)
	}
	defer out.Close()

	total := len(questions) * len(opts.Modes)
	fmt.Printf("BIRD eval: %d questions x %d modes = %d cases (model %s, evidence=%t, already done %d)\n",
		len(questions), len(opts.Modes), total, rt.Models.SQL, opts.Evidence, countDone(questions, opts, rt.Models.SQL, doneKeys))
	if opts.BudgetUSD > 0 {
		fmt.Printf("Budget: $%.3f of $%.2f already spent (ledger %s)\n", guard.spent(), opts.BudgetUSD, ledgerPath)
		if !guard.allow(0.01) {
			return fmt.Errorf("budget reached: $%.3f of $%.2f spent; raise --budget-usd to continue", guard.spent(), opts.BudgetUSD)
		}
	}

	// Batch path: every pending full_schema question goes out as one Message
	// Batch before the per-question loop; the loop then repairs and scores.
	batchResults := map[int]llm.BatchResult{}
	batchCtxTokens := map[int]int{}
	useBatch := false
	if gen, ok := llm.AsBatchGenerator(plainClient); ok && opts.Batch && containsMode(opts.Modes, AskModeFullSchema) {
		prompts := map[int]string{}
		pendingByDB := map[string][]bench.Question{}
		for _, q := range questions {
			if !doneKeys[opts.caseKey(AskModeFullSchema, birdQID(q), rt.Models.SQL)] {
				pendingByDB[q.DBID] = append(pendingByDB[q.DBID], q)
			}
		}
		for dbID, qs := range pendingByDB {
			store, cleanup, err := prepareBirdStore(ds, dbID, opts.WorkDir, askClient, rt.Models.Embedding, opts.Privacy, log)
			if err != nil {
				return err
			}
			for _, q := range qs {
				p, _, ctxTok, err := buildFullSchemaPrompt(birdPrompt(q, opts.Evidence), store, opts.Profiles, "sqlite")
				if err != nil {
					cleanup()
					return err
				}
				prompts[birdQID(q)] = p
				batchCtxTokens[birdQID(q)] = ctxTok
			}
			cleanup()
		}
		if len(prompts) > 0 {
			before := llm.CostUSD()
			res, err := runFullSchemaBatch(gen, rt.Models.SQL, opts.OutPath, opts.Evidence, prompts, guard, log)
			if err != nil {
				return err
			}
			batchResults = res
			useBatch = true
			if err := appendLedger(ledgerPath, spendEntry{Run: runName, Kind: "batch", Model: rt.Models.SQL, CostUSD: llm.CostUSD() - before,
				Note: fmt.Sprintf("full_schema batch, %d questions", len(prompts))}); err != nil {
				return err
			}
		}
	}

	byDB := map[string][]bench.Question{}
	var dbOrder []string
	for _, q := range questions {
		if _, ok := byDB[q.DBID]; !ok {
			dbOrder = append(dbOrder, q.DBID)
		}
		byDB[q.DBID] = append(byDB[q.DBID], q)
	}

	caseNo := 0
	for _, dbID := range dbOrder {
		pending := false
		for _, q := range byDB[dbID] {
			for _, m := range opts.Modes {
				if !doneKeys[opts.caseKey(m, birdQID(q), rt.Models.SQL)] {
					pending = true
				}
			}
		}
		if !pending {
			caseNo += len(byDB[dbID]) * len(opts.Modes)
			continue
		}

		store, cleanup, err := prepareBirdStore(ds, dbID, opts.WorkDir, askClient, rt.Models.Embedding, opts.Privacy, log)
		if err != nil {
			return err
		}

		sqlitePath, err := ds.DatabasePath(dbID)
		if err != nil {
			cleanup()
			return err
		}
		dbURL := readOnlySQLiteURL(sqlitePath)
		target, err := sql.Open("sqlite3", dbURL)
		if err != nil {
			cleanup()
			return err
		}

		dbRuntime := *rt
		dbRuntime.DatabaseURL = dbURL

		agentOpts := opts.Agent
		if opts.Folder && containsMode(opts.Modes, AskModeAgent) {
			metaPath := benchStorePath(opts.WorkDir, dbID, sqlitePath)
			var dir string
			if isSnow {
				// Spider 2.0-Snow has almost no foreign keys: auto area mode
				// (LLM grouping once --folder-llm has run).
				dir, _, err = compileBenchFolder(store, metaPath, folder.Options{Database: dbID, Privacy: opts.Privacy, Areas: folder.AreasAuto}, log)
			} else {
				dir, err = prepareBirdFolder(store, metaPath, dbID, opts.Privacy, log)
			}
			if err != nil {
				_ = target.Close()
				cleanup()
				return err
			}
			agentOpts.Folder = dir
		}

		for _, q := range byDB[dbID] {
			var gold map[string]struct{}
			var goldErr error
			goldRun := false
			var spider2Gold bench.Spider2Gold
			var snowGold []string

			for _, mode := range opts.Modes {
				caseNo++
				qid := birdQID(q)
				res := birdCaseResult{
					QuestionID: qid,
					DBID:       q.DBID,
					Difficulty: q.Difficulty,
					Mode:       string(mode),
					Evidence:   opts.Evidence,
					Model:      rt.Models.SQL,
					Variant:    opts.variant(mode),
					GoldSQL:    q.GoldSQL,
				}
				if doneKeys[res.key()] {
					continue
				}

				reserve := 0.005
				if mode == AskModeAgent {
					// an agent question may spend up to its own budget
					reserve = opts.Agent.MaxCostUSD
					if reserve <= 0 {
						reserve = DefaultAgentMaxCostUSD
					}
				}
				if !guard.allow(reserve) {
					_ = target.Close()
					cleanup()
					printBirdSummary(filterBirdResults(mustReadResults(opts.OutPath), questions, opts, rt.Models.SQL))
					return fmt.Errorf("budget reached: $%.3f of $%.2f spent; stopped before case %d (rerun with a higher --budget-usd to resume)", guard.spent(), opts.BudgetUSD, caseNo)
				}

				if !goldRun {
					if isSnow {
						snowGold, _, goldErr = snow.GoldTables(q)
						if goldErr == nil && len(snowGold) == 0 {
							goldErr = fmt.Errorf("every gold table is in another database")
						}
					} else if isSpider2 {
						spider2Gold, goldErr = spider2.Gold(q.ID)
					} else {
						gold, goldErr = bench.RowSet(target, q.GoldSQL, opts.QueryTimeout)
					}
					goldRun = true
				}

				before := llm.RequestCount()
				ptBefore, ctBefore := llm.TokenUsage()
				costBefore := llm.CostUSD()
				trace := &AskPipelineTrace{}
				started := time.Now()

				var result *AskPipelineResult
				var runErr error
				if br, ok := batchResults[qid]; ok && useBatch && mode == AskModeFullSchema {
					// Batched: the SQL is already generated; repair (normal
					// API, rare) and score here.
					res.Batched = true
					res.PromptTokens, res.CompletionTokens = br.InputTokens, br.OutputTokens
					res.LLMRequests = 1
					res.CostUSD = br.CostUSD
					res.Iterations = 1
					res.ContextTokens = batchCtxTokens[qid]
					batchSQL := ""
					if br.Response != nil {
						batchSQL = cleanSQL(br.Response.Content)
					}
					switch {
					case br.Err != nil:
						runErr = br.Err
					case batchSQL == "":
						runErr = fmt.Errorf("LLM returned empty response in full_schema mode")
					default:
						fixed, err := repairSQLIfNeeded(repairClient, target, "sqlite", birdPrompt(q, opts.Evidence), batchSQL, log)
						if err != nil {
							runErr = err
						} else {
							result = &AskPipelineResult{FinalSQL: fixed}
						}
					}
				} else {
					result, runErr = RunAskPipeline(AskPipelineInput{
						Query:        birdPrompt(q, opts.Evidence),
						Runtime:      &dbRuntime,
						Store:        store,
						AskClient:    askClient,
						PlainClient:  plainClient,
						RepairClient: repairClient,
						Trace:        trace,
						Log:          log,
						Mode:         mode,
						// Phase 1: budget-routed context and profiles.
						ContextBudget:  opts.ContextBudget,
						RenderProfiles: opts.Profiles,
						// Phase 2: the agent's value tools obey the same privacy mode.
						Privacy: opts.Privacy,
						Agent:   agentOpts,
					})
					res.ToolCalls, _, _ = summarizeTrace(trace)
					res.Iterations = len(trace.Iterations)
				}
				res.LatencyMs = time.Since(started).Milliseconds()
				res.LLMRequests += llm.RequestCount() - before
				ptAfter, ctAfter := llm.TokenUsage()
				res.PromptTokens += ptAfter - ptBefore
				res.CompletionTokens += ctAfter - ctBefore
				caseCost := llm.CostUSD() - costBefore
				res.CostUSD += caseCost
				if err := appendLedger(ledgerPath, spendEntry{Run: runName, Kind: "case", Model: rt.Models.SQL, CostUSD: caseCost,
					Note: fmt.Sprintf("%s %s", mode, caseLabel(ds, q))}); err != nil {
					_ = target.Close()
					cleanup()
					return err
				}
				if result != nil {
					res.PredSQL = result.FinalSQL
					res.RetrievedTables = result.RetrievedTables
					if result.ContextTokens > 0 {
						res.ContextTokens = result.ContextTokens
					}
					if result.IterationCount > 0 {
						res.Iterations = result.IterationCount
					}
					res.Checks = result.ResultChecks
				}

				switch {
				case goldErr != nil:
					res.Status = birdGoldError
					res.Error = "gold SQL failed: " + goldErr.Error()
				case runErr != nil && isProviderError(runErr):
					res.Status = birdErrored
					res.Error = runErr.Error()
				case runErr != nil:
					res.Status = birdIncorrect
					res.Error = runErr.Error()
				case isSnow:
					// Table finding: correct when the SQL reads every gold
					// table of the task's database (extra tables allowed;
					// precision is recorded).
					res.GoldTables = snowGold
					if len(res.RetrievedTables) > 0 {
						cr, _ := tableScores(snowGold, lowerAll(res.RetrievedTables))
						res.ContextRecall = &cr
					}
					pred, fromText, tErr := bench.SnowTablesRead(sqlitePath, res.PredSQL)
					if tErr != nil {
						res.Status = birdIncorrect
						res.Error = "reading tables of the predicted SQL: " + tErr.Error()
						break
					}
					res.PredTables = pred
					rec, prec := tableScores(snowGold, pred)
					res.TableRecall, res.TablePrecision = &rec, &prec
					if rec == 1 {
						res.Status = birdCorrect
					} else {
						res.Status = birdIncorrect
						res.Error = fmt.Sprintf("table recall %.2f (%d gold tables)", rec, len(snowGold))
					}
					if fromText {
						res.Error = strings.TrimSpace(res.Error + "; tables found by name (SQL did not prepare)")
					}
				case isSpider2:
					ok, detail, predErr, scoreErr := bench.ScoreSpider2(sqlitePath, res.PredSQL, spider2Gold, opts.QueryTimeout)
					switch {
					case scoreErr != nil:
						res.Status = birdGoldError
						res.Error = "scoring failed: " + scoreErr.Error()
					case predErr != nil:
						res.Status = birdIncorrect
						res.Error = "predicted SQL failed: " + predErr.Error()
					case ok:
						res.Status = birdCorrect
					default:
						res.Status = birdIncorrect
						res.Error = detail
					}
				default:
					pred, predErr := bench.RowSet(target, res.PredSQL, opts.QueryTimeout)
					if predErr != nil {
						res.Status = birdIncorrect
						res.Error = "predicted SQL failed: " + predErr.Error()
					} else if bench.SameRowSet(gold, pred) {
						res.Status = birdCorrect
					} else {
						res.Status = birdIncorrect
						res.Error = fmt.Sprintf("result mismatch (gold %d rows, predicted %d rows)", len(gold), len(pred))
					}
				}
				res.FinishedAt = time.Now().Format(time.RFC3339)

				if err := appendBirdResult(out, res); err != nil {
					_ = target.Close()
					cleanup()
					return err
				}
				fmt.Printf("[%d/%d] %-12s %-8s %-24s %-11s %-10s %5.1fs llm=%d tok=%d+%d $%.4f (total $%.3f)\n",
					caseNo, total, mode, caseLabel(ds, q), q.DBID, q.Difficulty, res.Status,
					float64(res.LatencyMs)/1000, res.LLMRequests, res.PromptTokens, res.CompletionTokens,
					res.CostUSD, guard.spent())
			}
		}

		_ = target.Close()
		cleanup()
	}

	all2, err := readBirdResults(opts.OutPath)
	if err != nil {
		return err
	}
	printBirdSummary(filterBirdResults(all2, questions, opts, rt.Models.SQL))
	return nil
}

// selectBirdQuestions loads the dataset's questions and keeps --ids when
// given, otherwise the seeded stratified --sample.
func selectBirdQuestions(ds bench.Dataset, opts birdEvalOptions) ([]bench.Question, error) {
	all, err := ds.Questions()
	if err != nil {
		return nil, err
	}
	if err := checkBirdIDs(all); err != nil {
		return nil, err
	}
	var questions []bench.Question
	if len(opts.IDs) > 0 {
		want := map[int]bool{}
		for _, id := range opts.IDs {
			want[id] = true
		}
		for _, q := range all {
			if want[birdQID(q)] {
				questions = append(questions, q)
			}
		}
		bench.SortQuestions(questions)
	} else {
		questions = bench.Sample(all, opts.Sample, opts.Seed)
	}
	if len(questions) == 0 {
		return nil, fmt.Errorf("no questions selected")
	}
	return questions, nil
}

// questionDBs lists the databases of the questions, in first-seen order.
func questionDBs(qs []bench.Question) []string {
	seen := map[string]bool{}
	var out []string
	for _, q := range qs {
		if !seen[q.DBID] {
			seen[q.DBID] = true
			out = append(out, q.DBID)
		}
	}
	return out
}

func containsMode(modes []AskPipelineMode, m AskPipelineMode) bool {
	for _, x := range modes {
		if x == m {
			return true
		}
	}
	return false
}

func mustReadResults(path string) []birdCaseResult {
	r, _ := readBirdResults(path)
	return r
}

func countDone(qs []bench.Question, opts birdEvalOptions, model string, doneKeys map[string]bool) int {
	n := 0
	for _, q := range qs {
		for _, m := range opts.Modes {
			if doneKeys[opts.caseKey(m, birdQID(q), model)] {
				n++
			}
		}
	}
	return n
}

// isProviderError reports failures of the LLM service itself (rate limits,
// network, 5xx), which say nothing about the model's SQL ability.
func isProviderError(err error) bool {
	msg := err.Error()
	return llm.IsBusy(err) || llm.IsUnavailable(err) || strings.Contains(msg, "LLM API request failed") ||
		strings.Contains(msg, "LLM request failed after")
}

func appendBirdResult(w io.Writer, r birdCaseResult) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func readBirdResults(path string) ([]birdCaseResult, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var out []birdCaseResult
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var r birdCaseResult
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			continue // a half-written last line from an interrupted run
		}
		// Old files use full_agent etc.: read them under the current names,
		// so resume keys, filtering and the summary treat them as the same mode.
		r.Mode = canonicalModeName(r.Mode)
		out = append(out, r)
	}
	return out, scanner.Err()
}

func filterBirdResults(results []birdCaseResult, qs []bench.Question, opts birdEvalOptions, model string) []birdCaseResult {
	ids := map[int]bool{}
	for _, q := range qs {
		ids[birdQID(q)] = true
	}
	modes := map[string]bool{}
	for _, m := range opts.Modes {
		modes[string(m)] = true
	}
	latest := map[string]birdCaseResult{}
	for _, r := range results {
		if ids[r.QuestionID] && modes[r.Mode] && r.Evidence == opts.Evidence && r.Model == model &&
			r.Variant == opts.variant(AskPipelineMode(r.Mode)) {
			latest[r.key()] = r
		}
	}
	out := make([]birdCaseResult, 0, len(latest))
	for _, r := range latest {
		out = append(out, r)
	}
	return out
}

func printBirdSummary(results []birdCaseResult) {
	type agg struct {
		correct, incorrect, errored, goldErr int
		latency, requests                    int64
	}
	byMode := map[string]*agg{}
	byModeDiff := map[string]*agg{}
	for _, r := range results {
		for _, key := range []string{r.Mode, r.Mode + "|" + r.Difficulty} {
			m := byMode
			if strings.Contains(key, "|") {
				m = byModeDiff
			}
			a, ok := m[key]
			if !ok {
				a = &agg{}
				m[key] = a
			}
			switch r.Status {
			case birdCorrect:
				a.correct++
			case birdIncorrect:
				a.incorrect++
			case birdErrored:
				a.errored++
			case birdGoldError:
				a.goldErr++
			}
			a.latency += r.LatencyMs
			a.requests += r.LLMRequests
		}
	}

	modes := make([]string, 0, len(byMode))
	for m := range byMode {
		modes = append(modes, m)
	}
	sort.Strings(modes)

	fmt.Println("\n=== BIRD Mini-Dev summary (accuracy excludes errored and gold_error) ===")
	fmt.Printf("%-12s %9s %9s %8s %8s %10s %9s\n", "mode", "accuracy", "correct", "errored", "gold_err", "avg_sec", "avg_llm")
	for _, m := range modes {
		a := byMode[m]
		scored := a.correct + a.incorrect
		n := scored + a.errored + a.goldErr
		acc := 0.0
		if scored > 0 {
			acc = 100 * float64(a.correct) / float64(scored)
		}
		fmt.Printf("%-12s %8.1f%% %4d/%-4d %8d %8d %10.1f %9.1f\n", m, acc, a.correct, scored, a.errored, a.goldErr,
			float64(a.latency)/1000/float64(max(n, 1)), float64(a.requests)/float64(max(n, 1)))
		for _, d := range []string{"simple", "moderate", "challenging"} {
			if b, ok := byModeDiff[m+"|"+d]; ok {
				s := b.correct + b.incorrect
				da := 0.0
				if s > 0 {
					da = 100 * float64(b.correct) / float64(s)
				}
				fmt.Printf("  %-10s %8.1f%% %4d/%-4d\n", d, da, b.correct, s)
			}
		}
	}
}

func birdLogger(path string) (*slog.Logger, func(), error) {
	if strings.TrimSpace(path) == "" {
		return slog.New(tint.NewHandler(os.Stderr, &tint.Options{Level: slog.LevelInfo})), func() {}, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return nil, nil, fmt.Errorf("open log file: %w", err)
	}
	h := slog.NewTextHandler(f, &slog.HandlerOptions{Level: slog.LevelDebug})
	return slog.New(h), func() { _ = f.Close() }, nil
}
