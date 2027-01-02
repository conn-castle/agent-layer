// Package dispatchtest provides the fixtures shared by the Agent Dispatch
// package tests.
package dispatchtest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

// ClaudeInitialize acknowledges the startup request without reading the prompt.
const ClaudeInitialize = `
IFS= read -r line || exit 3
case "$line" in *'"subtype":"initialize"'*) ;; *) exit 4 ;; esac
echo '{"type":"control_response","response":{"request_id":"initialize","subtype":"success"}}'
`

// ClaudeHandshake answers an optional session MCP check and reads $prompt.
const ClaudeHandshake = ClaudeInitialize + `
IFS= read -r line || exit 3
case "$line" in *'"subtype":"mcp_status"'*)
  echo '{"type":"control_response","response":{"request_id":"mcp_status","subtype":"success","response":{"mcpServers":[{"name":"fixture","status":"connected"}]}}}'
  IFS= read -r line || exit 3 ;;
esac
prompt=${line#*'"content":"'}; prompt=$(printf '%b' "${prompt%%'","role"'*}")
`

// CodexServer answers app-server requests until the prompt arrives, reads
// $prompt, and defines functions that report the rest of the turn. Set $thread
// first to choose a new thread's ID.
const CodexServer = `
: "${thread:=11111111-1111-4111-8111-111111111111}"
reply() { id=${line#*'"id":'}; printf '{"id":%s,%s}\n' "${id%%,*}" "$1"; }
note() { printf '{"method":"%s","params":{"threadId":"%s","turnId":"turn-1",%s}}\n' "$1" "$thread" "$2"; }
answer() { note item/completed "\"item\":{\"type\":\"agentMessage\",\"text\":\"$1\"}"; }
finish() { note turn/completed '"turn":{"id":"turn-1","status":"completed"}'; }
fail() { note turn/completed "\"turn\":{\"id\":\"turn-1\",\"status\":\"failed\",\"error\":$1}"; }
while IFS= read -r line || exit 3; do
  [ -z "${AL_TEST_LOG:-}" ] || printf 'RPC=%s\n' "$line" >> "$AL_TEST_LOG"
  case "$line" in
    *'"method":"initialized"'*) continue ;;
    *'"method":"turn/start"'*) break ;;
    *'"method":"thread/resume"'*) thread=${line#*'"threadId":"'}; thread=${thread%%'"'*} ;;
  esac
  reply '"result":{"approvalsReviewer":"'"${AL_TEST_REVIEWER:-user}"'","thread":{"id":"'"$thread"'"}}'
done
prompt=${line#*'"text":"'}; prompt=$(printf '%b' "${prompt%%'","type"'*}")
reply '"result":{"turn":{"id":"turn-1"}}'
note turn/started '"turn":{"id":"turn-1"}'
`

// MuseServer answers muse serve requests until the prompt arrives, reads
// $prompt, and defines functions that report the rest of the turn. begin starts
// another turn. record writes to the session's log, where $cause is the command
// behind the record. Set $opened first to add fields to the session's replies.
const MuseServer = `
field() { value=${line#*'"'"$1"'":"'}; value=${value%%'"'*}; printf %s "$value"; }
reply() { id=${line#*'"id":'}; printf '{"jsonrpc":"2.0","id":%s,%s}\n' "${id%%,*}" "$1"; }
note() { printf '{"jsonrpc":"2.0","method":"%s","params":{"sessionId":"%s","turnId":"%s",%s}}\n' "$1" "$session" "$turn" "$2"; }
item() { note "item/$1" "\"item\":{\"turnId\":\"$turn\",\"itemId\":\"$3\",\"kind\":\"$2\"$4}"; }
answer() { item completed agentMessage a ",\"text\":\"$1\""; }
usage() { note session/tokenUsage "\"modelId\":\"$1\",\"usage\":$2"; }
finish() { note turn/completed '"terminal":"completed"'; }
fail() { note turn/completed "\"terminal\":\"failed\",\"error\":$1"; }
begin() { turn=$1; note turn/started '"commandId":"'"$1"'","viewCursor":"cursor-'"$1"'","sourceRange":{"first":{"sequence":7}}'; }
record() { printf '{"payload_type":"runtime.session","causation_id":"%s","sequence":7,"payload":{"kind":"%s","run_id":"%s","source_run_record_id":"q","event":{"kind":"%s"%s}}}\n' "${cause:-}" "$1" "$turn" "$2" "${3:-}" >> "$0.log"; }
receive() {
  IFS= read -r line || exit 3
  [ -z "${AL_TEST_LOG:-}" ] || printf 'RPC=%s\n' "$line" >> "$AL_TEST_LOG"
}
while receive; do
  session=$(field sessionId)
  case "$line" in
    *'"method":"initialized"'*) continue ;;
    *'"method":"turn/start"'*) break ;;
  esac
  reply '"result":{"schema":{"version":1},"status":"accepted","viewCursor":"cursor","session":{"sessionId":"'"$session"'","path":"'"$0.log"'"}'"${opened:-}"'}'
done
take() {
  prompt=${line#*'"text":"'}; prompt=$(printf '%b' "${prompt%%'","type"'*}"); turn=$(field commandId)
  reply '"result":{"status":"accepted","turnId":"'"$turn"'"}'; begin "$turn"
}
take
`

