package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/skillimport"
)

const instructionsCommandName = messages.InstructionsUse

type importCommand string

func (kind importCommand) text(skills, instructions string) string {
	if kind == instructionsCommandName {
		return instructions
	}
	return skills
}

func newSkillsCmd(deps cliDeps) *cobra.Command { return newImportCmd(deps, commandSkills) }
func newInstructionsCmd(deps cliDeps) *cobra.Command {
	return newImportCmd(deps, instructionsCommandName)
}

func newImportCmd(deps cliDeps, kind importCommand) *cobra.Command {
	cmd := &cobra.Command{
		Use:   string(kind),
		Short: kind.text(messages.SkillsShort, messages.InstructionsShort),
		Long:  kind.text(messages.SkillsLong, messages.InstructionsLong),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.PersistentFlags().Bool("user-config", false, messages.SkillsUserConfigFlag)
	cmd.AddCommand(
		newImportAddCmd(deps, kind),
		newImportRemoveCmd(deps, kind),
		newImportStatusCmd(deps, kind),
		newImportDiffCmd(deps, kind),
		newImportPullCmd(deps, kind),
		newImportResetCmd(deps, kind),
		newImportResolveCmd(deps, kind),
		newImportPushCmd(deps, kind),
	)
	return cmd
}

func newImportDiffCmd(deps cliDeps, kind importCommand) *cobra.Command {
	var from string
	var to string
	cmd := &cobra.Command{
		Use:   messages.SkillsDiffUse,
		Short: kind.text(messages.SkillsDiffShort, messages.InstructionsDiffShort),
		Long:  kind.text(messages.SkillsDiffLong, messages.InstructionsDiffLong),
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(deps, cmd, "diff", false)
			if err != nil {
				return err
			}
			output, err := svc.Diff(cmd.Context(), args[0], from, to)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(output)
			return err
		},
	}
	cmd.Flags().StringVar(&from, "from", "local", messages.SkillsDiffFromFlag)
	cmd.Flags().StringVar(&to, "to", "upstream", messages.SkillsDiffToFlag)
	return cmd
}

func newImportResolveCmd(deps cliDeps, kind importCommand) *cobra.Command {
	return &cobra.Command{
		Use:   messages.SkillsResolveUse,
		Short: kind.text(messages.SkillsResolveShort, messages.InstructionsResolveShort),
		Long:  kind.text(messages.SkillsResolveLong, messages.InstructionsResolveLong),
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(deps, cmd, "resolve", true)
			if err != nil {
				return err
			}
			report, err := svc.Resolve(cmd.Context(), args[0])
			return finishSkillsOperation(cmd, "resolve", report, err)
		},
	}
}

func newImportResetCmd(deps cliDeps, kind importCommand) *cobra.Command {
	var yes bool
	promptFmt := kind.text(messages.SkillsResetConfirmFmt, messages.InstructionsResetConfirmFmt)
	cmd := &cobra.Command{
		Use:   messages.SkillsResetUse,
		Short: kind.text(messages.SkillsResetShort, messages.InstructionsResetShort),
		Long:  kind.text(messages.SkillsResetLong, messages.InstructionsResetLong),
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(deps, cmd, "reset", true)
			if err != nil {
				return err
			}
			if err := confirmSkillsMutation(deps, cmd, "reset", fmt.Sprintf(promptFmt, args[0]), yes); err != nil {
				return err
			}
			report, err := svc.Reset(cmd.Context(), args[0])
			return finishSkillsOperation(cmd, "reset", report, err)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, messages.SkillsYesFlag)
	return cmd
}

