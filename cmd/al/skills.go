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

// importCommandSpec holds explicit per-scope CLI metadata for `al skills` and
// `al instructions`.
type importCommandSpec struct {
	instructions bool
	name         string
	short        string
	long         string

	addUse        string
	addShort      string
	addLong       string
	addArgs       cobra.PositionalArgs
	addConfirmFmt string

	removeUse        string
	removeShort      string
	removeLong       string
	removeConfirmFmt string

	statusUse     string
	statusShort   string
	statusLong    string
	statusAllFlag string

	diffUse   string
	diffShort string
	diffLong  string

	pullUse   string
	pullShort string
	pullLong  string

	resetUse        string
	resetShort      string
	resetLong       string
	resetConfirmFmt string

	resolveUse   string
	resolveShort string
	resolveLong  string

	pushUse     string
	pushShort   string
	pushLong    string
	pushConfirm string

	nonInteractiveRequiresYesFmt string
	confirmationDeclinedFmt      string
	operationFailedFmt           string
}

var skillsCommandSpec = importCommandSpec{
	name:                         messages.SkillsUse,
	short:                        messages.SkillsShort,
	long:                         messages.SkillsLong,
	addUse:                       messages.SkillsAddUse,
	addShort:                     messages.SkillsAddShort,
	addLong:                      messages.SkillsAddLong,
	addArgs:                      cobra.MinimumNArgs(2),
	addConfirmFmt:                messages.SkillsAddConfirmFmt,
	removeUse:                    messages.SkillsRemoveUse,
	removeShort:                  messages.SkillsRemoveShort,
	removeLong:                   messages.SkillsRemoveLong,
	removeConfirmFmt:             messages.SkillsRemoveConfirmFmt,
	statusUse:                    messages.SkillsStatusUse,
	statusShort:                  messages.SkillsStatusShort,
	statusLong:                   messages.SkillsStatusLong,
	statusAllFlag:                messages.SkillsAllFlag,
	diffUse:                      messages.SkillsDiffUse,
	diffShort:                    messages.SkillsDiffShort,
	diffLong:                     messages.SkillsDiffLong,
	pullUse:                      messages.SkillsPullUse,
	pullShort:                    messages.SkillsPullShort,
	pullLong:                     messages.SkillsPullLong,
	resetUse:                     messages.SkillsResetUse,
	resetShort:                   messages.SkillsResetShort,
	resetLong:                    messages.SkillsResetLong,
	resetConfirmFmt:              messages.SkillsResetConfirmFmt,
	resolveUse:                   messages.SkillsResolveUse,
	resolveShort:                 messages.SkillsResolveShort,
	resolveLong:                  messages.SkillsResolveLong,
	pushUse:                      messages.SkillsPushUse,
	pushShort:                    messages.SkillsPushShort,
	pushLong:                     messages.SkillsPushLong,
	pushConfirm:                  messages.SkillsPushConfirm,
	nonInteractiveRequiresYesFmt: messages.SkillsNonInteractiveRequiresYesFmt,
	confirmationDeclinedFmt:      messages.SkillsConfirmationDeclinedFmt,
	operationFailedFmt:           messages.SkillsOperationFailedFmt,
}

var instructionsCommandSpec = importCommandSpec{
	instructions:                 true,
	name:                         messages.InstructionsUse,
	short:                        messages.InstructionsShort,
	long:                         messages.InstructionsLong,
	addUse:                       messages.InstructionsAddUse,
	addShort:                     messages.InstructionsAddShort,
	addLong:                      messages.InstructionsAddLong,
	addArgs:                      cobra.ExactArgs(2),
	addConfirmFmt:                messages.InstructionsAddConfirmFmt,
	removeUse:                    messages.InstructionsRemoveUse,
	removeShort:                  messages.InstructionsRemoveShort,
	removeLong:                   messages.InstructionsRemoveLong,
	removeConfirmFmt:             messages.InstructionsRemoveConfirmFmt,
	statusUse:                    messages.InstructionsStatusUse,
	statusShort:                  messages.InstructionsStatusShort,
	statusLong:                   messages.InstructionsStatusLong,
	statusAllFlag:                messages.InstructionsAllFlag,
	diffUse:                      messages.InstructionsDiffUse,
	diffShort:                    messages.InstructionsDiffShort,
	diffLong:                     messages.InstructionsDiffLong,
	pullUse:                      messages.InstructionsPullUse,
	pullShort:                    messages.InstructionsPullShort,
	pullLong:                     messages.InstructionsPullLong,
	resetUse:                     messages.InstructionsResetUse,
	resetShort:                   messages.InstructionsResetShort,
	resetLong:                    messages.InstructionsResetLong,
	resetConfirmFmt:              messages.InstructionsResetConfirmFmt,
	resolveUse:                   messages.InstructionsResolveUse,
	resolveShort:                 messages.InstructionsResolveShort,
	resolveLong:                  messages.InstructionsResolveLong,
	pushUse:                      messages.InstructionsPushUse,
	pushShort:                    messages.InstructionsPushShort,
	pushLong:                     messages.InstructionsPushLong,
	pushConfirm:                  messages.InstructionsPushConfirm,
	nonInteractiveRequiresYesFmt: messages.InstructionsNonInteractiveRequiresYesFmt,
	confirmationDeclinedFmt:      messages.InstructionsConfirmationDeclinedFmt,
	operationFailedFmt:           messages.InstructionsOperationFailedFmt,
}

