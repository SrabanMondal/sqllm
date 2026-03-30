package cli

import (
	"github.com/SrabanMondal/text2sql/internal/service"
	"github.com/spf13/cobra"
)

var listMissing, listAuto, listManual bool

var tableServiceFactory = getTableService
var selectionFlowRunner = runTableSelectionFlow

func newListCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List schema tables interactively",
		RunE: func(_ *cobra.Command, _ []string) error {
			svc, err := tableServiceFactory()
			if err != nil {
				return err
			}

			tables, err := svc.ListTables(service.Filter{
				MissingIntent: listMissing,
				AutoIntent:    listAuto,
				ManualIntent:  listManual,
			})
			if err != nil {
				return err
			}

			return selectionFlowRunner(svc, tables)
		},
	}
	cmd.Flags().BoolVar(&listMissing, "missing", false, "Show tables with missing intent")
	cmd.Flags().BoolVar(&listAuto, "auto", false, "Show tables with auto intent")
	cmd.Flags().BoolVar(&listManual, "manual", false, "Show tables with manual intent")
	return cmd
}