func newImportAddCmd(deps cliDeps, kind importCommand) *cobra.Command {
	var opts skillimport.AddOptions
	var yes bool
	promptFmt := kind.text(messages.SkillsAddConfirmFmt, messages.InstructionsAddConfirmFmt)
	cmd := &cobra.Command{
		Use:   kind.text(messages.SkillsAddUse, messages.InstructionsAddUse),
		Short: kind.text(messages.SkillsAddShort, messages.InstructionsAddShort),
		Long:  kind.text(messages.SkillsAddLong, messages.InstructionsAddLong),
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(deps, cmd, "add", true)
			if err != nil {
				return err
			}
			if err := confirmSkillsMutation(deps, cmd, "add", fmt.Sprintf(promptFmt, strings.Join(args[1:], ", "), args[0]), yes); err != nil {
				return err
			}
			opts.Repository = args[0]
			opts.Selectors = args[1:]
			report, err := svc.Add(cmd.Context(), opts)
			return finishSkillsOperation(cmd, "add", report, err)
		},
	}
	if kind == instructionsCommandName {
		cmd.Args = cobra.ExactArgs(2)
		opts.Order = cmd.Flags().Int("order", 0, messages.InstructionsOrderFlag)
		_ = cmd.MarkFlagRequired("order")
	}
	cmd.Flags().StringVar(&opts.Ref, "ref", "", messages.SkillsRefFlag)
	cmd.Flags().StringVar(&opts.Tracking, "tracking", "", messages.SkillsTrackingFlag)
	cmd.Flags().StringVar(&opts.WritePolicy, "write", "", messages.SkillsWriteFlag)
	cmd.Flags().StringVar(&opts.PushRepository, "push-repository", "", messages.SkillsPushRepositoryFlag)
	cmd.Flags().StringVar(&opts.PushBranch, "push-branch", "", messages.SkillsPushBranchFlag)
	cmd.Flags().BoolVar(&yes, "yes", false, messages.SkillsYesFlag)
	return cmd
}

func newImportRemoveCmd(deps cliDeps, kind importCommand) *cobra.Command {
	var yes bool
	promptFmt := kind.text(messages.SkillsRemoveConfirmFmt, messages.InstructionsRemoveConfirmFmt)
	cmd := &cobra.Command{
		Use:   kind.text(messages.SkillsRemoveUse, messages.InstructionsRemoveUse),
		Short: kind.text(messages.SkillsRemoveShort, messages.InstructionsRemoveShort),
		Long:  kind.text(messages.SkillsRemoveLong, messages.InstructionsRemoveLong),
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(deps, cmd, "remove", true)
			if err != nil {
				return err
			}
			if err := confirmSkillsMutation(deps, cmd, "remove", fmt.Sprintf(promptFmt, args[1], args[0]), yes); err != nil {
				return err
			}
			report, err := svc.Remove(cmd.Context(), args[0], args[1])
			return finishSkillsOperation(cmd, "remove", report, err)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, messages.SkillsYesFlag)
	return cmd
}

func newImportStatusCmd(deps cliDeps, kind importCommand) *cobra.Command {
	cmd := &cobra.Command{
		Use:   messages.SkillsStatusUse,
		Short: kind.text(messages.SkillsStatusShort, messages.InstructionsStatusShort),
		Long:  kind.text(messages.SkillsStatusLong, messages.InstructionsStatusLong),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(deps, cmd, "status", false)
			if err != nil {
				return err
			}
			all, _ := cmd.Flags().GetBool("all")
			status, err := svc.Status()
			if err != nil {
				return err
			}
			_, err = io.WriteString(cmd.OutOrStdout(), status.Render(all))
			return err
		},
	}
	cmd.Flags().Bool("all", false, kind.text(messages.SkillsAllFlag, messages.InstructionsAllFlag))
	return cmd
}

func newImportPullCmd(deps cliDeps, kind importCommand) *cobra.Command {
	return &cobra.Command{
		Use:   messages.SkillsPullUse,
		Short: kind.text(messages.SkillsPullShort, messages.InstructionsPullShort),
		Long:  kind.text(messages.SkillsPullLong, messages.InstructionsPullLong),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(deps, cmd, "pull", true)
			if err != nil {
				return err
			}
			report, err := svc.Pull(cmd.Context())
			return finishSkillsOperation(cmd, "pull", report, err)
		},
	}
}

