package main

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/Hinkolas/skali/internal/registrymigration"
)

func newClusterMigrateRegistryCommand() *cobra.Command {
	var yes, abort, retire bool
	cmd := &cobra.Command{
		Use:   "migrate-registry",
		Short: "Move the managed filesystem registry to internal S3",
		Long:  "Run on the installation server. Pauses writes and discards unfinished uploads from the copy. Retry the same command after interruption. Before commit, --abort restores filesystem writes. Keep the original PVC until you have verified the migration.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return errors.New("review the migration and write pause with --help, then confirm with --yes")
			}
			return registrymigration.Run(cmd.Context(), runner(), cmd.OutOrStdout(), abort, retire)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm the requested action")
	cmd.Flags().BoolVar(&abort, "abort", false, "Restore the original registry before S3 commit")
	cmd.Flags().BoolVar(&retire, "retire-source", false, "Release the source host after explicit removal of its archived PVC")
	cmd.MarkFlagsMutuallyExclusive("abort", "retire-source")
	return cmd
}
