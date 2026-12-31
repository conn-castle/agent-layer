package mcpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/dispatchtest"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/internal/sessionruntime"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/sessionmcp"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/imagelease"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

// Versions the stub providers report. Dispatch rejects versions older than
// the ones it was tested with.
const (
	claudeVersion = "2.1.355"
	codexVersion  = "0.144.1"
)

func init() { testutil.IsolateGit() }

// sessionRuntimeEnv passes the isolated runtime root to re-executed workers.
const sessionRuntimeEnv = "AL_TEST_SESSION_MCP_RUNTIME_ROOT"

// TestMain lets dispatch_start re-execute this binary as its detached worker.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == agentdispatch.WorkerCommand {
		os.Exit(runTestWorker(os.Args[2:]))
	}
	cleanup, err := dispatchtest.Isolate("agy", "claude", "codex", "grok", "muse")
	var runtimeRoot string
	if err == nil {
		runtimeRoot, err = isolateSessionRuntime()
	}
	code := 1
	if err == nil {
		code = m.Run()
	}
	if runtimeRoot != "" {
		err = errors.Join(err, os.RemoveAll(runtimeRoot))
	}
	if err := errors.Join(err, cleanup()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func isolateSessionRuntime() (string, error) {
	root, err := os.MkdirTemp(fsutil.CanonicalTempDir(), "mcpserver-session-mcp-rt-")
	if err != nil {
		return "", err
	}
	sessionruntime.Root = sessionmcp.RuntimeRoot(root)
	return root, os.Setenv(sessionRuntimeEnv, root)
}

// runTestWorker mirrors cmd/al's hidden worker command.
func runTestWorker(args []string) int {
	runtimeRoot := os.Getenv(sessionRuntimeEnv)
	if strings.TrimSpace(runtimeRoot) == "" {
		fmt.Fprintf(os.Stderr, "test dispatch worker requires %s; start it from a test binary whose TestMain isolated the session MCP runtime root\n", sessionRuntimeEnv)
		return 2
	}
	sessionruntime.Root = sessionmcp.RuntimeRoot(runtimeRoot)
	flags := flag.NewFlagSet(agentdispatch.WorkerCommand, flag.ExitOnError)
	root := flags.String("root", "", "")
	runID := flags.String("run", "", "")
	leaseFD := flags.Int("lease-fd", 0, "")
	_ = flags.Parse(args) // ExitOnError
	imagelease.AdoptFD(*leaseFD)
	if err := agentdispatch.RunWorker(*root, *runID, os.NewFile(3, "dispatch-worker-gate"), "dev"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func testPath(bin string) string { return bin + string(os.PathListSeparator) + os.Getenv("PATH") }

// stubProviders installs Claude and Codex stubs that complete every turn.
// Codex holds the follow-up turn open for cancellation.
func stubProviders(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	t.Setenv("PATH", testPath(bin))
	dispatchtest.WriteExecutable(t, filepath.Join(bin, "claude"), `#!/bin/sh
case "$1" in --version) echo `+claudeVersion+`; exit;; auth) echo '{"loggedIn":true}'; exit;; esac
echo "$*" > "$AL_RUN_DIR/observed-args.txt"
args="$*" id=
while [ "$#" -gt 0 ]; do
 case "$1" in --session-id) id=$2;; --resume) id=${id:-$2};; esac
 shift
done
turn=$(cat)
printf '{"type":"assistant","session_id":"%s","uuid":"%s","message":{"content":[{"type":"text","text":"done"}]}}\n' "$id" "$turn"
case "$args" in *--fork-session*) turn="fork $turn";; esac
printf '{"type":"result","session_id":"%s","is_error":false,"result":"%s","model_usage_since_last_result":{"claude-opus-5-5":{"inputTokens":17,"outputTokens":23,"costUSD":0.25}}}\n' "$id" "$turn"
`)
	dispatchtest.WriteExecutable(t, filepath.Join(bin, "codex"), `#!/bin/sh
if [ "$1" = --version ]; then echo `+codexVersion+`; exit; fi
if [ "$*" = "login status" ]; then exit; fi
echo "$*" > "$AL_RUN_DIR/observed-args.txt"
prompt=$(cat)
case "$prompt" in *"follow up"*) exec sleep 60;; esac
echo '{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}'
case "$prompt" in *refuse*) echo '{"type":"turn.failed","message":"provider refused"}'; exit;; esac
echo '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}'
echo '{"type":"turn.completed"}'
`)
}

// reserve creates a conversation that stays nonterminal without any process.
func reserve(t *testing.T, root string) agentdispatch.RunRecord {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, agentdispatch.Reserve(agentdispatch.ReserveOptions{Root: root, Stdout: &out, Env: []string{}}))
	var result agentdispatch.Result
	require.NoError(t, json.Unmarshal(out.Bytes(), &result))
	return loadRun(t, root, result.InvocationID)
}

func readRecord(t *testing.T, path string, record any) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test-owned dispatch state.
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, record))
}

