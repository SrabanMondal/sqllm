package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

func newExportCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "export",
		Short: "Export SQLite db to JSON (stub)",
		RunE: func(_ *cobra.Command, _ []string) error {
			fmt.Println("export command stubbed for future implementation")
			return nil
		},
	}
}

func newImportCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "import",
		Short: "Import JSON to SQLite db (stub)",
		RunE: func(_ *cobra.Command, _ []string) error {
			fmt.Println("import command stubbed for future implementation")
			return nil
		},
	}
}