func (spec importCommandSpec) newService(root string) *skillimport.Service {
	if spec.instructions {
		return skillimport.NewInstructions(root)
	}
	return skillimport.New(root)
}

func (spec importCommandSpec) newUserConfigService(dir string) *skillimport.Service {
	return skillimport.NewUserConfig(dir, spec.instructions)
}

// newSkillsCmd builds the `al skills` command family.
func newSkillsCmd() *cobra.Command { return newImportCmd(skillsCommandSpec) }

// newInstructionsCmd builds the `al instructions` command family.
func newInstructionsCmd() *cobra.Command { return newImportCmd(instructionsCommandSpec) }

func newImportCmd(spec importCommandSpec) *cobra.Command {
	cmd := &cobra.Command{
		Use:   spec.name,
		Short: spec.short,
		Long:  spec.long,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.PersistentFlags().Bool("user-config", false, messages.SkillsUserConfigFlag)
	cmd.AddCommand(
		newImportAddCmd(spec),
		newImportRemoveCmd(spec),
		newImportStatusCmd(spec),
		newImportDiffCmd(spec),
		newImportPullCmd(spec),
		newImportResetCmd(spec),
		newImportResolveCmd(spec),
		newImportPushCmd(spec),
	)
	return cmd
}

func newImportDiffCmd(spec importCommandSpec) *cobra.Command {
	var from string
	var to string
	cmd := &cobra.Command{
		Use:   spec.diffUse,
		Short: spec.diffShort,
		Long:  spec.diffLong,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(cmd, spec, "diff", false)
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

func newImportResolveCmd(spec importCommandSpec) *cobra.Command {
	return &cobra.Command{
		Use:   spec.resolveUse,
		Short: spec.resolveShort,
		Long:  spec.resolveLong,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(cmd, spec, "resolve", true)
			if err != nil {
				return err
			}
			report, err := svc.Resolve(cmd.Context(), args[0])
			return finishSkillsOperation(cmd, spec, "resolve", report, err)
		},
	}
}

func newImportResetCmd(spec importCommandSpec) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   spec.resetUse,
		Short: spec.resetShort,
		Long:  spec.resetLong,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(cmd, spec, "reset", true)
			if err != nil {
				return err
			}
			if err := confirmSkillsMutation(cmd, spec, "reset", fmt.Sprintf(spec.resetConfirmFmt, args[0]), yes); err != nil {
				return err
			}
			report, err := svc.Reset(cmd.Context(), args[0])
			return finishSkillsOperation(cmd, spec, "reset", report, err)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, messages.SkillsYesFlag)
	return cmd
}

func newImportAddCmd(spec importCommandSpec) *cobra.Command {
	var opts skillimport.AddOptions
	var yes bool
	cmd := &cobra.Command{
		Use:   spec.addUse,
		Short: spec.addShort,
		Long:  spec.addLong,
		Args:  spec.addArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(cmd, spec, "add", true)
			if err != nil {
				return err
			}
			if err := confirmSkillsMutation(cmd, spec, "add", fmt.Sprintf(spec.addConfirmFmt, strings.Join(args[1:], ", "), args[0]), yes); err != nil {
				return err
			}
			opts.Repository = args[0]
			opts.Selectors = args[1:]
			if spec.instructions {
				order, _ := cmd.Flags().GetInt("order")
				opts.Order = &order
			}
			report, err := svc.Add(cmd.Context(), opts)
			return finishSkillsOperation(cmd, spec, "add", report, err)
		},
	}
	cmd.Flags().StringVar(&opts.Ref, "ref", "", messages.SkillsRefFlag)
	cmd.Flags().StringVar(&opts.Tracking, "tracking", "", messages.SkillsTrackingFlag)
	cmd.Flags().StringVar(&opts.WritePolicy, "write", "", messages.SkillsWriteFlag)
	cmd.Flags().StringVar(&opts.PushRepository, "push-repository", "", messages.SkillsPushRepositoryFlag)
	cmd.Flags().StringVar(&opts.PushBranch, "push-branch", "", messages.SkillsPushBranchFlag)
	cmd.Flags().BoolVar(&yes, "yes", false, messages.SkillsYesFlag)
	if spec.instructions {
		cmd.Flags().Int("order", 0, messages.InstructionsOrderFlag)
		_ = cmd.MarkFlagRequired("order")
	}
	return cmd
}