func runPath(root, id string) string {
	return filepath.Join(root, projectpaths.Runs, id, "dispatch.json")
}

func loadRun(t *testing.T, root, id string) agentdispatch.RunRecord {
	t.Helper()
	var record agentdispatch.RunRecord
	readRecord(t, runPath(root, id), &record)
	return record
}

// launch calls a tool that starts a worker. Cleanup cancels an unfinished
// invocation, because its provider outlives the worker, then reaps the worker.
func launch(t *testing.T, root string, session *mcp.ClientSession, tool string, input any) agentdispatch.Result {
	t.Helper()
	result := decodeToolResult(t, callMCPTool(t, session, tool, input))
	t.Cleanup(func() {
		record := loadRun(t, root, result.InvocationID)
		if !record.TerminationConfirmed {
			_, err := agentdispatch.CancelInvocation(agentdispatch.CancelRequest{Root: root, InvocationID: record.ID})
			assert.NoError(t, err)
		}
		dispatchtest.ReapWorker(t, record.SupervisorPID)
	})
	require.Equal(t, "running", result.State)
	return result
}

// awaitTerminal waits outside MCP so tests can keep a short server wait.
func awaitTerminal(t *testing.T, root, id string) agentdispatch.Result {
	t.Helper()
	result, err := agentdispatch.WaitInvocation(agentdispatch.WaitRequest{Root: root, InvocationID: id, Condition: "termination_confirmed", Timeout: 15 * time.Second})
	require.NoError(t, err)
	require.True(t, result.TerminationConfirmed)
	return *result
}

func complete(t *testing.T, root string, session *mcp.ClientSession, input startInput) agentdispatch.Result {
	t.Helper()
	result := awaitTerminal(t, root, launch(t, root, session, ToolStart, input).InvocationID)
	require.Equal(t, "completed", result.State, result.Error)
	return result
}

// TestWorkerUsesIsolatedSessionRuntime observes the root through the settings
// path a re-executed worker hands its provider.
func TestWorkerUsesIsolatedSessionRuntime(t *testing.T) {
	require.NotEqual(t, sessionmcp.DefaultRuntimeRoot(), sessionruntime.Root)
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	stubProviders(t)
	session := newMCPTestSession(t, newMCPTestTools(t, root))
	result := complete(t, root, session, startInput{Agent: agentdispatch.AgentClaude, Prompt: "x", AllowedSkills: &[]string{}})
	args, err := os.ReadFile(filepath.Join(filepath.Dir(result.ResultPath), "observed-args.txt"))
	require.NoError(t, err)
	require.Contains(t, string(args), filepath.Join(string(sessionruntime.Root), "runs")+string(filepath.Separator))
}

func TestWorkerRejectsBlankSessionRuntime(t *testing.T) {
	for _, value := range []string{"", " \t"} {
		cmd := exec.Command(os.Args[0], agentdispatch.WorkerCommand, "--root", t.TempDir(), "--run", "unused") // #nosec G204 G702 -- re-executes this test binary.
		cmd.Env = append(os.Environ(), sessionRuntimeEnv+"="+value)
		output, err := cmd.CombinedOutput()
		require.Error(t, err)
		require.Equal(t, 2, cmd.ProcessState.ExitCode())
		require.Contains(t, string(output), "requires "+sessionRuntimeEnv)
	}
}
