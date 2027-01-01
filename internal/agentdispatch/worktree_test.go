package agentdispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/dispatchtest"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func setupWorktreeDispatchFixture(t *testing.T) (mainDir, wtDir, binDir, homeDir, xdgDir string) {
	t.Helper()
	homeDir, xdgDir = t.TempDir(), filepath.Join(t.TempDir(), "xdg")
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	for _, k := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "GROK_HOME", "MUSE_SESSIONS_DIR", "AL_REPO_ROOT", "AL_WORKSPACE_ROOT"} {
		t.Setenv(k, "")
	}
	base := t.TempDir()
	mainDir = testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := install.Run(mainDir, install.Options{System: install.RealSystem{}}); err != nil {
		t.Fatalf("install.Run: %v", err)
	}
	cfg := `[approvals]
mode = "all"
[agents.claude]
enabled = true
local_config_dir = true
[agents.claude.agent_specific.env]
DISPATCH_WORKTREE_CLAUDE_ENV = "main-config"
[agents.claude_vscode]
enabled = false
[agents.codex]
enabled = true
local_config_dir = true
[agents.antigravity]
enabled = true
[agents.grok]
enabled = true
local_config_dir = true
[agents.muse]
enabled = true
local_config_dir = true
[agents.vscode]
enabled = false
[agents.copilot_cli]
enabled = false
`
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", ".env"), []byte("AL_SECRET_TOKEN=main-dispatch-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, mainDir, "add", ".gitignore")
	testutil.RunGit(t, mainDir, "commit", "--quiet", "-m", "init al")
	wtDir = testutil.AddWorktree(t, mainDir, filepath.Join(base, "wt"), "feat-dispatch")
	binDir = t.TempDir()
	return mainDir, wtDir, binDir, homeDir, xdgDir
}

func writeDispatchProviderStub(t *testing.T, binDir, name, body string) {
	t.Helper()
	agent := map[string]string{"claude": AgentClaude, "codex": AgentCodex, "agy": AgentAntigravity, "grok": AgentGrok, "muse": AgentMuse}[name]
	version := supportedProviderVersions[agent]
	var drain string
	if name == "claude" {
		drain = `if [ "$1" = --print ]; then` + dispatchtest.ClaudeHandshake + "fi"
	}
	script := fmt.Sprintf(`#!/bin/sh
if [ "${1:-}" = "--version" ]; then printf '%%s\n' %q; exit 0; fi
if [ %q = "muse" ] && [ "${1:-}" = "serve" ]; then
  while IFS= read -r line; do
    id="$(printf '%%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')"
    case "$line" in
      *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%%s,"result":{"schema":{"version":1}}}\n' "$id" ;;
      *'"id":'*) printf '{"jsonrpc":"2.0","id":%%s,"result":{"approvals":[],"userInputs":[]}}\n' "$id" ;;
    esac
  done
  exit 0
fi
if [ -n "${AL_TEST_LOG:-}" ]; then
  {
    printf 'ARGS=%%s\nPWD=%%s\nAL_REPO_ROOT=%%s\nAL_WORKSPACE_ROOT=%%s\nSECRET=%%s\nCLAUDE_CONFIG_DIR=%%s\nCODEX_HOME=%%s\nGROK_HOME=%%s\n' \
      "$*" "$PWD" "${AL_REPO_ROOT:-}" "${AL_WORKSPACE_ROOT:-}" "${AL_SECRET_TOKEN:-}" "${CLAUDE_CONFIG_DIR:-}" "${CODEX_HOME:-}" "${GROK_HOME:-}"
  } >> "$AL_TEST_LOG"
fi
%s
%s
`, version, name, drain, body)
	writeExecutable(t, filepath.Join(binDir, name), script)
}