// RepoConfig selects the config values a fixture repository varies.
type RepoConfig struct {
	AntigravityModel             string
	ClaudeModel                  string
	ClaudeReasoningEffort        string
	ClaudeLocalConfigDir         bool
	CodexModel                   string
	CodexReasoningEffort         string
	CodexLocalConfigDir          bool
	DispatchMaxDepth             int
	DispatchSessionRetentionDays int
}

// WriteRepo creates a temporary Agent Layer project and returns its root.
func WriteRepo(t *testing.T, repoConfig RepoConfig) string {
	t.Helper()
	root := t.TempDir()
	testutil.RunGit(t, root, "init", "--quiet") // Codex dispatch needs a Git repository.
	paths := config.DefaultPaths(root)
	localConfigLine := ""
	if repoConfig.ClaudeLocalConfigDir {
		localConfigLine = "local_config_dir = true\n"
	}
	codexLocalConfigLine := ""
	if repoConfig.CodexLocalConfigDir {
		codexLocalConfigLine = "local_config_dir = true\n"
	}
	antigravityModelLine := ""
	if repoConfig.AntigravityModel != "" {
		antigravityModelLine = fmt.Sprintf("model = %q\n", repoConfig.AntigravityModel)
	}
	dispatchBlock := ""
	if repoConfig.DispatchMaxDepth != 0 {
		dispatchBlock = fmt.Sprintf("max_depth = %d\n", repoConfig.DispatchMaxDepth)
	}
	if repoConfig.DispatchSessionRetentionDays != 0 {
		dispatchBlock += fmt.Sprintf("session_retention_days = %d\n", repoConfig.DispatchSessionRetentionDays)
	}
	configToml := fmt.Sprintf(`
[[instructions.local]]
selectors = ["00_rules.md"]
order = 0

[dispatch]
%s

[approvals]
mode = "all"

[agents.antigravity]
enabled = true
%s

[agents.claude]
enabled = true
model = %q
reasoning_effort = %q
%s
[agents.claude_vscode]
enabled = false

[agents.codex]
enabled = true
model = %q
reasoning_effort = %q
%s

[agents.vscode]
enabled = false

[agents.copilot_cli]
enabled = false

[agents.grok]
enabled = false

[agents.muse]
enabled = false

[warnings]
instruction_token_threshold = 50000
mcp_server_threshold = 50
`, dispatchBlock, antigravityModelLine, repoConfig.ClaudeModel, repoConfig.ClaudeReasoningEffort, localConfigLine,
		repoConfig.CodexModel, repoConfig.CodexReasoningEffort, codexLocalConfigLine)
	block, err := templates.Read("gitignore.block")
	require.NoError(t, err)
	skillDir := filepath.Join(paths.SkillsDir, "review-plan")
	require.NoError(t, os.MkdirAll(paths.InstructionsDir, 0o700))
	require.NoError(t, os.MkdirAll(skillDir, 0o700))
	require.NoError(t, os.WriteFile(paths.ConfigPath, []byte(configToml), 0o600))
	require.NoError(t, os.WriteFile(paths.EnvPath, nil, 0o600))
	require.NoError(t, os.WriteFile(paths.CommandsAllow, nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(paths.InstructionsDir, "00_rules.md"), []byte("base"), 0o600))
	skill := "---\nname: review-plan\ndescription: Review a plan.\n---\n\nReview it.\n"
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skill), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "gitignore.block"), block, 0o600))
	return root
}

