package cli

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/folder"
	"github.com/SrabanMondal/text2sql/internal/llm"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
	"github.com/SrabanMondal/text2sql/pkg/logger"
	"github.com/spf13/cobra"
)

// defaultEstimateModel prices --dry-run when no profile names a model.
const defaultEstimateModel = "claude-haiku-5-5"

type compileFlags struct {
	profile, metadata, name, out, privacy, model string
	llm, batch, dryRun                           bool
	areas                                        string
	regroup                                      bool
}

func newCompileCommand() *cobra.Command {
	var f compileFlags
	cmd := &cobra.Command{
		Use:   "compile",
		Short: "Experimental: compile the schema into a folder of markdown an agent can navigate",
		Long: `Compiles the metadata store (after scan/enrich) into a folder: README.md (root
map), _areas.md, _joins.md, _glossary.md, one folder per area (tables linked by
foreign keys) and one page per table. Default location: ~/.sqllm/folders/<id>/,
next to the metadata store; --out writes it elsewhere (for example into a repo).

Each file keeps its "## Notes" section across recompiles. Only files whose
content changed are rewritten. --llm adds area names, table purposes and
glossary meanings from one LLM pass (off by default); --dry-run prints its
request count, tokens and cost and writes nothing.

--metadata <file> compiles any metadata store directly (for example a
bird-eval store); the store is opened read-only.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCompile(cmd.Context(), cmd.OutOrStdout(), f)
		},
	}
	cmd.Flags().StringVar(&f.profile, "profile", "", "profile name (default: the active profile)")
	cmd.Flags().StringVar(&f.metadata, "metadata", "", "metadata store file to compile instead of the profile's")
	cmd.Flags().StringVar(&f.name, "name", "", "database name shown in README.md (default: profile or file name)")
	cmd.Flags().StringVar(&f.out, "out", "", "output folder (default ~/.sqllm/folders/<metadata-id>)")
	cmd.Flags().StringVar(&f.privacy, "privacy", "", "privacy mode for shown values: samples, shape, schema, samples-unmasked (default: the profile's, else samples)")
	cmd.Flags().BoolVar(&f.llm, "llm", false, "run the LLM pass (area names, table purposes, glossary meanings)")
	cmd.Flags().BoolVar(&f.batch, "batch", true, "send the LLM pass as one batch when the provider supports it (half price)")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "print the LLM pass estimate and write nothing")
	cmd.Flags().StringVar(&f.model, "model", "", "model for the LLM pass (default: the profile's intent model)")
	cmd.Flags().StringVar(&f.areas, "areas", "auto", "how tables form areas: fk (foreign-key components), llm (groups chosen by the LLM pass; foreign-key areas until it runs) or auto (llm when under 20% of the tables sit in multi-table foreign-key areas)")
	cmd.Flags().BoolVar(&f.regroup, "regroup", false, "with --llm in llm area mode: group the tables again instead of reusing the saved grouping")
	return cmd
}

func runCompile(ctx context.Context, w io.Writer, f compileFlags) error {
	if ctx == nil {
		ctx = context.Background()
	}
	log := logger.New(false)

	var rt *runtimecfg.Runtime
	loadRuntime := func() error {
		if rt != nil {
			return nil
		}
		var p *config.Profile
		var err error
		if strings.TrimSpace(f.profile) != "" {
			p, err = config.LoadProfile(f.profile)
		} else {
			p, err = config.LoadActiveProfile()
		}
		if err != nil {
			return err
		}
		rt, err = runtimecfg.ResolveRuntime(p)
		if err != nil {
			return err
		}
		if f.name == "" {
			f.name = p.Name
		}
		return nil
	}

	metaPath := strings.TrimSpace(f.metadata)
	if metaPath == "" {
		if err := loadRuntime(); err != nil {
			return err
		}
		metaPath = rt.MetadataPath
	} else if f.profile != "" || (f.llm && !f.dryRun) {
		if err := loadRuntime(); err != nil {
			return err
		}
	}
	if _, err := os.Stat(metaPath); err != nil {
		return fmt.Errorf("metadata store %s: %w (run 'sqllm scan' first)", metaPath, err)
	}
	id := metadataID(metaPath)
	if f.name == "" {
		f.name = id
	}

	privacy := f.privacy
	if strings.TrimSpace(privacy) == "" && rt != nil {
		privacy = rt.Privacy
	}
	privacy, err := db.ParsePrivacy(privacy)
	if err != nil {
		return err
	}

	outDir := strings.TrimSpace(f.out)
	if outDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		outDir = filepath.Join(home, ".sqllm", "folders", id)
	}

	model := strings.TrimSpace(f.model)
	if model == "" && rt != nil {
		model = rt.Models.Intent
	}
	if model == "" {
		model = defaultEstimateModel
	}

	storeDB, err := sql.Open("sqlite3", readOnlySQLiteURL(metaPath))
	if err != nil {
		return fmt.Errorf("open metadata store: %w", err)
	}
	defer storeDB.Close()
	store := db.NewSQLiteStore(storeDB, log)

	opt := folder.Options{Database: f.name, Privacy: privacy, LLM: f.llm, DryRun: f.dryRun, Model: model}
	// Without a client, assume batch support for Claude models (the only
	// provider with batches today).
	opt.Batch = f.batch && strings.HasPrefix(model, "claude-") && (rt == nil || rt.Provider == "anthropic")
	areas, err := folder.ParseAreasMode(f.areas)
	if err != nil {
		return err
	}
	opt.Areas, opt.Regroup = areas, f.regroup
	if f.llm && !f.dryRun {
		client, err := llm.NewClient(rt.ClientConfig(model, folder.DescribeSystemPrompt, &http.Client{Timeout: 180 * time.Second}, log))
		if err != nil {
			return fmt.Errorf("LLM client: %w", err)
		}
		d := &folder.LLMDescriber{Chat: client, Model: model, Log: log}
		opt.Batch = false
		if f.batch {
			if gen, ok := llm.AsBatchGenerator(client); ok {
				d.Batch, opt.Batch = gen, true
			}
		}
		opt.Describer = d
	}

	out := &folder.DirFS{Root: outDir}
	res, err := folder.Compile(ctx, store, out, opt)
	if err != nil {
		return err
	}

	fmt.Fprintf(w, "Database %s: %d tables, %d areas (%d multi-table, %d single-table)\n",
		f.name, res.Tables, res.Areas, res.MultiAreas, res.SingleAreas)
	if res.AreasMode == folder.AreasLLM {
		state := "grouped by the LLM pass"
		switch {
		case !res.Grouped:
			state = "not grouped yet (foreign-key areas until --llm runs)"
		case res.GroupingStale:
			state = "grouped by the LLM pass for an earlier table set (new tables in unassigned/; --llm --regroup to redo)"
		}
		fmt.Fprintf(w, "Areas: llm mode, %s; %d table families\n", state, res.Families)
	}
	if f.llm || f.dryRun {
		e := res.LLM
		mode := "one call each"
		if e.Batch {
			mode = "batch, half price"
		}
		price := fmt.Sprintf("about $%.4f", e.CostUSD)
		if !e.PriceKnown {
			price = "price unknown for this model"
		}
		fmt.Fprintf(w, "LLM pass: %d requests (%s), ~%d input + ~%d output tokens, %s with %s\n",
			e.Requests, mode, e.InputTokens, e.OutputTokens, price, e.Model)
		if g := res.LLMGrouping; g.Requests > 0 {
			fmt.Fprintf(w, "  of which grouping: %d requests, ~%d input + ~%d output tokens, about $%.4f (a second batch, after the purposes)\n",
				g.Requests, g.InputTokens, g.OutputTokens, g.CostUSD)
		}
	}
	if f.dryRun {
		fmt.Fprintf(w, "Dry run: nothing written. README.md would be ~%d tokens. Folder: %s\n", res.RootTokens, outDir)
		return nil
	}
	if f.llm {
		fmt.Fprintf(w, "LLM pass wrote %d items\n", res.LLMItems)
	}
	fmt.Fprintf(w, "Files: %d written, %d unchanged, %d moved, %d removed to _removed/, %d deleted\n",
		res.Written, res.Unchanged, res.Moved, res.Removed, res.Deleted)
	fmt.Fprintf(w, "README.md: ~%d tokens (budget %d)\nFolder: %s\n", res.RootTokens, folder.RootBudgetTokens, outDir)
	return nil
}

// metadataID names a store's folder: its file name without .meta.db / .db.
func metadataID(path string) string {
	base := filepath.Base(path)
	for _, ext := range []string{".meta.db", ".db", ".sqlite"} {
		if strings.HasSuffix(strings.ToLower(base), ext) {
			return base[:len(base)-len(ext)]
		}
	}
	return base
}
