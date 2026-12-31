package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/conn-castle/agent-layer/internal/agentdispatch"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedbridge"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/musepolicy"
	"github.com/conn-castle/agent-layer/internal/quietflag"
	"github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/update"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

// Version, Commit, and BuildDate are overridden at build time.
var (
	Version   = "dev"
	Commit    = unknownVersion
	BuildDate = unknownVersion
)

func main() {
	os.Exit(runWithSignalContext(defaultCLIDeps(), os.Args, os.Stdout, os.Stderr, signal.NotifyContext))
}

// runWithSignalContext executes the CLI with a root context canceled by process signals.
func runWithSignalContext(
	deps cliDeps,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	notifyContext func(context.Context, ...os.Signal) (context.Context, context.CancelFunc),
) int {
	ctx, stop := notifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	restoreSignals := context.AfterFunc(ctx, stop)
	exitCode := 0
	runMain(ctx, deps, args, stdout, stderr, func(code int) { exitCode = code })
	restoreSignals()
	stop()
	return exitCode
}

// SilentExitError reports an exit code without emitting error output.
type SilentExitError struct {
	Code int
}

func (e SilentExitError) Error() string {
	return fmt.Sprintf("exit %d", e.Code)
}

// execute runs the CLI command with the provided args and output writers.
func execute(ctx context.Context, deps cliDeps, args []string, stdout io.Writer, stderr io.Writer) error {
	cmd := newRootCmd(deps)
	cmd.Version = versionString(deps)
	cmd.SetVersionTemplate(messages.VersionTemplate)
	if len(args) > 1 {
		cmd.SetArgs(args[1:])
	}
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	return cmd.ExecuteContext(ctx)
}

// runMain handles version dispatch and executes the CLI, exiting on fatal errors.
func runMain(ctx context.Context, deps cliDeps, args []string, stdout io.Writer, stderr io.Writer, exit func(int)) {
	if len(args) >= 2 && args[1] == isolatedbridge.Command { // #nosec G602 -- length checked before indexing.
		if code := isolatedbridge.Run(ctx, args[2:], stderr); code != 0 {
			exit(code)
		}
		return
	}
	if len(args) == 3 && args[1] == musepolicy.AllowMCPCommand { // #nosec G602 -- exact length checked before indexing.
		err := isolatedbridge.CheckExecutable()
		if err == nil {
			err = musepolicy.AllowMCPServers(strings.Split(args[2], ","), os.Stdin, stdout)
		}
		handleRunError(err, stderr, exit, false)
		return
	}
	if len(args) == 2 && args[1] == update.RefreshCommand { // #nosec G602 -- exact length checked before indexing.
		update.RefreshCache(ctx)
		return
	}
	if len(args) == 2 && args[1] == update.RefreshForkCommand { // #nosec G602 -- exact length checked before indexing.
		deps.spawnDetachedRefresh()
		return
	}
	if len(args) > 1 && isDispatchQuota(args[1:]) {
		handleRunError(deps.execute(ctx, deps, args, stdout, stderr), stderr, exit, false)
		return
	}
	cwd, err := deps.getwd()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		exit(1)
		return
	}
	sys := &startupSystem{deps: deps, cwd: cwd, args: args, stderr: stderr}
	if !shouldBypassDispatch(args) {
		dispatch := deps.maybeExec
		if isDispatchMCPServer(args) {
			dispatch = deps.maybeExecMCPServer
		}
		if handleRunError(dispatch(ctx, sys, args, deps.version, cwd), stderr, exit, true) {
			return
		}
	}
	// This can run git, so a dispatch worker does it after adopting its image lease.
	if len(args) < 2 || firstCommandArg(args[1:]) != agentdispatch.WorkerCommand {
		if handleRunError(versiondispatch.ConfigureDevelopmentEnvironment(sys), stderr, exit, false) {
			return
		}
	}
	if handleRunError(deps.execute(ctx, deps, args, stdout, stderr), stderr, exit, false) {
		return
	}
}

