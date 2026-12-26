package main

import (
	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/update"
)

func newUpdateCmd() *cobra.Command {
	return newUpdateCmdWithUpdater(update.SelfUpdater{})
}

func newUpdateCmdWithUpdater(updater update.SelfUpdater) *cobra.Command {
	return &cobra.Command{
		Use:   messages.UpdateUse,
		Short: messages.UpdateShort,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return updater.Run(cmd.Context(), update.SelfUpdateOptions{
				CurrentVersion: Version,
				Stdin:          cmd.InOrStdin(),
				Stdout:         cmd.OutOrStdout(),
				Stderr:         cmd.ErrOrStderr(),
			})
		},
	}
}
