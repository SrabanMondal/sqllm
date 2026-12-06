package cli

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/bench"
	"github.com/spf13/cobra"
)

func newBenchBuildCommand() *cobra.Command {
	var (
		birdQuestions, birdDBRoot, spiderDir string
		levels, dbs                          string
		opts                                 bench.BuildOptions
	)
	cmd := &cobra.Command{
		Use:   "bench-build",
		Short: "Build schema-scaled BIRD databases padded with distractor tables",
		Long: `Copies each BIRD database and pads it with distractor tables up to each
level's table count: whole unrelated databases from BIRD and Spider 1.0, plus
near-duplicates of the database's own tables (archives, staging, backups,
versions). Every gold query is re-run to check it returns the same rows, and a
manifest per database and level records exactly what was added.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			lv, err := parseLevels(levels)
			if err != nil {
				return err
			}
			return runBenchBuild(bench.BIRD{QuestionsPath: birdQuestions, DBRoot: birdDBRoot},
				bench.Spider{Root: spiderDir}, lv, splitList(dbs), opts)
		},
	}
	cmd.Flags().StringVar(&birdQuestions, "bird-questions", "", "BIRD Mini-Dev mini_dev_sqlite.jsonl (required)")
	cmd.Flags().StringVar(&birdDBRoot, "bird-db-root", "", "BIRD dev_databases folder (required)")
	cmd.Flags().StringVar(&spiderDir, "spider-dir", "", "Spider 1.0 spider_data folder (required)")
	cmd.Flags().StringVar(&levels, "levels", "L1:50,L2:200,L3:1000", "Levels as name:total_tables, comma-separated")
	cmd.Flags().StringVar(&dbs, "dbs", "", "Only these BIRD databases (comma-separated; default all)")
	cmd.Flags().StringVar(&opts.OutDir, "out-dir", filepath.Join("data", "bench"), "Where padded databases are written")
	cmd.Flags().StringVar(&opts.ManifestDir, "manifest-dir", filepath.Join("bench", "manifests"), "Where manifests are written (commit these)")
	cmd.Flags().Int64Var(&opts.Seed, "seed", 42, "Seed: the same seed gives the same databases")
	cmd.Flags().Float64Var(&opts.NearDupShare, "near-share", 0.3, "Share of added tables that are near-duplicates")
	cmd.Flags().IntVar(&opts.MaxRows, "max-rows", 500, "Rows copied into each distractor table")
	cmd.Flags().DurationVar(&opts.QueryTimeout, "query-timeout", 120*time.Second, "Timeout per gold query check")
	_ = cmd.MarkFlagRequired("bird-questions")
	_ = cmd.MarkFlagRequired("bird-db-root")
	_ = cmd.MarkFlagRequired("spider-dir")
	return cmd
}

func runBenchBuild(bird bench.BIRD, spider bench.Spider, levels []bench.Level, only []string, opts bench.BuildOptions) error {
	opts.Logf = func(f string, a ...any) { fmt.Printf(f+"\n", a...) }

	gold, err := bird.Questions()
	if err != nil {
		return err
	}
	ids, err := bird.DBIDs()
	if err != nil {
		return err
	}
	if len(only) > 0 {
		ids = only
	}

	unrelated := []bench.TableSource{&bench.DatabaseTables{DS: bird}, &bench.DatabaseTables{DS: spider}}
	near := bench.NearDuplicates{}

	fmt.Printf("%-24s %-4s %6s %6s %6s %6s %9s %6s %6s %7s\n", "database", "lvl", "tables", "near", "unrel", "empty", "ddl_tok~", "gold", "unver", "secs")
	for _, id := range ids {
		cache := bench.GoldCache{}
		for _, lv := range levels {
			start := time.Now()
			m, err := bench.Build(bird, id, lv, unrelated, near, gold, cache, opts)
			if err != nil {
				return fmt.Errorf("%s %s: %w", id, lv.Name, err)
			}
			fmt.Printf("%-24s %-4s %6d %6d %6d %6d %9d %6d %6d %7.1f\n", id, lv.Name, m.TotalTables, m.NearDuplicates,
				m.Unrelated, m.EmptyDistractors, m.DDLTokensApprox, m.GoldChecked, len(m.GoldUnverified), time.Since(start).Seconds())
		}
	}
	return nil
}

func parseLevels(s string) ([]bench.Level, error) {
	var out []bench.Level
	for _, part := range splitList(s) {
		name, n, ok := strings.Cut(part, ":")
		if !ok {
			return nil, fmt.Errorf("level %q: want name:tables, e.g. L1:50", part)
		}
		tables, err := strconv.Atoi(n)
		if err != nil || tables <= 0 {
			return nil, fmt.Errorf("level %q: tables must be a positive number", part)
		}
		out = append(out, bench.Level{Name: strings.TrimSpace(name), Tables: tables})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Tables < out[j].Tables })
	return out, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
