package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/messages"
)

const affirmativeResponse = "yes"

func newRootCmd(deps cliDeps) *cobra.Command {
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

	root.AddCommand(
		newInitCmd(deps),
		newUpdateCmd(deps),
		newUpgradeCmd(deps),
		newSyncCmd(deps),
		newInspectCmd(deps),
		newSkillsCmd(deps),
		newInstructionsCmd(deps),
		newHookCmd(deps),
		newMcpPromptsCmd(),
		newProbeCmd(deps),
		newProbeMCPFixtureCmd(),
		newDispatchCmd(deps),
		newDispatchWorkerCmd(deps),
		newDispatchSessionMCPCmd(),
		newMCPExecCmd(deps),
	)
	root.AddCommand(newLaunchCmds(deps)...)
	root.AddCommand(
		newDoctorCmd(deps),
		newWizardCmd(deps),
		newBenchmarkCmd(deps),
		newOrganizeScratchCmd(deps),
		newCompletionCmd(deps),
	)
	return root
}
