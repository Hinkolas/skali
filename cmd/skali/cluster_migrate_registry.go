package main

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/Hinkolas/skali/internal/registrymigration"
)

func newClusterMigrateRegistryCommand() *cobra.Command {
	var yes, abort, retire, check bool
	cmd := &cobra.Command{
		Use:   "migrate-registry",
		Short: "Move the managed filesystem registry to internal S3",
		Long:  "Use --check on a controller to estimate capacity without starting migration. Run the migration on the installation server. Pauses writes and discards unfinished uploads from the copy. Retry the same command after interruption. Before commit, --abort restores filesystem writes. Back up the registry first. Skali automatically deletes the original volume after 24 hours if S3 checks pass.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if check {
				return registrymigration.CheckCapacity(cmd.Context(), runner(), cmd.OutOrStdout())
			}
			if !yes {
				return errors.New("review the migration and write pause with --help, then confirm with --yes")
			}
			return registrymigration.Run(cmd.Context(), runner(), cmd.OutOrStdout(), abort, retire)
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "Check filesystem registry size and live S3 capacity on a controller without starting migration")
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm the requested action")
	cmd.Flags().BoolVar(&abort, "abort", false, "Restore the original registry before S3 commit")
	cmd.Flags().BoolVar(&retire, "retire-source", false, "Request deletion of the original registry volume now, subject to the same safety checks")
	cmd.MarkFlagsMutuallyExclusive("check", "abort", "retire-source")
	cmd.MarkFlagsMutuallyExclusive("check", "yes")
	return cmd
}
