package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/agentdispatch"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
)

const (
	dispatchStartCommand     = "start"
	dispatchMCPServerCommand = "mcp-server"
	dispatchMCPWorkingDirEnv = "AL_MCP_WORKING_DIR" //nolint:gosec // Internal working-directory metadata, not a credential.
)

func newDispatchCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:          messages.DispatchUse,
		Short:        messages.DispatchShort,
		Long:         messages.DispatchLong,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newDispatchOptionsCmd(), newDispatchQuotaCmd(), newDispatchReserveCmd(), newDispatchStartCmd(), newDispatchWaitCmd(), newDispatchContinueCmd(), newDispatchCancelCmd(), newDispatchInspectCmd(), newDispatchOutputCmd(), newDispatchMCPServerCmd())
	return cmd
}

// newDispatchMCPServerCmd serves the Agent Dispatch MCP tools over stdio. It is
// hidden because clients launch it from generated MCP configuration; the public
// `al dispatch` surface remains the documented commands.
func newDispatchMCPServerCmd() *cobra.Command {
	return &cobra.Command{
		Use:          dispatchMCPServerCommand,
		Hidden:       true,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			roots, workingDir, err := resolveProjectRootsAndWorkingDir()
			if err != nil {
				return err
			}
			workspaceRoot, workDir, err := rootedMCPWorkspace(
				roots.ConfigRoot,
				roots.WorkspaceRoot,
				workingDir,
				os.Getenv(config.EnvWorkspaceRoot),
				os.Getenv(dispatchMCPWorkingDirEnv),
			)
			if err != nil {
				return err
			}
			return dispatchCommandError(cmd, agentdispatch.RunMCPServer(cmd.Context(), agentdispatch.MCPServerOptions{
				Root: roots.ConfigRoot, WorkspaceRoot: workspaceRoot, WorkDir: workDir, Version: cmd.Root().Version, Env: os.Environ(),
			}))
		},
	}
}

// rootedMCPWorkspace resolves the active workspace root and working directory
// for an MCP server or wrapper process started via a rooted launcher script.
//
// Resolution priority:
//  1. envWorkspaceRoot (AL_WORKSPACE_ROOT), when absolute and belonging to configRoot.
//     If mcpWorkingDir (AL_MCP_WORKING_DIR) is also inside that workspace, workDir
//     is refined to mcpWorkingDir to preserve subdirectory cwd.
//  2. mcpWorkingDir (AL_MCP_WORKING_DIR), when absolute and belonging to configRoot.
//  3. fallbackWorkspace / fallbackWorkDir when the client spawned outside the project.
//
// Malformed linked-worktree metadata in either environment variable always fails
// closed instead of silently falling back to the main checkout. Candidates are
// used verbatim because POSIX paths may legally begin or end with whitespace.
func rootedMCPWorkspace(configRoot, fallbackWorkspace, fallbackWorkDir, envWorkspaceRoot, mcpWorkingDir string) (string, string, error) {
	if envWorkspaceRoot != "" && filepath.IsAbs(envWorkspaceRoot) {
		candidateRoots, found, err := findProjectRoots(envWorkspaceRoot)
		if err != nil {
			return "", "", err
		}
		if found && clients.SamePath(candidateRoots.ConfigRoot, configRoot) {
			workspaceRoot := candidateRoots.WorkspaceRoot
			workDir := workspaceRoot
			if mcpWorkingDir != "" && filepath.IsAbs(mcpWorkingDir) {
				mcpRoots, mcpFound, mcpErr := findProjectRoots(mcpWorkingDir)
				if mcpErr != nil {
					return "", "", mcpErr
				}
				if mcpFound && clients.SamePath(mcpRoots.WorkspaceRoot, workspaceRoot) {
					workDir = filepath.Clean(mcpWorkingDir)
				}
			}
			return workspaceRoot, workDir, nil
		}
	}
	if mcpWorkingDir != "" && filepath.IsAbs(mcpWorkingDir) {
		candidateRoots, found, err := findProjectRoots(mcpWorkingDir)
		if err != nil {
			return "", "", err
		}
		if found && clients.SamePath(candidateRoots.ConfigRoot, configRoot) {
			return candidateRoots.WorkspaceRoot, filepath.Clean(mcpWorkingDir), nil
		}
	}
	return fallbackWorkspace, fallbackWorkDir, nil
}

