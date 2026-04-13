package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/SrabanMondal/text2sql/internal/config"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
	"github.com/SrabanMondal/text2sql/pkg/logger"
	"github.com/spf13/cobra"
)

func newEvalCommand() *cobra.Command {
	var datasetPath string
	var evalDBPath string
	var showDetails bool

	cmd := &cobra.Command{
		Use:   "eval",
		Short: "Run MVP text-to-SQL evaluation harness",
		RunE: func(_ *cobra.Command, _ []string) error {
			profile, err := config.LoadActiveProfile()
			if err != nil {
				return err
			}

			rt, err := runtimecfg.ResolveRuntime(profile)
			if err != nil {
				return fmt.Errorf("failed to resolve runtime from active profile: %w", err)
			}

			log := logger.New(true)

			dataset, err := LoadEvalDataset(datasetPath)
			if err != nil {
				return err
			}

			if evalDBPath == "" {
				evalDBPath, err = defaultEvalDBPath()
				if err != nil {
					return err
				}
			}

			runResult, err := RunEvaluation(EvalRunnerInput{
				BaseRuntime: rt,
				Dataset:     dataset,
				EvalDBPath:  evalDBPath,
				Log:         log,
			})
			if err != nil {
				return err
			}

			if showDetails {
				printEvalCaseResults(runResult)
			}
			printEvalSummary(runResult)
			return nil
		},
	}

	cmd.Flags().StringVar(&datasetPath, "dataset", filepath.Join("eval", "dataset.json"), "Path to evaluation dataset JSON")
	cmd.Flags().StringVar(&evalDBPath, "eval-db", "", "Path for temporary evaluation target SQLite database")
	cmd.Flags().BoolVar(&showDetails, "details", true, "Print per-query evaluation output")

	return cmd
}

func defaultEvalDBPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to resolve user home directory: %w", err)
	}
	return filepath.Join(home, ".sqllm", "eval", "target.db"), nil
}

func printEvalCaseResults(run *EvalRunResult) {
	if run == nil {
		return
	}

	for _, modeResult := range run.Modes {
		fmt.Printf("\n--- Mode: %s ---\n", modeResult.Mode)
		for _, r := range modeResult.Cases {
			status := "PASS"
			if !r.ExecutionSuccess {
				status = "FAIL"
			}

			fmt.Printf("[%s] %s | iter=%d latency=%dms full=%d partial=%d tools=%v\n",
				status,
				r.ID,
				r.IterationCount,
				r.LatencyMs,
				r.MaxFullTables,
				r.MaxPartialTables,
				r.ToolCalls,
			)
			fmt.Printf("  Q: %s\n", r.Question)
			if r.FinalSQL != "" {
				fmt.Printf("  SQL: %s\n", r.FinalSQL)
			}
			if r.EXEvaluated {
				exStatus := "incorrect"
				if r.EXCorrect {
					exStatus = "correct"
				}
				fmt.Printf("  EX: %s\n", exStatus)
				if r.EXError != "" {
					fmt.Printf("  EX_ERR: %s\n", r.EXError)
				}
			}
			if r.HasRetrievalGT {
				fmt.Printf("  Retrieval: precision=%.3f recall=%.3f\n", r.Precision, r.Recall)
				fmt.Printf("  Required tables: %v\n", r.RequiredTables)
				fmt.Printf("  Retrieved tables: %v\n", r.RetrievedTables)
			}
			if r.Error != "" {
				fmt.Printf("  ERR: %s\n", r.Error)
			}
		}
	}
}

func printEvalSummary(run *EvalRunResult) {
	if run == nil {
		return
	}

	fmt.Println("\n=== Evaluation Summary ===")
	for _, modeResult := range run.Modes {
		s := modeResult.Summary
		fmt.Printf("\nMode: %s\n", modeResult.Mode)
		fmt.Printf("  Total queries: %d\n", s.TotalQueries)
		fmt.Printf("  Execution success: %d\n", s.ExecutionSuccessCount)
		fmt.Printf("  Execution success rate: %.2f%%\n", s.ExecutionSuccessRate*100)
		fmt.Printf("  EX correct count: %d\n", s.EXCount)
		fmt.Printf("  EX evaluated count: %d\n", s.EXEvaluatedCount)
		fmt.Printf("  EX accuracy: %.2f%%\n", s.EXRate*100)
		fmt.Printf("  Retrieval evaluated queries: %d\n", s.RetrievalEvaluated)
		fmt.Printf("  Average precision: %.3f\n", s.AveragePrecision)
		fmt.Printf("  Average recall: %.3f\n", s.AverageRecall)
		fmt.Printf("  Average latency: %.2f ms\n", s.AverageLatencyMs)
		fmt.Printf("  Average iteration count: %.2f\n", s.AverageIterationCount)
	}
}
