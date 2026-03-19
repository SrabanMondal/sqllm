// Package cli builds Cobra commands for the text-to-sql tool.
// This file exists in internal/cli to centralize root command wiring for all subcommands.
package cli

import "github.com/spf13/cobra"

// NewRootCommand constructs the root CLI command and attaches subcommands.
func NewRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "sqllm",
		Short: "Local text-to-SQL CLI agent",
	}

	root.AddCommand(newConfigCommand())
	root.AddCommand(newScanCommand())
	root.AddCommand(newAskCommand())
	return root
}
