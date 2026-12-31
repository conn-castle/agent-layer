package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/probe"
	"github.com/conn-castle/agent-layer/internal/probe/antigravity"
	"github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/update"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

func TestMainVersion(t *testing.T) {
	var out bytes.Buffer
	if err := execute(context.Background(), defaultCLIDeps(), []string{"al", "--version"}, &out, &out); err != nil {
		t.Fatalf("execute error: %v", err)
	}
	if !strings.Contains(out.String(), Version) {
		t.Fatalf("expected version output, got %q", out.String())
	}
}

func TestRunMainSuccess(t *testing.T) {
	deps := defaultCLIDeps()
	deps.maybeExec = func(context.Context, versiondispatch.System, []string, string, string) error {
		return nil
	}

	var out bytes.Buffer
	called := false
	runMain(context.Background(), deps, []string{"al", "--version"}, &out, &out, func(code int) {
		called = true
	})
	if called {
		t.Fatalf("unexpected exit")
	}
}

func TestRunMainError(t *testing.T) {
	deps := defaultCLIDeps()
	deps.maybeExec = func(context.Context, versiondispatch.System, []string, string, string) error {
		return nil
	}

	var out bytes.Buffer
	code := 0
	runMain(context.Background(), deps, []string{"al", "unknown"}, &out, &out, func(exitCode int) {
		code = exitCode
	})
	if code != 1 {
		t.Fatalf("expected exit code 1, got %d", code)
	}
	if !strings.Contains(out.String(), "unknown command") {
		t.Fatalf("expected error output, got %q", out.String())
	}
}

func TestRunWithSignalContextCancelsAndRestoresSignals(t *testing.T) {
	tests := []struct {
		name string
		sig  os.Signal
	}{
		{name: "interrupt", sig: os.Interrupt},
		{name: "termination", sig: syscall.SIGTERM},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := defaultCLIDeps()
			deps.maybeExec = func(context.Context, versiondispatch.System, []string, string, string) error { return nil }
			started := make(chan struct{})
			deps.execute = func(ctx context.Context, _ cliDeps, _ []string, _ io.Writer, _ io.Writer) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}

			stopped := make(chan struct{})
			notifyContext := func(parent context.Context, signals ...os.Signal) (context.Context, context.CancelFunc) {
				ctx, stop := signal.NotifyContext(parent, signals...)
				var once sync.Once
				return ctx, func() {
					stop()
					once.Do(func() { close(stopped) })
				}
			}

			var out bytes.Buffer
			done := make(chan int, 1)
			go func() {
				done <- runWithSignalContext(deps, []string{"al"}, &out, &out, notifyContext)
			}()

			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("command did not start")
			}
			if err := syscall.Kill(os.Getpid(), tt.sig.(syscall.Signal)); err != nil {
				t.Fatalf("send %s: %v", tt.name, err)
			}

			select {
			case exitCode := <-done:
				if exitCode != 1 {
					t.Fatalf("exit code = %d, want 1", exitCode)
				}
				select {
				case <-stopped:
				default:
					t.Fatal("signal handlers were not restored before returning")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("signal-canceled command did not return")
			}
			if got := out.String(); got != context.Canceled.Error()+"\n" {
				t.Fatalf("diagnostic = %q, want one cancellation diagnostic", got)
			}
		})
	}
}

func TestRunWithSignalContextCancelsVersionDispatch(t *testing.T) {
	started := make(chan struct{})
	deps := defaultCLIDeps()
	deps.maybeExec = func(ctx context.Context, _ versiondispatch.System, _ []string, _ string, _ string) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	executed := false
	deps.execute = func(context.Context, cliDeps, []string, io.Writer, io.Writer) error {
		executed = true
		return nil
	}

	var out bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runWithSignalContext(deps, []string{"al", "doctor"}, &out, &out, signal.NotifyContext)
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("version dispatch did not start")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatalf("send interrupt: %v", err)
	}

	select {
	case exitCode := <-done:
		if exitCode != 1 {
			t.Fatalf("exit code = %d, want 1", exitCode)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("interrupted version dispatch did not return")
	}
	if executed {
		t.Fatal("command ran after version dispatch was interrupted")
	}
	if got := out.String(); got != context.Canceled.Error()+"\n" {
		t.Fatalf("diagnostic = %q, want one cancellation diagnostic", got)
	}
}