const (
	stubClaudeSession = `session=""; prev=""; for a in "$@"; do
  if [ "$prev" = "s" ]; then session="$a"; prev=""; continue; fi
  case "$a" in --session-id|--resume) prev="s" ;; esac
done
`
	stubClaudeOK = stubClaudeSession + `printf '{"type":"result","session_id":"%s","result":"ok","is_error":false}\n' "$session"`
	stubCodexOK  = dispatchtest.CodexServer + `answer ok; finish`
	stubMuseOK   = `session=""; prev=""; for a in "$@"; do
  if [ "$prev" = "s" ]; then session="$a"; prev=""; continue; fi
  case "$a" in --session-id) prev="s" ;; esac
done
printf '{"schema_version":1,"stream":{"kind":"session","id":"%s"},"payload_type":"session.run.linked","payload":{"command_id":"931263cf-2570-4977-a443-e7ec7b6fd2fa","run_stream":{"id":"931263cf-2570-4977-a443-e7ec7b6fd2fa","kind":"run"}}}\n' "$session"
printf '{"schema_version":1,"stream":{"kind":"session","id":"%s"},"payload_type":"run.terminal.completed","payload":{"command_id":"931263cf-2570-4977-a443-e7ec7b6fd2fa","run_stream":{"id":"931263cf-2570-4977-a443-e7ec7b6fd2fa","kind":"run"},"terminal":"completed","text":"ok"}}\n' "$session"`
)

func testWorktreeEnv(binDir, homeDir, xdgDir, logPath string, extra ...string) []string {
	env := []string{"PATH=" + testPath(binDir), "HOME=" + homeDir, "XDG_CONFIG_HOME=" + xdgDir, clients.EnvDispatchActive + "=0"}
	if tmp := os.Getenv("TMPDIR"); tmp != "" {
		env = append(env, "TMPDIR="+tmp)
	}
	if logPath != "" {
		env = append(env, "AL_TEST_LOG="+logPath)
	}
	return append(env, extra...)
}

func trackWorktreeDispatchWorkers(t *testing.T) (workerLauncher, func()) {
	t.Helper()
	var pids []int
	wait := func() {
		t.Helper()
		// Terminal state and provider shutdown can precede the worker's final state writes.
		for _, pid := range pids {
			dispatchtest.ReapWorker(t, pid)
		}
		pids = nil
	}
	t.Cleanup(wait)
	return func(root, runID, logPath string) (launchedWorker, error) {
		worker, err := launchDetachedWorker(root, runID, logPath)
		if err == nil {
			pids = append(pids, worker.pid)
		}
		return worker, err
	}, wait
}