// rootedMCPWorkingDir preserves the MCP client's original cwd when it belongs
// to the same Agent Layer project. Clients that start the server elsewhere use
// the canonical root embedded by sync instead.
func rootedMCPWorkingDir(root string, fallback string, candidate string) string {
	_, workDir, err := rootedMCPWorkspace(root, root, fallback, "", candidate)
	if err != nil {
		return fallback
	}
	return workDir
}

func newDispatchOptionsCmd() *cobra.Command {
	return &cobra.Command{
		Use:          messages.DispatchOptionsUse,
		Short:        messages.DispatchOptionsShort,
		Long:         messages.DispatchOptionsLong,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			roots, err := resolveProjectRoots()
			if err != nil {
				return err
			}
			return dispatchCommandError(cmd, agentdispatch.WriteOptions(agentdispatch.OptionsRequest{
				Context: cmd.Context(), Root: roots.ConfigRoot, WorkspaceRoot: roots.WorkspaceRoot, Env: os.Environ(), Stdout: cmd.OutOrStdout(),
			}))
		},
	}
}

func newDispatchReserveCmd() *cobra.Command {
	var continueHandle string
	cmd := &cobra.Command{
		Use:          "reserve",
		Short:        messages.DispatchReserveShort,
		Long:         messages.DispatchReserveLong,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			roots, err := resolveProjectRoots()
			if err != nil {
				return err
			}
			opts := agentdispatch.ReserveOptions{Root: roots.ConfigRoot, Stdout: cmd.OutOrStdout(), Env: os.Environ()}
			// A present but empty --continue (such as an unset shell variable)
			// must fail instead of allocating a fresh start reservation.
			if cmd.Flags().Changed("continue") {
				opts.ContinueHandle = &continueHandle
			}
			return dispatchCommandError(cmd, agentdispatch.Reserve(opts))
		},
	}
	cmd.Flags().StringVar(&continueHandle, "continue", "", messages.DispatchReserveContinueFlag)
	return cmd
}

func newDispatchStartCmd() *cobra.Command {
	var agent, model, effort, role, skill, prompt, promptFile, reservation string
	var maxDepth int
	var mcpConfigs []string
	cmd := &cobra.Command{
		Use:          dispatchStartCommand,
		Short:        "Start a new asynchronous agent conversation",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			roots, workingDir, err := resolveProjectRootsAndWorkingDir()
			if err != nil {
				return err
			}
			opts := agentdispatch.StartOptions{
				Context: cmd.Context(), Root: roots.ConfigRoot, WorkspaceRoot: roots.WorkspaceRoot, WorkDir: workingDir, Agent: agent, Model: model,
				ReasoningEffort: effort, Role: role, Skill: skill, Prompt: prompt, PromptFile: promptFile,
				MCPConfigs: mcpConfigs,
				Stdout:     cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr(), Env: os.Environ(),
			}
			if cmd.Flags().Changed("max-depth") {
				opts.MaxDepth = &maxDepth
			}
			// A present but empty --reservation (such as an unset shell
			// variable) must fail as unknown, never fall back to a plain start.
			if cmd.Flags().Changed("reservation") {
				opts.Reservation = &reservation
			}
			return dispatchCommandError(cmd, agentdispatch.Start(opts))
		},
	}
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return dispatchCommandError(cmd, &agentdispatch.ExitError{Code: agentdispatch.ExitUsage, Message: err.Error()})
	})
	cmd.Flags().StringVar(&agent, "agent", "", messages.DispatchAgentFlag)
	cmd.Flags().StringVar(&model, "model", "", messages.DispatchModelFlag)
	cmd.Flags().StringVar(&effort, "reasoning-effort", "", messages.DispatchReasoningEffortFlag)
	cmd.Flags().StringVar(&role, "role", "", messages.DispatchRoleFlag)
	cmd.Flags().StringVar(&skill, "skill", "", messages.DispatchSkillFlag)
	cmd.Flags().IntVar(&maxDepth, "max-depth", 0, messages.DispatchMaxDepthFlag)
	cmd.Flags().StringVar(&reservation, "reservation", "", messages.DispatchReservationFlag)
	cmd.Flags().StringArrayVar(&mcpConfigs, "mcp-config", nil, messages.DispatchMCPConfigFlag)
	addDispatchPromptFlags(cmd, &prompt, &promptFile)
	return cmd
}