func newImportPushCmd(deps cliDeps, kind importCommand) *cobra.Command {
	var yes bool
	prompt := kind.text(messages.SkillsPushConfirm, messages.InstructionsPushConfirm)
	cmd := &cobra.Command{
		Use:   messages.SkillsPushUse,
		Short: kind.text(messages.SkillsPushShort, messages.InstructionsPushShort),
		Long:  kind.text(messages.SkillsPushLong, messages.InstructionsPushLong),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(deps, cmd, "push", true)
			if err != nil {
				return err
			}
			if err := confirmSkillsMutation(deps, cmd, "push", prompt, yes); err != nil {
				return err
			}
			report, err := svc.Push(cmd.Context())
			return finishSkillsOperation(cmd, "push", report, err)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, messages.SkillsYesFlag)
	return cmd
}

func resolveImportService(deps cliDeps, cmd *cobra.Command, operation string, mutating bool) (*skillimport.Service, error) {
	if isUserConfigCommand(cmd) {
		userDir, err := config.UserConfigDir()
		if err != nil {
			return nil, err
		}
		return skillimport.NewUserConfig(userDir, isInstructionsCommand(cmd)), nil
	}
	roots, err := resolveProjectRoots(deps)
	if err != nil {
		return nil, err
	}
	if mutating {
		if err := refuseLinkedWorktreeMutation(importCommandName(cmd)+" "+operation, roots); err != nil {
			return nil, err
		}
	}
	return importService(cmd, roots.ConfigRoot), nil
}

// confirmSkillsMutation protects persistent configuration changes, destructive
// imported-skill replacement, and remote publication. Interactive calls use a
// default-no prompt; automation must opt in explicitly with --yes.
func confirmSkillsMutation(deps cliDeps, cmd *cobra.Command, operation string, prompt string, yes bool) error {
	if yes {
		return nil
	}
	if !deps.isTerminal() {
		return fmt.Errorf(messages.ImportNonInteractiveRequiresYesFmt, importCommandName(cmd), operation)
	}
	confirmed, err := promptYesNo(newCommandPromptReader(cmd), cmd.OutOrStdout(), prompt, false)
	if err != nil {
		return fmt.Errorf("read al %s %s confirmation: %w", importCommandName(cmd), operation, err)
	}
	if !confirmed {
		return fmt.Errorf(messages.ImportConfirmationDeclinedFmt, importCommandName(cmd), operation)
	}
	return nil
}

// finishSkillsOperation writes the deterministic report and converts partial or
// total failure into a nonzero exit.
//
// A failure that prevented the operation from starting is returned as an
// ordinary error. Once per-skill results exist, the report is printed first so
// the user sees every outcome, and the command exits nonzero without repeating
// the report as an error message.
func finishSkillsOperation(cmd *cobra.Command, operation string, report *skillimport.Report, err error) error {
	opLabel := "al " + importCommandName(cmd) + " " + operation
	if isUserConfigCommand(cmd) {
		opLabel += " --user-config"
	}
	if report != nil && (len(report.Skills) > 0 || len(report.Sources) > 0 || report.ProjectionErr != nil) {
		if _, writeErr := io.WriteString(cmd.OutOrStdout(), report.Render(opLabel)); writeErr != nil {
			return writeErr
		}
		if err != nil {
			return err
		}
		if report.Failed() {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), messages.ImportOperationFailedFmt+"\n", importCommandName(cmd), operation)
			return &SilentExitError{Code: 1}
		}
		return nil
	}
	if err != nil {
		return err
	}
	if report != nil {
		_, writeErr := io.WriteString(cmd.OutOrStdout(), report.Render(opLabel))
		return writeErr
	}
	return nil
}

func isUserConfigCommand(cmd *cobra.Command) bool {
	enabled, _ := cmd.Flags().GetBool("user-config")
	return enabled
}

func isInstructionsCommand(cmd *cobra.Command) bool {
	for c := cmd; c != nil; c = c.Parent() {
		if c.Name() == instructionsCommandName {
			return true
		}
	}
	return false
}
func importCommandName(cmd *cobra.Command) string {
	if isInstructionsCommand(cmd) {
		return instructionsCommandName
	}
	return commandSkills
}
func importService(cmd *cobra.Command, root string) *skillimport.Service {
	if isInstructionsCommand(cmd) {
		return skillimport.NewInstructions(root)
	}
	return skillimport.New(root)
}
