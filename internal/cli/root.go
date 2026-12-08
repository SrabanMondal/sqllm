package cli

import "github.com/spf13/cobra"

// NewRootCommand constructs the root CLI command and attaches subcommands.
func NewRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "sqllm",
		Short: "Local text-to-SQL CLI agent",
	}

	root.AddCommand(
		newInitCommand(),
		newProfileCommand(),
		newScanCommand(),
		newEnrichCommand(),
		newCompileCommand(),
		newAskCommand(),
		newEvalCommand(),
		newBirdEvalCommand(),
		newBirdFetchCommand(),
		newBenchBuildCommand(),
		newListCommand(),
		newSearchCommand(),
		newExportCommand(),
		newImportCommand(),
		newServeCommand(),
	)
	return root
}