func newDispatchWaitCmd() *cobra.Command {
	var condition string
	cmd := &cobra.Command{
		Use: "wait <handle-or-invocation-id>", Short: messages.DispatchWaitShort, Long: messages.DispatchWaitLong,
		Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			roots, err := resolveProjectRoots()
			if err != nil {
				return err
			}
			return dispatchCommandError(cmd, agentdispatch.Wait(agentdispatch.WaitRequest{
				Context: cmd.Context(), Root: roots.ConfigRoot, ID: args[0], Condition: condition, Stdout: cmd.OutOrStdout(),
			}))
		},
	}
	cmd.Flags().StringVar(&condition, "condition", "", "Wait until terminal (default) or termination_confirmed")
	return cmd
}

func newDispatchContinueCmd() *cobra.Command {
	var prompt, promptFile, reservation string
	cmd := &cobra.Command{
		Use: "continue [<handle>]", Short: "Continue a terminal agent conversation or launch a continuation reservation",
		Args: cobra.MaximumNArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			roots, workingDir, err := resolveProjectRootsAndWorkingDir()
			if err != nil {
				return err
			}
			opts := agentdispatch.ContinueOptions{
				Context: cmd.Context(), Root: roots.ConfigRoot, WorkspaceRoot: roots.WorkspaceRoot, WorkDir: workingDir, Prompt: prompt,
				PromptFile: promptFile, Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr(), Env: os.Environ(),
			}
			if len(args) == 1 {
				if strings.TrimSpace(args[0]) == "" {
					return dispatchCommandError(cmd, &agentdispatch.ExitError{Code: agentdispatch.ExitUsage, Message: "dispatch continue handle cannot be empty"})
				}
				opts.Handle = args[0]
			}
			// A present but empty --reservation (such as an unset shell
			// variable) must fail as unknown, never fall back to a plain continue.
			if cmd.Flags().Changed("reservation") {
				opts.Reservation = &reservation
			} else if len(args) == 0 {
				return dispatchCommandError(cmd, &agentdispatch.ExitError{Code: agentdispatch.ExitUsage, Message: "dispatch continue requires a conversation handle or --reservation <invocation-id>"})
			}
			return dispatchCommandError(cmd, agentdispatch.Continue(opts))
		},
	}
	cmd.Flags().StringVar(&reservation, "reservation", "", messages.DispatchContinueReservationFlag)
	addDispatchPromptFlags(cmd, &prompt, &promptFile)
	return cmd
}

func newDispatchCancelCmd() *cobra.Command {
	return &cobra.Command{
		Use: "cancel <handle-or-invocation-id>", Short: "Cancel one running or unconfirmed invocation",
		Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			roots, err := resolveProjectRoots()
			if err != nil {
				return err
			}
			return dispatchCommandError(cmd, agentdispatch.Cancel(agentdispatch.CancelRequest{Root: roots.ConfigRoot, ID: args[0], Stdout: cmd.OutOrStdout(), Env: os.Environ()}))
		},
	}
}

