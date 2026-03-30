package cli

import (
	"github.com/SrabanMondal/text2sql/internal/service"
	"github.com/spf13/cobra"
)

func newSearchCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "search [prefix]",
		Short: "Search schema tables by name prefix",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			svc, err := tableServiceFactory()
			if err != nil {
				return err
			}

			tables, err := svc.ListTables(service.Filter{Search: args[0]})
			if err != nil {
				return err
			}

			return selectionFlowRunner(svc, tables)
		},
	}
}
