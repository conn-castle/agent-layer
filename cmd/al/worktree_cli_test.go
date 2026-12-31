package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/doctor"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/messages"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

func setupWorktreeCLIRepo(t *testing.T, extraConfig ...string) (mainDir, wtDir string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	t.Setenv("CODEX_HOME", "")
	t.Setenv("AL_WORKSPACE_ROOT", "")
	t.Setenv("AL_MCP_WORKING_DIR", "")

	base := t.TempDir()
	mainDir = testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := install.Run(mainDir, install.Options{System: install.RealSystem{}}); err != nil {
		t.Fatalf("install.Run: %v", err)
	}
	cfg := `[approvals]
mode = "all"
[agents.claude]
enabled = true
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = true
local_config_dir = true
[agents.antigravity]
enabled = true
[agents.grok]
enabled = false
[agents.muse]
enabled = false
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
[[mcp.servers]]
id = "repo-fs"
enabled = true
clients = ["antigravity"]
transport = "stdio"
command = "/bin/echo"
args = ["${AL_REPO_ROOT}"]
env = { TOKEN = "${AL_SECRET_TOKEN}" }
[[mcp.servers]]
id = " repo-fs "
enabled = true
clients = ["antigravity"]
transport = "stdio"
command = "/bin/ls"
args = ["-d", "${AL_REPO_ROOT}"]
` + strings.Join(extraConfig, "\n")
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", ".env"), []byte("AL_SECRET_TOKEN=cli-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, mainDir, "add", ".gitignore")
	testutil.RunGit(t, mainDir, "commit", "--quiet", "-m", "init al")
	wtDir = testutil.AddWorktree(t, mainDir, filepath.Join(base, "wt"), "feat-cli")
	return mainDir, wtDir
}

func runCLICmd(t *testing.T, dir string, args ...string) (string, string, error) {
	t.Helper()
	return runCLICmdWithDeps(t, defaultCLIDeps(), dir, args...)
}

func runCLICmdWithDeps(t *testing.T, deps cliDeps, dir string, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	var err error
	testutil.WithWorkingDir(t, dir, func() {
		err = execute(context.Background(), deps, append([]string{"al"}, args...), &stdout, &stderr)
	})
	return stdout.String(), stderr.String(), err
}

func TestLinkedWorktreeChecksMatchSyncWithoutWriting(t *testing.T) {
	main, wt := setupWorktreeCLIRepo(t, `[[mcp.servers]]
id = "repo-http"
enabled = true
transport = "http"
url = "https://example.test/${AL_REPO_ROOT}"
`)

	check := func(want ...doctor.Status) {
		t.Helper()
		before := testutil.SnapshotEvidence(t, main, wt)
		results := doctor.CheckStructureForWorkspace(main, wt)
		configResults, _ := doctor.CheckConfigForWorkspace(main, wt)
		require.Equal(t, before, testutil.SnapshotEvidence(t, main, wt))
		require.Contains(t, configResults, doctor.Result{
			Status: doctor.StatusWarn, CheckName: messages.DoctorCheckNameConfig,
			Message:        fmt.Sprintf(messages.WarningsLinkedWorktreeAntigravityHTTPMCPFmt, "repo-http"),
			Recommendation: messages.WarningsLinkedWorktreeAntigravityHTTPMCPFix,
		})
		require.Len(t, results, len(want))
		for i, status := range want {
			require.Equal(t, status, results[i].Status)
		}
		last := results[len(results)-1]
		_, err := alsync.RunForWorkspaceContext(t.Context(), main, wt)
		if last.Status == doctor.StatusFail {
			require.EqualError(t, err, last.Message+" "+last.Recommendation)
		} else {
			require.NoError(t, err)
		}
	}
	check(doctor.StatusOK) // Both entries are missing.
	for _, dir := range []string{"working", "cache"} {
		entry := filepath.Join(wt, ".agent-layer", dir)
		require.NoError(t, os.Remove(entry))
		require.NoError(t, os.WriteFile(entry, nil, 0o600))
		check(doctor.StatusOK, doctor.StatusFail)
		require.NoError(t, os.Remove(entry))
		require.NoError(t, os.Symlink(main, entry))
		check(doctor.StatusOK, doctor.StatusFail)
		require.NoError(t, os.Remove(entry))
		local := filepath.Join(entry, "local")
		require.NoError(t, os.MkdirAll(local, 0o750))
		check(doctor.StatusOK, doctor.StatusFail)
		require.NoError(t, os.Remove(local))
		check(doctor.StatusOK) // Sync can replace the empty directory.
	}
	require.NoError(t, os.WriteFile(filepath.Join(wt, ".gitignore"), nil, 0o600))
	check(doctor.StatusOK, doctor.StatusWarn)
}