// WriteExecutable creates or replaces an executable test fixture.
func WriteExecutable[T string | []byte](t *testing.T, path string, content T) {
	t.Helper()
	// A concurrent fork can inherit the writable descriptor until exec,
	// causing an immediate exec of the fixture to fail with ETXTBSY.
	syscall.ForkLock.RLock()
	err := os.WriteFile(path, []byte(content), 0o700) // #nosec G306,G703 -- test-owned executable fixture.
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
}

// ReapWorker reaps a real detached worker so it cannot outlive the
// test. The worker is a released child of the test binary, so it is reaped
// directly rather than probed, which would report its zombie as alive.
func ReapWorker(t *testing.T, pid int) {
	t.Helper()
	if pid <= 0 {
		t.Errorf("detached worker PID = %d", pid)
		return
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var status syscall.WaitStatus
		reaped, err := syscall.Wait4(pid, &status, syscall.WNOHANG, nil)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case err != nil:
			t.Errorf("wait for detached worker %d: %v", pid, err)
			return
		case reaped == pid:
			return
		case time.Now().After(deadline):
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_, _ = syscall.Wait4(pid, &status, 0, nil)
			t.Errorf("detached worker %d did not exit within 10s", pid)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Isolate clears inherited dispatch settings and hides the named provider CLIs
// installed on PATH, so no test reaches a real provider. Call cleanup after the suite.
func Isolate(providers ...string) (cleanup func() error, err error) {
	for _, key := range []string{clients.EnvDispatchActive, clients.EnvDispatchMaxDepth, config.EnvBenchmarkWorkspace, config.EnvBenchmarkDispatchTargets} {
		_ = os.Unsetenv(key)
	}
	path, shadowRoot, err := hideProviders(os.Getenv("PATH"), providers)
	if err == nil {
		err = os.Setenv("PATH", path)
	}
	return func() error {
		if shadowRoot == "" {
			return nil
		}
		return os.RemoveAll(shadowRoot) // #nosec G703 -- shadowRoot is the temporary directory Isolate created.
	}, err
}

// hideProviders replaces every PATH entry that contains a dispatch provider
// binary with a shadow directory linking everything else in it, so system
// tools that share a directory with a provider stay reachable. Tests install
// stub providers in their own directories instead.
func hideProviders(path string, providers []string) (string, string, error) {
	shadowRoot := ""
	dirs := filepath.SplitList(path)
	for i, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil || !slices.ContainsFunc(entries, func(entry os.DirEntry) bool { return slices.Contains(providers, entry.Name()) }) {
			continue
		}
		if shadowRoot == "" {
			if shadowRoot, err = os.MkdirTemp("", "agentdispatch-path-"); err != nil {
				return "", "", err
			}
		}
		source, err := filepath.Abs(dir)
		if err != nil {
			return "", shadowRoot, err
		}
		shadow := filepath.Join(shadowRoot, strconv.Itoa(i))
		if err := os.Mkdir(shadow, 0o700); err != nil {
			return "", shadowRoot, err
		}
		for _, entry := range entries {
			if !slices.Contains(providers, entry.Name()) {
				if err := os.Symlink(filepath.Join(source, entry.Name()), filepath.Join(shadow, entry.Name())); err != nil {
					return "", shadowRoot, err
				}
			}
		}
		dirs[i] = shadow
	}
	return strings.Join(dirs, string(os.PathListSeparator)), shadowRoot, nil
}
