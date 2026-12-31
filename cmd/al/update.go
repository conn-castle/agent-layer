package main

import (
	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/messages"
)

func newUpdateCmd(deps cliDeps) *cobra.Command {
	return &cobra.Command{
		Use:   messages.UpdateUse,
		Short: messages.UpdateShort,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return deps.updater.Run(cmd.Context(), deps.version, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
}
