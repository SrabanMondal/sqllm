package cli

import (
	"fmt"
	"io"
	"log/slog"

	"github.com/SrabanMondal/text2sql/internal/bench"
	"github.com/SrabanMondal/text2sql/internal/folder"
	"github.com/SrabanMondal/text2sql/internal/llm"
)

// benchPrepare is bird-eval's --prepare-only and --folder-llm work for
// spider2-snow: stores (schema, profiles, short-text embeddings), schema
// folders in auto area mode, and optionally the folder LLM pass.
type benchPrepare struct {
	ds             bench.Dataset
	dbIDs          []string
	workDir        string
	privacy        string
	embedder       llm.Client // embeddings only; its chat side is never called
	embeddingModel string
	log            *slog.Logger
	w              io.Writer

	// Folder LLM pass; describer nil means none ($0).
	describer folder.Describer
	model     string
	batch     bool
	// Spend: the ledger the pass is written to, the --budget-usd guard, and
	// the session's LLM spend so far (llm.CostUSD), to record actual cost.
	ledgerPath, runName string
	guard               budgetGuard
	sessionCost         func() float64
}

type preparedDB struct {
	id       string
	metaPath string
	res      *folder.Result
	estimate folder.Estimate
	// grouping requests within estimate
	groupingRequests int
}

// run prepares every database, prints a summary line for each, and runs the
// folder LLM pass when a describer is set, refusing to start when the
// ledger plus the pass's estimate would pass the budget.
func (p *benchPrepare) run() error {
	var dbs []preparedDB
	var total float64
	for _, id := range p.dbIDs {
		store, cleanup, err := prepareBirdStore(p.ds, id, p.workDir, p.embedder, p.embeddingModel, p.privacy, p.log)
		if err != nil {
			return err
		}
		sqlitePath, err := p.ds.DatabasePath(id)
		if err != nil {
			cleanup()
			return err
		}
		metaPath := benchStorePath(p.workDir, id, sqlitePath)
		opt := folder.Options{Database: id, Privacy: p.privacy, Areas: folder.AreasAuto}
		_, res, err := compileBenchFolder(store, metaPath, opt, p.log)
		if err == nil && p.describer != nil {
			opt.DryRun, opt.LLM, opt.Model, opt.Batch = true, true, p.model, p.batch
			var est *folder.Result
			if _, est, err = compileBenchFolder(store, metaPath, opt, p.log); err == nil {
				dbs = append(dbs, preparedDB{id: id, metaPath: metaPath, res: res, estimate: est.LLM, groupingRequests: est.LLMGrouping.Requests})
				total += est.LLM.CostUSD
			}
		} else if err == nil {
			dbs = append(dbs, preparedDB{id: id, metaPath: metaPath, res: res})
		}
		cleanup()
		if err != nil {
			return err
		}
	}

	fmt.Fprintf(p.w, "%-32s %7s %6s %9s %-5s %8s\n", "database", "tables", "areas", "families", "mode", "map_tok")
	for _, d := range dbs {
		fmt.Fprintf(p.w, "%-32s %7d %6d %9d %-5s %8d\n", d.id, d.res.Tables, d.res.Areas, d.res.Families, d.res.AreasMode, d.res.RootTokens)
	}
	if p.describer == nil {
		return nil
	}

	fmt.Fprintf(p.w, "Folder LLM pass (%s, batch=%t): about $%.4f in all\n", p.model, p.batch, total)
	for _, d := range dbs {
		if d.estimate.Requests > 0 {
			fmt.Fprintf(p.w, "  %-30s %d requests (%d grouping), ~%d input + ~%d output tokens, about $%.4f\n", d.id, d.estimate.Requests,
				d.groupingRequests, d.estimate.InputTokens, d.estimate.OutputTokens, d.estimate.CostUSD)
		}
	}
	if !p.guard.allow(total) {
		return fmt.Errorf("budget: $%.3f spent + about $%.4f for the folder LLM pass passes $%.2f; raise --budget-usd to run it", p.guard.spent(), total, p.guard.budget)
	}
	for _, d := range dbs {
		if d.estimate.Requests == 0 {
			continue
		}
		if err := p.llmPass(d); err != nil {
			return err
		}
	}
	return nil
}

// llmPass runs the folder LLM pass (purposes, then grouping) for one
// database, records its cost in the ledger, and re-embeds the tables that
// now have purposes.
func (p *benchPrepare) llmPass(d preparedDB) error {
	store, cleanup, err := prepareBirdStore(p.ds, d.id, p.workDir, p.embedder, p.embeddingModel, p.privacy, p.log)
	if err != nil {
		return err
	}
	defer cleanup()
	before := p.sessionCost()
	opt := folder.Options{Database: d.id, Privacy: p.privacy, Areas: folder.AreasAuto, LLM: true, Describer: p.describer, Model: p.model, Batch: p.batch}
	dir, res, err := compileBenchFolder(store, d.metaPath, opt, p.log)
	cost, note := p.sessionCost()-before, "actual"
	if cost <= 0 && res != nil {
		cost, note = res.LLM.CostUSD, "estimated"
	}
	if lerr := appendLedger(p.ledgerPath, spendEntry{Run: p.runName, Kind: "folder-llm", Model: p.model, CostUSD: cost,
		Note: fmt.Sprintf("folder LLM pass %s (%s cost)", d.id, note)}); lerr != nil {
		return lerr
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(p.w, "%s: LLM pass wrote %d items; %d areas (grouped=%t), map ~%d tokens, $%.4f (%s)\n",
		d.id, res.LLMItems, res.Areas, res.Grouped, res.RootTokens, cost, note)
	if res.LLMItems == 0 {
		return nil
	}
	n, err := reembedWithPurposes(store, dir, p.embedder, p.embeddingModel)
	if err != nil {
		return err
	}
	fmt.Fprintf(p.w, "%s: re-embedded %d tables with their purposes\n", d.id, n)
	return nil
}

// newFolderDescriber is the folder LLM pass's describer for bird-eval: a
// client with the describe system prompt, as one batch when the provider
// supports it.
func newFolderDescriber(cfg llm.Config, model string, log *slog.Logger) (folder.Describer, bool, error) {
	client, err := llm.NewClient(cfg)
	if err != nil {
		return nil, false, fmt.Errorf("folder LLM client: %w", err)
	}
	d := &folder.LLMDescriber{Chat: client, Model: model, Log: log}
	if gen, ok := llm.AsBatchGenerator(client); ok {
		d.Batch = gen
		return d, true, nil
	}
	return d, false, nil
}