func TestWorktreeCLI_SyncIfUnsynced(t *testing.T) {
	mainDir, wtDir := setupWorktreeCLIRepo(t)
	_, stderr, err := runCLICmd(t, wtDir, "sync", "--if-unsynced")
	require.NoError(t, err, stderr)
	cache := filepath.Join(wtDir, ".agent-layer", "cache")
	_, err = os.Readlink(cache)
	require.NoError(t, err)

	// A stale-sync warning is reported unless quiet and never fails the command.
	block := filepath.Join(mainDir, ".agent-layer", "gitignore.block")
	require.NoError(t, os.WriteFile(block, []byte("# updated in main\n"), 0o600))
	_, stderr, err = runCLICmd(t, wtDir, "sync", "--if-unsynced")
	require.NoError(t, err)
	require.Contains(t, stderr, warnings.CodeLinkedWorktreeSyncStale)
	_, stderr, err = runCLICmd(t, wtDir, "-q", "sync", "--if-unsynced")
	require.NoError(t, err)
	require.Empty(t, stderr)

	configPath := filepath.Join(mainDir, ".agent-layer", "config.toml")
	cfg, err := os.ReadFile(configPath) // #nosec G304 -- test-owned fixture path.
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, append(cfg, "[warnings]\nnoise_mode = \"quiet\"\n"...), 0o600)) // #nosec G703 -- test-owned fixture path.
	_, stderr, err = runCLICmd(t, wtDir, "sync", "--if-unsynced")
	require.NoError(t, err)
	require.Empty(t, stderr)

	require.NoError(t, os.Remove(cache))
	require.NoError(t, os.WriteFile(cache, nil, 0o600))
	_, _, err = runCLICmd(t, wtDir, "sync", "--if-unsynced")
	require.ErrorContains(t, err, "unmanaged file")
}

func TestWorktreeCLI_SyncIfUnsyncedInMainCheckout(t *testing.T) {
	root := testutil.InitGitRepo(t, t.TempDir())
	writeTestRepo(t, root, exceedTokenThreshold)
	instructions := filepath.Join(root, "AGENTS.md")
	require.NoError(t, os.WriteFile(instructions, []byte("stale instructions\n"), 0o600))
	_, stderr, err := runCLICmd(t, root, "sync", "--if-unsynced")
	require.NoError(t, err)
	require.Contains(t, stderr, warnings.CodeInstructionsTooLarge)
	generated, err := os.ReadFile(instructions) // #nosec G304 -- test-owned fixture path.
	require.NoError(t, err)
	require.Contains(t, string(generated), "This is a test instruction")
}

