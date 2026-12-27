package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/projection"
)

const mcpExecCommand = "__mcp-exec"

var mcpExecSyscall = syscall.Exec

// newMCPExecCmd executes one configured stdio MCP server resolved against the
// active workspace (main checkout or linked Git worktree). Shared-home clients
// like Antigravity invoke this hidden wrapper so ${AL_REPO_ROOT} resolves per
// active session without embedding secrets into shared MCP config or argv.
func newMCPExecCmd() *cobra.Command {
	var client, serverID string
	cmd := &cobra.Command{
		Use:          mcpExecCommand,
		Hidden:       true,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runMCPExec(strings.TrimSpace(client), strings.TrimSpace(serverID))
		},
	}
	cmd.Flags().StringVar(&client, "client", "", "Target client identifier")
	cmd.Flags().StringVar(&serverID, "server", "", "Configured MCP server identifier")
	return cmd
}

func runMCPExec(client, serverID string) error {
	if client == "" || serverID == "" {
		return fmt.Errorf("%s requires --client and --server", mcpExecCommand)
	}
	roots, workingDir, err := resolveProjectRootsAndWorkingDir()
	if err != nil {
		return err
	}
	workspaceRoot, workDir, err := rootedMCPWorkspace(
		roots.ConfigRoot,
		roots.WorkspaceRoot,
		workingDir,
		roots.LinkedWorktree,
		true,
		os.Getenv(config.EnvWorkspaceRoot),
		os.Getenv(dispatchMCPWorkingDirEnv),
	)
	if err != nil {
		return err
	}
	// A stdio launch needs only config.toml and .env, not instructions, skills, or command approvals.
	fsys := os.DirFS(roots.ConfigRoot)
	paths := config.DefaultPaths(roots.ConfigRoot)
	if err := fsutil.RequireRealDirectory(paths.BaseDir); err != nil {
		return err
	}
	cfg, err := config.LoadConfigFS(fsys, roots.ConfigRoot, paths.ConfigPath)
	if err != nil {
		return err
	}
	projectEnv, err := config.LoadEnvFS(fsys, roots.ConfigRoot, paths.EnvPath)
	if err != nil {
		return err
	}
	project := &config.ProjectConfig{Config: *cfg, Env: config.WithBuiltInEnv(projectEnv, workspaceRoot), Root: roots.ConfigRoot, WorkspaceRoot: workspaceRoot}
	server, found, err := projection.ResolveSingleClientServer(project.Config, client, serverID, project.PlaceholderEnv(), nil)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("MCP server %q is not enabled for client %q", serverID, client)
	}
	if server.Transport != config.TransportStdio {
		return fmt.Errorf("MCP server %q uses unsupported transport %q for %s", serverID, server.Transport, mcpExecCommand)
	}

	parentEnv := os.Environ()
	env := clients.BuildEnv(parentEnv, project.Env, nil)
	if active, ok := clients.GetEnv(parentEnv, clients.EnvDispatchActive); ok {
		env = clients.SetUniqueEnv(env, clients.EnvDispatchActive, active)
	}
	if maxDepth, ok := clients.GetEnv(parentEnv, clients.EnvDispatchMaxDepth); ok {
		env = clients.SetUniqueEnv(env, clients.EnvDispatchMaxDepth, maxDepth)
	}
	env = clients.UnsetEnv(env, dispatchMCPWorkingDirEnv)
	env = clients.UnsetEnv(env, dispatchMCPSharedHomeEnv)
	if config.UsesAPIKeyAuth(project.Config, client) {
		env = config.WithoutAPIKeyEnvVars(env)
	} else {
		env = config.WithoutAgentAPIKeyEnvVars(env)
	}
	envKeys := make([]string, 0, len(server.Env))
	for k := range server.Env {
		envKeys = append(envKeys, k)
	}
	slices.Sort(envKeys)
	for _, k := range envKeys {
		env = clients.SetUniqueEnv(env, k, server.Env[k])
	}

	if err := os.Chdir(workDir); err != nil {
		return fmt.Errorf("change directory to %s: %w", workDir, err)
	}
	secrets := config.CollectAPIKeySecrets(parentEnv, project.Env)
	execPath, err := resolveMCPExecPath(server.Command, env)
	if err != nil {
		return fmt.Errorf("resolve MCP server %q command %q: %s", serverID, config.RedactSecrets(server.Command, secrets...), config.RedactSecrets(err.Error(), secrets...))
	}
	argv := make([]string, 0, 1+len(server.Args))
	argv = append(argv, server.Command)
	argv = append(argv, server.Args...)
	if err := mcpExecSyscall(execPath, argv, env); err != nil {
		return fmt.Errorf("%s", config.RedactSecrets(err.Error(), secrets...))
	}
	return nil
}

func resolveMCPExecPath(command string, env []string) (string, error) {
	if command == "" {
		return "", fmt.Errorf("command is empty")
	}
	if filepath.IsAbs(command) {
		return command, nil
	}
	if strings.ContainsRune(command, os.PathSeparator) || strings.ContainsRune(command, '/') {
		return filepath.Abs(command)
	}
	if pathEnv, ok := clients.GetEnv(env, "PATH"); ok && pathEnv != os.Getenv("PATH") {
		if err := os.Setenv("PATH", pathEnv); err != nil {
			return "", err
		}
	}
	return exec.LookPath(command)
}