func newDispatchInspectCmd() *cobra.Command {
	return &cobra.Command{
		Use: "inspect <handle-or-invocation-id>", Short: "Observe one invocation without waiting",
		Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			roots, err := resolveProjectRoots()
			if err != nil {
				return err
			}
			return dispatchCommandError(cmd, agentdispatch.Inspect(agentdispatch.InspectRequest{Root: roots.ConfigRoot, ID: args[0], Stdout: cmd.OutOrStdout()}))
		},
	}
}

func newDispatchOutputCmd() *cobra.Command {
	var artifact string
	var offset int64
	var tail bool
	cmd := &cobra.Command{
		Use: "output <handle-or-invocation-id>", Short: "Read bounded final or partial output",
		Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			roots, err := resolveProjectRoots()
			if err != nil {
				return err
			}
			return dispatchCommandError(cmd, agentdispatch.Output(agentdispatch.OutputRequest{
				Root: roots.ConfigRoot, ID: args[0], Artifact: artifact, Offset: offset, Tail: tail, Stdout: cmd.OutOrStdout(),
			}))
		},
	}
	cmd.Flags().StringVar(&artifact, "artifact", "", "Output name (final_answer or events)")
	cmd.Flags().Int64Var(&offset, "offset", 0, "Byte cursor from a previous next_offset")
	cmd.Flags().BoolVar(&tail, "tail", false, "Read the last bounded page (incompatible with offset)")
	_ = cmd.MarkFlagRequired("artifact")
	return cmd
}

func addDispatchPromptFlags(cmd *cobra.Command, prompt *string, promptFile *string) {
	cmd.Flags().StringVar(prompt, "prompt", "", "Prompt text")
	cmd.Flags().StringVar(promptFile, "prompt-file", "", "Path to a file containing the prompt")
}

func newDispatchWorkerCmd() *cobra.Command {
	var root, runID string
	cmd := &cobra.Command{
		Use:    "__dispatch-worker",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			gate := os.NewFile(3, "dispatch-worker-gate")
			if gate == nil {
				return errors.New("dispatch worker gate is unavailable")
			}
			defer func() { _ = gate.Close() }()
			return agentdispatch.RunWorker(root, runID, gate)
		},
	}
	cmd.Flags().StringVar(&root, "root", "", "")
	cmd.Flags().StringVar(&runID, "run", "", "")
	_ = cmd.MarkFlagRequired("root")
	_ = cmd.MarkFlagRequired("run")
	return cmd
}

func newDispatchSessionMCPCmd() *cobra.Command {
	var runDir, server, specPath, digest string
	var verifyHandshake bool
	cmd := &cobra.Command{
		Use:          "__dispatch-session-mcp",
		Hidden:       true,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(_ *cobra.Command, _ []string) error {
			return agentdispatch.RunSessionMCPServerWithOptions(runDir, server, specPath, digest, verifyHandshake)
		},
	}
	cmd.Flags().StringVar(&runDir, "run-dir", "", "")
	cmd.Flags().StringVar(&server, "server", "", "")
	cmd.Flags().StringVar(&specPath, "spec", "", "")
	cmd.Flags().StringVar(&digest, "digest", "", "")
	cmd.Flags().BoolVar(&verifyHandshake, "verify-handshake", false, "")
	_ = cmd.MarkFlagRequired("run-dir")
	_ = cmd.MarkFlagRequired("server")
	_ = cmd.MarkFlagRequired("spec")
	_ = cmd.MarkFlagRequired("digest")
	return cmd
}

func dispatchCommandError(cmd *cobra.Command, err error) error {
	if err == nil {
		return nil
	}
	var dispatchErr *agentdispatch.ExitError
	if errors.As(err, &dispatchErr) {
		if _, writeErr := fmt.Fprintln(cmd.ErrOrStderr(), dispatchErr.Error()); writeErr != nil {
			return writeErr
		}
		return &SilentExitError{Code: dispatchErr.Code}
	}
	return err
}
