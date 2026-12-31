package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/messages"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/wizard"
)

func runWizardAnswers(ctx context.Context, root string, pinVersion string, answersPath string, out io.Writer) error {
	ui, err := wizard.NewScriptedUIFromFile(answersPath)
	if err != nil {
		return err
	}
	return wizard.RunWithWriter(ctx, root, ui, alsync.RunContext, pinVersion, out)
}

func newWizardCmd(deps cliDeps) *cobra.Command {
	var profilePath string
	var answersPath string
	var yes bool
	var cleanupBackups bool

	cmd := &cobra.Command{
		Use:   messages.WizardUse,
		Short: messages.WizardShort,
		Long:  messages.WizardLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			root, _, err := resolveInitRoot(deps, messages.WizardUse, false)
			if err != nil {
				return err
			}

			if cleanupBackups {
				removed, cleanErr := deps.cleanupWizardBackups(root)
				if cleanErr != nil {
					return cleanErr
				}
				if len(removed) == 0 {
					_, _ = fmt.Fprintln(cmd.OutOrStdout(), messages.WizardCleanupBackupsNone)
					return nil
				}
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), messages.WizardCleanupBackupsHeader)
				for _, path := range removed {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), messages.WizardCleanupBackupsPathFmt, path)
				}
				return nil
			}

			pinned, err := resolvePinVersion("", deps.version)
			if err != nil {
				return err
			}

			if profilePath != "" && answersPath != "" {
				return errors.New(messages.WizardProfileAnswersConflict)
			}
			// --yes only applies to profile application; reject it for --answers
			// and the interactive path so it never fails silently.
			if yes && profilePath == "" {
				return errors.New(messages.WizardYesRequiresProfile)
			}

			if profilePath != "" {
				return deps.runWizardProfile(commandContext(cmd), root, pinned, profilePath, yes, cmd.OutOrStdout())
			}

			if answersPath != "" {
				return deps.runWizardAnswers(cmd.Context(), root, pinned, answersPath, cmd.OutOrStdout())
			}

			if !deps.isTerminal() {
				return errors.New(messages.WizardRequiresTerminal)
			}

			return deps.runWizard(cmd.Context(), root, pinned)
		},
	}

	cmd.Flags().StringVar(&profilePath, "profile", "", messages.WizardProfileFlagHelp)
	cmd.Flags().StringVar(&answersPath, "answers", "", messages.WizardAnswersFlagHelp)
	cmd.Flags().BoolVar(&yes, "yes", false, messages.WizardProfileYesFlagHelp)
	cmd.Flags().BoolVar(&cleanupBackups, "cleanup-backups", false, messages.WizardCleanupBackupsFlagHelp)
	return cmd
}
