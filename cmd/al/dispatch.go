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
	"github.com/conn-castle/agent-layer/internal/projection"
)

const (
	dispatchStartCommand     = "start"
	dispatchMCPServerCommand = "mcp-server"
	dispatchMCPWorkingDirEnv = "AL_MCP_WORKING_DIR"        //nolint:gosec // Internal working-directory metadata, not a credential.
	dispatchMCPSharedHomeEnv = projection.EnvMCPSharedHome //nolint:gosec // Internal MCP routing marker, not a credential.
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
				roots.LinkedWorktree,
				os.Getenv(dispatchMCPSharedHomeEnv) == "1",
				os.Getenv(config.EnvWorkspaceRoot),
				os.Getenv(dispatchMCPWorkingDirEnv),
			)
			if err != nil {
				return err
			}
			serverEnv := clients.UnsetEnv(clients.UnsetEnv(os.Environ(), dispatchMCPSharedHomeEnv), dispatchMCPWorkingDirEnv)
			return dispatchCommandError(cmd, agentdispatch.RunMCPServer(cmd.Context(), agentdispatch.MCPServerOptions{
				Root: roots.ConfigRoot, WorkspaceRoot: workspaceRoot, WorkDir: workDir, Version: cmd.Root().Version, Env: serverEnv,
			}))
		},
	}
}

// rootedMCPWorkspace resolves the active workspace root and working directory
// for an MCP server or wrapper process started via a rooted launcher script.
//
// Routing rules distinguish worktree-local projections, shared-home
// projections, and checkout-local main projections:
//
//  1. Worktree-local launcher (fallbackLinked == true, i.e. $1 is a linked
//     worktree): keep fallbackWorkspace as the workspace root so an inherited
//     AL_WORKSPACE_ROOT from another window or checkout never overrides it.
//     Refine workDir to mcpWorkingDir only when mcpWorkingDir is inside
//     fallbackWorkspace.
//  2. Shared-home launcher (sharedHome == true, e.g. Antigravity's shared
//     .agy/.../mcp_config.json or main's shared .codex/config.toml when linked
//     worktrees exist): prefer the validated session workspace
//     envWorkspaceRoot (AL_WORKSPACE_ROOT) before spawn cwd, refining workDir
//     to mcpWorkingDir only when mcpWorkingDir belongs to that same workspace
//     (and is not inside a shared provider home directory). Fall back to
//     mcpWorkingDir when envWorkspaceRoot is unset or belongs to another repo,
//     then to fallbackWorkspace.
//  3. Checkout-local main launcher (fallbackLinked == false && !sharedHome,
//     e.g. <main>/.mcp.json or <main>/.vscode/mcp.json): prefer mcpWorkingDir
//     when belonging to configRoot (and not inside a shared provider home),
//     falling back to envWorkspaceRoot for neutral spawn cwds, then
//     fallbackWorkspace.
//
// Malformed linked-worktree metadata in an inspected environment variable
// always fails closed instead of silently falling back to the main checkout.
// Candidates are used verbatim because POSIX paths may legally begin or end
// with whitespace.
func rootedMCPWorkspace(configRoot, fallbackWorkspace, fallbackWorkDir string, fallbackLinked bool, sharedHome bool, envWorkspaceRoot, mcpWorkingDir string) (string, string, error) {
	if fallbackLinked {
		workDir := fallbackWorkDir
		if mcpWorkingDir != "" && filepath.IsAbs(mcpWorkingDir) {
			mcpRoots, mcpFound, mcpErr := findProjectRoots(mcpWorkingDir)
			if mcpErr != nil {
				return "", "", mcpErr
			}
			if mcpFound && clients.SamePath(mcpRoots.WorkspaceRoot, fallbackWorkspace) {
				workDir = filepath.Clean(mcpWorkingDir)
			}
		}
		return fallbackWorkspace, workDir, nil
	}

	if sharedHome {
		if envWorkspaceRoot != "" && filepath.IsAbs(envWorkspaceRoot) {
			envRoots, envFound, envErr := findProjectRoots(envWorkspaceRoot)
			if envErr != nil {
				return "", "", envErr
			}
			if envFound && clients.SamePath(envRoots.ConfigRoot, configRoot) {
				workDir := envRoots.WorkspaceRoot
				if mcpWorkingDir != "" && filepath.IsAbs(mcpWorkingDir) {
					mcpRoots, mcpFound, mcpErr := findProjectRoots(mcpWorkingDir)
					if mcpErr != nil {
						return "", "", mcpErr
					}
					if mcpFound && clients.SamePath(mcpRoots.WorkspaceRoot, envRoots.WorkspaceRoot) && !isSharedProviderHomeDir(configRoot, mcpWorkingDir) {
						workDir = filepath.Clean(mcpWorkingDir)
					}
				}
				return envRoots.WorkspaceRoot, workDir, nil
			}
		}
		if mcpWorkingDir != "" && filepath.IsAbs(mcpWorkingDir) {
			candidateRoots, found, err := findProjectRoots(mcpWorkingDir)
			if err != nil {
				return "", "", err
			}
			if found && clients.SamePath(candidateRoots.ConfigRoot, configRoot) && !isSharedProviderHomeDir(configRoot, mcpWorkingDir) {
				return candidateRoots.WorkspaceRoot, filepath.Clean(mcpWorkingDir), nil
			}
		}
		return fallbackWorkspace, fallbackWorkDir, nil
	}

	if mcpWorkingDir != "" && filepath.IsAbs(mcpWorkingDir) {
		candidateRoots, found, err := findProjectRoots(mcpWorkingDir)
		if err != nil {
			return "", "", err
		}
		if found && clients.SamePath(candidateRoots.ConfigRoot, configRoot) && !isSharedProviderHomeDir(configRoot, mcpWorkingDir) {
			return candidateRoots.WorkspaceRoot, filepath.Clean(mcpWorkingDir), nil
		}
	}
	if envWorkspaceRoot != "" && filepath.IsAbs(envWorkspaceRoot) {
		candidateRoots, found, err := findProjectRoots(envWorkspaceRoot)
		if err != nil {
			return "", "", err
		}
		if found && clients.SamePath(candidateRoots.ConfigRoot, configRoot) {
			return candidateRoots.WorkspaceRoot, candidateRoots.WorkspaceRoot, nil
		}
	}
	return fallbackWorkspace, fallbackWorkDir, nil
}

// isSharedProviderHomeDir reports whether dir lies inside one of main's shared
// repo-local provider home directories (.agy, .codex, .grok-config,
// .claude-config), which should be treated as neutral for shared-home MCP
// workspace routing so AL_WORKSPACE_ROOT still selects the active session's
// worktree if a client spawns an MCP server from its own home directory.
func isSharedProviderHomeDir(configRoot, dir string) bool {
	canonicalDir := clients.ResolvePath(dir)
	for _, homeName := range []string{".agy", ".codex", ".grok-config", ".claude-config"} {
		homePath := clients.ResolvePath(filepath.Join(configRoot, homeName))
		rel, err := filepath.Rel(homePath, canonicalDir)
		if err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))) {
			return true
		}
	}
	return false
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
