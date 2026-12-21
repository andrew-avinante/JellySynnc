package cmd

import (
	syncer "github.com/andrew-avinante/JellySynnc/internal/sync"
	"github.com/spf13/cobra"
)

var syncCmd = &cobra.Command{
	Use:   "sync",
	Short: "Run a one-shot sync",
	RunE:  runSync,
}

func init() {
	syncCmd.Flags().Bool("report", false, "write a JSON reconciliation report to stdout after sync")
	rootCmd.AddCommand(syncCmd)
}

func runSync(cmd *cobra.Command, args []string) error {
	cfg, database, err := setup(cfgFile)
	if err != nil {
		return err
	}
	defer database.Close()

	s := syncer.New(cfg, database)
	report, err := cmd.Flags().GetBool("report")
	if err != nil {
		return err
	}
	if report {
		return s.RunWithReport(cmd.Context(), cmd.OutOrStdout())
	}
	return s.Run(cmd.Context())
}