func TestRunMain_DispatchError(t *testing.T) {
	deps := defaultCLIDeps()
	deps.maybeExec = func(context.Context, versiondispatch.System, []string, string, string) error {
		return errors.New("dispatch failed")
	}

	var out bytes.Buffer
	var code int
	runMain(context.Background(), deps, []string{"al"}, &out, &out, func(c int) { code = c })

	if code != 1 {
		t.Errorf("expected exit 1, got %d", code)
	}
	if !strings.Contains(out.String(), "dispatch failed") {
		t.Errorf("expected output to contain 'dispatch failed', got %q", out.String())
	}
}

func TestRunMain_Dispatched(t *testing.T) {
	deps := defaultCLIDeps()
	deps.maybeExec = func(context.Context, versiondispatch.System, []string, string, string) error {
		return versiondispatch.ErrDispatched
	}

	var out bytes.Buffer
	var code int
	runMain(context.Background(), deps, []string{"al"}, &out, &out, func(c int) { code = c })

	if code != 0 {
		t.Errorf("expected exit 0 (default), got %d (called exit?)", code)
	}
	// Verify no error output
	if out.String() != "" {
		t.Errorf("expected no output, got %q", out.String())
	}
}

func TestRunMain_CommandsBypassDispatch(t *testing.T) {
	for _, cmd := range []string{"init", "upgrade", "update"} {
		t.Run(cmd, func(t *testing.T) {
			dispatchCalled := false
			deps := defaultCLIDeps()
			deps.maybeExec = func(context.Context, versiondispatch.System, []string, string, string) error {
				dispatchCalled = true
				return errors.New("dispatch should be bypassed for " + cmd)
			}

			var out bytes.Buffer
			exitCode := -1
			runMain(context.Background(), deps, []string{"al", cmd, "--help"}, &out, &out, func(code int) {
				exitCode = code
			})

			if dispatchCalled {
				t.Fatalf("expected dispatch to be bypassed for %s", cmd)
			}
			if exitCode != -1 {
				t.Fatalf("expected no exit call for %s, got %d", cmd, exitCode)
			}
		})
	}
}

func TestShouldBypassDispatch(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "No subcommand", args: []string{"al"}, want: false},
		{name: "Init command", args: []string{"al", "init"}, want: true},
		{name: "Offline inspect", args: []string{"al", "--quiet", "inspect", "--json"}, want: true},
		{name: "Update command", args: []string{"al", "update"}, want: true},
		{name: "Upgrade command", args: []string{"al", "upgrade"}, want: true},
		{name: "Non-init command", args: []string{"al", "doctor"}, want: false},
		{name: "Global version flag only", args: []string{"al", "--version"}, want: false},
		{name: "Double-dash init", args: []string{"al", "--", "init"}, want: true},
		{name: "Flag then init", args: []string{"al", "--help", "init"}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldBypassDispatch(tt.args); got != tt.want {
				t.Fatalf("shouldBypassDispatch(%v) = %v, want %v", tt.args, got, tt.want)
			}
		})
	}
}

func TestHasQuietFlag(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "quiet long", args: []string{"al", "--quiet"}, want: true},
		{name: "quiet short", args: []string{"al", "-q"}, want: true},
		{name: "quiet true", args: []string{"al", "--quiet=true"}, want: true},
		{name: "short true", args: []string{"al", "-q=true"}, want: true},
		{name: "prompt value", args: []string{"al", "--quiet", "dispatch", "start", "--agent", "codex", "--prompt", "--quiet=false"}, want: true},
		{name: "quiet text", args: []string{"al", "dispatch", "start", "--prompt", "-q"}},
		{name: "launcher override", args: []string{"al", "--quiet", "claude", "-q=false"}},
		{name: "client argument", args: []string{"al", "--quiet", "claude", "--", "-q=false"}, want: true},
		{name: "last flag wins", args: []string{"al", "--quiet", "-q=false"}},
		{name: "quiet one", args: []string{"al", "--quiet=1"}, want: true},
		{name: "quiet false", args: []string{"al", "--quiet=false"}, want: false},
		{name: "quiet zero", args: []string{"al", "--quiet=0"}, want: false},
		{name: "value then quiet", args: []string{"al", "dispatch", "start", "--prompt", "--agent", "-q"}, want: true},
		{name: "malformed assignment", args: []string{"al", "-q", "doctor", "--quiet=maybe"}},
		{name: "help stops", args: []string{"al", "doctor", "--help", "-q"}},
		{name: "help before launcher", args: []string{"al", "--help", "-q", "codex"}, want: true},
		{name: "flag value before launcher", args: []string{"al", "--settings", "foo.json", "claude", "--continue", "-q"}, want: true},
		{name: "clustered quiet", args: []string{"al", "--quiet=false", "doctor", "-qq"}, want: true},
		{name: "separator stops", args: []string{"al", "--", "--quiet"}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasQuietFlag(tt.args); got != tt.want {
				t.Fatalf("hasQuietFlag(%v) = %v, want %v", tt.args, got, tt.want)
			}
		})
	}
}

