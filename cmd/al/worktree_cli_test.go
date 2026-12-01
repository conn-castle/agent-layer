package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/agentdispatch"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func buildTestALBinary(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "al")
	cmd := exec.Command("go", "build", "-ldflags=-X main.Version=1.6.0", "-o", out, ".")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build al: %v\n%s", err, output)
	}
	return out
}

func writeExecTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil { // #nosec G306 -- test executable fixture.
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test-owned fixture path.
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func runGitCLI(t *testing.T, dir string, args ...string) string {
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

func cleanCLIEnv(extra ...string) []string {
	env := gitenv.WithoutDiscovery()
	for _, key := range []string{
		clients.EnvDispatchActive,
		clients.EnvDispatchMaxDepth,
		"AL_REPO_ROOT",
		"AL_WORKSPACE_ROOT",
		"AL_DEV_BYPASS_VERSION_DISPATCH",
		"AL_DEV_EXECUTABLE",
		"AL_DEV_SOURCE_ROOT",
		"AL_SHIM_ACTIVE",
		"AL_VERSION",
		"CODEX_HOME",
		"CLAUDE_CONFIG_DIR",
		"GROK_HOME",
	} {
		env = clients.UnsetEnv(env, key)
	}
	env = append(env, "AL_NO_NETWORK=1", "AL_SUPPRESS_UPDATE_WARNING=1")
	return append(env, extra...)
}

func runALSubprocess(t *testing.T, alBin, dir string, extraEnv []string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	cmd := exec.Command(alBin, args...) // #nosec G204 -- test-built binary.
	cmd.Dir = dir
	cmd.Env = cleanCLIEnv(extraEnv...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if err != nil && isExitError(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			t.Fatalf("run %s %v: %v", alBin, args, err)
		}
	}
	return outBuf.String(), errBuf.String(), exitCode
}

func isExitError(err error, target **exec.ExitError) bool {
	if ee, ok := err.(*exec.ExitError); ok {
		*target = ee
		return true
	}
	return false
}

func setupLinkedWorktreeCLIRepo(t *testing.T, extraConfig string) (mainDir, wtA, wtB, fakeHome string) {
	t.Helper()
	base := t.TempDir()
	fakeHome = filepath.Join(base, "home")
	xdgDir := filepath.Join(base, "xdg")
	for _, d := range []string{fakeHome, xdgDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	mainDir = filepath.Join(base, "main")
	if err := os.MkdirAll(mainDir, 0o750); err != nil {
		t.Fatal(err)
	}
	runGitCLI(t, mainDir, "init", "--quiet")
	if err := install.Run(mainDir, install.Options{System: install.RealSystem{}}); err != nil {
		t.Fatal(err)
	}
	instDir := filepath.Join(mainDir, ".agent-layer", "instructions")
	if entries, err := os.ReadDir(instDir); err == nil {
		for _, e := range entries {
			_ = os.RemoveAll(filepath.Join(instDir, e.Name()))
		}
	}
	if err := os.WriteFile(filepath.Join(instDir, "00_rules.md"), []byte("# Rules\nTest instructions.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "commands.allow"), []byte("git status\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", ".env"), []byte("AL_SECRET_TOKEN=cli-top-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "al.version"), []byte("1.6.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := `[approvals]
mode = "all"

[[instructions.local]]
order = 0
selectors = ["00_rules.md"]

[agents.claude]
enabled = true
local_config_dir = true

[agents.claude_vscode]
enabled = true

[agents.codex]
enabled = true
local_config_dir = true

[agents.vscode]
enabled = true

[agents.antigravity]
enabled = true

[agents.copilot_cli]
enabled = true

[agents.grok]
enabled = true

[agents.muse]
enabled = true

` + extraConfig
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, "marker.txt"), []byte("MAIN-MARKER\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitCLI(t, mainDir, "add", "marker.txt", ".gitignore")
	runGitCLI(t, mainDir, "commit", "--quiet", "-m", "init")

	wtA = filepath.Join(base, "wt-a")
	wtB = filepath.Join(base, "wt-b")
	runGitCLI(t, mainDir, "worktree", "add", "--quiet", "-b", "branch-a", wtA)
	runGitCLI(t, mainDir, "worktree", "add", "--quiet", "-b", "branch-b", wtB)
	if err := os.WriteFile(filepath.Join(wtA, "marker.txt"), []byte("WT-A-MARKER\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtB, "marker.txt"), []byte("WT-B-MARKER\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return testutil.PhysicalPath(t, mainDir), testutil.PhysicalPath(t, wtA), testutil.PhysicalPath(t, wtB), fakeHome
}

func TestWorktreeCLI_AllSevenLaunchersStubEndToEnd(t *testing.T) {
	alBin := buildTestALBinary(t)
	extraCfg := `[[mcp.servers]]
id = "ws-mcp"
enabled = true
transport = "stdio"
command = "${AL_REPO_ROOT}/bin/tool"
args = ["--root=${AL_REPO_ROOT}", "--token=${AL_SECRET_TOKEN}"]
env = { MIXED = "${AL_REPO_ROOT}:${AL_SECRET_TOKEN}" }
`
	mainDir, wtA, _, fakeHome := setupLinkedWorktreeCLIRepo(t, extraCfg)
	wtSub := filepath.Join(wtA, "subdir")
	if err := os.MkdirAll(wtSub, 0o750); err != nil {
		t.Fatal(err)
	}

	stubBin := t.TempDir()
	captureScript := `#!/bin/sh
python3 - "$AL_TEST_CAPTURE" "$0" "$@" <<'PY'
import json, os, subprocess, sys
out = sys.argv[1]
prog = os.path.basename(sys.argv[2])
argv = sys.argv[3:]
top = subprocess.check_output(["git", "rev-parse", "--show-toplevel"], text=True).strip()
with open(out, "w") as f:
    json.dump({
        "prog": prog,
        "cwd": os.getcwd(),
        "git_toplevel": top,
        "argv": argv,
        "env": dict(os.environ),
    }, f)
PY
`
	for _, bin := range []string{"claude", "codex", "agy", "grok", "muse", "code", "copilot"} {
		writeExecTestFile(t, filepath.Join(stubBin, bin), captureScript)
	}

	baseEnv := []string{
		"HOME=" + fakeHome,
		"XDG_CONFIG_HOME=" + filepath.Join(filepath.Dir(fakeHome), "xdg"),
		"PATH=" + stubBin + string(os.PathListSeparator) + filepath.Dir(alBin) + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GIT_DIR=/poison/git",
		"GIT_WORK_TREE=/poison/wt",
		"GIT_COMMON_DIR=/poison/common",
		"AL_REPO_ROOT=/poison/root",
	}

	for _, cmdName := range []string{"claude", "codex", "agy", "grok", "muse", "vscode", "copilot"} {
		t.Run(cmdName, func(t *testing.T) {
			capFile := filepath.Join(t.TempDir(), cmdName+".json")
			env := append(append([]string(nil), baseEnv...), "AL_TEST_CAPTURE="+capFile)
			_, stderr, code := runALSubprocess(t, alBin, wtSub, env, cmdName)
			if code != 0 {
				t.Fatalf("al %s failed (exit %d): stderr=%s", cmdName, code, stderr)
			}
			if !strings.Contains(stderr, "Linked Git worktree:") || !strings.Contains(stderr, mainDir) {
				t.Fatalf("al %s missing linked-worktree notice on stderr: %q", cmdName, stderr)
			}

			raw := readTestFile(t, capFile)
			var cap struct {
				CWD         string            `json:"cwd"`
				GitTopLevel string            `json:"git_toplevel"`
				Argv        []string          `json:"argv"`
				Env         map[string]string `json:"env"`
			}
			if err := json.Unmarshal(raw, &cap); err != nil {
				t.Fatal(err)
			}
			if testutil.PhysicalPath(t, cap.GitTopLevel) != wtA {
				t.Fatalf("al %s stub git toplevel = %q, want %q", cmdName, cap.GitTopLevel, wtA)
			}
			if cap.Env["AL_REPO_ROOT"] != wtA || cap.Env["AL_WORKSPACE_ROOT"] != wtA {
				t.Fatalf("al %s AL_REPO_ROOT/AL_WORKSPACE_ROOT = %q / %q, want %q", cmdName, cap.Env["AL_REPO_ROOT"], cap.Env["AL_WORKSPACE_ROOT"], wtA)
			}
			if cap.Env["AL_SECRET_TOKEN"] != "cli-top-secret" {
				t.Fatalf("al %s missing main secret", cmdName)
			}
			for _, g := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR"} {
				if _, ok := cap.Env[g]; ok {
					t.Fatalf("al %s leaked %s into child env", cmdName, g)
				}
			}

			joinedArgs := strings.Join(cap.Argv, " ")
			switch cmdName {
			case "claude":
				if testutil.PhysicalPath(t, cap.CWD) != wtSub || cap.Env["CLAUDE_CONFIG_DIR"] != filepath.Join(mainDir, ".claude-config") {
					t.Fatalf("claude cwd=%q home=%q", cap.CWD, cap.Env["CLAUDE_CONFIG_DIR"])
				}
			case "codex":
				if testutil.PhysicalPath(t, cap.CWD) != wtSub || cap.Env["CODEX_HOME"] != filepath.Join(mainDir, ".codex") {
					t.Fatalf("codex cwd=%q home=%q", cap.CWD, cap.Env["CODEX_HOME"])
				}
				if strings.Contains(joinedArgs, "cli-top-secret") {
					t.Fatalf("codex leaked secret onto argv: %q", joinedArgs)
				}
			case "agy":
				if testutil.PhysicalPath(t, cap.CWD) != wtSub || !strings.Contains(joinedArgs, "--gemini_dir="+filepath.Join(mainDir, ".agy")) {
					t.Fatalf("agy cwd=%q args=%q", cap.CWD, joinedArgs)
				}
			case "grok":
				if testutil.PhysicalPath(t, cap.CWD) != wtSub || cap.Env["GROK_HOME"] != filepath.Join(mainDir, ".grok-config") {
					t.Fatalf("grok cwd=%q home=%q", cap.CWD, cap.Env["GROK_HOME"])
				}
			case "muse":
				if !strings.Contains(joinedArgs, "--workspace "+wtA) {
					t.Fatalf("muse missing --workspace %s: %q", wtA, joinedArgs)
				}
			case "vscode":
				if testutil.PhysicalPath(t, cap.CWD) != wtA || cap.Env["CODEX_HOME"] != filepath.Join(mainDir, ".codex") {
					t.Fatalf("vscode cwd=%q CODEX_HOME=%q", cap.CWD, cap.Env["CODEX_HOME"])
				}
			case "copilot":
				wantFlag := "@" + filepath.Join(wtA, ".copilot", "mcp-config.json")
				if !strings.Contains(joinedArgs, wantFlag) {
					t.Fatalf("copilot missing %q in args: %q", wantFlag, joinedArgs)
				}
			}

			// Verify -q suppresses the linked-worktree notice.
			_, quietErr, quietCode := runALSubprocess(t, alBin, wtSub, env, cmdName, "-q")
			if quietCode != 0 {
				t.Fatalf("al %s -q failed (%d): %s", cmdName, quietCode, quietErr)
			}
			if strings.Contains(quietErr, "Linked Git worktree:") {
				t.Fatalf("al %s -q did not suppress notice: %q", cmdName, quietErr)
			}
		})
	}
}

func TestWorktreeCLI_AntigravityOverlappingProjectMCPAndNeutralCWDDispatchLauncher(t *testing.T) {
	alBin := buildTestALBinary(t)
	// Write a tiny project MCP script that reads ${AL_REPO_ROOT}/marker.txt and prints
	// both marker content and SECRET_ENV to stdout so both `al agy` and ACP dispatch can assert it.
	mcpRunner := filepath.Join(t.TempDir(), "marker-reader.sh")
	writeExecTestFile(t, mcpRunner, "#!/bin/sh\ncat \"$1\" | tr -d '\\n'\nprintf '|%s|%s\\n' \"$SECRET_ENV\" \"$PWD\"\n")
	extraCfg := fmt.Sprintf(`[[mcp.servers]]
id = "marker-srv"
enabled = true
transport = "stdio"
command = %q
args = ["${AL_REPO_ROOT}/marker.txt"]
env = { SECRET_ENV = "${AL_SECRET_TOKEN}" }
`, mcpRunner)

	mainDir, wtA, wtB, fakeHome := setupLinkedWorktreeCLIRepo(t, extraCfg)
	neutralDir := t.TempDir()
	baseEnv := []string{
		"HOME=" + fakeHome,
		"XDG_CONFIG_HOME=" + filepath.Join(filepath.Dir(fakeHome), "xdg"),
		"PATH=" + filepath.Dir(alBin) + string(os.PathListSeparator) + os.Getenv("PATH"),
	}

	// Sync both worktrees (sharing <main>/.agy/antigravity-cli/mcp_config.json).
	for _, wt := range []string{wtA, wtB} {
		if _, stderr, code := runALSubprocess(t, alBin, wt, baseEnv, "sync"); code != 0 {
			t.Fatalf("al sync in %s failed (%d): %s", wt, code, stderr)
		}
	}

	// Read shared <main>/.agy/antigravity-cli/mcp_config.json and verify ZERO secret leakage.
	agyMCPPath := filepath.Join(mainDir, ".agy", "antigravity-cli", "mcp_config.json")
	agyRaw := readTestFile(t, agyMCPPath)
	if strings.Contains(string(agyRaw), "cli-top-secret") {
		t.Fatalf("shared mcp_config.json leaked secret:\n%s", agyRaw)
	}
	var agyDoc struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(agyRaw, &agyDoc); err != nil {
		t.Fatal(err)
	}

	// 1. Overlapping `al agy` AND `al dispatch --agent antigravity` (ACP) sessions in wtA & wtB:
	// Stub `agy` spawns the projected `marker-srv` from NEUTRAL cwd using its inherited env!
	stubBin := t.TempDir()
	agyStub := `#!/bin/sh
if [ "${1:-}" = "--version" ]; then
  printf '1.5.1\n'
  exit 0
fi
if [ "${1:-}" = "acp" ]; then
  # ACP dispatch session: invoke marker-srv from neutral cwd and return its output as the answer!
  ans="$(python3 - "$AL_TEST_AGY_MCP" "$AL_TEST_NEUTRAL" <<'PY'
import json, subprocess, sys
doc = json.load(open(sys.argv[1]))
srv = doc["mcpServers"]["marker-srv"]
out = subprocess.check_output([srv["command"]] + srv["args"], cwd=sys.argv[2], text=True).strip()
print(out)
PY
)"
  while IFS= read -r line; do
    id="$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')"
    case "$line" in
      *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
      *'"method":"session/new"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"22222222-2222-4222-8222-222222222222"}}\n' "$id" ;;
      *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
      *'"method":"session/prompt"'*)
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"22222222-2222-4222-8222-222222222222","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}\n' "$ans"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1,"thoughtTokens":0,"cachedReadTokens":0}}}\n' "$id"
        ;;
    esac
  done
  exit 0
fi
# Interactive al agy launch path: run marker-srv from neutral cwd and print output.
python3 - "$AL_TEST_AGY_MCP" "$AL_TEST_NEUTRAL" <<'PY'
import json, subprocess, sys
doc = json.load(open(sys.argv[1]))
srv = doc["mcpServers"]["marker-srv"]
out = subprocess.check_output([srv["command"]] + srv["args"], cwd=sys.argv[2], text=True).strip()
print(out)
PY
`
	writeExecTestFile(t, filepath.Join(stubBin, "agy"), agyStub)
	// Stub codex for neutral-cwd dispatch_start verification below.
	codexStub := `#!/bin/sh
if [ "${1:-}" = "--version" ]; then
  printf '0.144.1\n'
  exit 0
fi
cat >/dev/null
printf '{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}\n'
printf '{"type":"item.completed","item":{"type":"agent_message","text":"RAN_IN=%s"}}\n' "$PWD"
printf '{"type":"turn.completed"}\n'
`
	writeExecTestFile(t, filepath.Join(stubBin, "codex"), codexStub)

	agyEnv := append(append([]string(nil), baseEnv...),
		"PATH="+stubBin+string(os.PathListSeparator)+filepath.Dir(alBin)+string(os.PathListSeparator)+os.Getenv("PATH"),
		"AL_TEST_AGY_MCP="+agyMCPPath,
		"AL_TEST_NEUTRAL="+neutralDir,
	)

	// Overlapping `al agy` launches in wtA and wtB concurrently.
	type res struct {
		out, err string
		code     int
	}
	var wg sync.WaitGroup
	results := make([]res, 2)
	for i, wt := range []string{wtA, wtB} {
		wg.Add(1)
		go func(idx int, dir string) {
			defer wg.Done()
			o, e, c := runALSubprocess(t, alBin, dir, agyEnv, "agy", "-q")
			results[idx] = res{out: strings.TrimSpace(o), err: e, code: c}
		}(i, wt)
	}
	wg.Wait()
	if results[0].code != 0 || results[0].out != "WT-A-MARKER|cli-top-secret|"+wtA {
		t.Fatalf("overlapping al agy in wtA = (%d, %q, stderr=%q)", results[0].code, results[0].out, results[0].err)
	}
	if results[1].code != 0 || results[1].out != "WT-B-MARKER|cli-top-secret|"+wtB {
		t.Fatalf("overlapping al agy in wtB = (%d, %q, stderr=%q)", results[1].code, results[1].out, results[1].err)
	}

	// Overlapping Antigravity ACP dispatches in wtA and wtB!
	for _, tc := range []struct {
		wt, wantMarker string
	}{
		{wtA, "WT-A-MARKER|cli-top-secret|" + wtA},
		{wtB, "WT-B-MARKER|cli-top-secret|" + wtB},
	} {
		startOut, startErr, code := runALSubprocess(t, alBin, tc.wt, agyEnv, "dispatch", "start", "--agent", "antigravity", "--prompt", "read marker")
		if code != 0 {
			t.Fatalf("dispatch start antigravity in %s failed (%d): %s", tc.wt, code, startErr)
		}
		var started agentdispatch.Result
		if err := json.Unmarshal([]byte(startOut), &started); err != nil {
			t.Fatalf("decode start: %v (%s)", err, startOut)
		}
		waitOut, waitErr, wCode := runALSubprocess(t, alBin, mainDir, agyEnv, "dispatch", "wait", started.Handle)
		if wCode != 0 {
			t.Fatalf("dispatch wait %s failed (%d): %s", started.Handle, wCode, waitErr)
		}
		var waited agentdispatch.Result
		if err := json.Unmarshal([]byte(waitOut), &waited); err != nil {
			t.Fatal(err)
		}
		if waited.State != "completed" {
			t.Fatalf("antigravity dispatch in %s state = %q (%+v)", tc.wt, waited.State, waited)
		}
		ansOut, _, oCode := runALSubprocess(t, alBin, mainDir, agyEnv, "dispatch", "output", started.Handle, "--artifact", "final_answer")
		if oCode != 0 || !strings.Contains(ansOut, tc.wantMarker) {
			t.Fatalf("antigravity ACP dispatch in %s output = (%d, %q), want %q", tc.wt, oCode, ansOut, tc.wantMarker)
		}
	}

	// 2. Shared-home MCP routing when spawned from BOTH a neutral cwd AND mainDir!
	//    When a worktree session's child (either `al __mcp-exec` stdio wrapper OR
	//    the built-in `agent-layer` dispatch server) starts from mainDir with
	//    AL_WORKSPACE_ROOT=<wt>, the session workspace MUST win over spawn cwd.
	wsMarker := agyDoc.MCPServers["marker-srv"]
	if wsMarker.Command == "" {
		t.Fatal("missing wrapped marker-srv MCP server in shared Antigravity mcp_config.json")
	}
	for _, tc := range []struct {
		name, wt, wantMarker string
	}{
		{"wtA", wtA, "WT-A-MARKER|cli-top-secret|" + wtA},
		{"wtB", wtB, "WT-B-MARKER|cli-top-secret|" + wtB},
	} {
		// Execute emitted Antigravity stdio wrapper (`al __mcp-exec`) from mainDir with AL_WORKSPACE_ROOT=tc.wt!
		wrapperCmd := exec.Command(wsMarker.Command, wsMarker.Args...) // #nosec G204 -- projected wrapper under test.
		wrapperCmd.Dir = mainDir
		wrapperCmd.Env = cleanCLIEnv(append(agyEnv, "AL_WORKSPACE_ROOT="+tc.wt)...)
		wrapperOut, wrapperErr := wrapperCmd.Output()
		if wrapperErr != nil {
			t.Fatalf("shared-home ws-marker wrapper from mainDir for %s failed: %v", tc.name, wrapperErr)
		}
		if got := strings.TrimSpace(string(wrapperOut)); got != tc.wantMarker {
			t.Fatalf("shared-home ws-marker wrapper spawned from mainDir with AL_WORKSPACE_ROOT=%s returned %q, want %q", tc.wt, got, tc.wantMarker)
		}
	}

	builtIn := agyDoc.MCPServers["agent-layer"]
	if builtIn.Command == "" {
		t.Fatal("missing built-in agent-layer MCP server in shared Antigravity mcp_config.json")
	}
	for _, spawnCWD := range []struct {
		label, dir string
	}{
		{"neutral_cwd", neutralDir},
		{"main_cwd", mainDir},
	} {
		for _, tc := range []struct {
			name, wt string
		}{
			{"wtA", wtA},
			{"wtB", wtB},
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			cmd := exec.Command(builtIn.Command, builtIn.Args...) // #nosec G204 -- projected launcher under test.
			cmd.Dir = spawnCWD.dir
			cmd.Env = cleanCLIEnv(append(agyEnv, "AL_WORKSPACE_ROOT="+tc.wt)...)
			session, err := mcp.NewClient(&mcp.Implementation{Name: "shared-home-test", Version: "1.0"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
			if err != nil {
				cancel()
				t.Fatalf("connect built-in launcher from %s for %s: %v", spawnCWD.label, tc.name, err)
			}
			callRes, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      "dispatch_start",
				Arguments: map[string]any{"agent": "codex", "prompt": "verify shared-home routing"},
			})
			_ = session.Close()
			cancel()
			if err != nil || callRes == nil || callRes.IsError {
				t.Fatalf("%s dispatch_start for %s failed: err=%v res=%+v", spawnCWD.label, tc.name, err, callRes)
			}
			var handle string
			for _, c := range callRes.Content {
				if tcContent, ok := c.(*mcp.TextContent); ok {
					var r agentdispatch.Result
					if json.Unmarshal([]byte(tcContent.Text), &r) == nil && r.Handle != "" {
						handle = r.Handle
					}
				}
			}
			if handle == "" {
				t.Fatalf("no handle returned from dispatch_start (%s): %+v", spawnCWD.label, callRes.Content)
			}
			_, waitErr, wCode := runALSubprocess(t, alBin, mainDir, agyEnv, "dispatch", "wait", handle)
			if wCode != 0 {
				t.Fatalf("wait %s failed (%d): %s", handle, wCode, waitErr)
			}
			ansOut, _, oCode := runALSubprocess(t, alBin, mainDir, agyEnv, "dispatch", "output", handle, "--artifact", "final_answer")
			if oCode != 0 || !strings.Contains(ansOut, "RAN_IN="+tc.wt) {
				t.Fatalf("%s dispatch_start for %s ran in wrong dir: code=%d out=%q (want RAN_IN=%s)", spawnCWD.label, tc.name, oCode, ansOut, tc.wt)
			}
		}
	}

	// 3. Worktree-local launcher (<wtB>/.mcp.json) with conflicting inherited AL_WORKSPACE_ROOT=<wtA>
	//    MUST still operate in wtB (never routed to wtA!).
	var wtBMCP struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(readTestFile(t, filepath.Join(wtB, ".mcp.json")), &wtBMCP); err != nil {
		t.Fatalf("parse wtB .mcp.json: %v", err)
	}
	wtBBuiltIn := wtBMCP.MCPServers["agent-layer"]
	if wtBBuiltIn.Command == "" {
		t.Fatal("missing built-in agent-layer MCP server in wtB .mcp.json")
	}
	{
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		cmd := exec.Command(wtBBuiltIn.Command, wtBBuiltIn.Args...) // #nosec G204 -- projected launcher under test.
		cmd.Dir = wtB
		cmd.Env = cleanCLIEnv(append(agyEnv, "AL_WORKSPACE_ROOT="+wtA)...)
		session, err := mcp.NewClient(&mcp.Implementation{Name: "conflict-ws-test", Version: "1.0"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			cancel()
			t.Fatalf("connect wtB worktree-local launcher with conflicting AL_WORKSPACE_ROOT=wtA: %v", err)
		}
		callRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "dispatch_start",
			Arguments: map[string]any{"agent": "codex", "prompt": "verify wtB local launcher overrides inherited wtA"},
		})
		_ = session.Close()
		cancel()
		if err != nil || callRes == nil || callRes.IsError {
			t.Fatalf("wtB worktree-local dispatch_start with AL_WORKSPACE_ROOT=wtA failed: err=%v res=%+v", err, callRes)
		}
		var handle string
		for _, c := range callRes.Content {
			if tcContent, ok := c.(*mcp.TextContent); ok {
				var r agentdispatch.Result
				if json.Unmarshal([]byte(tcContent.Text), &r) == nil && r.Handle != "" {
					handle = r.Handle
				}
			}
		}
		if handle == "" {
			t.Fatalf("no handle returned from wtB dispatch_start: %+v", callRes.Content)
		}
		_, waitErr, wCode := runALSubprocess(t, alBin, mainDir, agyEnv, "dispatch", "wait", handle)
		if wCode != 0 {
			t.Fatalf("wait %s failed (%d): %s", handle, wCode, waitErr)
		}
		ansOut, _, oCode := runALSubprocess(t, alBin, mainDir, agyEnv, "dispatch", "output", handle, "--artifact", "final_answer")
		if oCode != 0 || !strings.Contains(ansOut, "RAN_IN="+wtB) {
			t.Fatalf("wtB local launcher with inherited AL_WORKSPACE_ROOT=wtA ran in wrong dir: code=%d out=%q (want RAN_IN=%s)", oCode, ansOut, wtB)
		}
	}

	// 4. Malformed linked-worktree metadata in AL_MCP_WORKING_DIR or AL_WORKSPACE_ROOT fails closed (never routes to main).
	brokenWT := t.TempDir()
	if err := os.WriteFile(filepath.Join(brokenWT, ".git"), []byte("gitdir: /nonexistent/.git/worktrees/corrupt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, badEnvKey := range []string{"AL_MCP_WORKING_DIR", "AL_WORKSPACE_ROOT"} {
		_, stderr, code := runALSubprocess(t, alBin, mainDir, append(agyEnv, badEnvKey+"="+brokenWT), "dispatch", "mcp-server")
		if code == 0 {
			t.Fatalf("dispatch mcp-server unexpectedly succeeded with malformed %s=%s", badEnvKey, brokenWT)
		}
		if !strings.Contains(stderr, "invalid linked Git worktree") {
			t.Fatalf("dispatch mcp-server error for malformed %s = %q", badEnvKey, stderr)
		}
	}
}

func TestWorktreeCLI_MutatingRefusalsAllowedCommandsSyncAndDoctor(t *testing.T) {
	alBin := buildTestALBinary(t)
	extraCfg := `[[mcp.servers]]
id = "http-ws"
enabled = true
clients = ["antigravity"]
transport = "http"
url = "https://example.com/${AL_REPO_ROOT}/sse"
`
	mainDir, wtA, _, fakeHome := setupLinkedWorktreeCLIRepo(t, extraCfg)
	baseEnv := []string{
		"HOME=" + fakeHome,
		"XDG_CONFIG_HOME=" + filepath.Join(filepath.Dir(fakeHome), "xdg"),
		"PATH=" + filepath.Dir(alBin) + string(os.PathListSeparator) + os.Getenv("PATH"),
	}

	// Snapshot main config.toml before running mutating refusals.
	cfgPath := filepath.Join(mainDir, ".agent-layer", "config.toml")
	cfgBefore := readTestFile(t, cfgPath)

	// 1. ALL mutating setup commands MUST refuse cleanly in linked worktree and point to mainDir.
	refusedCmds := [][]string{
		{"init", "--no-wizard"},
		{"init", "--here", "--no-wizard"},
		{"upgrade", "--yes", "--apply-managed-updates"},
		{"upgrade", "rollback", "snap-123"},
		{"upgrade", "repair-gitignore-block"},
		{"wizard"},
		{"wizard", "--cleanup-backups"},
		{"wizard", "--profile", "profile.toml"},
		{"wizard", "--answers", "answers.json"},
		{"skills", "add", "--yes", "https://example.com/repo.git", "skill-a"},
		{"skills", "remove", "--yes", "https://example.com/repo.git", "skill-a"},
		{"skills", "pull"},
		{"skills", "push", "--yes"},
		{"skills", "reset", "--yes", "skill-a"},
		{"skills", "resolve", "skill-a"},
		{"instructions", "add", "--yes", "--order", "5", "https://example.com/repo.git", "05.md"},
		{"instructions", "remove", "--yes", "https://example.com/repo.git", "05.md"},
		{"instructions", "pull"},
		{"instructions", "push", "--yes"},
		{"instructions", "reset", "--yes", "05.md"},
		{"instructions", "resolve", "05.md"},
	}
	for _, args := range refusedCmds {
		t.Run("refuse_"+strings.Join(args[:min(2, len(args))], "_"), func(t *testing.T) {
			_, stderr, code := runALSubprocess(t, alBin, wtA, baseEnv, args...)
			if code == 0 {
				t.Fatalf("al %v unexpectedly succeeded in linked worktree", args)
			}
			if !strings.Contains(stderr, "cannot modify .agent-layer/ configuration from a linked Git worktree") || !strings.Contains(stderr, mainDir) {
				t.Fatalf("al %v refusal message = %q, want main checkout %s guidance", args, stderr, mainDir)
			}
		})
	}
	cfgAfter := readTestFile(t, cfgPath)
	if string(cfgAfter) != string(cfgBefore) {
		t.Fatal("mutating refusals modified main config.toml")
	}

	// 2. Read-only commands MUST succeed in linked worktree!
	for _, args := range [][]string{
		{"skills", "status"},
		{"instructions", "status"},
		{"upgrade", "rollback", "--list"},
	} {
		t.Run("allow_"+strings.Join(args, "_"), func(t *testing.T) {
			_, stderr, code := runALSubprocess(t, alBin, wtA, baseEnv, args...)
			if code != 0 {
				t.Fatalf("read-only al %v failed (%d): %s", args, code, stderr)
			}
		})
	}
	// Run `al upgrade plan` in-process (Version == "dev") so it exercises read-only
	// planning against mainDir without requiring a future 1.6.0 migration manifest.
	t.Run("allow_upgrade_plan", func(t *testing.T) {
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(wtA); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })
		var out, errBuf bytes.Buffer
		if err := execute(context.Background(), []string{"al", "upgrade", "plan"}, &out, &errBuf); err != nil {
			t.Fatalf("read-only al upgrade plan failed: %v (stderr=%s)", err, errBuf.String())
		}
		if !strings.Contains(out.String(), "Upgrade plan (dry-run)") {
			t.Fatalf("expected dry-run plan output, got:\n%s", out.String())
		}
	})

	// 3. Pre-existing non-empty .agent-layer/working/ MUST fail sync (including -q)
	//    and quiet launches loudly while preserving local notes untouched, and
	//    `al doctor` reports the conflict cleanly.
	localNotePath := filepath.Join(wtA, ".agent-layer", "working", "local.txt")
	if err := os.MkdirAll(filepath.Dir(localNotePath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localNotePath, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stubBinDir := t.TempDir()
	claudeCanary := filepath.Join(t.TempDir(), "claude-ran")
	writeExecTestFile(t, filepath.Join(stubBinDir, "claude"), "#!/bin/sh\ntouch \""+claudeCanary+"\"\nexit 0\n")
	launchEnv := []string{
		"HOME=" + fakeHome,
		"XDG_CONFIG_HOME=" + filepath.Join(filepath.Dir(fakeHome), "xdg"),
		"PATH=" + filepath.Dir(alBin) + string(os.PathListSeparator) + stubBinDir + string(os.PathListSeparator) + os.Getenv("PATH"),
	}

	_, conflictErr, conflictCode := runALSubprocess(t, alBin, wtA, launchEnv, "sync")
	if conflictCode == 0 || !strings.Contains(conflictErr, "is non-empty and was not linked") {
		t.Fatalf("al sync with non-empty working/ expected conflict failure, got code=%d stderr=%q", conflictCode, conflictErr)
	}
	_, quietConflictErr, quietConflictCode := runALSubprocess(t, alBin, wtA, launchEnv, "sync", "-q")
	if quietConflictCode == 0 || !strings.Contains(quietConflictErr, "is non-empty and was not linked") {
		t.Fatalf("al sync -q with non-empty working/ must fail loudly with actionable conflict, got code=%d stderr=%q", quietConflictCode, quietConflictErr)
	}
	_, quietLaunchErr, quietLaunchCode := runALSubprocess(t, alBin, wtA, launchEnv, "claude", "-q")
	if quietLaunchCode == 0 || !strings.Contains(quietLaunchErr, "is non-empty and was not linked") {
		t.Fatalf("al claude -q with non-empty working/ must refuse to launch without sharing, got code=%d stderr=%q", quietLaunchCode, quietLaunchErr)
	}
	if _, statErr := os.Stat(claudeCanary); !os.IsNotExist(statErr) {
		t.Fatal("al claude -q launched provider despite shared-storage conflict")
	}
	if got := string(readTestFile(t, localNotePath)); got != "keep\n" {
		t.Fatalf("pre-existing local note was modified or lost: %q", got)
	}

	docOut, _, _ := runALSubprocess(t, alBin, wtA, baseEnv, "doctor")
	if !strings.Contains(docOut, wtA) || !strings.Contains(docOut, "config from "+mainDir) {
		t.Fatalf("al doctor missing dual-root header:\n%s", docOut)
	}
	if !strings.Contains(docOut, "Linked Git worktree:") {
		t.Fatalf("al doctor missing linked-worktree notice:\n%s", docOut)
	}
	if !strings.Contains(docOut, "is non-empty and was not linked") || !strings.Contains(docOut, "Antigravity HTTP MCP server") {
		t.Fatalf("al doctor missing shared-storage or Antigravity HTTP MCP warnings:\n%s", docOut)
	}
	docQuietOut, _, _ := runALSubprocess(t, alBin, wtA, baseEnv, "doctor", "-q")
	if strings.Contains(docQuietOut, "Linked Git worktree:") {
		t.Fatalf("al doctor -q did not suppress linked-worktree notice:\n%s", docQuietOut)
	}

	// Resolve the conflict (simulating user moving the note to main and removing
	// the local directory), then verify `al sync` emits notice + Antigravity HTTP
	// warning and `al sync -q` suppresses the notice.
	if err := os.RemoveAll(filepath.Dir(localNotePath)); err != nil {
		t.Fatal(err)
	}
	_, syncErr, _ := runALSubprocess(t, alBin, wtA, baseEnv, "sync")
	if !strings.Contains(syncErr, "Linked Git worktree:") || !strings.Contains(syncErr, mainDir) {
		t.Fatalf("al sync missing linked-worktree notice on stderr: %q", syncErr)
	}
	if !strings.Contains(syncErr, "LINKED_WORKTREE_ANTIGRAVITY_HTTP_MCP") {
		t.Fatalf("al sync missing expected Antigravity HTTP MCP warning on stderr:\n%s", syncErr)
	}
	_, syncQuietErr, _ := runALSubprocess(t, alBin, wtA, baseEnv, "sync", "-q")
	if strings.Contains(syncQuietErr, "Linked Git worktree:") {
		t.Fatalf("al sync -q did not suppress linked-worktree notice: %q", syncQuietErr)
	}
}

func TestLinkedWorktreeCLI_ExternalGitignoredDispatchReadOnlyProbeAndQuietConfig(t *testing.T) {
	alBin := buildTestALBinary(t)

	// Build a main checkout where .agent-layer/ is NOT tracked in Git (gitignored),
	// so the external linked worktree has NO .agent-layer/ directory at all.
	baseDir := t.TempDir()
	baseDir, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(baseDir): %v", err)
	}
	mainDir := filepath.Join(baseDir, "main")
	wtExt := filepath.Join(baseDir, "ext-wt")
	fakeHome := filepath.Join(baseDir, "home")
	if err := os.MkdirAll(mainDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fakeHome, 0o750); err != nil {
		t.Fatal(err)
	}
	runGitCLI(t, mainDir, "init")
	runGitCLI(t, mainDir, "config", "user.email", "test@example.com")
	runGitCLI(t, mainDir, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(mainDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitCLI(t, mainDir, "add", "README.md")
	runGitCLI(t, mainDir, "commit", "-m", "initial")

	if err := install.Run(mainDir, install.Options{System: install.RealSystem{}}); err != nil {
		t.Fatalf("install.Run: %v", err)
	}
	cfgPath := filepath.Join(mainDir, ".agent-layer", "config.toml")
	cfgBytes := readTestFile(t, cfgPath)
	cfgText := strings.Replace(string(cfgBytes), "noise_mode = \"default\"", "noise_mode = \"quiet\"", 1)
	if !strings.Contains(cfgText, "noise_mode = \"quiet\"") {
		cfgText += "\n[warnings]\nnoise_mode = \"quiet\"\n"
	}
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitCLI(t, mainDir, "worktree", "add", "-b", "ext-branch", wtExt)
	if _, err := os.Stat(filepath.Join(wtExt, ".agent-layer")); !os.IsNotExist(err) {
		t.Fatalf("expected external worktree to have no .agent-layer/, got err=%v", err)
	}

	baseEnv := []string{
		"HOME=" + fakeHome,
		"XDG_CONFIG_HOME=" + filepath.Join(baseDir, "xdg"),
		"PATH=" + filepath.Dir(alBin) + string(os.PathListSeparator) + os.Getenv("PATH"),
	}

	// 1. `al dispatch reserve` and `al dispatch inspect` from external gitignored worktree must anchor to mainDir.
	resOut, resErr, resCode := runALSubprocess(t, alBin, wtExt, baseEnv, "dispatch", "reserve")
	if resCode != 0 {
		t.Fatalf("al dispatch reserve from external worktree failed (%d): stdout=%s stderr=%s", resCode, resOut, resErr)
	}
	var reserved struct {
		InvocationID string `json:"invocation_id"`
	}
	if err := json.Unmarshal([]byte(resOut), &reserved); err != nil || reserved.InvocationID == "" {
		t.Fatalf("parse reserve JSON (%s): %v", resOut, err)
	}
	if _, err := os.Stat(filepath.Join(wtExt, ".agent-layer")); !os.IsNotExist(err) {
		t.Fatalf("al dispatch reserve must not create .agent-layer in worktree, got err=%v", err)
	}
	inspOut, inspErr, inspCode := runALSubprocess(t, alBin, wtExt, baseEnv, "dispatch", "inspect", reserved.InvocationID)
	if inspCode != 0 {
		t.Fatalf("al dispatch inspect from external worktree failed (%d): stdout=%s stderr=%s", inspCode, inspOut, inspErr)
	}
	if !strings.Contains(inspOut, reserved.InvocationID) {
		t.Fatalf("al dispatch inspect output missing invocation id %q:\n%s", reserved.InvocationID, inspOut)
	}

	// 2. Read-only `al skills status` / `al instructions status` work from external gitignored worktree.
	for _, args := range [][]string{{"skills", "status"}, {"instructions", "status"}} {
		_, stderr, code := runALSubprocess(t, alBin, wtExt, baseEnv, args...)
		if code != 0 {
			t.Fatalf("al %v from external gitignored worktree failed (%d): %s", args, code, stderr)
		}
	}

	// 3. `quietFromConfig` reads mainDir's warnings.noise_mode = "quiet" from external worktree.
	if !quietFromConfig(wtExt) {
		t.Fatalf("expected quietFromConfig(%q) to read noise_mode = quiet from main checkout %q", wtExt, mainDir)
	}

	// 4. `probeCommandRunner` and `al upgrade plan` resolve mainDir from external gitignored worktree.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(wtExt); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	var planOut, planErr bytes.Buffer
	if err := execute(context.Background(), []string{"al", "upgrade", "plan"}, &planOut, &planErr); err != nil {
		t.Fatalf("al upgrade plan from external gitignored worktree failed: %v (stderr=%s)", err, planErr.String())
	}
	if !strings.Contains(planOut.String(), "Upgrade plan (dry-run)") {
		t.Fatalf("expected dry-run plan output, got:\n%s", planOut.String())
	}
	var gotProbeRoot, gotProbeTmp string
	runner := probeCommandRunner(func(_ context.Context, rootDir string, tmpRoot string) (any, int, string, error) {
		gotProbeRoot = rootDir
		gotProbeTmp = tmpRoot
		return map[string]string{"ok": "true"}, 0, "", nil
	}, "probe failed (%d): %s")
	probeCmd := &cobra.Command{}
	probeCmd.SetContext(context.Background())
	probeCmd.SetOut(&bytes.Buffer{})
	if err := runner(probeCmd, nil); err != nil {
		t.Fatalf("probeCommandRunner from external worktree: %v", err)
	}
	if gotProbeRoot != mainDir {
		t.Fatalf("probeCommandRunner root = %q, want mainDir %q", gotProbeRoot, mainDir)
	}
	wantTmp := filepath.Join(mainDir, ".agent-layer", "working")
	if gotProbeTmp != wantTmp {
		t.Fatalf("probeCommandRunner tmpRoot = %q, want %q", gotProbeTmp, wantTmp)
	}
}

func TestWorktreeCLI_CodexQuietTrustWarningAndMissingAdminHeadZeroWrites(t *testing.T) {
	alBin := buildTestALBinary(t)
	mainDir, wtA, wtB, fakeHome := setupLinkedWorktreeCLIRepo(t, "")

	// Switch Codex to user-level home (local_config_dir = false) with an untrusted
	// fakeHome/.codex so `al codex` emits the linked-worktree trust prerequisite.
	cfgPath := filepath.Join(mainDir, ".agent-layer", "config.toml")
	cfgBytes := readTestFile(t, cfgPath)
	updatedCfg := strings.Replace(string(cfgBytes), "[agents.codex]\nenabled = true\nlocal_config_dir = true", "[agents.codex]\nenabled = true\nlocal_config_dir = false", 1)
	if updatedCfg == string(cfgBytes) {
		t.Fatalf("failed to toggle agents.codex.local_config_dir in test fixture")
	}
	if err := os.WriteFile(cfgPath, []byte(updatedCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	stubBin := t.TempDir()
	writeExecTestFile(t, filepath.Join(stubBin, "codex"), "#!/bin/sh\nexit 0\n")
	baseEnv := []string{
		"HOME=" + fakeHome,
		"XDG_CONFIG_HOME=" + filepath.Join(filepath.Dir(fakeHome), "xdg"),
		"PATH=" + stubBin + string(os.PathListSeparator) + filepath.Dir(alBin) + string(os.PathListSeparator) + os.Getenv("PATH"),
	}

	// 1. Non-quiet `al codex` emits the trust warning EXACTLY ONCE (not duplicated by launch.go).
	_, stderrNormal, codeNormal := runALSubprocess(t, alBin, wtA, baseEnv, "codex")
	if codeNormal != 0 {
		t.Fatalf("al codex failed (%d): %s", codeNormal, stderrNormal)
	}
	trustMarker := "does not trust linked worktree"
	if gotCount := strings.Count(stderrNormal, trustMarker); gotCount != 1 {
		t.Fatalf("expected Codex trust warning exactly once in non-quiet `al codex`, got %d:\n%s", gotCount, stderrNormal)
	}

	// 2. Quiet `al -q codex` suppresses the Codex trust warning completely.
	_, stderrQuiet, codeQuiet := runALSubprocess(t, alBin, wtA, baseEnv, "-q", "codex")
	if codeQuiet != 0 {
		t.Fatalf("al -q codex failed (%d): %s", codeQuiet, stderrQuiet)
	}
	if strings.Contains(stderrQuiet, trustMarker) {
		t.Fatalf("expected `al -q codex` to suppress Codex trust warning, got:\n%s", stderrQuiet)
	}

	// 3. Removing admin HEAD in a real linked worktree makes `al sync -q` fail closed
	//    with ZERO generated workspace files written!
	adminHead := filepath.Join(mainDir, ".git", "worktrees", "wt-b", "HEAD")
	if err := os.Remove(adminHead); err != nil {
		t.Fatalf("remove admin HEAD %s: %v", adminHead, err)
	}
	_, stderrBroken, codeBroken := runALSubprocess(t, alBin, wtB, baseEnv, "sync", "-q")
	if codeBroken == 0 {
		t.Fatalf("expected `al sync -q` with missing admin HEAD to fail closed (stderr=%s)", stderrBroken)
	}
	for _, rel := range []string{"AGENTS.md", ".mcp.json", filepath.Join(".codex", "config.toml")} {
		if _, statErr := os.Stat(filepath.Join(wtB, rel)); !os.IsNotExist(statErr) {
			t.Fatalf("`al sync -q` wrote %s into worktree with missing admin HEAD", rel)
		}
	}
}
