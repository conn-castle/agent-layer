package agentdispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func runGitDispatch(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- fixed test helper.
	cmd.Env = append(gitenv.WithoutDiscovery(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// isolatedWorktreeEnv builds a minimal, hermetic environment without copying
// ambient provider-home overrides or unrelated AL_* secrets from os.Environ().
func isolatedWorktreeEnv(binDir, homeDir, xdgDir, logPath string, extra ...string) []string {
	env := []string{
		"PATH=" + testPath(binDir),
		"HOME=" + homeDir,
		"XDG_CONFIG_HOME=" + xdgDir,
		clients.EnvDispatchActive + "=0",
	}
	if tmpDir := os.Getenv("TMPDIR"); tmpDir != "" {
		env = append(env, "TMPDIR="+tmpDir)
	}
	if logPath != "" {
		env = append(env, "AL_TEST_LOG="+logPath)
	}
	return append(env, extra...)
}

// writeWorktreeDispatchStub writes a provider stub that records only an
// explicit allowlist of non-sensitive diagnostic fields (never wildcard AL_*
// env dumps or raw secret values).
func writeWorktreeDispatchStub(t *testing.T, binDir, name, bodyScript string) {
	t.Helper()
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	version := supportedProviderVersions[map[string]string{
		"claude": AgentClaude,
		"codex":  AgentCodex,
		"agy":    AgentAntigravity,
		"grok":   AgentGrok,
		"muse":   AgentMuse,
	}[name]]
	drainStdin := "cat >/dev/null"
	if name == "agy" || name == "grok" || name == "muse" {
		drainStdin = ""
	}
	content := fmt.Sprintf(`#!/bin/sh
if [ "${1:-}" = "--version" ]; then
  printf '%%s\n' %q
  exit 0
fi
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
  secret_leaked="no"
  {
    i=0
    for arg in "$@"; do
      case "$arg" in
        *main-dispatch-secret*)
          secret_leaked="yes"
          echo "ARG_${i}=<REDACTED_SECRET>"
          ;;
        *)
          echo "ARG_${i}=${arg}"
          ;;
      esac
      i=$((i + 1))
    done
    echo "ARG_SECRET_LEAKED=${secret_leaked}"
    if [ "${AL_SECRET_TOKEN:-}" = "main-dispatch-secret" ]; then
      echo "AL_SECRET_TOKEN_MATCH=yes"
    else
      echo "AL_SECRET_TOKEN_MATCH=no"
    fi
    printf 'AL_REPO_ROOT=%%s\n' "${AL_REPO_ROOT:-}"
    printf 'AL_WORKSPACE_ROOT=%%s\n' "${AL_WORKSPACE_ROOT:-}"
    printf 'CODEX_HOME=%%s\n' "${CODEX_HOME:-}"
    printf 'CLAUDE_CONFIG_DIR=%%s\n' "${CLAUDE_CONFIG_DIR:-}"
    printf 'GROK_HOME=%%s\n' "${GROK_HOME:-}"
    printf 'PWD=%%s\nGIT_TOP=%%s\n' "$PWD" "$(git rev-parse --show-toplevel)"
  } >> "$AL_TEST_LOG"
fi
%s
if [ %q = "codex" ]; then
  printf '{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}\n'
fi
%s
if [ %q = "claude" ]; then
  session=""
  previous=""
  for arg in "$@"; do
    if [ "$previous" = "session" ] || [ "$previous" = "resume" ]; then
      session="$arg"
      previous=""
      continue
    fi
    case "$arg" in
      --session-id) previous="session" ;;
      --resume) previous="resume" ;;
    esac
  done
  printf '{"type":"result","session_id":"%%s","result":"ok","is_error":false}\n' "$session"
fi
if [ %q = "codex" ]; then
  printf '{"type":"turn.completed"}\n'
fi
`, version, name, drainStdin, name, bodyScript, name, name)
	if err := os.WriteFile(filepath.Join(binDir, name), []byte(content), 0o700); err != nil { // #nosec G306 -- test stub executable.
		t.Fatalf("write stub %s: %v", name, err)
	}
}

func setupLinkedWorktreeDispatchRepo(t *testing.T, monorepoSubdir string) (configRoot, workspaceRoot, mainGitRoot, wtGitRoot string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("GROK_HOME", "")
	t.Setenv("AL_REPO_ROOT", "")
	t.Setenv("AL_WORKSPACE_ROOT", "")
	t.Setenv(clients.EnvDispatchActive, "0")
	t.Setenv(clients.EnvDispatchMaxDepth, "")

	base := t.TempDir()
	mainGitRoot = filepath.Join(base, "main")
	if err := os.MkdirAll(mainGitRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	runGitDispatch(t, mainGitRoot, "init", "--quiet")

	cfgBase := mainGitRoot
	if monorepoSubdir != "" {
		cfgBase = filepath.Join(mainGitRoot, monorepoSubdir)
		if err := os.MkdirAll(cfgBase, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := install.Run(cfgBase, install.Options{System: install.RealSystem{}}); err != nil {
		t.Fatalf("install.Run: %v", err)
	}
	instDir := filepath.Join(cfgBase, ".agent-layer", "instructions")
	if entries, err := os.ReadDir(instDir); err == nil {
		for _, e := range entries {
			_ = os.RemoveAll(filepath.Join(instDir, e.Name()))
		}
	}
	if err := os.WriteFile(filepath.Join(instDir, "00_rules.md"), []byte("rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgBase, ".agent-layer", "commands.allow"), []byte("git status\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgBase, ".agent-layer", ".env"), []byte("AL_SECRET_TOKEN=main-dispatch-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgTOML := `[approvals]
mode = "all"

[[instructions.local]]
order = 0
selectors = ["00_rules.md"]

[agents.claude]
enabled = true
local_config_dir = true

[agents.claude_vscode]
enabled = false

[agents.codex]
enabled = true
local_config_dir = true

[agents.vscode]
enabled = false

[agents.antigravity]
enabled = true

[agents.copilot_cli]
enabled = false

[agents.grok]
enabled = true

[agents.muse]
enabled = true

[[mcp.servers]]
id = "project-srv"
enabled = true
transport = "stdio"
command = "${AL_REPO_ROOT}/bin/proj"
args = ["--root=${AL_REPO_ROOT}", "--token=${AL_SECRET_TOKEN}"]
env = { MIXED = "${AL_REPO_ROOT}:${AL_SECRET_TOKEN}" }
`
	if err := os.WriteFile(filepath.Join(cfgBase, ".agent-layer", "config.toml"), []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgBase, "marker.txt"), []byte("main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitDispatch(t, mainGitRoot, "add", ".")
	runGitDispatch(t, mainGitRoot, "commit", "--quiet", "-m", "init")

	wtGitRoot = filepath.Join(base, "wt-a")
	runGitDispatch(t, mainGitRoot, "worktree", "add", "--quiet", "-b", "wt-a", wtGitRoot)

	mainGitRoot = testutil.PhysicalPath(t, mainGitRoot)
	wtGitRoot = testutil.PhysicalPath(t, wtGitRoot)
	configRoot = mainGitRoot
	workspaceRoot = wtGitRoot
	if monorepoSubdir != "" {
		configRoot = filepath.Join(mainGitRoot, monorepoSubdir)
		workspaceRoot = filepath.Join(wtGitRoot, monorepoSubdir)
	}
	return configRoot, workspaceRoot, mainGitRoot, wtGitRoot
}

func startAndRunWorkerInTest(t *testing.T, opts StartOptions) Result {
	t.Helper()
	var gate *os.File
	var started bytes.Buffer
	opts.Stdout = &started
	opts.launchWorker = func(string, string, string) (launchedWorker, error) {
		read, write, err := os.Pipe()
		gate = read
		return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, err
	}
	if err := Start(opts); err != nil {
		t.Fatalf("Start(%s): %v", opts.Agent, err)
	}
	defer func() { _ = gate.Close() }()
	var result Result
	if err := json.Unmarshal(started.Bytes(), &result); err != nil {
		t.Fatalf("decode Start result: %v (%s)", err, started.String())
	}
	if err := RunWorker(opts.Root, result.InvocationID, gate); err != nil {
		t.Fatalf("RunWorker(%s, %s): %v", opts.Agent, result.InvocationID, err)
	}
	return result
}

func continueAndRunWorkerInTest(t *testing.T, opts ContinueOptions) Result {
	t.Helper()
	var gate *os.File
	var out bytes.Buffer
	opts.Stdout = &out
	opts.launchWorker = func(string, string, string) (launchedWorker, error) {
		read, write, err := os.Pipe()
		gate = read
		return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, err
	}
	if err := Continue(opts); err != nil {
		t.Fatalf("Continue(%s): %v", opts.Handle, err)
	}
	defer func() { _ = gate.Close() }()
	var result Result
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode Continue result: %v (%s)", err, out.String())
	}
	if err := RunWorker(opts.Root, result.InvocationID, gate); err != nil {
		t.Fatalf("RunWorker continue(%s): %v", result.InvocationID, err)
	}
	return result
}

func TestDispatchLinkedWorktree_AllFiveProvidersAndMonorepo(t *testing.T) {
	sessionMCPJSON := `{"mcpServers":{"ephemeral":{"command":"/bin/echo","args":["hello"]}}}`

	providers := []struct {
		agent  string
		binary string
		script string
	}{
		{
			agent:  AgentClaude,
			binary: "claude",
			script: `session=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "s" ]; then session="$arg"; prev=""; continue; fi
  case "$arg" in --session-id|--resume) prev="s" ;; esac
done
printf '{"type":"system","subtype":"init","session_id":"%s","mcp_servers":[{"name":"ephemeral","status":"connected"}]}\n' "$session"
printf '{"type":"stream_event","event":{"delta":{"type":"text_delta","text":"claude wt ok"}}}\n'`,
		},
		{
			agent:  AgentCodex,
			binary: "codex",
			script: `printf '{"type":"item.completed","item":{"type":"agent_message","text":"codex wt ok"}}\n'`,
		},
		{
			agent:  AgentAntigravity,
			binary: "agy",
			script: antigravityStructuredOK,
		},
		{
			agent:  AgentGrok,
			binary: "grok",
			script: antigravityStructuredOK,
		},
		{
			agent:  AgentMuse,
			binary: "muse",
			script: `while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) session="$2"; shift ;;
  esac
  shift
done
printf '{"schema_version":1,"stream":{"kind":"session","id":"%s"},"payload_type":"session.run.linked","payload":{"kind":"session_run_linked","command_id":"r1","run_stream":{"kind":"run","id":"r1"}}}\n' "$session"
printf '{"schema_version":1,"stream":{"kind":"session","id":"%s"},"payload_type":"run.terminal.completed","payload":{"kind":"run_terminal","command_id":"r1","run_stream":{"kind":"run","id":"r1"},"terminal":"completed","text":"muse wt ok"}}\n' "$session"`,
		},
	}

	// Prove the fixture stays hermetic even when the outer environment exports
	// harmless provider-home overrides and an unrelated AL_* credential.
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "ambient-codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "ambient-claude"))
	t.Setenv("GROK_HOME", filepath.Join(t.TempDir(), "ambient-grok"))
	t.Setenv("AL_AMBIENT_UNRELATED_SECRET", "must-never-appear-in-logs")

	for _, monorepo := range []string{"", filepath.Join("packages", "app")} {
		suiteName := "standard"
		if monorepo != "" {
			suiteName = "monorepo"
		}
		t.Run(suiteName, func(t *testing.T) {
			configRoot, workspaceRoot, mainGitRoot, wtGitRoot := setupLinkedWorktreeDispatchRepo(t, monorepo)
			workSub := filepath.Join(workspaceRoot, "sub")
			if err := os.MkdirAll(workSub, 0o750); err != nil {
				t.Fatal(err)
			}
			mcpFile := filepath.Join(t.TempDir(), "session-mcp.json")
			if err := os.WriteFile(mcpFile, []byte(sessionMCPJSON), 0o600); err != nil {
				t.Fatal(err)
			}

			// Verify BuildOptions succeeds for the linked worktree with hermetic env.
			optsResp, err := BuildOptions(OptionsRequest{
				Context:       context.Background(),
				Root:          configRoot,
				WorkspaceRoot: workspaceRoot,
				Env:           isolatedWorktreeEnv(t.TempDir(), os.Getenv("HOME"), os.Getenv("XDG_CONFIG_HOME"), ""),
				LookPath:      alwaysFound,
				VersionLookup: func(_, agent string) (string, error) { return supportedProviderVersions[agent], nil },
			})
			if err != nil || len(optsResp.Agents) == 0 {
				t.Fatalf("BuildOptions in linked worktree failed: resp=%+v err=%v", optsResp, err)
			}

			for _, p := range providers {
				t.Run(p.agent, func(t *testing.T) {
					binDir := t.TempDir()
					logPath := filepath.Join(t.TempDir(), p.agent+".log")
					writeWorktreeDispatchStub(t, binDir, p.binary, p.script)
					t.Setenv("PATH", testPath(binDir))
					t.Setenv("AL_TEST_LOG", logPath)
					t.Setenv("GIT_DIR", "/poison/git")
					t.Setenv("GIT_WORK_TREE", "/poison/wt")
					t.Setenv("AL_REPO_ROOT", "/poison/root")

					providerEnv := isolatedWorktreeEnv(
						binDir,
						os.Getenv("HOME"),
						os.Getenv("XDG_CONFIG_HOME"),
						logPath,
						"GIT_DIR=/poison/git",
						"GIT_WORK_TREE=/poison/wt",
						"AL_REPO_ROOT=/poison/root",
					)

					var mcpConfigs []string
					// Non-ACP providers (claude, codex, muse) don't require an ACP client-side
					// subprocess handshake against __dispatch-session-mcp from a shell stub.
					if p.agent != AgentAntigravity && p.agent != AgentGrok {
						mcpConfigs = []string{mcpFile}
					}

					started := startAndRunWorkerInTest(t, StartOptions{
						Root:          configRoot,
						WorkspaceRoot: workspaceRoot,
						WorkDir:       workSub,
						Agent:         p.agent,
						Prompt:        "check linked worktree",
						MCPConfigs:    mcpConfigs,
						Env:           providerEnv,
						LookPath:      mockLookPath(binDir),
						VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[p.agent], nil },
					})

					var inspectOut bytes.Buffer
					if err := Inspect(InspectRequest{Root: configRoot, Handle: started.Handle, Stdout: &inspectOut}); err != nil {
						t.Fatalf("Inspect(%s): %v", started.Handle, err)
					}
					var inspected Result
					if err := json.Unmarshal(inspectOut.Bytes(), &inspected); err != nil {
						t.Fatal(err)
					}
					if inspected.State != dispatchStateCompleted {
						t.Fatalf("provider %s state = %q, want completed (%+v)", p.agent, inspected.State, inspected)
					}

					logBytes, err := os.ReadFile(logPath) // #nosec G304 -- test-owned log path.
					if err != nil {
						t.Fatal(err)
					}
					logText := string(logBytes)

					if strings.Contains(logText, "must-never-appear-in-logs") {
						t.Fatalf("%s stub log leaked unrelated ambient secret", p.agent)
					}

					// Verify workspace cwd, real git rev-parse toplevel, env hygiene, main secret, and main homes.
					if !strings.Contains(logText, "PWD="+workSub) {
						t.Fatalf("%s did not run in worktree subdir %s:\n%s", p.agent, workSub, logText)
					}
					if !strings.Contains(logText, "GIT_TOP="+wtGitRoot) {
						t.Fatalf("%s real git rev-parse --show-toplevel did not target worktree %s:\n%s", p.agent, wtGitRoot, logText)
					}
					if !strings.Contains(logText, "AL_REPO_ROOT="+workspaceRoot) || !strings.Contains(logText, "AL_WORKSPACE_ROOT="+workspaceRoot) {
						t.Fatalf("%s missing worktree AL_REPO_ROOT / AL_WORKSPACE_ROOT:\n%s", p.agent, logText)
					}
					if !strings.Contains(logText, "AL_SECRET_TOKEN_MATCH=yes") {
						t.Fatalf("%s missing main .env secret:\n%s", p.agent, logText)
					}
					switch p.agent {
					case AgentClaude:
						if !strings.Contains(logText, "CLAUDE_CONFIG_DIR="+filepath.Join(configRoot, ".claude-config")) {
							t.Fatalf("claude did not use main CLAUDE_CONFIG_DIR:\n%s", logText)
						}
					case AgentCodex:
						if !strings.Contains(logText, "CODEX_HOME="+filepath.Join(configRoot, ".codex")) {
							t.Fatalf("codex did not use main CODEX_HOME:\n%s", logText)
						}
						// Mixed ${AL_REPO_ROOT}+secret MUST stay absent from Codex argv!
						if !strings.Contains(logText, "ARG_SECRET_LEAKED=no") {
							t.Fatalf("codex leaked secret onto argv:\n%s", logText)
						}
					case AgentAntigravity:
						if !strings.Contains(logText, "--gemini_dir="+filepath.Join(configRoot, ".agy")) {
							t.Fatalf("antigravity did not use main --gemini_dir:\n%s", logText)
						}
						if !strings.Contains(logText, `"cwd":"`+workSub+`"`) {
							t.Fatalf("antigravity ACP session/new missing worktree cwd %s:\n%s", workSub, logText)
						}
					case AgentGrok:
						if !strings.Contains(logText, "GROK_HOME="+filepath.Join(configRoot, ".grok-config")) {
							t.Fatalf("grok did not use main GROK_HOME:\n%s", logText)
						}
						if !strings.Contains(logText, `"cwd":"`+workSub+`"`) {
							t.Fatalf("grok ACP session/new missing worktree cwd %s:\n%s", workSub, logText)
						}
					case AgentMuse:
						if !strings.Contains(logText, "="+workspaceRoot) {
							t.Fatalf("muse missing --workspace %s:\n%s", workspaceRoot, logText)
						}
					}

					// Zero provider homes, .env, or dispatch records in worktree.
					for _, forbidden := range []string{".agy", ".grok-config", ".claude-config", filepath.Join(".agent-layer", ".env"), filepath.Join(".agent-layer", "state")} {
						if _, err := os.Lstat(filepath.Join(workspaceRoot, forbidden)); !os.IsNotExist(err) {
							t.Fatalf("forbidden %q created inside worktree %s", forbidden, workspaceRoot)
						}
					}
					_ = mainGitRoot
				})
			}
		})
	}
}

func TestDispatchLinkedWorktree_CrossCheckoutLifecycleContinuationIdentityAndSymlinkEscape(t *testing.T) {
	configRoot, workspaceRoot, mainGitRoot, wtGitRoot := setupLinkedWorktreeDispatchRepo(t, "")
	wtSub := filepath.Join(workspaceRoot, "nested")
	if err := os.MkdirAll(wtSub, 0o750); err != nil {
		t.Fatal(err)
	}

	// Create a second worktree to exercise cross-checkout continue from another worktree too.
	otherWT := filepath.Join(filepath.Dir(wtGitRoot), "wt-b")
	runGitDispatch(t, mainGitRoot, "worktree", "add", "--quiet", "-b", "wt-b", otherWT)
	otherWT = testutil.PhysicalPath(t, otherWT)

	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "codex.log")
	writeWorktreeDispatchStub(t, binDir, "codex", `printf '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}\n'`)
	t.Setenv("PATH", testPath(binDir))
	t.Setenv("AL_TEST_LOG", logPath)
	baseEnv := isolatedWorktreeEnv(binDir, os.Getenv("HOME"), os.Getenv("XDG_CONFIG_HOME"), logPath)

	// 1. Reserve + Start via --reservation in wtSub.
	var reserveOut bytes.Buffer
	if err := Reserve(ReserveOptions{Root: configRoot, Stdout: &reserveOut, Env: baseEnv}); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	var reserved Result
	if err := json.Unmarshal(reserveOut.Bytes(), &reserved); err != nil {
		t.Fatal(err)
	}
	started := startAndRunWorkerInTest(t, StartOptions{
		Root:          configRoot,
		WorkspaceRoot: workspaceRoot,
		WorkDir:       wtSub,
		Agent:         AgentCodex,
		Reservation:   &reserved.Handle,
		Prompt:        "turn 1",
		Env:           baseEnv,
		LookPath:      mockLookPath(binDir),
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
	})

	// 2. Cross-checkout Wait, Inspect, and Output from main while worktree exists.
	var waitOut, inspectOut, outputOut bytes.Buffer
	if err := Wait(WaitRequest{Root: configRoot, Handle: started.Handle, Stdout: &waitOut, Timeout: 5 * time.Second}); err != nil {
		t.Fatalf("Wait from main: %v", err)
	}
	if err := Inspect(InspectRequest{Root: configRoot, Handle: started.Handle, Stdout: &inspectOut}); err != nil {
		t.Fatalf("Inspect from main: %v", err)
	}
	if err := Output(OutputRequest{Root: configRoot, Handle: started.Handle, Artifact: "final_answer", Stdout: &outputOut}); err != nil {
		t.Fatalf("Output from main: %v", err)
	}

	// 2b. In-place `git worktree repair` (with worktree.useRelativePaths=true) rewrites
	// .git and admin gitdir mtimes while preserving worktree instance identity -> Continue MUST still succeed!
	runGitDispatch(t, mainGitRoot, "config", "worktree.useRelativePaths", "true")
	runGitDispatch(t, mainGitRoot, "worktree", "repair", wtGitRoot)

	// 3. Cross-checkout Continue (ordinary) from main, with poisoned GIT_* env -> MUST still run in original wtSub!
	if err := os.Truncate(logPath, 0); err != nil {
		t.Fatal(err)
	}
	poisonedEnv := isolatedWorktreeEnv(binDir, os.Getenv("HOME"), os.Getenv("XDG_CONFIG_HOME"), logPath,
		"GIT_DIR="+filepath.Join(mainGitRoot, ".git"),
		"GIT_WORK_TREE="+mainGitRoot,
	)
	t.Setenv("GIT_DIR", filepath.Join(mainGitRoot, ".git"))
	t.Setenv("GIT_WORK_TREE", mainGitRoot)
	cont1 := continueAndRunWorkerInTest(t, ContinueOptions{
		Root:          configRoot,
		WorkspaceRoot: configRoot, // Caller is in main!
		WorkDir:       configRoot,
		Handle:        started.Handle,
		Prompt:        "turn 2 from main",
		Env:           poisonedEnv,
		LookPath:      mockLookPath(binDir),
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
	})
	_ = cont1
	logText, _ := os.ReadFile(logPath) // #nosec G304 -- test-owned log path.
	if !strings.Contains(string(logText), "PWD="+wtSub) || !strings.Contains(string(logText), "GIT_TOP="+wtGitRoot) || !strings.Contains(string(logText), "AL_REPO_ROOT="+workspaceRoot) {
		t.Fatalf("cross-checkout continue from main did not stay anchored to original worktree %s:\n%s", wtSub, logText)
	}

	// 4. Cross-checkout Continue --reservation from another worktree (wt-b) -> MUST still run in original wtSub!
	if err := os.Truncate(logPath, 0); err != nil {
		t.Fatal(err)
	}
	contHandle := started.Handle
	var contResOut bytes.Buffer
	if err := Reserve(ReserveOptions{Root: configRoot, ContinueHandle: &contHandle, Stdout: &contResOut, Env: baseEnv}); err != nil {
		t.Fatalf("Reserve --continue: %v", err)
	}
	var contRes Result
	if err := json.Unmarshal(contResOut.Bytes(), &contRes); err != nil {
		t.Fatal(err)
	}
	continueAndRunWorkerInTest(t, ContinueOptions{
		Root:          configRoot,
		WorkspaceRoot: otherWT, // Caller is in wt-b!
		WorkDir:       otherWT,
		Reservation:   &contRes.InvocationID,
		Prompt:        "turn 3 from wt-b",
		Env:           baseEnv,
		LookPath:      mockLookPath(binDir),
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
	})
	logText, _ = os.ReadFile(logPath) // #nosec G304 -- test-owned log path.
	if !strings.Contains(string(logText), "PWD="+wtSub) || !strings.Contains(string(logText), "GIT_TOP="+wtGitRoot) {
		t.Fatalf("cross-checkout continue --reservation from wt-b did not stay anchored to original worktree %s:\n%s", wtSub, logText)
	}

	// 5. Symlink escape on stored subdir <wt>/nested -> Continue fails with ExitUnavailable and ZERO writes to target!
	escapeTarget := t.TempDir()
	if err := os.RemoveAll(wtSub); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(escapeTarget, wtSub); err != nil {
		t.Fatal(err)
	}
	err := Continue(ContinueOptions{
		Root:          configRoot,
		WorkspaceRoot: configRoot,
		WorkDir:       configRoot,
		Handle:        started.Handle,
		Prompt:        "must fail on symlink escape",
		Env:           baseEnv,
		LookPath:      mockLookPath(binDir),
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker:  fakeWorkerLauncher(nil),
	})
	requireDispatchExitCode(t, err, ExitUnavailable)
	if entries, _ := os.ReadDir(escapeTarget); len(entries) != 0 {
		t.Fatalf("Continue wrote files into symlink escape target: %v", entries)
	}

	// 6. Worker-boundary recheck: restore real wtSub, enqueue a continuation (without running worker yet),
	// then replace wtSub with a symlink escape BEFORE RunWorker executes -> RunWorker MUST fail cleanly with ExitUnavailable!
	if err := os.Remove(wtSub); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtSub, 0o750); err != nil {
		t.Fatal(err)
	}
	var workerGate *os.File
	var queuedOut bytes.Buffer
	if err := Continue(ContinueOptions{
		Root:          configRoot,
		WorkspaceRoot: configRoot,
		WorkDir:       configRoot,
		Handle:        started.Handle,
		Prompt:        "worker boundary check",
		Stdout:        &queuedOut,
		Env:           baseEnv,
		LookPath:      mockLookPath(binDir),
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker: func(string, string, string) (launchedWorker, error) {
			read, write, pipeErr := os.Pipe()
			workerGate = read
			return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, pipeErr
		},
	}); err != nil {
		t.Fatalf("queue continuation: %v", err)
	}
	defer func() { _ = workerGate.Close() }()
	var queued Result
	if err := json.Unmarshal(queuedOut.Bytes(), &queued); err != nil {
		t.Fatal(err)
	}
	// Replace wtSub with symlink to escapeTarget2 AFTER Continue succeeded, BEFORE RunWorker runs!
	escapeTarget2 := t.TempDir()
	if err := os.RemoveAll(wtSub); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(escapeTarget2, wtSub); err != nil {
		t.Fatal(err)
	}
	workerErr := RunWorker(configRoot, queued.InvocationID, workerGate)
	requireDispatchExitCode(t, workerErr, ExitUnavailable)
	if entries, _ := os.ReadDir(escapeTarget2); len(entries) != 0 {
		t.Fatalf("RunWorker wrote files into symlink escape target: %v", entries)
	}

	// 7. Remove original worktree: wait, inspect, output, and cancel (on a pending reservation) still succeed from main!
	var pendingResOut bytes.Buffer
	if err := Reserve(ReserveOptions{Root: configRoot, Stdout: &pendingResOut, Env: baseEnv}); err != nil {
		t.Fatal(err)
	}
	var pendingRes Result
	if err := json.Unmarshal(pendingResOut.Bytes(), &pendingRes); err != nil {
		t.Fatal(err)
	}
	runGitDispatch(t, mainGitRoot, "worktree", "remove", "--force", wtGitRoot)

	for _, check := range []struct {
		name string
		fn   func() error
	}{
		{"wait", func() error {
			var b bytes.Buffer
			return Wait(WaitRequest{Root: configRoot, InvocationID: started.InvocationID, Stdout: &b, Timeout: 5 * time.Second})
		}},
		{"inspect", func() error {
			var b bytes.Buffer
			return Inspect(InspectRequest{Root: configRoot, Handle: started.Handle, Stdout: &b})
		}},
		{"output", func() error {
			var b bytes.Buffer
			return Output(OutputRequest{Root: configRoot, InvocationID: started.InvocationID, Artifact: "final_answer", Stdout: &b})
		}},
		{"cancel", func() error {
			var b bytes.Buffer
			return Cancel(CancelRequest{Root: configRoot, Handle: pendingRes.Handle, Stdout: &b, Env: baseEnv})
		}},
	} {
		if err := check.fn(); err != nil {
			t.Fatalf("post-removal %s from main failed: %v", check.name, err)
		}
	}

	// 8. Recreate a BRAND NEW worktree at the EXACT SAME PATH -> Continue MUST fail with ExitUnavailable (identity mismatch)!
	runGitDispatch(t, mainGitRoot, "worktree", "add", "--quiet", "-b", "wt-a-recreated", wtGitRoot)
	if err := os.MkdirAll(wtSub, 0o750); err != nil {
		t.Fatal(err)
	}
	err = Continue(ContinueOptions{
		Root:          configRoot,
		WorkspaceRoot: configRoot,
		WorkDir:       configRoot,
		Handle:        started.Handle,
		Prompt:        "must fail on recreated worktree identity mismatch",
		Env:           baseEnv,
		LookPath:      mockLookPath(binDir),
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker:  fakeWorkerLauncher(nil),
	})
	requireDispatchExitCode(t, err, ExitUnavailable)
}

func TestDispatchLinkedWorktree_SubdirSkillProjectionSymlinkContainment(t *testing.T) {
	for _, tc := range []struct {
		name      string
		agent     string
		binary    string
		parentDir string
	}{
		{name: "codex_shared_agents_symlink", agent: AgentCodex, binary: "codex", parentDir: ".agents"},
		{name: "claude_skills_symlink", agent: AgentClaude, binary: "claude", parentDir: ".claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configRoot, workspaceRoot, _, _ := setupLinkedWorktreeDispatchRepo(t, "")
			workSub := filepath.Join(workspaceRoot, "sub")
			if err := os.MkdirAll(workSub, 0o750); err != nil {
				t.Fatal(err)
			}
			outside := t.TempDir()
			sentinel := filepath.Join(outside, "skills", "sentinel")
			if err := os.MkdirAll(filepath.Dir(sentinel), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sentinel, []byte("do-not-delete\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(workSub, tc.parentDir)); err != nil {
				t.Fatal(err)
			}

			binDir := t.TempDir()
			writeWorktreeDispatchStub(t, binDir, tc.binary, `printf '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}\n'`)
			env := isolatedWorktreeEnv(binDir, os.Getenv("HOME"), os.Getenv("XDG_CONFIG_HOME"), "")
			err := Start(StartOptions{
				Root:          configRoot,
				WorkspaceRoot: workspaceRoot,
				WorkDir:       workSub,
				Agent:         tc.agent,
				Prompt:        "must fail closed on symlinked skill parent",
				Env:           env,
				LookPath:      mockLookPath(binDir),
				VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[tc.agent], nil },
				launchWorker:  fakeWorkerLauncher(nil),
			})
			if err == nil {
				t.Fatalf("expected Start(%s) in subdir with symlinked %s to fail closed", tc.agent, tc.parentDir)
			}
			got, readErr := os.ReadFile(sentinel) // #nosec G304 -- test-owned external sentinel path.
			if readErr != nil || string(got) != "do-not-delete\n" {
				t.Fatalf("external sentinel %s was modified or deleted: err=%v content=%q", sentinel, readErr, got)
			}
		})
	}
}

func TestDispatchLinkedWorktree_CodexExternalHomeTrustGate(t *testing.T) {
	configRoot, workspaceRoot, _, _ := setupLinkedWorktreeDispatchRepo(t, "")
	foreignCodex := filepath.Join(t.TempDir(), "foreign-codex")
	if err := os.MkdirAll(foreignCodex, 0o700); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "codex.log")
	writeWorktreeDispatchStub(t, binDir, "codex", `printf '{"type":"item.completed","item":{"type":"agent_message","text":"trusted ok"}}\n'`)
	t.Setenv("PATH", testPath(binDir))
	t.Setenv("AL_TEST_LOG", logPath)
	t.Setenv("CODEX_HOME", foreignCodex)

	env := isolatedWorktreeEnv(binDir, os.Getenv("HOME"), os.Getenv("XDG_CONFIG_HOME"), logPath, "CODEX_HOME="+foreignCodex)

	// 1. Untrusted foreign CODEX_HOME fails closed BEFORE starting Codex.
	err := Start(StartOptions{
		Root:          configRoot,
		WorkspaceRoot: workspaceRoot,
		WorkDir:       workspaceRoot,
		Agent:         AgentCodex,
		Prompt:        "must fail untrusted foreign home",
		Env:           env,
		LookPath:      mockLookPath(binDir),
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker:  fakeWorkerLauncher(nil),
	})
	requireDispatchExitCode(t, err, ExitConfig)
	if !strings.Contains(err.Error(), filepath.Join(foreignCodex, "config.toml")) || !strings.Contains(err.Error(), workspaceRoot) {
		t.Fatalf("expected actionable trust prerequisite naming foreign config and worktree, got: %v", err)
	}
	if _, statErr := os.Stat(logPath); !os.IsNotExist(statErr) {
		t.Fatalf("Codex stub was unexpectedly executed while foreign CODEX_HOME was untrusted")
	}

	// 2. Trusting the worktree in foreignCodex/config.toml allows dispatch to run with the preserved foreign CODEX_HOME.
	trustTOML := fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"\n", workspaceRoot)
	if err := os.WriteFile(filepath.Join(foreignCodex, "config.toml"), []byte(trustTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	started := startAndRunWorkerInTest(t, StartOptions{
		Root:          configRoot,
		WorkspaceRoot: workspaceRoot,
		WorkDir:       workspaceRoot,
		Agent:         AgentCodex,
		Prompt:        "now trusted",
		Env:           env,
		LookPath:      mockLookPath(binDir),
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
	})
	if started.Handle == "" {
		t.Fatal("expected non-empty handle after trusting foreign CODEX_HOME")
	}
	logBytes, err := os.ReadFile(logPath) // #nosec G304 -- test-owned log path.
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logBytes), "CODEX_HOME="+foreignCodex) {
		t.Fatalf("expected Codex to preserve foreign CODEX_HOME=%s:\n%s", foreignCodex, logBytes)
	}

	// 3. Foreign CODEX_HOME supplied via project.Env (not in base env) must also fail closed.
	untrustedEnvHome := filepath.Join(t.TempDir(), "project-env-codex")
	if err := os.MkdirAll(untrustedEnvHome, 0o700); err != nil {
		t.Fatal(err)
	}
	trueVal := true
	envProject := &config.ProjectConfig{
		Root:          configRoot,
		WorkspaceRoot: workspaceRoot,
		Env:           map[string]string{"CODEX_HOME": untrustedEnvHome},
		Config:        config.Config{Agents: config.AgentsConfig{Codex: config.CodexConfig{LocalConfigDir: &trueVal}}},
	}
	if err := checkCodexLinkedWorktreeTrust(envProject, AgentCodex, isolatedWorktreeEnv(binDir, os.Getenv("HOME"), os.Getenv("XDG_CONFIG_HOME"), logPath)); err == nil {
		t.Fatal("expected checkCodexLinkedWorktreeTrust to fail closed when project.Env supplies untrusted CODEX_HOME")
	}

	// 4. Managed main <configRoot>/.codex/config.toml explicitly marking workspaceRoot as
	//    "untrusted" must be preserved across projection AND fail closed in dispatch start!
	t.Setenv("CODEX_HOME", "")
	cleanEnv := isolatedWorktreeEnv(binDir, os.Getenv("HOME"), os.Getenv("XDG_CONFIG_HOME"), logPath)
	mainCodexDir := filepath.Join(configRoot, ".codex")
	if err := os.MkdirAll(mainCodexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	untrustedManaged := fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"\n[projects.%q]\ntrust_level = \"untrusted\"\n", configRoot, workspaceRoot)
	if err := os.WriteFile(filepath.Join(mainCodexDir, "config.toml"), []byte(untrustedManaged), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(logPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	err = Start(StartOptions{
		Root:          configRoot,
		WorkspaceRoot: workspaceRoot,
		WorkDir:       workspaceRoot,
		Agent:         AgentCodex,
		Prompt:        "must fail managed-home explicit untrusted",
		Env:           cleanEnv,
		LookPath:      mockLookPath(binDir),
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker:  fakeWorkerLauncher(nil),
	})
	requireDispatchExitCode(t, err, ExitConfig)
	if !strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("expected untrusted error for managed main home, got: %v", err)
	}
	if _, statErr := os.Stat(logPath); !os.IsNotExist(statErr) {
		t.Fatal("Codex stub unexpectedly ran while managed main home explicitly marked worktree untrusted")
	}
}

func TestDispatchLinkedWorktree_ConnectedMCPServerRejectsReplacedWorktree(t *testing.T) {
	configRoot, workspaceRoot, mainGitRoot, wtGitRoot := setupLinkedWorktreeDispatchRepo(t, "")
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "codex.log")
	writeWorktreeDispatchStub(t, binDir, "codex", `printf '{"type":"item.completed","item":{"type":"agent_message","text":"mcp initial"}}\n'`)
	t.Setenv("PATH", testPath(binDir))
	t.Setenv("AL_TEST_LOG", logPath)

	env := isolatedWorktreeEnv(binDir, os.Getenv("HOME"), os.Getenv("XDG_CONFIG_HOME"), logPath)
	tools, err := newDispatchToolServer(MCPServerOptions{
		Root:          configRoot,
		WorkspaceRoot: workspaceRoot,
		WorkDir:       workspaceRoot,
		Version:       "dev",
		Env:           env,
	})
	if err != nil {
		t.Fatalf("newDispatchToolServer: %v", err)
	}
	if tools.originWorktreeIdentity == nil {
		t.Fatal("expected newDispatchToolServer to capture originWorktreeIdentity for linked worktree")
	}
	session := newMCPTestSession(t, tools)

	// Start one real conversation via Start+RunWorker so we have a durable handle to inspect post-removal.
	started := startAndRunWorkerInTest(t, StartOptions{
		Root:          configRoot,
		WorkspaceRoot: workspaceRoot,
		WorkDir:       workspaceRoot,
		Agent:         AgentCodex,
		Prompt:        "seed durable handle",
		Env:           env,
		LookPath:      mockLookPath(binDir),
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
	})

	// In-place `git worktree repair` keeps the connected MCP server's identity valid!
	runGitDispatch(t, mainGitRoot, "config", "worktree.useRelativePaths", "true")
	runGitDispatch(t, mainGitRoot, "worktree", "repair", wtGitRoot)
	if err := tools.checkWorkspaceIdentity(); err != nil {
		t.Fatalf("checkWorkspaceIdentity failed after in-place git worktree repair: %v", err)
	}

	// Force-remove wt and recreate a brand new worktree at the EXACT SAME path while MCP stays connected.
	runGitDispatch(t, mainGitRoot, "worktree", "remove", "--force", wtGitRoot)
	runGitDispatch(t, mainGitRoot, "worktree", "add", "--quiet", "-b", "wt-mcp-replaced", wtGitRoot)
	if err := os.Remove(logPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	// State-changing provider work (dispatch_start, dispatch_options, dispatch_continue) MUST fail cleanly!
	startRes := callMCPTool(t, session, ToolStart, StartInput{Agent: AgentCodex, Prompt: "must reject replacement"})
	if !startRes.IsError || !strings.Contains(toolResultText(startRes), "removed or recreated") {
		t.Fatalf("expected dispatch_start on replaced worktree to fail with identity mismatch, got: %+v (%s)", startRes, toolResultText(startRes))
	}
	optRes := callMCPTool(t, session, ToolOptions, OptionsInput{})
	if !optRes.IsError || !strings.Contains(toolResultText(optRes), "removed or recreated") {
		t.Fatalf("expected dispatch_options on replaced worktree to fail with identity mismatch, got: %+v (%s)", optRes, toolResultText(optRes))
	}
	// Zero projections written into the replacement worktree and zero provider invocations!
	for _, unexpected := range []string{"AGENTS.md", ".mcp.json", filepath.Join(".codex", "config.toml")} {
		if _, statErr := os.Stat(filepath.Join(workspaceRoot, unexpected)); !os.IsNotExist(statErr) {
			t.Fatalf("connected MCP server wrote %s into replacement worktree", unexpected)
		}
	}
	if _, statErr := os.Stat(logPath); !os.IsNotExist(statErr) {
		t.Fatal("connected MCP server unexpectedly executed provider in replacement worktree")
	}

	// Durable control tools (inspect, output, wait) MUST remain available on the same connected server.
	if inspRes := callMCPTool(t, session, ToolInspect, SelectorInput{Handle: started.Handle}); inspRes.IsError {
		t.Fatalf("durable dispatch_inspect failed after worktree replacement: %s", toolResultText(inspRes))
	}
	if outRes := callMCPTool(t, session, ToolOutput, OutputInput{Handle: started.Handle, Artifact: "final_answer"}); outRes.IsError {
		t.Fatalf("durable dispatch_output failed after worktree replacement: %s", toolResultText(outRes))
	}
	if waitRes := callMCPTool(t, session, ToolWait, WaitInput{Handle: started.Handle}); waitRes.IsError {
		t.Fatalf("durable dispatch_wait failed after worktree replacement: %s", toolResultText(waitRes))
	}
}

func TestDispatchLinkedWorktree_ConnectedMCPPromptFIFOSymlinkToMainFailsClosed(t *testing.T) {
	configRoot, workspaceRoot, mainGitRoot, wtGitRoot := setupLinkedWorktreeDispatchRepo(t, "")
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "codex.log")
	writeWorktreeDispatchStub(t, binDir, "codex", `printf '{"type":"item.completed","item":{"type":"agent_message","text":"should never run"}}\n'`)
	t.Setenv("PATH", testPath(binDir))
	t.Setenv("AL_TEST_LOG", logPath)

	// Remove main's AGENTS.md so we can verify zero writes occur in main if the
	// removed worktree path is replaced by a symlink pointing to main.
	mainAgentsMD := filepath.Join(configRoot, "AGENTS.md")
	_ = os.Remove(mainAgentsMD)

	env := isolatedWorktreeEnv(binDir, os.Getenv("HOME"), os.Getenv("XDG_CONFIG_HOME"), logPath)
	tools, err := newDispatchToolServer(MCPServerOptions{
		Root:          configRoot,
		WorkspaceRoot: workspaceRoot,
		WorkDir:       workspaceRoot,
		Version:       "dev",
		Env:           env,
	})
	if err != nil {
		t.Fatalf("newDispatchToolServer: %v", err)
	}
	session := newMCPTestSession(t, tools)

	fifoPath := testutil.MakeFIFO(t, filepath.Join(t.TempDir(), "prompt.fifo"), false)
	type callOutcome struct {
		res *mcp.CallToolResult
	}
	done := make(chan callOutcome, 1)
	go func() {
		res := callMCPTool(t, session, ToolStart, StartInput{
			Agent:      AgentCodex,
			PromptFile: fifoPath,
		})
		done <- callOutcome{res: res}
	}()

	// Opening the FIFO for writing blocks until Start's resolvePromptSource has
	// already passed handleStart's initial checkWorkspaceIdentity and opened the
	// FIFO for reading — deterministic synchronization with zero sleeps.
	writer, err := os.OpenFile(fifoPath, os.O_WRONLY, 0) // #nosec G304 -- test-owned FIFO path.
	if err != nil {
		t.Fatalf("open prompt FIFO for writing: %v", err)
	}

	// While Start is blocked reading the FIFO, remove the linked worktree and
	// replace its pathname with a symlink pointing directly at main!
	runGitDispatch(t, mainGitRoot, "worktree", "remove", "--force", wtGitRoot)
	if err := os.Symlink(mainGitRoot, wtGitRoot); err != nil {
		_ = writer.Close()
		t.Fatalf("symlink replaced worktree path to main: %v", err)
	}

	if _, err := writer.WriteString("prompt after worktree replaced by symlink to main\n"); err != nil {
		_ = writer.Close()
		t.Fatalf("write prompt FIFO: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close prompt FIFO: %v", err)
	}

	outcome := <-done
	if outcome.res == nil || !outcome.res.IsError {
		t.Fatalf("expected dispatch_start to fail closed when removed worktree became symlink to main, got: %+v (%s)", outcome.res, toolResultText(outcome.res))
	}
	if _, statErr := os.Stat(logPath); !os.IsNotExist(statErr) {
		t.Fatal("provider unexpectedly launched in main after worktree path became symlink to main")
	}
	if _, statErr := os.Stat(mainAgentsMD); !os.IsNotExist(statErr) {
		t.Fatal("AGENTS.md was unexpectedly written in main after worktree path became symlink to main")
	}
}