func TestStartupQuietMatchesCommands(t *testing.T) {
	var visit func(*cobra.Command)
	visit = func(cmd *cobra.Command) {
		args := strings.Fields(cmd.CommandPath())
		// Only pass-through commands treat -q after --prompt as a flag.
		require.Equal(t, cmd.DisableFlagParsing, hasQuietFlag(append(args, "--prompt", "-q")), cmd.CommandPath())
		cmd.LocalFlags().VisitAll(func(f *pflag.Flag) {
			require.Equal(t, f.NoOptDefVal != "", hasQuietFlag(append(args, "--"+f.Name, "-q")), "%s --%s", cmd.CommandPath(), f.Name)
			if f.Shorthand != "" {
				require.Equal(t, f.NoOptDefVal != "", hasQuietFlag(append(args, "-"+f.Shorthand, "-q")), "%s -%s", cmd.CommandPath(), f.Shorthand)
			}
		})
		for _, child := range cmd.Commands() {
			visit(child)
		}
	}
	visit(newRootCmd(defaultCLIDeps()))
}

func TestRunMainStartupDiscovery(t *testing.T) {
	rootDir := t.TempDir()
	agentLayerDir := filepath.Join(rootDir, ".agent-layer")
	if err := os.MkdirAll(agentLayerDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	configPath := filepath.Join(agentLayerDir, "config.toml")
	if err := os.WriteFile(configPath, []byte("[warnings]\nnoise_mode = \"quiet\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	outside := t.TempDir()
	deps := defaultCLIDeps()
	deps.version = "1.9.0"
	t.Setenv(alenv.EnvVersionOverride, deps.version)
	t.Setenv(alenv.EnvDevelopmentExecutable, "")
	deps.execute = func(context.Context, cliDeps, []string, io.Writer, io.Writer) error { return nil }

	for _, tc := range []struct {
		cwd, command, bypass, source string
		calls                        int
		wantOutput                   bool
	}{
		{rootDir, "doctor", "", "", 1, false},
		{outside, "--version", "", "", 1, true},
		{outside, "--quiet --version", "", "", 1, false},
		{rootDir, "inspect", "", "", 0, false},
		{rootDir, "skills --user-config", "", "", 0, false},
		{rootDir, "doctor", "1", "", 0, false},
		{rootDir, "doctor", "1", rootDir, 1, false},
		{rootDir, "doctor", "1", outside, 1, false},
		{rootDir, "inspect", "1", rootDir, 1, false},
	} {
		t.Chdir(tc.cwd)
		t.Setenv(alenv.EnvDevelopmentBypassVersionDispatch, tc.bypass)
		t.Setenv(alenv.EnvDevelopmentSourceRoot, tc.source)
		calls := 0
		deps.findProjectRoots = func(start string) (root.ProjectRoots, bool, error) {
			calls++
			return root.FindProjectRoots(start)
		}
		var stderr bytes.Buffer
		runMain(t.Context(), deps, strings.Fields("al "+tc.command), io.Discard, &stderr, func(code int) { t.Fatalf("%+v: exit %d: %s", tc, code, stderr.String()) })
		if calls != tc.calls || (stderr.Len() > 0) != tc.wantOutput {
			t.Errorf("%+v: got %d lookups, stderr %q", tc, calls, stderr.String())
		}
	}
}

func TestRunMain_SilentExitError(t *testing.T) {
	for _, err := range []error{&SilentExitError{Code: 3}, &clients.ExitCodeError{Code: 3, Err: errors.New("exit status 3")}} {
		deps := defaultCLIDeps()
		deps.maybeExec = func(context.Context, versiondispatch.System, []string, string, string) error {
			return err
		}

		var out bytes.Buffer
		exitCode := 0
		runMain(context.Background(), deps, []string{"al"}, &out, &out, func(code int) { exitCode = code })
		if exitCode != 3 {
			t.Fatalf("expected exit 3, got %d", exitCode)
		}
		if out.String() != "" {
			t.Fatalf("expected no output, got %q", out.String())
		}
	}
}

func TestRunMain_DispatchWrappedExitErrorPropagatesCode(t *testing.T) {
	deps := defaultCLIDeps()
	deps.maybeExec = func(context.Context, versiondispatch.System, []string, string, string) error {
		return fmt.Errorf("dispatch failed: %w", wrappedExitError(t, 42))
	}

	var out bytes.Buffer
	exitCode := 0
	runMain(context.Background(), deps, []string{"al"}, &out, &out, func(code int) { exitCode = code })
	if exitCode != 42 {
		t.Fatalf("expected exit 42, got %d", exitCode)
	}
	if !strings.Contains(out.String(), "dispatch failed:") {
		t.Fatalf("expected wrapped error output, got %q", out.String())
	}
}

func TestRunMain_ExecuteWrappedExitErrorPropagatesCode(t *testing.T) {
	deps := defaultCLIDeps()
	deps.maybeExec = func(context.Context, versiondispatch.System, []string, string, string) error {
		return nil
	}

	deps.execute = func(context.Context, cliDeps, []string, io.Writer, io.Writer) error {
		return fmt.Errorf("execute failed: %w", wrappedExitError(t, 43))
	}

	var out bytes.Buffer
	exitCode := 0
	runMain(context.Background(), deps, []string{"al"}, &out, &out, func(code int) { exitCode = code })
	if exitCode != 43 {
		t.Fatalf("expected exit 43, got %d", exitCode)
	}
	if !strings.Contains(out.String(), "execute failed:") {
		t.Fatalf("expected wrapped error output, got %q", out.String())
	}
}

func TestRunMainCancellationReachesContextAwareCommand(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return root, nil }

	deps.maybeExec = func(context.Context, versiondispatch.System, []string, string, string) error { return nil }

	started := make(chan struct{})
	deps.runAntigravityProbe = func(ctx context.Context, _ string, _ probe.Auth) (*antigravity.Result, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out bytes.Buffer
	exitCode := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		runMain(ctx, deps, []string{"al", "probe", "agy"}, &out, &out, func(code int) { exitCode = code })
	}()

	select {
	case <-started:
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("probe did not start")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled command did not return")
	}

	if exitCode != 1 {
		t.Fatalf("exit code = %d, want 1", exitCode)
	}
	if got := out.String(); got != context.Canceled.Error()+"\n" {
		t.Fatalf("diagnostic = %q, want one cancellation diagnostic", got)
	}
}

func wrappedExitError(t *testing.T, code int) error {
	t.Helper()
	binDir := t.TempDir()
	testutil.WriteStubWithExit(t, binDir, "fail", code)
	cmd := exec.Command(filepath.Join(binDir, "fail"))
	err := cmd.Run()
	if err == nil {
		t.Fatalf("expected non-zero exit from stub")
	}
	return err
}

func TestVersionString(t *testing.T) {
	tests := []struct {
		name      string
		version   string
		commit    string
		buildDate string
		want      string
	}{
		{
			name:      "Version only",
			version:   "v1.0.0",
			commit:    "",
			buildDate: "",
			want:      "v1.0.0",
		},
		{
			name:      "Version and Commit",
			version:   "v1.0.0",
			commit:    "abcdef",
			buildDate: "",
			want:      "v1.0.0 (commit abcdef)",
		},
		{
			name:      "Version and BuildDate",
			version:   "v1.0.0",
			commit:    "",
			buildDate: "2023-01-01",
			want:      "v1.0.0 (built 2023-01-01)",
		},
		{
			name:      "All metadata",
			version:   "v1.0.0",
			commit:    "abcdef",
			buildDate: "2023-01-01",
			want:      "v1.0.0 (commit abcdef, built 2023-01-01)",
		},
		{
			name:      "Unknown metadata filtered",
			version:   "v1.0.0",
			commit:    "unknown",
			buildDate: "unknown",
			want:      "v1.0.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := cliDeps{version: tt.version, commit: tt.commit, buildDate: tt.buildDate}
			if got := versionString(deps); got != tt.want {
				t.Errorf("versionString() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Explicit source provenance survives CLI setup instead of being replaced with
// the current executable (which may be a transient go run binary).
func TestRunMainPreservesExplicitDevelopmentExecutable(t *testing.T) {
	t.Setenv(alenv.EnvDevelopmentBypassVersionDispatch, "1")
	t.Setenv(alenv.EnvDevelopmentExecutable, "/stale/al")
	want := "/stale/al"
	deps := defaultCLIDeps()
	deps.execute = func(context.Context, cliDeps, []string, io.Writer, io.Writer) error {
		if got := os.Getenv(alenv.EnvDevelopmentExecutable); got != want {
			t.Fatalf("child executable = %q, want %q", got, want)
		}
		return nil
	}
	runMain(context.Background(), deps, []string{"al", "--version"}, io.Discard, io.Discard, func(code int) { t.Fatalf("unexpected exit %d", code) })
}

func TestRunMainRefreshBypassesDispatchAndProjectCommands(t *testing.T) {
	t.Setenv(alenv.EnvNoNetwork, "1")
	deps := defaultCLIDeps()
	deps.maybeExec = func(context.Context, versiondispatch.System, []string, string, string) error {
		t.Fatal("refresh attempted version dispatch")
		return nil
	}
	deps.execute = func(context.Context, cliDeps, []string, io.Writer, io.Writer) error {
		t.Fatal("refresh executed project command")
		return nil
	}
	var out bytes.Buffer
	runMain(context.Background(), deps, []string{"al", update.RefreshCommand}, &out, &out, func(int) { t.Fatal("refresh failed CLI execution") })
	if out.Len() != 0 {
		t.Fatalf("refresh emitted output: %q", out.String())
	}
	spawned := false
	deps.spawnDetachedRefresh = func() { spawned = true }
	out.Reset()
	runMain(context.Background(), deps, []string{"al", update.RefreshForkCommand}, &out, &out, func(int) { t.Fatal("fork failed CLI execution") })
	if !spawned {
		t.Fatal("fork command did not detach the refresh helper")
	}
	if out.Len() != 0 {
		t.Fatalf("fork emitted output: %q", out.String())
	}
}

func TestRunMainRoutesOnlyMCPServerToImageDispatch(t *testing.T) {
	var routed []string
	deps := defaultCLIDeps()
	deps.maybeExec = func(context.Context, versiondispatch.System, []string, string, string) error {
		routed = append(routed, "plain")
		return versiondispatch.ErrDispatched
	}
	deps.maybeExecMCPServer = func(context.Context, versiondispatch.System, []string, string, string) error {
		routed = append(routed, "mcp-server")
		return versiondispatch.ErrDispatched
	}
	for _, args := range [][]string{
		{"al", "dispatch", "mcp-server"},
		{"al", "--quiet", "dispatch", "mcp-server"},
		{"al", "dispatch", "mcp-server", "--quiet"},
		{"al", "-q", "dispatch", "-q", "mcp-server", "--quiet=true"},
		{"al", "dispatch", "--quiet=false", "mcp-server"},
		{"al", "dispatch", "mcp-server", "-q=false"},
		{"al", "dispatch", "mcp-server", "--"},
		{"al", "dispatch", "start"},
		{"al", "dispatch", "mcp-server", "--", "-q"},
		{"al", "dispatch", "mcp-server", "extra"},
		{"al", "mcp-server"},
		{"al", "--verbose", "dispatch", "mcp-server"},
		{"al", "--quiet=maybe", "dispatch", "mcp-server"},
		{"al", "dispatch", "mcp-server", "--help"},
		{}, // No argv[0]: plain dispatch reports it instead of panicking.
	} {
		runMain(context.Background(), deps, args, io.Discard, io.Discard, func(int) {})
	}
	if want := []string{"mcp-server", "mcp-server", "mcp-server", "mcp-server", "mcp-server", "mcp-server", "mcp-server", "plain", "plain", "plain", "plain", "plain", "plain", "plain", "plain"}; !slices.Equal(routed, want) {
		t.Fatalf("routed %v, want %v", routed, want)
	}
}

func TestRunMainIsolatedBridgeBypassesDispatchAndRefusesNonContainerPath(t *testing.T) {
	deps := defaultCLIDeps()
	deps.maybeExec = func(context.Context, versiondispatch.System, []string, string, string) error {
		t.Fatal("isolated bridge must bypass version dispatch")
		return nil
	}
	for _, args := range [][]string{
		{"al", "__dispatch-isolated-bridge"},
		{"al", "__dispatch-isolated-bridge", "--mcp-socket", "/nonexistent.sock"},
		{"al", "__dispatch-muse-mcp-allow", "tools"},
	} {
		var out bytes.Buffer
		code := 0
		runMain(context.Background(), deps, args, &out, &out, func(c int) { code = c })
		if code != 1 || !strings.Contains(out.String(), "/opt/al/bin/al") {
			t.Fatalf("%v: got code=%d output=%q, want exit 1 mentioning /opt/al/bin/al", args, code, out.String())
		}
	}
}
