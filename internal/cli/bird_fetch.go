package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/SrabanMondal/text2sql/internal/bench"
	"github.com/spf13/cobra"
)

func newBirdFetchCommand() *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:   "bird-fetch",
		Short: "Download BIRD Mini-Dev (SQLite questions + dev databases, about 330 MB)",
		Long: `Downloads the BIRD Mini-Dev question file (Hugging Face) and the BIRD dev
databases (about 330 MB zipped, about 1.4 GB unzipped), then unzips them.
The data is licensed CC BY-SA 4.0 and is not stored in this repository.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			ds, err := bench.FetchBIRD(dir, os.Stdout)
			if err != nil {
				return err
			}
			fmt.Printf("\nReady.\n  questions: %s\n  databases: %s\n\nRun:\n  sqllm bird-eval --questions %s --db-root %s --sample 60\n",
				ds.QuestionsPath, ds.DBRoot, ds.QuestionsPath, ds.DBRoot)
			return nil
		},
	}
	cmd.Flags().StringVar(&dir, "dir", filepath.Join("data", "bird"), "Folder to download into")
	return cmd
}