func TestWorktreeCLI_RefusalsAllowedNoticesAndDoctor(t *testing.T) {
	mainDir, wtDir := setupWorktreeCLIRepo(t)

	// Mutating setup commands refuse cleanly in a linked worktree and direct to main.
	for _, args := range [][]string{
		{"init", "--no-wizard"},
		{"init", "--here", "--no-wizard"},
		{"upgrade", "--yes", "--apply-managed-updates"},
		{"upgrade", "rollback", "snap-1"},
		{"upgrade", "repair-gitignore-block"},
		{"wizard"},
		{"skills", "pull"},
		{"instructions", "pull"},
	} {
		_, _, err := runCLICmd(t, wtDir, args...)
		if err == nil || !strings.Contains(err.Error(), mainDir) {
			t.Fatalf("al %v in worktree: err=%v, want refusal naming %s", args, err, mainDir)
		}
	}

	// Read-only subcommands succeed in a linked worktree.
	for _, args := range [][]string{
		{"upgrade", "plan"},
		{"upgrade", "rollback", "--list"},
		{"skills", "status"},
		{"instructions", "status"},
	} {
		if _, stderr, err := runCLICmd(t, wtDir, args...); err != nil {
			t.Fatalf("read-only al %v failed: %v (stderr=%s)", args, err, stderr)
		}
	}

	// Sync emits linked-worktree notice (noting inactive branch config.toml when present), suppressed by -q.
	if err := os.MkdirAll(filepath.Join(wtDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".agent-layer", "config.toml"), []byte("# inactive\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runCLICmd(t, wtDir, "sync")
	if err != nil {
		t.Fatalf("al sync in worktree: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stderr, mainDir) || !strings.Contains(stderr, "inactive") {
		t.Fatalf("expected linked-worktree notice with mainDir and inactive note, got: %q", stderr)
	}

	_, quietStderr, err := runCLICmd(t, wtDir, "-q", "sync")
	if err != nil {
		t.Fatalf("al -q sync: %v (stderr=%s)", err, quietStderr)
	}
	if strings.Contains(quietStderr, mainDir) {
		t.Fatalf("expected -q to suppress linked-worktree notice, got: %q", quietStderr)
	}

	// Doctor reports both roots, loads config from main, and prints the linked-worktree notice.
	docOut, _, _ := runCLICmd(t, wtDir, "doctor")
	for _, want := range []string{mainDir, wtDir, "Linked Git worktree:", "[OK]   Config"} {
		if !strings.Contains(docOut, want) {
			t.Fatalf("doctor output missing %q:\n%s", want, docOut)
		}
	}

	// Doctor's notice honors -q and warnings.noise_mode = "quiet"; its header
	// still names both roots.
	quietDocOut, _, _ := runCLICmd(t, wtDir, "-q", "doctor")
	configPath := filepath.Join(mainDir, ".agent-layer", "config.toml")
	cfg, err := os.ReadFile(configPath) // #nosec G304 -- test-owned fixture path.
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, append(cfg, []byte("[warnings]\nnoise_mode = \"quiet\"\n")...), 0o600); err != nil { // #nosec G703 -- test-owned fixture path.
		t.Fatal(err)
	}
	configQuietDocOut, _, _ := runCLICmd(t, wtDir, "doctor")
	for name, out := range map[string]string{"-q": quietDocOut, "noise_mode": configQuietDocOut} {
		if strings.Contains(out, "Linked Git worktree:") || !strings.Contains(out, mainDir) || !strings.Contains(out, wtDir) {
			t.Fatalf("doctor with quiet %s: want both roots and no notice:\n%s", name, out)
		}
	}
}

func TestWorktreeCLI_MCPExecResolvesWorktreeAndSecrets(t *testing.T) {
	mainDir, wtDir := setupWorktreeCLIRepo(t)
	if _, _, err := runCLICmd(t, wtDir, "sync"); err != nil {
		t.Fatalf("sync worktree: %v", err)
	}

	deps := defaultCLIDeps()
	call := testutil.CaptureExec(t, &deps.mcpExec, nil)
	t.Setenv(config.EnvWorkspaceRoot, wtDir)
	// Built-ins beat the process environment; an empty process value does not beat .env.
	t.Setenv(config.BuiltinRepoRootEnvVar, "stale-root")
	t.Setenv("AL_SECRET_TOKEN", "")
	t.Setenv("AL_CLAUDE_API_KEY", "fixture-al-claude-secret")
	t.Setenv("AL_ANTIGRAVITY_API_KEY", "fixture-al-agy-secret")
	t.Setenv("OPENAI_API_KEY", "fixture-native-openai")
	t.Setenv("GEMINI_API_KEY", "fixture-native-gemini")

	// Default subscription mode strips AL_*_API_KEY vars while preserving provider-native keys.
	if _, _, err := runCLICmdWithDeps(t, deps, mainDir, mcpExecCommand, "--client", "antigravity", "--server", "repo-fs"); err != nil {
		t.Fatalf("__mcp-exec subscription mode failed: %v", err)
	}
	call.AssertCalled(t, "/bin/echo", []string{"/bin/echo", wtDir})
	subEnv := strings.Join(call.Env, "\n")
	for _, want := range []string{"TOKEN=cli-secret", "OPENAI_API_KEY=fixture-native-openai", "GEMINI_API_KEY=fixture-native-gemini"} {
		if !slices.Contains(call.Env, want) {
			t.Fatalf("__mcp-exec subscription env missing %s", want)
		}
	}
	for _, forbidden := range []string{"fixture-al-claude-secret", "fixture-al-agy-secret", "AL_CLAUDE_API_KEY=", "AL_ANTIGRAVITY_API_KEY="} {
		if strings.Contains(subEnv, forbidden) {
			t.Fatalf("__mcp-exec subscription env leaked agent API key (%s)", forbidden)
		}
	}

	padded := testutil.CaptureExec(t, &deps.mcpExec, nil)
	_, _, err := runCLICmdWithDeps(t, deps, mainDir, mcpExecCommand, "--client", "antigravity", "--server", " repo-fs ")
	require.NoError(t, err)
	padded.AssertCalled(t, "/bin/ls", []string{"/bin/ls", "-d", wtDir})

	// Switching the launching client to auth_method = "api_key" strips provider-native keys too.
	cfgPath := filepath.Join(mainDir, ".agent-layer", "config.toml")
	rawCfg, err := os.ReadFile(cfgPath) // #nosec G304 -- test-owned fixture path.
	if err != nil {
		t.Fatal(err)
	}
	updatedCfg := strings.Replace(string(rawCfg), "[agents.antigravity]\nenabled = true", "[agents.antigravity]\nenabled = true\nauth_method = \"api_key\"", 1)
	if updatedCfg == string(rawCfg) {
		t.Fatalf("could not enable api_key in fixture config:\n%s", rawCfg)
	}
	if err := os.WriteFile(cfgPath, []byte(updatedCfg), 0o600); err != nil { // #nosec G703 -- test-owned fixture path.
		t.Fatal(err)
	}
	t.Setenv("AL_SECRET_TOKEN", "process-secret")
	apiCall := testutil.CaptureExec(t, &deps.mcpExec, nil)
	if _, _, err := runCLICmdWithDeps(t, deps, mainDir, mcpExecCommand, "--client", "antigravity", "--server", "repo-fs"); err != nil {
		t.Fatalf("__mcp-exec api_key mode failed: %v", err)
	}
	apiEnv := strings.Join(apiCall.Env, "\n")
	if !slices.Contains(apiCall.Env, "TOKEN=process-secret") {
		t.Fatalf("__mcp-exec api_key env missing process-precedence TOKEN=process-secret")
	}
	for _, forbidden := range []string{
		"fixture-al-claude-secret", "fixture-al-agy-secret",
		"fixture-native-openai", "fixture-native-gemini",
		"AL_CLAUDE_API_KEY=", "AL_ANTIGRAVITY_API_KEY=",
		"OPENAI_API_KEY=", "GEMINI_API_KEY=",
	} {
		if strings.Contains(apiEnv, forbidden) {
			t.Fatalf("__mcp-exec api_key env leaked key (%s)", forbidden)
		}
	}

	testutil.CaptureExec(t, &deps.mcpExec, errors.New("exec failed: fixture-al-agy-secret"))
	_, _, err = runCLICmdWithDeps(t, deps, mainDir, mcpExecCommand, "--client", "antigravity", "--server", "repo-fs")
	require.EqualError(t, err, "exec failed: [REDACTED]")
	testutil.ForbidExec(t, &deps.mcpExec)
	_, _, err = runCLICmdWithDeps(t, deps, mainDir, mcpExecCommand, "--client", "antigravity")
	require.ErrorContains(t, err, "requires --client and --server")
	_, _, err = runCLICmdWithDeps(t, deps, mainDir, mcpExecCommand, "--client", "codex", "--server", "repo-fs")
	require.ErrorContains(t, err, "not enabled for client")
	base := config.DefaultPaths(mainDir).BaseDir
	external := filepath.Join(t.TempDir(), "external")
	require.NoError(t, os.Rename(base, external))
	require.NoError(t, os.Symlink(external, base))
	_, _, err = runCLICmdWithDeps(t, deps, mainDir, mcpExecCommand, "--client", "antigravity", "--server", "repo-fs")
	require.ErrorContains(t, err, ".agent-layer must be a real unlinked directory")
}

func TestWorktreeCLI_MCPExecSources(t *testing.T) {
	for _, name := range []string{"skills", "instructions", "commands.allow", "config.toml", ".env"} {
		t.Run(name, func(t *testing.T) {
			mainDir, wtDir := setupWorktreeCLIRepo(t)
			path := filepath.Join(mainDir, ".agent-layer", name)
			require.NoError(t, os.Rename(path, path+".bak"))
			if name != "commands.allow" {
				require.NoError(t, os.WriteFile(path, []byte("INVALID LINE"), 0o600))
			}
			_, err := config.LoadProjectConfigForWorkspace(mainDir, wtDir)
			require.ErrorContains(t, err, path)

			deps := defaultCLIDeps()
			call := testutil.CaptureExec(t, &deps.mcpExec, nil)
			_, _, err = runCLICmdWithDeps(t, deps, wtDir, mcpExecCommand, "--client", "antigravity", "--server", "repo-fs")
			if name == "config.toml" || name == ".env" {
				require.ErrorContains(t, err, path)
				require.False(t, call.Called)
				return
			}
			require.NoError(t, err)
			call.AssertCalled(t, "/bin/echo", []string{"/bin/echo", wtDir})
		})
	}
}
