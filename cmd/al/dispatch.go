package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/agentdispatch"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/mcpserver"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/imagelease"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

const (
	dispatchStartCommand     = "start"
	dispatchSandboxFlag      = "sandbox"
	dispatchMCPServerCommand = "mcp-server"
	dispatchMCPWorkingDirEnv = "AL_MCP_WORKING_DIR"        //nolint:gosec // Internal working-directory metadata, not a credential.
	dispatchMCPSharedHomeEnv = projection.EnvMCPSharedHome //nolint:gosec // Internal MCP routing marker, not a credential.
)

func newDispatchCmd(deps cliDeps) *cobra.Command {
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
	cmd.AddCommand(newDispatchOptionsCmd(deps), newDispatchQuotaCmd(deps), newDispatchReserveCmd(deps), newDispatchStartCmd(deps), newDispatchWaitCmd(deps), newDispatchContinueCmd(deps), newDispatchForkCmd(deps), newDispatchSteerCmd(deps), newDispatchCancelCmd(deps), newDispatchInspectCmd(deps), newDispatchOutputCmd(deps), newDispatchMCPServerCmd(deps))
	return cmd
}

// newDispatchMCPServerCmd serves the Agent Dispatch MCP tools over stdio. It is
// hidden because clients launch it from generated MCP configuration; the public
// `al dispatch` surface remains the documented commands.
func newDispatchMCPServerCmd(deps cliDeps) *cobra.Command {
	return &cobra.Command{
		Use:          dispatchMCPServerCommand,
		Hidden:       true,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			roots, workingDir, err := resolveProjectRootsAndWorkingDir(deps)
			if err != nil {
				return err
			}
			workspaceRoot, workDir, err := rootedMCPWorkspace(
				deps,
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
			return dispatchCommandError(cmd, deps.runDispatchMCPServer(cmd.Context(), mcpserver.Options{
				Root: roots.ConfigRoot, WorkspaceRoot: workspaceRoot, WorkDir: workDir, Version: cmd.Root().Version, Env: serverEnv,
			}))
		},
	}
}

// rootedMCPWorkspace resolves the active workspace root and working directory
// for an MCP server or wrapper process started via a rooted launcher script.
func rootedMCPWorkspace(deps cliDeps, configRoot, fallbackWorkspace, fallbackWorkDir string, fallbackLinked, sharedHome bool, envWorkspaceRoot, mcpWorkingDir string) (string, string, error) {
	lookup := func(dir string, skipSharedHome bool) (string, bool, error) {
		if dir == "" || !filepath.IsAbs(dir) {
			return "", false, nil
		}
		roots, found, err := deps.findProjectRoots(dir)
		if err != nil {
			return "", false, err
		}
		if !found || !providerhome.SamePath(roots.ConfigRoot, configRoot) || (skipSharedHome && providerhome.IsSharedHomeDir(configRoot, dir)) {
			return "", false, nil
		}
		return roots.WorkspaceRoot, true, nil
	}

	if fallbackLinked {
		workDir := fallbackWorkDir
		if ws, ok, err := lookup(mcpWorkingDir, false); err != nil {
			return "", "", err
		} else if ok && providerhome.SamePath(ws, fallbackWorkspace) {
			workDir = filepath.Clean(mcpWorkingDir)
		}
		return fallbackWorkspace, workDir, nil
	}

	if sharedHome {
		if envWS, ok, err := lookup(envWorkspaceRoot, false); err != nil {
			return "", "", err
		} else if ok {
			workDir := envWS
			if mcpWS, mcpOK, mcpErr := lookup(mcpWorkingDir, true); mcpErr != nil {
				return "", "", mcpErr
			} else if mcpOK && providerhome.SamePath(mcpWS, envWS) {
				workDir = filepath.Clean(mcpWorkingDir)
			}
			return envWS, workDir, nil
		}
		if mcpWS, ok, err := lookup(mcpWorkingDir, true); err != nil {
			return "", "", err
		} else if ok {
			return mcpWS, filepath.Clean(mcpWorkingDir), nil
		}
		return fallbackWorkspace, fallbackWorkDir, nil
	}

	if mcpWS, ok, err := lookup(mcpWorkingDir, true); err != nil {
		return "", "", err
	} else if ok {
		return mcpWS, filepath.Clean(mcpWorkingDir), nil
	}
	if envWS, ok, err := lookup(envWorkspaceRoot, false); err != nil {
		return "", "", err
	} else if ok {
		return envWS, envWS, nil
	}
	return fallbackWorkspace, fallbackWorkDir, nil
}