func newImportRemoveCmd(spec importCommandSpec) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   spec.removeUse,
		Short: spec.removeShort,
		Long:  spec.removeLong,
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(cmd, spec, "remove", true)
			if err != nil {
				return err
			}
			if err := confirmSkillsMutation(cmd, spec, "remove", fmt.Sprintf(spec.removeConfirmFmt, args[1], args[0]), yes); err != nil {
				return err
			}
			report, err := svc.Remove(cmd.Context(), args[0], args[1])
			return finishSkillsOperation(cmd, spec, "remove", report, err)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, messages.SkillsYesFlag)
	return cmd
}

func newImportStatusCmd(spec importCommandSpec) *cobra.Command {
	cmd := &cobra.Command{
		Use:   spec.statusUse,
		Short: spec.statusShort,
		Long:  spec.statusLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(cmd, spec, "status", false)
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
	cmd.Flags().Bool("all", false, spec.statusAllFlag)
	return cmd
}

func newImportPullCmd(spec importCommandSpec) *cobra.Command {
	return &cobra.Command{
		Use:   spec.pullUse,
		Short: spec.pullShort,
		Long:  spec.pullLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(cmd, spec, "pull", true)
			if err != nil {
				return err
			}
			report, err := svc.Pull(cmd.Context())
			return finishSkillsOperation(cmd, spec, "pull", report, err)
		},
	}
}

func newImportPushCmd(spec importCommandSpec) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   spec.pushUse,
		Short: spec.pushShort,
		Long:  spec.pushLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := resolveImportService(cmd, spec, "push", true)
			if err != nil {
				return err
			}
			if err := confirmSkillsMutation(cmd, spec, "push", spec.pushConfirm, yes); err != nil {
				return err
			}
			report, err := svc.Push(cmd.Context())
			return finishSkillsOperation(cmd, spec, "push", report, err)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, messages.SkillsYesFlag)
	return cmd
}

func resolveImportService(cmd *cobra.Command, spec importCommandSpec, operation string, mutating bool) (*skillimport.Service, error) {
	if isUserConfigCommand(cmd) {
		userDir, err := config.UserConfigDir()
		if err != nil {
			return nil, err
		}
		return spec.newUserConfigService(userDir), nil
	}
	roots, err := resolveProjectRoots()
	if err != nil {
		return nil, err
	}
	if mutating {
		if err := refuseLinkedWorktreeMutation(spec.name+" "+operation, roots); err != nil {
			return nil, err
		}
	}
	return spec.newService(roots.ConfigRoot), nil
}

// confirmSkillsMutation protects persistent configuration changes, destructive
// imported-skill replacement, and remote publication. Interactive calls use a
// default-no prompt; automation must opt in explicitly with --yes.
func confirmSkillsMutation(cmd *cobra.Command, spec importCommandSpec, operation string, prompt string, yes bool) error {
	if yes {
		return nil
	}
	if !isTerminal() {
		return fmt.Errorf("%s", fmt.Sprintf(spec.nonInteractiveRequiresYesFmt, operation))
	}
	confirmed, err := promptYesNo(newCommandPromptReader(cmd), cmd.OutOrStdout(), prompt, false)
	if err != nil {
		return fmt.Errorf("read al %s %s confirmation: %w", spec.name, operation, err)
	}
	if !confirmed {
		return fmt.Errorf(spec.confirmationDeclinedFmt, operation)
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
func finishSkillsOperation(cmd *cobra.Command, spec importCommandSpec, operation string, report *skillimport.Report, err error) error {
	opLabel := "al " + spec.name + " " + operation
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
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), spec.operationFailedFmt+"\n", operation)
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
