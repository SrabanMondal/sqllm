package cli

import "github.com/spf13/cobra"

// NewRootCommand constructs the root CLI command and attaches subcommands.
func NewRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "sqllm",
		Short: "Local text-to-SQL CLI agent",
	}

	root.AddCommand(
		newConfigCommand(),
		newScanCommand(),
		newEnrichCommand(),
		newAskCommand(),
		newListCommand(),
		newShowCommand(),
		newEditCommand(),
		newExportCommand(),
		newImportCommand(),
	)
	return root
}
