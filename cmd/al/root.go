package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/messages"
)

const affirmativeResponse = "yes"

func newRootCmdWithoutSubcommands() *cobra.Command {
	root := &cobra.Command{
		Use:           messages.RootUse,
		Short:         messages.RootShort,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			showVersion, _ := cmd.Flags().GetBool("version")
			if showVersion {
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), cmd.Version); err != nil {
					return err
				}
				return nil
			}
			return cmd.Help()
		},
	}

	root.Flags().Bool("version", false, messages.RootVersionFlag)
	root.PersistentFlags().BoolP("quiet", "q", false, messages.RootQuietFlag)
	return root
}

func newRootCmd() *cobra.Command {
	root := newRootCmdWithoutSubcommands()
	root.AddCommand(
		newInitCmd(),
		newUpdateCmd(),
		newUpgradeCmd(),
		newSyncCmd(),
		newInspectCmd(),
		newSkillsCmd(),
		newInstructionsCmd(),
		newHookCmd(),
		newMcpPromptsCmd(),
		newProbeCmd(),
		newProbeMCPFixtureCmd(),
		newDispatchCmd(),
		newDispatchWorkerCmd(),
		newDispatchSessionMCPCmd(),
		newMCPExecCmd(),
	)
	root.AddCommand(newLaunchCmds()...)
	root.AddCommand(
		newDoctorCmd(),
		newWizardCmd(),
		newBenchmarkCmd(),
		newOrganizeScratchCmd(),
		newCompletionCmd(),
	)
	return root
}