func waitForProviderPID(t *testing.T, root, runID string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		record := mustLoadRun(t, root, runID)
		if record.PID > 0 {
			return
		}
		if terminalDispatchState(record.State) {
			t.Fatalf("run %s ended before starting provider: state=%q reason=%q", runID, record.State, record.TerminalReason)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for run %s to publish provider PID", runID)
}

func TestWorktreeDispatchAllFiveProviders(t *testing.T) {
	mainDir, wtDir, binDir, homeDir, xdgDir := setupWorktreeDispatchFixture(t)
	t.Setenv("PATH", testPath(binDir))
	writeTestFile(t, filepath.Join(xdgDir, "muse", "auth.json"), "{}", 0o600)
	// Only Claude takes the main checkout's configured value over the caller's.
	t.Setenv("DISPATCH_WORKTREE_CLAUDE_ENV", "caller")
	writeTestFile(t, filepath.Join(wtDir, ".agent-layer", "config.toml"), "[agents.claude.agent_specific.env]\nDISPATCH_WORKTREE_CLAUDE_ENV = \"worktree-override\"\n", 0o600)
	launchWorker, waitForWorkers := trackWorktreeDispatchWorkers(t)
	// Keep provider logs in the parent TempDir so subtest teardown cannot
	// remove them before the parent test's worker reaper runs.
	logDir := t.TempDir()

	providers := []struct {
		agent, bin, body, wantMarker string
	}{
		{AgentClaude, "claude", stubClaudeOK, "CLAUDE_CONFIG_DIR=" + filepath.Join(mainDir, ".claude-config")},
		{AgentCodex, "codex", stubCodexOK, "CODEX_HOME=" + filepath.Join(mainDir, ".codex")},
		{AgentAntigravity, "agy", antigravityStructuredOK, "--gemini_dir=" + filepath.Join(mainDir, ".agy")},
		{AgentGrok, "grok", antigravityStructuredOK, "/" + sessionSkillsGrokDir},
		{AgentMuse, "muse", stubMuseOK, "--workspace " + wtDir},
	}

	var handles []string
	for _, p := range providers {
		t.Run(p.agent, func(t *testing.T) {
			wantEnv := "caller"
			if p.agent == AgentClaude {
				wantEnv = "main-config"
			}
			writeDispatchProviderStub(t, binDir, p.bin, fmt.Sprintf("[ \"$DISPATCH_WORKTREE_CLAUDE_ENV\" = %q ] || exit 1\n", wantEnv)+p.body)
			logPath := filepath.Join(logDir, p.agent+".log")
			t.Setenv("AL_TEST_LOG", logPath)
			checkedLaunch := func(root, runID, workerLog string) (launchedWorker, error) {
				assertFileDoesNotContain(t, filepath.Join(filepathForRun(root, runID), workerRequestFile), "main-config")
				return launchWorker(root, runID, workerLog)
			}

			res := mustStart(t, StartOptions{
				Context: context.Background(), Root: mainDir, WorkspaceRoot: wtDir, WorkDir: wtDir,
				Agent: p.agent, Prompt: "hello", Stderr: &bytes.Buffer{},
				Env: testWorktreeEnv(binDir, homeDir, xdgDir, logPath), launchWorker: checkedLaunch,
			})
			handles = append(handles, res.Handle)

			if err := Wait(WaitRequest{Context: context.Background(), Root: mainDir, ID: res.Handle, Stdout: &bytes.Buffer{}, Timeout: 15 * time.Second, PollInterval: 20 * time.Millisecond}); err != nil {
				t.Fatalf("Wait(%s): %v", p.agent, err)
			}
			waitForWorkers()
			runDir := filepathForRun(mainDir, res.InvocationID)
			for _, path := range []string{logPath, filepath.Join(runDir, dispatchRunFile), filepath.Join(runDir, "provider.events"), filepath.Join(runDir, workerLogFile)} {
				assertFileDoesNotContain(t, path, "main-config")
			}
			logBytes, err := os.ReadFile(logPath) // #nosec G304 -- test-owned log path.
			if err != nil {
				t.Fatalf("read provider log: %v", err)
			}
			logText := string(logBytes)
			for _, want := range []string{"PWD=" + wtDir, "AL_REPO_ROOT=" + wtDir, "AL_WORKSPACE_ROOT=" + wtDir, "SECRET=main-dispatch-secret", p.wantMarker} {
				if !strings.Contains(logText, want) {
					t.Fatalf("%s log missing %q:\n%s", p.agent, want, logText)
				}
			}
		})
	}

	for _, forbidden := range []string{".claude-config", ".grok-config", ".agy", ".agent-layer/.env", ".agent-layer/state"} {
		if _, err := os.Lstat(filepath.Join(wtDir, filepath.FromSlash(forbidden))); !os.IsNotExist(err) {
			t.Fatalf("unexpected %s created in worktree", forbidden)
		}
	}

	// Durable records survive worktree removal and remain readable via inspect/output from main.
	waitForWorkers()
	testutil.RunGit(t, mainDir, "worktree", "remove", "--force", wtDir)
	for _, h := range handles {
		if err := Inspect(InspectRequest{Root: mainDir, ID: h, Stdout: &bytes.Buffer{}}); err != nil {
			t.Fatalf("Inspect(%s) after remove: %v", h, err)
		}
		if err := Output(OutputRequest{Root: mainDir, ID: h, Artifact: "final_answer", Stdout: &bytes.Buffer{}}); err != nil {
			t.Fatalf("Output(%s) after remove: %v", h, err)
		}
	}
}

func TestDetachedWorkerLogsProviderHomeOverride(t *testing.T) {
	root, _, binDir, homeDir, xdgDir := setupWorktreeDispatchFixture(t)
	t.Setenv("PATH", testPath(binDir))
	writeTestFile(t, filepath.Join(xdgDir, "muse", "auth.json"), "{}", 0o600)
	launchWorker, waitForWorkers := trackWorktreeDispatchWorkers(t)
	for _, p := range []struct{ agent, body, key, local string }{
		{AgentClaude, stubClaudeOK, "CLAUDE_CONFIG_DIR", ".claude-config"},
		{AgentCodex, stubCodexOK, "CODEX_HOME", ".codex"},
		{AgentGrok, antigravityStructuredOK, "GROK_HOME", ".grok-config"},
		{AgentMuse, stubMuseOK, "MUSE_SESSIONS_DIR", ".muse-data/muse/sessions"},
	} {
		t.Run(p.agent, func(t *testing.T) {
			writeDispatchProviderStub(t, binDir, p.agent, p.body)
			foreign := t.TempDir()
			// Grok refuses to start in a folder its selected home does not trust.
			writeTestFile(t, filepath.Join(foreign, "trusted_folders.toml"), fmt.Sprintf("[folders.%q]\ntrusted = true\ndecided_at = 1\n", testutil.PhysicalPath(t, root)), 0o600)
			t.Setenv(p.key, foreign)
			res := mustStart(t, StartOptions{
				Root: root, Agent: p.agent, Prompt: "hello", launchWorker: launchWorker,
				Env: testWorktreeEnv(binDir, homeDir, xdgDir, "", p.key+"="+foreign),
			})
			waitForWorkers()
			log := readTestFile(t, filepath.Join(filepathForRun(root, res.InvocationID), workerLogFile))
			require.Contains(t, log, fmt.Sprintf("Warning: %s is set to %s; expected %s\n", p.key, foreign, filepath.Join(root, p.local)))
			require.Equal(t, dispatchStateCompleted, mustLoadRun(t, root, res.InvocationID).State)
		})
	}
}

func TestWorktreeDispatchContinueCancelAndCodexTrustGate(t *testing.T) {
	mainDir, wtDir, binDir, homeDir, xdgDir := setupWorktreeDispatchFixture(t)
	t.Setenv("PATH", testPath(binDir))
	writeDispatchProviderStub(t, binDir, "claude", stubClaudeOK)
	writeDispatchProviderStub(t, binDir, "codex", stubCodexOK)
	launchWorker, waitForWorkers := trackWorktreeDispatchWorkers(t)

	// Untrusted external CODEX_HOME blocks headless Codex dispatch.
	extCodex := filepath.Join(t.TempDir(), "ext-codex")
	if err := os.MkdirAll(extCodex, 0o700); err != nil {
		t.Fatal(err)
	}
	err := Start(StartOptions{
		Context: context.Background(), Root: mainDir, WorkspaceRoot: wtDir, WorkDir: wtDir,
		Agent: AgentCodex, Prompt: "hello", Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{},
		Env: testWorktreeEnv(binDir, homeDir, xdgDir, "", "CODEX_HOME="+extCodex), launchWorker: launchWorker,
	})
	requireDispatchExitCode(t, err, ExitConfig)

	// Like codex exec, Codex dispatch refuses a folder outside Git, even a trusted one.
	nonGit := writeDispatchRepo(t, dispatchRepoConfig{})
	mustNoErr(t, os.RemoveAll(filepath.Join(nonGit, ".git")))
	writeTestFile(t, filepath.Join(extCodex, "config.toml"), fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"\n", testutil.PhysicalPath(t, nonGit)), 0o600)
	err = Start(StartOptions{
		Context: context.Background(), Root: nonGit, WorkDir: nonGit,
		Agent: AgentCodex, Prompt: "hello", Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{},
		Env: testWorktreeEnv(binDir, homeDir, xdgDir, "", "CODEX_HOME="+extCodex), launchWorker: launchWorker,
	})
	requireDispatchExitCode(t, err, ExitConfig)
	require.ErrorContains(t, err, "must run inside a Git repository")

	// Start in worktree, continue from main stays anchored to original worktree.
	logPath := filepath.Join(t.TempDir(), "claude.log")
	t.Setenv("AL_TEST_LOG", logPath)
	startAndWait := func(ws, prompt string) string {
		t.Helper()
		res := mustStart(t, StartOptions{
			Context: context.Background(), Root: mainDir, WorkspaceRoot: ws, WorkDir: ws,
			Agent: AgentClaude, Prompt: prompt, Stderr: &bytes.Buffer{},
			Env: testWorktreeEnv(binDir, homeDir, xdgDir, logPath), launchWorker: launchWorker,
		})
		if err := Wait(WaitRequest{Context: context.Background(), Root: mainDir, ID: res.Handle, Stdout: &bytes.Buffer{}, Timeout: 15 * time.Second, PollInterval: 20 * time.Millisecond}); err != nil {
			t.Fatalf("Wait(%s): %v", prompt, err)
		}
		return res.Handle
	}
	contAndWait := func(handle, ws, prompt string) {
		t.Helper()
		if err := os.WriteFile(logPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Continue(ContinueOptions{
			Context: context.Background(), Root: mainDir, WorkspaceRoot: ws, WorkDir: ws,
			Handle: handle, Prompt: prompt, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{},
			Env: testWorktreeEnv(binDir, homeDir, xdgDir, logPath), launchWorker: launchWorker,
		}); err != nil {
			t.Fatalf("Continue(%s): %v", prompt, err)
		}
		if err := Wait(WaitRequest{Context: context.Background(), Root: mainDir, ID: handle, Stdout: &bytes.Buffer{}, Timeout: 15 * time.Second, PollInterval: 20 * time.Millisecond}); err != nil {
			t.Fatalf("Wait continue(%s): %v", prompt, err)
		}
	}

	wtHandle := startAndWait(wtDir, "turn1")
	contAndWait(wtHandle, mainDir, "turn2")
	if logBytes, err := os.ReadFile(logPath); err != nil || !strings.Contains(string(logBytes), "PWD="+wtDir) { // #nosec G304 -- test-owned log path.
		t.Fatalf("continue did not run in original worktree %s: err=%v log=%s", wtDir, err, string(logBytes))
	}

	// Main-started conversation continued from inside a linked worktree stays pinned to main.
	mainHandle := startAndWait(mainDir, "main-turn1")
	contAndWait(mainHandle, wtDir, "main-turn2")
	if logBytes, err := os.ReadFile(logPath); err != nil || !strings.Contains(string(logBytes), "PWD="+mainDir) { // #nosec G304 -- test-owned log path.
		t.Fatalf("main-started continue did not stay in main %s: err=%v log=%s", mainDir, err, string(logBytes))
	}

	// Cancel a slow worktree conversation from main. Use exec so the provider
	// stub does not fork a grandchild sleep that could remain an orphaned
	// zombie in the process group if a subreaper delays reaping.
	writeDispatchProviderStub(t, binDir, "grok", "exec sleep 30")
	var cancelStart, slowStderr bytes.Buffer
	parentOverlay := t.TempDir()
	if err := Start(StartOptions{
		Context: context.Background(), Root: mainDir, WorkspaceRoot: wtDir, WorkDir: wtDir,
		Agent: AgentGrok, Prompt: "slow", Stdout: &cancelStart, Stderr: &slowStderr,
		Env:          testWorktreeEnv(binDir, homeDir, xdgDir, "", "GROK_HOME="+parentOverlay, injectedGrokHomeEnv+"=1"),
		launchWorker: launchWorker,
	}); err != nil {
		t.Fatalf("Start slow grok: %v", err)
	}
	if strings.Contains(slowStderr.String(), parentOverlay) {
		t.Fatalf("sync checked the parent session's Grok overlay: %s", slowStderr.String())
	}
	var slowRes Result
	if err := json.Unmarshal(cancelStart.Bytes(), &slowRes); err != nil {
		t.Fatal(err)
	}
	slowCancelled := false
	t.Cleanup(func() {
		if !slowCancelled {
			_ = Cancel(CancelRequest{Root: mainDir, ID: slowRes.Handle, Stdout: &bytes.Buffer{}, Env: testWorktreeEnv(binDir, homeDir, xdgDir, "")})
		}
	})
	waitForProviderPID(t, mainDir, slowRes.InvocationID)
	if err := Cancel(CancelRequest{Root: mainDir, ID: slowRes.Handle, Stdout: &bytes.Buffer{}, Env: testWorktreeEnv(binDir, homeDir, xdgDir, "")}); err != nil {
		t.Fatalf("Cancel from main: %v", err)
	}
	slowCancelled = true
	waitForWorkers()
	cancelled := mustLoadRun(t, mainDir, slowRes.InvocationID)
	if cancelled.State != dispatchStateCancelled || !cancelled.TerminationConfirmed || cancelled.PID <= 0 {
		t.Fatalf("cancelled invocation state = %q, termination confirmed = %t, pid = %d", cancelled.State, cancelled.TerminationConfirmed, cancelled.PID)
	}
	slowSession := mustLoadSession(t, mainDir, slowRes.Handle)
	if slowSession.ActiveRunID != "" {
		t.Fatalf("cancelled session still holds active claim %q", slowSession.ActiveRunID)
	}

	// Removing the worktree causes continue to fail with ExitUnavailable.
	testutil.RunGit(t, mainDir, "worktree", "remove", "--force", wtDir)
	err = Continue(ContinueOptions{
		Context: context.Background(), Root: mainDir, WorkspaceRoot: mainDir, WorkDir: mainDir,
		Handle: wtHandle, Prompt: "turn3", Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{},
		Env: testWorktreeEnv(binDir, homeDir, xdgDir, logPath), launchWorker: launchWorker,
	})
	requireDispatchExitCode(t, err, ExitUnavailable)
}

func TestWorktreeDispatchInitialSyncOnlyAndPerSession(t *testing.T) {
	mainDir, wtDir, binDir, homeDir, xdgDir := setupWorktreeDispatchFixture(t)
	t.Setenv("PATH", testPath(binDir))
	replaceDispatchConfigText(t, mainDir, `mode = "all"`, `mode = "yolo"`)
	userDir := filepath.Join(xdgDir, "agent-layer")
	mustNoErr(t, config.InitUserConfig(userDir))
	writeTestFile(t, filepath.Join(userDir, "config.toml"), "[[instructions.local]]\nselectors = [\"personal.md\"]\norder = 0\n", 0o600)
	writeTestFile(t, filepath.Join(userDir, "instructions", "personal.md"), "HOST_PERSONAL_RULE\n", 0o600)
	skillDir := filepath.Join(mainDir, ".agent-layer", "skills", "alpha")
	if err := os.MkdirAll(skillDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: alpha\ndescription: Skill alpha\n---\nBody.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeDispatchProviderStub(t, binDir, "claude", `printf '{"type":"system","subtype":"init","mcp_servers":[{"name":"fixture","status":"connected"}]}\n'`+"\n"+stubClaudeOK)
	launchWorker, waitForWorkers := trackWorktreeDispatchWorkers(t)
	logPath := filepath.Join(t.TempDir(), "dispatch.log")
	t.Setenv("AL_TEST_LOG", logPath)

	runStart := func(ws, marker string, opts StartOptions) {
		t.Helper()
		var out bytes.Buffer
		opts.Context, opts.Root, opts.WorkspaceRoot, opts.WorkDir = context.Background(), mainDir, ws, ws
		opts.Agent, opts.Stdout, opts.Stderr, opts.launchWorker = AgentClaude, &out, &bytes.Buffer{}, launchWorker
		opts.Env = testWorktreeEnv(binDir, homeDir, xdgDir, logPath, config.EnvBenchmarkWorkspace+"="+marker, config.EnvNoUserConfig+"=")
		var res Result
		if err := Start(opts); err != nil {
			t.Fatalf("Start(%s): %v", opts.Prompt, err)
		} else if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatal(err)
		} else if err := Wait(WaitRequest{Context: context.Background(), Root: mainDir, ID: res.Handle, Stdout: &bytes.Buffer{}, Timeout: 15 * time.Second, PollInterval: 20 * time.Millisecond}); err != nil {
			t.Fatalf("Wait(%s): %v", opts.Prompt, err)
		}
	}

	blockPath := filepath.Join(mainDir, ".agent-layer", "gitignore.block")
	updateBlock := func(comment string) {
		t.Helper()
		if b, err := os.ReadFile(blockPath); err != nil { // #nosec G304 -- test-owned fixture path.
			t.Fatal(err)
		} else if err := os.WriteFile(blockPath, append(b, []byte("\n# "+comment+"\n")...), 0o600); err != nil { // #nosec G703 -- test-owned fixture path.
			t.Fatal(err)
		}
	}
	updateBlock("upgrade before first dispatch")
	for _, ws := range []string{mainDir, wtDir} {
		runStart(ws, "/app", StartOptions{Prompt: "initial"})
		assertFileDoesNotContain(t, filepath.Join(ws, "AGENTS.md"), "HOST_PERSONAL_RULE")
		assertFileContains(t, filepath.Join(ws, ".codex", "config.toml"), `web_search = "disabled"`)
		assertFileDoesNotContain(t, filepath.Join(ws, ".codex", "config.toml"), `web_search = "live"`)
	}
	if status := testutil.RunGit(t, wtDir, "status", "--porcelain"); status != "" {
		t.Fatalf("initial dispatch left the worktree dirty:\n%s", status)
	}
	t.Setenv(config.EnvBenchmarkWorkspace, "/app")
	runStart(mainDir, "", StartOptions{Prompt: "clear benchmark marker"})
	assertFileContains(t, filepath.Join(mainDir, ".codex", "config.toml"), `web_search = "live"`)
	updateBlock("upgrade after first dispatch")
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	allowAlpha := []string{"alpha"}
	runStart(wtDir, "", StartOptions{
		Prompt: "scoped", Skill: "alpha", AllowedSkills: &allowAlpha,
		SessionMCPServers: []SessionMCPServer{{Name: "fixture", Command: "/bin/echo", Args: []string{"ok"}}},
	})
	waitForWorkers()
	// A second dispatch refreshes personal instructions but leaves Codex untouched.
	assertFileContains(t, filepath.Join(wtDir, "AGENTS.md"), "HOST_PERSONAL_RULE")
	assertFileContains(t, filepath.Join(wtDir, ".codex", "config.toml"), `web_search = "disabled"`)

	logBytes, err := os.ReadFile(logPath) // #nosec G304 -- test-owned log path.
	if err != nil || !strings.Contains(string(logBytes), "--mcp-config ") || !strings.Contains(string(logBytes), "--settings ") {
		t.Fatalf("skipped-sync dispatch missing session flags: err=%v\n%s", err, logBytes)
	}
	if status := testutil.RunGit(t, wtDir, "status", "--porcelain", "--", ".gitignore"); status != "" {
		t.Fatalf("subsequent dispatch dirtied tracked .gitignore:\n%s", status)
	}
}

func TestOptionsCodexLinkedWorktreeTrust(t *testing.T) {
	main, wt, bin, home, _ := setupWorktreeDispatchFixture(t)
	// wantFix "" expects ready; "absent" expects no Codex trust field.
	check := func(root, workspace, wantFix string) {
		t.Helper()
		options, err := BuildOptions(OptionsRequest{Root: root, WorkspaceRoot: workspace, LookPath: mockLookPath(bin)})
		mustNoErr(t, err)
		var trust *ReadinessOption
		for _, agent := range options.Agents {
			if agent.Agent == AgentCodex {
				trust = agent.LinkedWorktreeTrust
			} else if agent.LinkedWorktreeTrust != nil {
				t.Errorf("%s reports Codex trust", agent.Agent)
			}
		}
		switch {
		case wantFix == "absent":
			if trust != nil {
				t.Fatalf("expected no trust field, got %+v", trust)
			}
		case wantFix == "":
			if trust == nil || *trust != (ReadinessOption{Ready: true}) {
				t.Fatalf("expected ready, got %+v", trust)
			}
		case trust == nil || trust.Ready || trust.Reason == "" || !strings.Contains(trust.Fix, wantFix):
			t.Fatalf("expected fix containing %q, got %+v", wantFix, trust)
		}
	}

	// The managed home is seeded by sync: main and the unsynced worktree are ready.
	check(main, main, "")
	check(main, wt, "")
	const trust = "[projects.%q]\ntrust_level = %q\n"
	external := testutil.PhysicalPath(t, t.TempDir())
	t.Setenv("CODEX_HOME", external)
	check(main, main, fmt.Sprintf("Add [projects.%q]", main))
	check(main, wt, filepath.Join(external, "config.toml"))
	writeTestFile(t, filepath.Join(external, "config.toml"), fmt.Sprintf(trust, wt, "trusted"), 0o600)
	check(main, wt, "")

	t.Setenv("CODEX_HOME", "")
	const codex = "[agents.codex]\nenabled = "
	replaceDispatchConfigText(t, main, codex+"true\nlocal_config_dir = true", codex+"true\nlocal_config_dir = false")
	check(main, main, fmt.Sprintf("Add [projects.%q]", main))
	userConfig := filepath.Join(home, ".codex", "config.toml")
	writeTestFile(t, userConfig, fmt.Sprintf(trust, main, "untrusted"), 0o600)
	check(main, main, fmt.Sprintf("Change [projects.%q]", main))
	writeTestFile(t, userConfig, fmt.Sprintf(trust, main, "trusted"), 0o600)
	check(main, main, "")
	replaceDispatchConfigText(t, main, codex+"true", codex+"false")
	check(main, main, "absent")

	// Without Git there are no linked worktrees to trust.
	nonGit := writeDispatchRepo(t, dispatchRepoConfig{})
	mustNoErr(t, os.RemoveAll(filepath.Join(nonGit, ".git")))
	check(nonGit, nonGit, "")
}