func newDispatchOptionsCmd(deps cliDeps) *cobra.Command {
	var noLiveModels bool
	cmd := &cobra.Command{
		Use:          messages.DispatchOptionsUse,
		Short:        messages.DispatchOptionsShort,
		Long:         messages.DispatchOptionsLong,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			roots, err := resolveProjectRoots(deps)
			if err != nil {
				return err
			}
			return dispatchCommandError(cmd, agentdispatch.WriteOptions(agentdispatch.OptionsRequest{
				Context: cmd.Context(), Root: roots.ConfigRoot, WorkspaceRoot: roots.WorkspaceRoot,
				Env: os.Environ(), Stdout: cmd.OutOrStdout(), NoLiveModels: noLiveModels,
			}))
		},
	}
	cmd.Flags().BoolVar(&noLiveModels, "no-live-models", false, messages.DispatchNoLiveModelsFlag)
	return cmd
}

func newDispatchReserveCmd(deps cliDeps) *cobra.Command {
	var continueHandle string
	cmd := &cobra.Command{
		Use:          "reserve",
		Short:        messages.DispatchReserveShort,
		Long:         messages.DispatchReserveLong,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			roots, err := resolveProjectRoots(deps)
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

func newDispatchStartCmd(deps cliDeps) *cobra.Command {
	var agent, model, effort, role, skill, prompt, promptFile, reservation, sandbox string
	var maxDepth int
	var mcpConfigs, allowSkills []string
	var noSkills bool
	cmd := &cobra.Command{
		Use:          dispatchStartCommand,
		Short:        "Start a new asynchronous agent conversation",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if noSkills && cmd.Flags().Changed("allow-skill") {
				return dispatchCommandError(cmd, &agentdispatch.ExitError{Code: agentdispatch.ExitUsage, Message: "--no-skills cannot be combined with --allow-skill"})
			}
			if err := requireDispatchSandboxValue(cmd, sandbox); err != nil {
				return err
			}
			roots, workingDir, err := resolveProjectRootsAndWorkingDir(deps)
			if err != nil {
				return err
			}
			opts := agentdispatch.StartOptions{
				Context: cmd.Context(), Root: roots.ConfigRoot, WorkspaceRoot: roots.WorkspaceRoot, WorkDir: workingDir, Agent: agent, Model: model,
				ReasoningEffort: effort, Role: role, Skill: skill, Sandbox: sandbox, Prompt: prompt, PromptFile: promptFile,
				MCPConfigs: mcpConfigs,
				Stdout:     cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr(), Env: os.Environ(),
			}
			if noSkills {
				empty := []string{}
				opts.AllowedSkills = &empty
			} else if cmd.Flags().Changed("allow-skill") {
				copied := slices.Clone(allowSkills)
				opts.AllowedSkills = &copied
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
	cmd.Flags().StringArrayVar(&allowSkills, "allow-skill", nil, messages.DispatchAllowSkillFlag)
	cmd.Flags().BoolVar(&noSkills, "no-skills", false, messages.DispatchNoSkillsFlag)
	cmd.Flags().IntVar(&maxDepth, "max-depth", 0, messages.DispatchMaxDepthFlag)
	cmd.Flags().StringVar(&reservation, "reservation", "", messages.DispatchReservationFlag)
	cmd.Flags().StringArrayVar(&mcpConfigs, "mcp-config", nil, messages.DispatchMCPConfigFlag)
	cmd.Flags().StringVar(&sandbox, dispatchSandboxFlag, "", messages.DispatchSandboxFlag)
	addDispatchPromptFlags(cmd, &prompt, &promptFile)
	return cmd
}

// requireDispatchSandboxValue rejects a present but empty --sandbox (such as
// an unset shell variable), which must never fall back to the host sandbox.
func requireDispatchSandboxValue(cmd *cobra.Command, sandbox string) error {
	if cmd.Flags().Changed(dispatchSandboxFlag) && strings.TrimSpace(sandbox) == "" {
		return dispatchCommandError(cmd, &agentdispatch.ExitError{Code: agentdispatch.ExitUsage, Message: fmt.Sprintf("--sandbox cannot be empty; expected %q or %q", agentdispatch.SandboxHost, agentdispatch.SandboxIsolated)})
	}
	return nil
}

func newDispatchWaitCmd(deps cliDeps) *cobra.Command {
	var condition string
	cmd := &cobra.Command{
		Use: "wait <handle-or-invocation-id>", Short: messages.DispatchWaitShort, Long: messages.DispatchWaitLong,
		Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			roots, err := resolveProjectRoots(deps)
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

func newDispatchForkCmd(deps cliDeps) *cobra.Command {
	var prompt, promptFile, from, sandbox string
	cmd := &cobra.Command{Use: "fork <handle>", Short: "Start an independent conversation from a completed invocation", Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireDispatchSandboxValue(cmd, sandbox); err != nil {
				return err
			}
			roots, _, err := resolveProjectRootsAndWorkingDir(deps)
			if err != nil {
				return err
			}
			opts := agentdispatch.ForkOptions{Context: cmd.Context(), Root: roots.ConfigRoot, Handle: args[0], Sandbox: sandbox, Prompt: prompt, PromptFile: promptFile, Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr(), Env: os.Environ()}
			if cmd.Flags().Changed("from-invocation") {
				opts.FromInvocationID = &from
			}
			return dispatchCommandError(cmd, agentdispatch.Fork(opts))
		}}
	cmd.Flags().StringVar(&from, "from-invocation", "", "Completed source invocation UUID (default latest completed)")
	cmd.Flags().StringVar(&sandbox, dispatchSandboxFlag, "", messages.DispatchForkSandboxFlag)
	addDispatchPromptFlags(cmd, &prompt, &promptFile)
	return cmd
}

func newDispatchContinueCmd(deps cliDeps) *cobra.Command {
	var prompt, promptFile, reservation, sandbox string
	cmd := &cobra.Command{
		Use: "continue [<handle>]", Short: "Continue a terminal agent conversation or launch a continuation reservation",
		Args: cobra.MaximumNArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireDispatchSandboxValue(cmd, sandbox); err != nil {
				return err
			}
			roots, workingDir, err := resolveProjectRootsAndWorkingDir(deps)
			if err != nil {
				return err
			}
			opts := agentdispatch.ContinueOptions{
				Context: cmd.Context(), Root: roots.ConfigRoot, WorkspaceRoot: roots.WorkspaceRoot, WorkDir: workingDir, Sandbox: sandbox, Prompt: prompt,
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
	cmd.Flags().StringVar(&sandbox, dispatchSandboxFlag, "", messages.DispatchContinueSandboxFlag)
	addDispatchPromptFlags(cmd, &prompt, &promptFile)
	return cmd
}

func newDispatchSteerCmd(deps cliDeps) *cobra.Command {
	var prompt, promptFile string
	cmd := &cobra.Command{
		Use: "steer <handle-or-invocation-id>", Short: messages.DispatchSteerShort, Long: messages.DispatchSteerLong,
		Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			roots, workingDir, err := resolveProjectRootsAndWorkingDir(deps)
			if err != nil {
				return err
			}
			return dispatchCommandError(cmd, agentdispatch.Steer(agentdispatch.SteerOptions{ID: args[0], ContinueOptions: agentdispatch.ContinueOptions{
				Context: cmd.Context(), Root: roots.ConfigRoot, WorkspaceRoot: roots.WorkspaceRoot, WorkDir: workingDir, Prompt: prompt,
				PromptFile: promptFile, Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr(), Env: os.Environ(),
			}}))
		},
	}
	addDispatchPromptFlags(cmd, &prompt, &promptFile)
	return cmd
}

func newDispatchCancelCmd(deps cliDeps) *cobra.Command {
	return &cobra.Command{
		Use: "cancel <handle-or-invocation-id>", Short: "Cancel one running or unconfirmed invocation",
		Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			roots, err := resolveProjectRoots(deps)
			if err != nil {
				return err
			}
			return dispatchCommandError(cmd, agentdispatch.Cancel(agentdispatch.CancelRequest{Root: roots.ConfigRoot, ID: args[0], Stdout: cmd.OutOrStdout(), Env: os.Environ()}))
		},
	}
}

func newDispatchInspectCmd(deps cliDeps) *cobra.Command {
	return &cobra.Command{
		Use: "inspect <handle-or-invocation-id>", Short: "Observe one invocation without waiting",
		Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			roots, err := resolveProjectRoots(deps)
			if err != nil {
				return err
			}
			return dispatchCommandError(cmd, agentdispatch.Inspect(agentdispatch.InspectRequest{Root: roots.ConfigRoot, ID: args[0], Stdout: cmd.OutOrStdout()}))
		},
	}
}

func newDispatchOutputCmd(deps cliDeps) *cobra.Command {
	var artifact string
	var offset int64
	var tail bool
	cmd := &cobra.Command{
		Use: "output <handle-or-invocation-id>", Short: "Read bounded final or partial output",
		Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			roots, err := resolveProjectRoots(deps)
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

func newDispatchWorkerCmd(deps cliDeps) *cobra.Command {
	var root, runID string
	var leaseFD int
	cmd := &cobra.Command{
		Use:    agentdispatch.WorkerCommand,
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			// Adopt first: until then, child processes would inherit the lease.
			imagelease.AdoptFD(leaseFD)
			if err := versiondispatch.ConfigureDevelopmentEnvironment(versiondispatch.RealSystem{}); err != nil {
				return err
			}
			gate := os.NewFile(3, "dispatch-worker-gate")
			if gate == nil {
				return errors.New("dispatch worker gate is unavailable")
			}
			defer func() { _ = gate.Close() }()
			return agentdispatch.RunWorker(root, runID, gate, deps.version)
		},
	}
	cmd.Flags().StringVar(&root, "root", "", "")
	cmd.Flags().StringVar(&runID, "run", "", "")
	cmd.Flags().IntVar(&leaseFD, "lease-fd", 0, "")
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
