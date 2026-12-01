package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/messages"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/terminal"
	"github.com/conn-castle/agent-layer/internal/updatewarn"
	"github.com/conn-castle/agent-layer/internal/wizard"
)

var runWizardProfile = func(ctx context.Context, root string, pinVersion string, profilePath string, apply bool, out io.Writer) error {
	return wizard.RunProfile(ctx, root, alsync.RunContext, pinVersion, profilePath, apply, out)
}

var runWizardAnswers = func(ctx context.Context, root string, pinVersion string, answersPath string, out io.Writer) error {
	ui, err := wizard.NewScriptedUIFromFile(answersPath)
	if err != nil {
		return err
	}
	return wizard.RunWithWriter(ctx, root, ui, alsync.RunContext, pinVersion, out)
}

var cleanupWizardBackups = wizard.CleanupBackups

func newWizardCmd() *cobra.Command {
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
			wd, err := getwd()
			if err != nil {
				return err
			}
			if wtRoots, isLinked, err := detectLinkedWorktree(wd); err != nil {
				return err
			} else if isLinked {
				return refuseLinkedWorktreeMutation(messages.WizardUse, wtRoots)
			}
			root, _, err := resolveInitRoot(false)
			if err != nil {
				return err
			}

			if cleanupBackups {
				removed, cleanErr := cleanupWizardBackups(root)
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

			updatewarn.WarnIfOutdated(cmd.Context(), Version, cmd.ErrOrStderr())

			pinned, err := resolvePinVersion("", Version)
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
				return runWizardProfile(commandContext(cmd), root, pinned, profilePath, yes, cmd.OutOrStdout())
			}

			if answersPath != "" {
				return runWizardAnswers(cmd.Context(), root, pinned, answersPath, cmd.OutOrStdout())
			}

			if !isTerminal() {
				return errors.New(messages.WizardRequiresTerminal)
			}

			return runWizard(cmd.Context(), root, pinned)
		},
	}

	cmd.Flags().StringVar(&profilePath, "profile", "", messages.WizardProfileFlagHelp)
	cmd.Flags().StringVar(&answersPath, "answers", "", messages.WizardAnswersFlagHelp)
	cmd.Flags().BoolVar(&yes, "yes", false, messages.WizardProfileYesFlagHelp)
	cmd.Flags().BoolVar(&cleanupBackups, "cleanup-backups", false, messages.WizardCleanupBackupsFlagHelp)
	return cmd
}

// isTerminal is a seam for tests to force non-interactive behavior.
// The default implementation uses terminal.IsInteractive().
var isTerminal = terminal.IsInteractive