func handleRunError(err error, stderr io.Writer, exit func(int), allowDispatched bool) bool {
	if err == nil {
		return false
	}
	if allowDispatched && errors.Is(err, versiondispatch.ErrDispatched) {
		return true
	}
	var silent *SilentExitError
	if errors.As(err, &silent) {
		exit(silent.Code)
		return true
	}
	var exitCode *clients.ExitCodeError
	if errors.As(err, &exitCode) {
		exit(exitCode.Code)
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		_, _ = fmt.Fprintln(stderr, err)
		code := exitErr.ExitCode()
		if code <= 0 {
			code = 1
		}
		exit(code)
		return true
	}
	_, _ = fmt.Fprintln(stderr, err)
	exit(1)
	return true
}

// shouldBypassDispatch reports whether dispatch should be skipped for this invocation.
// `al init`, `al update`, and `al upgrade` run through the invoking CLI. Global updates
// must operate on the installed binary, while repository upgrade planning must use the
// invoking binary's templates rather than an older repo-pinned version.
func shouldBypassDispatch(args []string) bool {
	if len(args) < 2 {
		return false
	}
	command := firstCommandArg(args[1:])
	// Inspect must never download or cache a pinned binary.
	if command == inspectCommandName || command == commandInit || command == commandUpdate || command == commandUpgrade || command == agentdispatch.WorkerCommand || command == "__dispatch-session-mcp" {
		return true
	}
	if hasUserConfigFlag(args) && (command == commandSkills || command == instructionsCommandName) {
		return true
	}
	return false
}

func hasUserConfigFlag(args []string) bool {
	for i, arg := range args {
		if i == 0 {
			continue
		}
		trimmed := strings.TrimSpace(arg)
		if trimmed == "" {
			continue
		}
		if trimmed == "--" {
			break
		}
		if trimmed == flagUserConfig {
			return true
		}
		if value, ok := strings.CutPrefix(trimmed, flagUserConfigPrefix); ok {
			parsed, err := strconv.ParseBool(value)
			if err == nil && parsed {
				return true
			}
		}
	}
	return false
}

// isDispatchQuota keeps the quota query on the invoking binary, so it
// cannot fetch an older pinned CLI or write to a configured version cache.
func isDispatchQuota(args []string) bool {
	dispatch := false
	for _, arg := range args {
		if _, valid, _ := quietflag.Parse(arg); valid {
			continue
		}
		if dispatch {
			return arg == dispatchQuotaCommand
		}
		if arg != commandDispatch {
			return false
		}
		dispatch = true
	}
	return false
}

// isDispatchMCPServer reports whether args run the hidden MCP server command,
// al dispatch mcp-server. The persistent --quiet flag is the only flag valid
// on that path and may appear anywhere before a "--" terminator, as cobra
// parses it; arguments after the terminator are positional.
func isDispatchMCPServer(args []string) bool {
	if len(args) < 2 {
		return false
	}
	path, err := quietflag.Strip(args[1:])
	if err != nil {
		return false
	}
	if i := slices.Index(path, "--"); i >= 0 {
		path = slices.Delete(path, i, i+1)
	}
	return slices.Equal(path, []string{commandDispatch, dispatchMCPServerCommand})
}

// firstCommandArg extracts the first non-flag token from root command arguments.
func firstCommandArg(args []string) string {
	for idx, arg := range args {
		trimmed := strings.TrimSpace(arg)
		if trimmed == "" {
			continue
		}
		if trimmed == "--" {
			if idx+1 >= len(args) {
				return ""
			}
			return strings.TrimSpace(args[idx+1]) //nolint:gosec // bounds checked on line 124
		}
		if strings.HasPrefix(trimmed, "-") {
			continue
		}
		return trimmed
	}
	return ""
}

// cobraCommandArg returns the command Cobra selects from root arguments. Before
// the command, any flag the root does not define consumes the next argument.
func cobraCommandArg(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return ""
		case arg == "" || arg == "--quiet" || arg == "-q" || arg == "--version" || strings.Contains(arg, "=") && arg[0] == '-':
		case strings.HasPrefix(arg, "--") || len(arg) == 2 && arg[0] == '-':
			i++
		case arg[0] != '-':
			return arg
		}
	}
	return ""
}

// hasQuietFlag reads startup flags without constructing the Cobra tree.
func hasQuietFlag(args []string) bool {
	if len(args) < 2 {
		return false
	}
	args = args[1:]
	command := cobraCommandArg(args)
	switch command {
	case messages.ClaudeUse, messages.CodexUse, messages.VSCodeUse, messages.AntigravityUse,
		messages.CopilotUse, messages.GrokUse, agentMuse, "benchmark":
		_, quiet, _, _ := splitLaunchArgs(args, false)
		return quiet
	}
	quiet := false
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; arg {
		case "--", "--help", "-h":
			return quiet
		case "--version":
			if command != "" { // Only the root's --version is boolean.
				i++
			}
		// Skip separate values even when they look like flags, e.g. --prompt "-q".
		case "--agent", "--allow-skill", "--answers", "--artifact", "--client", "--condition",
			"--continue", "--diff-lines", "--digest", "--expect-account", "--format", "--from",
			"--from-invocation", "--keep", "--lease-fd", "--max-depth", "--mcp-config", "--min-group",
			"--model", "--offset", "--order", "--profile", "--prompt", "--prompt-file", "--push-branch",
			"--push-repository", "--reasoning-effort", "--ref", "--reservation", "--retries", "--role",
			"--root", "--run", "--run-dir", "--sandbox", "--server", "--skill", "--spec", "--timeout",
			"--to", "--tracking", "--write":
			i++
		default:
			for strings.HasPrefix(arg, "-qq") { // Cobra reads -qq as -q -q.
				arg = "-" + arg[2:]
			}
			enabled, valid, err := quietflag.Parse(arg)
			if err != nil {
				return false
			}
			if valid {
				quiet = enabled
			}
		}
	}
	return quiet
}

// startupSystem shares discovery only for the invocation's working directory.
// Keep misses and errors too, so best-effort diagnostics cannot mask a required lookup failure.
type startupSystem struct {
	versiondispatch.RealSystem
	deps     cliDeps
	cwd      string
	discover sync.Once
	roots    root.ProjectRoots
	found    bool
	err      error

	args        []string
	stderr      io.Writer
	diagnostics sync.Once
}

func (s *startupSystem) FindProjectRoots(start string) (root.ProjectRoots, bool, error) {
	if start != s.cwd {
		return s.deps.findProjectRoots(start)
	}
	s.discover.Do(func() {
		s.roots, s.found, s.err = s.deps.findProjectRoots(start)
	})
	return s.roots, s.found, s.err
}

func (s *startupSystem) Stderr() io.Writer {
	s.diagnostics.Do(func() {
		if hasQuietFlag(s.args) || (!hasUserConfigFlag(s.args) && s.quietFromConfig()) {
			s.stderr = io.Discard
		}
	})
	return s.stderr
}

func (s *startupSystem) quietFromConfig() bool {
	roots, found, err := s.FindProjectRoots(s.cwd)
	if err != nil || !found {
		return false
	}
	return quietFromConfigRoot(roots.ConfigRoot)
}

// quietFromConfigRoot reports whether configRoot's config.toml sets
// warnings.noise_mode = "quiet". An unreadable config is not quiet.
func quietFromConfigRoot(configRoot string) bool {
	cfg, err := config.LoadConfigLenient(config.DefaultPaths(configRoot).ConfigPath)
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(cfg.Warnings.NoiseMode), "quiet")
}

// versionString formats the build version with optional commit and build date metadata.
func versionString(deps cliDeps) string {
	meta := []string{}
	if deps.commit != "" && deps.commit != unknownVersion {
		meta = append(meta, fmt.Sprintf(messages.VersionCommitFmt, deps.commit))
	}
	if deps.buildDate != "" && deps.buildDate != unknownVersion {
		meta = append(meta, fmt.Sprintf(messages.VersionBuildFmt, deps.buildDate))
	}
	if len(meta) == 0 {
		return deps.version
	}
	return fmt.Sprintf(messages.VersionFullFmt, deps.version, strings.Join(meta, ", "))
}
