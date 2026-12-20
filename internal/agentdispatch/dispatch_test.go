package agentdispatch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/quota"
	"github.com/conn-castle/agent-layer/internal/skilltree"
	"github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/updatewarn"
)

const antigravityStructuredOK = `while IFS= read -r line; do
  if [ -n "${AL_TEST_LOG:-}" ]; then
    printf 'ACP=%s\n' "$line" >> "$AL_TEST_LOG"
  fi
  id="$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')"
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*|*'"method":"session/resume"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"22222222-2222-4222-8222-222222222222"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"22222222-2222-4222-8222-222222222222","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}\n' "${AL_TEST_AGY_ANSWER:-agy ok}"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":2,"thoughtTokens":1,"cachedReadTokens":0}}}\n' "$id"
      ;;
  esac
done`

func TestProviderAssignedSessionPreservesResolvedSettings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent, executable, response, model, effort string
		repoConfig                                 dispatchRepoConfig
	}{
		{
			agent: AgentCodex, executable: "codex",
			response: `printf '{"type":"item.completed","item":{"type":"agent_message","text":"done"}}\n'`,
			model:    "gpt-5.4", effort: "high",
			repoConfig: dispatchRepoConfig{CodexModel: "gpt-5.4", CodexReasoningEffort: "high"},
		},
		{
			agent: AgentAntigravity, executable: "agy", response: antigravityStructuredOK,
			model: "gemini-4-neon-medium", effort: "medium",
			repoConfig: dispatchRepoConfig{AntigravityModel: "gemini-4-neon-medium"},
		},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			root := writeDispatchRepo(t, tc.repoConfig)
			binDir := t.TempDir()
			logPath := filepath.Join(t.TempDir(), "provider.log")
			writeDispatchStub(t, binDir, tc.executable, tc.response)
			if err := executeFreshDispatch(dispatchExecRequest{
				Root: root, Agent: tc.agent, Prompt: "First turn",
				Env:      []string{"PATH=" + testPath(binDir), "AL_TEST_LOG=" + logPath},
				LookPath: mockLookPath(binDir),
			}); err != nil {
				t.Fatal(err)
			}
			sessions, err := listSessions(root)
			if err != nil || len(sessions) != 1 {
				t.Fatalf("fresh dispatch sessions = %#v, %v", sessions, err)
			}
			session := sessions[0]
			if session.ProviderSessionID == "" || session.Model != tc.model || session.ReasoningEffort != tc.effort || !session.TargetPinned {
				t.Fatalf("fresh dispatch lost resolved settings: %#v", session)
			}
			reserved := reserveContinuationInTest(t, root, session.Name)
			if err := Continue(ContinueOptions{
				Root: root, WorkDir: root, Reservation: &reserved.InvocationID, Prompt: "Second turn",
				Env: []string{}, LookPath: alwaysFound,
				VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[tc.agent], nil },
				launchWorker:  fakeWorkerLauncher(nil),
			}); err != nil {
				t.Fatal(err)
			}
			var request workerRequest
			if err := readJSON(filepath.Join(filepathForRun(root, reserved.InvocationID), workerRequestFile), &request); err != nil {
				t.Fatal(err)
			}
			if request.Model != tc.model || request.Effort != tc.effort || !request.TargetPinned {
				t.Fatalf("continuation did not inherit resolved settings: %#v", request)
			}
		})
	}
}

func TestRunUsesSuppliedRepositoryRootWithoutCreatingWorktree(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...) // #nosec G204 -- fixed test command with a test-owned path.
		// Resolve the repository from the path above, never from an inherited
		// GIT_DIR: git exports it to hooks, so under pre-commit this fixture would
		// otherwise operate on the developer's own checkout.
		cmd.Env = gitenv.WithoutDiscovery()
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return string(output)
	}
	git("init")
	before := git("worktree", "list", "--porcelain")

	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "codex.log")
	writeDispatchStub(t, binDir, "codex", `printf 'PWD=%s\n' "$PWD" >> "$AL_TEST_LOG"
printf '{"type":"item.completed","item":{"type":"agent_message","text":"done"}}\n'`)
	if err := executeFreshDispatch(dispatchExecRequest{
		Root:     root,
		Agent:    AgentCodex,
		Prompt:   "work here",
		Env:      []string{"PATH=" + testPath(binDir), "AL_TEST_LOG=" + logPath},
		LookPath: mockLookPath(binDir),
	}); err != nil {
		t.Fatalf("dispatch error: %v", err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	assertFileContains(t, logPath, "PWD="+resolvedRoot)
	if after := git("worktree", "list", "--porcelain"); after != before {
		t.Fatalf("dispatch changed git worktrees:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestRunLaunchesProviderWithSkillsInSuppliedWorkingDirectory(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	workingDir := t.TempDir()
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "codex.log")
	writeDispatchStub(t, binDir, "codex", `printf 'PWD=%s\n' "$PWD" >> "$AL_TEST_LOG"
printf '{"type":"item.completed","item":{"type":"agent_message","text":"done"}}\n'`)

	if err := executeFreshDispatch(dispatchExecRequest{
		Root:     root,
		WorkDir:  workingDir,
		Agent:    AgentCodex,
		Skill:    "review-plan",
		Prompt:   "work in caller checkout",
		Env:      []string{"PATH=" + testPath(binDir), "AL_TEST_LOG=" + logPath},
		LookPath: mockLookPath(binDir),
	}); err != nil {
		t.Fatalf("dispatch error: %v", err)
	}

	resolvedWorkingDir, err := filepath.EvalSymlinks(workingDir)
	if err != nil {
		t.Fatalf("resolve working directory: %v", err)
	}
	assertFileContains(t, logPath, "PWD="+resolvedWorkingDir)
	if _, err := os.Stat(filepath.Join(workingDir, ".agents", "skills", "review-plan", "SKILL.md")); err != nil {
		t.Fatalf("stat working-directory skill projection: %v", err)
	}
}

func TestBuildOptionsJSONShape(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{AntigravityModel: "Gemini 3.1 Pro (High)"})
	// Provider discovery must work despite invalid User Config and a pending skill import.
	xdg := t.TempDir()
	writeTestFile(t, filepath.Join(xdg, "agent-layer", "config.toml"), "[invalid", 0o600)
	writeTestFile(t, filepath.Join(config.DefaultPaths(root).ImportedSkillsDir, ".staging", "keep"), "keep", 0o600)
	options, err := BuildOptions(OptionsRequest{
		Root: root,
		Env:  []string{config.EnvXDGConfigHome + "=" + xdg, config.EnvNoUserConfig + "="},
		LookPath: func(string) (string, error) {
			return "/bin/mock", nil
		},
		VersionLookup: func(_ string, agent string) (string, error) {
			return supportedProviderVersions[agent], nil
		},
	})
	if err != nil {
		t.Fatalf("BuildOptions error: %v", err)
	}
	var claude AgentOption
	for _, target := range options.Agents {
		if target.Agent == AgentClaude {
			claude = target
		}
	}
	if !claude.Model.OverrideSupported || len(claude.Model.Suggestions) != 0 || !claude.Model.AllowCustom || claude.Model.DiscoveryError == "" || claude.Model.Source != "unavailable" {
		t.Fatalf("unexpected claude model metadata: %#v", claude.Model)
	}
	var codex AgentOption
	for _, target := range options.Agents {
		if target.Agent == AgentCodex {
			codex = target
		}
	}
	if !codex.Model.OverrideSupported || len(codex.Model.Suggestions) != 0 || !codex.Model.AllowCustom || codex.Model.DiscoveryError == "" || codex.Model.Source != "unavailable" {
		t.Fatalf("unexpected codex model metadata: %#v", codex.Model)
	}
	if !codex.ReasoningEffort.OverrideSupported || !codex.ReasoningEffort.AllowCustom {
		t.Fatalf("unexpected codex reasoning effort metadata: %#v", codex.ReasoningEffort)
	}
	if want := config.FieldOptionValues(config.CodexReasoningEffortFieldKey); !slices.Equal(codex.ReasoningEffort.Suggestions, want) {
		t.Fatalf("codex reasoning effort suggestions = %v, want shared catalog %v", codex.ReasoningEffort.Suggestions, want)
	}
	var agy AgentOption
	for _, target := range options.Agents {
		if target.Agent == AgentAntigravity {
			agy = target
		}
	}
	if !agy.Model.OverrideSupported || agy.Model.Configured != "Gemini 3.1 Pro (High)" || !agy.Model.AllowCustom {
		t.Fatalf("unexpected antigravity model metadata: %#v", agy.Model)
	}
	if len(agy.Model.Suggestions) != 0 || agy.Model.DiscoveryError == "" {
		t.Fatalf("unexpected antigravity model suggestions: %#v", agy.Model.Suggestions)
	}
	if agy.ReasoningEffort.OverrideSupported {
		t.Fatalf("antigravity reasoning_effort should remain unsupported: %#v", agy.ReasoningEffort)
	}
}

func TestBuildOptionsUsesTargetModelSuggestionProvider(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "agy.log")
	writeDispatchStub(t, binDir, "agy", `if [ "$2" = "models" ]; then
  printf 'live\tLive Antigravity Model\nbackup\tBackup Antigravity Model\n'
fi`)

	options, err := BuildOptions(OptionsRequest{
		Root: root,
		Env: []string{
			"PATH=" + testPath(binDir),
			"AL_TEST_LOG=" + logPath,
		},
		LookPath: mockLookPath(binDir),
	})
	if err != nil {
		t.Fatalf("BuildOptions error: %v", err)
	}
	var agy AgentOption
	for _, target := range options.Agents {
		if target.Agent == AgentAntigravity {
			agy = target
		}
	}
	got := strings.Join(agy.Model.Suggestions, ",")
	if got != "live,backup" {
		t.Fatalf("antigravity suggestions = %q", got)
	}
	assertFileContains(t, logPath, "ARG_0=--gemini_dir="+filepath.Join(root, ".agy"))
	assertFileContains(t, logPath, "ARG_1=models")
	assertFileContains(t, logPath, "AGY_CLI_DISABLE_AUTO_UPDATE=1")
}

func TestStartBlocksNestedDispatchAtDepthOne(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 1})
	err := Start(StartOptions{
		Root: root, Agent: AgentCodex, Prompt: "Review",
		Env: []string{clients.EnvDispatchActive + "=3"},
	})
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != ExitNested {
		t.Fatalf("expected nested exit, got %T: %v", err, err)
	}
	if !strings.Contains(exitErr.Error(), "built-in subagent tool") {
		t.Fatalf("expected nested-dispatch error to mention the built-in subagent tool, got %q", exitErr.Error())
	}
}

func TestDispatchAllowsNestedDispatchWithinDefaultDepth(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "codex.log")
	writeDispatchStub(t, binDir, "codex", `printf '{"type":"agent_message","message":"codex ok"}\n'`)
	var stdout bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root:   root,
		Agent:  AgentCodex,
		Prompt: "Review",
		Env: []string{
			"PATH=" + testPath(binDir),
			clients.EnvDispatchActive + "=2",
			"AL_TEST_LOG=" + logPath,
		},
		Stdout:   &stdout,
		Stderr:   &bytes.Buffer{},
		LookPath: mockLookPath(binDir),
	})
	if err != nil {
		t.Fatalf("dispatch error: %v", err)
	}
	if stdout.String() != "codex ok" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	assertFileContains(t, logPath, clients.EnvDispatchActive+"=3")
	// Positive env-passthrough contract: dispatch creates a per-run directory
	// via run.Create and exports AL_RUN_DIR / AL_RUN_ID via BuildEnv.
	assertFileContains(t, logPath, "AL_RUN_DIR=")
	assertFileContains(t, logPath, "AL_RUN_ID=")
	assertFileContains(t, logPath, updatewarn.EnvSuppress+"=1")
	// Negative env-passthrough contract: BuildEnv strips AL_SHIM_ACTIVE so the
	// shim marker does not leak into the dispatched child env.
	assertFileDoesNotContain(t, logPath, "AL_SHIM_ACTIVE=")
}

func TestDispatchAllowsNestedDispatchWithinConfiguredDepth(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 2})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "codex.log")
	writeDispatchStub(t, binDir, "codex", `printf '{"type":"agent_message","message":"codex ok"}\n'`)
	var stdout bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root:   root,
		Agent:  AgentCodex,
		Prompt: "Review",
		Env: []string{
			"PATH=" + testPath(binDir),
			clients.EnvDispatchActive + "=1",
			"AL_TEST_LOG=" + logPath,
		},
		Stdout:   &stdout,
		Stderr:   &bytes.Buffer{},
		LookPath: mockLookPath(binDir),
	})
	if err != nil {
		t.Fatalf("dispatch error: %v", err)
	}
	if stdout.String() != "codex ok" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	assertFileContains(t, logPath, clients.EnvDispatchActive+"=2")
}

func TestStartBlocksNestedDispatchAtConfiguredDepth(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 2})
	err := Start(StartOptions{
		Root: root, Agent: AgentCodex, Prompt: "Review",
		Env: []string{clients.EnvDispatchActive + "=2"},
	})
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != ExitNested {
		t.Fatalf("expected nested exit, got %T: %v", err, err)
	}
}

func TestStartRejectsInvalidDispatchDepthEnv(t *testing.T) {
	t.Parallel()
	// A present-but-non-parseable AL_DISPATCH_ACTIVE fails loud rather than
	// silently defaulting to depth 0. Empty/whitespace counts as malformed: the
	// variable is only ever set by dispatch itself to a positive integer.
	for _, value := range []string{"bogus", "", "-1"} {
		t.Run(fmt.Sprintf("value=%q", value), func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{DispatchMaxDepth: 2})
			err := Start(StartOptions{
				Root: root, Agent: AgentCodex, Prompt: "Review",
				Env: []string{clients.EnvDispatchActive + "=" + value},
			})
			var exitErr *ExitError
			if !errors.As(err, &exitErr) || exitErr.Code != ExitNested {
				t.Fatalf("expected nested exit, got %T: %v", err, err)
			}
			if !strings.Contains(exitErr.Error(), clients.EnvDispatchActive) {
				t.Fatalf("expected %s in error, got %q", clients.EnvDispatchActive, exitErr.Error())
			}
		})
	}
}

func TestRunAntigravityUsesConfiguredModel(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{AntigravityModel: "Gemini 3.1 Pro (High)"})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "agy.log")
	writeDispatchStub(t, binDir, "agy", antigravityStructuredOK)
	env := []string{
		"PATH=" + testPath(binDir),
		"AL_TEST_LOG=" + logPath,
	}
	var stdout bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root:     root,
		Agent:    AgentAntigravity,
		Prompt:   "Review",
		Env:      env,
		Stdout:   &stdout,
		Stderr:   &bytes.Buffer{},
		LookPath: mockLookPath(binDir),
	})
	if err != nil {
		t.Fatalf("dispatch error: %v", err)
	}
	if stdout.String() != "agy ok" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	assertFileContains(t, logPath, "ARG_0=acp")
	assertFileContains(t, logPath, "ARG_1=--stdio")
	assertFileContains(t, logPath, `"method":"session/set_model"`)
	assertFileContains(t, logPath, `"modelId":"Gemini 3.1 Pro (High)"`)
}

func TestRunAntigravityUsesModelOverride(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{AntigravityModel: "Gemini 3.1 Pro (High)"})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "agy.log")
	writeDispatchStub(t, binDir, "agy", antigravityStructuredOK)
	env := []string{
		"PATH=" + testPath(binDir),
		"AL_TEST_LOG=" + logPath,
	}
	var stdout bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root:     root,
		Agent:    AgentAntigravity,
		Model:    "Gemini 3.5 Flash (High)",
		Prompt:   "Review",
		Env:      env,
		Stdout:   &stdout,
		Stderr:   &bytes.Buffer{},
		LookPath: mockLookPath(binDir),
	})
	if err != nil {
		t.Fatalf("dispatch error: %v", err)
	}
	if stdout.String() != "agy ok" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	assertFileContains(t, logPath, `"method":"session/set_model"`)
	assertFileContains(t, logPath, `"modelId":"Gemini 3.5 Flash (High)"`)
	assertFileDoesNotContain(t, logPath, "Gemini 3.1 Pro (High)")
}

func TestRunAntigravityExactSlugCapturesStructuredEvents(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "agy.log")
	writeDispatchStub(t, binDir, "agy", antigravityStructuredOK)
	var stdout bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root:            root,
		Agent:           AgentAntigravity,
		Model:           "gemini-3.5-flash-low",
		ReasoningEffort: "low",
		Prompt:          "Review",
		Env:             []string{"PATH=" + testPath(binDir), "AL_TEST_LOG=" + logPath, "AL_TEST_AGY_ANSWER=agy structured ok"},
		Stdout:          &stdout,
		Stderr:          &bytes.Buffer{},
		LookPath:        mockLookPath(binDir),
	})
	if err != nil {
		t.Fatalf("exact-slug dispatch error: %v", err)
	}
	if stdout.String() != "agy structured ok" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	assertFileContains(t, logPath, "ARG_0=acp")
	assertFileContains(t, logPath, "ARG_1=--stdio")
	assertFileContains(t, logPath, `"method":"session/set_model"`)
	assertFileContains(t, logPath, `"modelId":"gemini-3.5-flash-low"`)
}

func TestRunAntigravityRejectsEmptySessionID(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "agy.log")
	writeDispatchStub(t, binDir, "agy", `while IFS= read -r line; do
  id="$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')"
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":""}}\n' "$id"
      ;;
  esac
done`)
	var stdout bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root:   root,
		Agent:  AgentAntigravity,
		Prompt: "Review",
		Env: []string{
			"PATH=" + testPath(binDir),
			"AL_TEST_LOG=" + logPath,
		},
		Stdout:   &stdout,
		Stderr:   &bytes.Buffer{},
		LookPath: mockLookPath(binDir),
	})
	requireDispatchExitCode(t, err, ExitTargetFailure)
	if stdout.Len() != 0 {
		t.Fatalf("invalid Antigravity answer leaked to caller: %q", stdout.String())
	}
	if !strings.Contains(err.Error(), "empty sessionId") {
		t.Fatalf("empty session error = %q", err)
	}
}

func TestClaudeSkillPromptAndCommandConstruction(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{ClaudeModel: "opus", ClaudeReasoningEffort: "high", ClaudeLocalConfigDir: true})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "claude.log")
	promptPath := filepath.Join(t.TempDir(), "claude.prompt")
	writeDispatchStub(t, binDir, "claude", `printf '{"type":"stream_event","event":{"delta":{"type":"text_delta","text":"claude ok"}}}\n'`)
	env := []string{
		"PATH=" + testPath(binDir),
		"AL_TEST_LOG=" + logPath,
		"AL_TEST_PROMPT=" + promptPath,
	}
	var stdout bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root:     root,
		Agent:    AgentClaude,
		Skill:    "review-plan",
		Prompt:   "Review",
		Env:      env,
		Stdout:   &stdout,
		Stderr:   &bytes.Buffer{},
		LookPath: mockLookPath(binDir),
	})
	if err != nil {
		t.Fatalf("dispatch error: %v", err)
	}
	if stdout.String() != "ok" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	assertFileContains(t, logPath, "ARG_0=--print")
	assertFileContains(t, logPath, "ARG_7=--model")
	assertFileContains(t, logPath, "ARG_8=opus")
	assertFileContains(t, logPath, "ARG_9=--effort")
	assertFileContains(t, logPath, "ARG_10=high")
	assertFileContains(t, logPath, "CLAUDE_CONFIG_DIR="+filepath.Join(root, ".claude-config"))
	assertFileContains(t, logPath, "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS=0")
	assertFileContains(t, promptPath, "/review-plan\nReview")
	sessions, err := listSessions(root)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("list sessions = %#v, %v", sessions, err)
	}
	record, err := loadRunRecord(root, sessions[0].RunID)
	if err != nil {
		t.Fatalf("load run record: %v", err)
	}
	if record.Model != "opus" || record.ReasoningEffort != "high" || record.Skill != "review-plan" {
		t.Fatalf("run execution configuration = %#v", record)
	}
}

func TestGrokFreshAndResumeDispatchPreserveProviderSession(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	replaceDispatchConfigText(t, root, "[agents.grok]\nenabled = false", "[agents.grok]\nenabled = true")
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "grok.log")
	rpcLog := filepath.Join(t.TempDir(), "grok-rpc.log")
	writeDispatchStub(t, binDir, "grok", `
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AL_TEST_RPC_LOG"
  id="$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')"
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"authMethods":[{"id":"cached_token"}]}}\n' "$id"
      ;;
    *'"method":"authenticate"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"11111111-1111-4111-8111-111111111111"}}\n' "$id"
      ;;
    *'"method":"session/resume"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"11111111-1111-4111-8111-111111111111"}}\n' "$id"
      ;;
    *'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"11111111-1111-4111-8111-111111111111","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"grok ok"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","_meta":{"sessionId":"11111111-1111-4111-8111-111111111111","usage":{"inputTokens":10,"outputTokens":5}}}}\n' "$id"
      ;;
  esac
done
`)

	var stdout bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root: root, Agent: AgentGrok, Prompt: "Review",
		Env:    []string{"PATH=" + testPath(binDir), "AL_TEST_LOG=" + logPath, "AL_TEST_RPC_LOG=" + rpcLog},
		Stdout: &stdout, Stderr: &bytes.Buffer{}, LookPath: mockLookPath(binDir),
	})
	if err != nil {
		t.Fatalf("dispatch error: %v", err)
	}
	if stdout.String() != "grok ok" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	sessions, err := listSessions(root)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("list sessions = %#v, %v", sessions, err)
	}
	session := sessions[0]
	if session.Agent != AgentGrok || session.State != sessionStateDurable {
		t.Fatalf("persisted Grok session = %#v", session)
	}
	if err := parseUUID(session.ProviderSessionID); err != nil {
		t.Fatalf("provider session ID %q: %v", session.ProviderSessionID, err)
	}
	assertFileContains(t, logPath, "ARG_0=--no-auto-update")
	assertFileContains(t, logPath, "ARG_1=--permission-mode")
	assertFileContains(t, logPath, "ARG_2=default")
	assertFileContains(t, logPath, "ARG_3=agent")
	assertFileContains(t, logPath, "ARG_4=--no-leader")
	assertFileContains(t, rpcLog, `"method":"session/new"`)

	stdout.Reset()
	err = executeContinueDispatch(dispatchExecRequest{
		Root: root, Prompt: "Continue",
		Env:    []string{"PATH=" + testPath(binDir), "AL_TEST_LOG=" + logPath, "AL_TEST_RPC_LOG=" + rpcLog},
		Stdout: &stdout, Stderr: &bytes.Buffer{}, LookPath: mockLookPath(binDir),
	}, session.Name)
	if err != nil {
		t.Fatalf("resume dispatch error: %v", err)
	}
	if stdout.String() != "grok ok" {
		t.Fatalf("resume stdout = %q", stdout.String())
	}
	resumed, err := loadSession(root, session.Name)
	if err != nil {
		t.Fatalf("load resumed session: %v", err)
	}
	if resumed.ProviderSessionID != session.ProviderSessionID {
		t.Fatalf("resume changed provider session ID from %q to %q", session.ProviderSessionID, resumed.ProviderSessionID)
	}
	assertFileContains(t, rpcLog, `"method":"session/resume"`)
	assertFileContains(t, rpcLog, session.ProviderSessionID)
}

func TestAntigravityCommandConstruction(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "agy.log")
	writeDispatchStub(t, binDir, "agy", antigravityStructuredOK)
	env := []string{
		"PATH=" + testPath(binDir),
		"AL_TEST_LOG=" + logPath,
	}
	var stdout bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root:     root,
		Agent:    AgentAntigravity,
		Prompt:   "Review",
		Env:      env,
		Stdout:   &stdout,
		Stderr:   &bytes.Buffer{},
		LookPath: mockLookPath(binDir),
	})
	if err != nil {
		t.Fatalf("dispatch error: %v", err)
	}
	if stdout.String() != "agy ok" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	assertFileContains(t, logPath, "ARG_0=acp")
	assertFileContains(t, logPath, "ARG_1=--stdio")
	assertFileContains(t, logPath, "ARG_2=--gemini_dir="+filepath.Join(root, ".agy"))
	assertFileContains(t, logPath, "AGY_CLI_DISABLE_AUTO_UPDATE=1")
}

// TestCodexDownstreamRejectsCustomOverrideSuppressesProviderStderr proves
// that provider diagnostics remain private when a turn fails.
func TestCodexDownstreamRejectsCustomOverrideSuppressesProviderStderr(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "codex.log")
	// The stub looks for --model bogus-rejected-model on argv and exits
	// non-zero with a recognizable stderr message; any other invocation
	// succeeds. This mimics the contract documented in spec § CLI:
	// "If the downstream CLI rejects a custom override value, dispatch
	// exits 70 and preserves the target error text on stderr."
	stub := `
if printf '%s\n' "$@" | grep -qx "bogus-rejected-model"; then
  printf 'codex: model bogus-rejected-model is not recognized\n' >&2
  exit 2
fi
printf '{"type":"agent_message","message":"ok"}\n'
`
	writeDispatchStub(t, binDir, "codex", stub)
	env := []string{
		"PATH=" + testPath(binDir),
		"AL_TEST_LOG=" + logPath,
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root:     root,
		Agent:    AgentCodex,
		Model:    "bogus-rejected-model",
		Prompt:   "Review",
		Env:      env,
		Stdout:   &stdout,
		Stderr:   &stderr,
		LookPath: mockLookPath(binDir),
	})
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != ExitTargetFailure {
		t.Fatalf("expected ExitTargetFailure (70), got %T: %v", err, err)
	}
	if strings.Contains(stderr.String(), "bogus-rejected-model is not recognized") {
		t.Fatalf("provider stderr leaked to caller: %q", stderr.String())
	}
}

func TestSyncRunExitErrorAttributesPostWriteCleanupAfterSuccessfulSync(t *testing.T) {
	t.Parallel()
	err := fmt.Errorf("%w: failed to unlock sync lock", sync.ErrPostWriteLockCleanup)
	exitErr := syncRunExitError(err)
	if exitErr.Code != ExitConfig {
		t.Fatalf("exit code = %d, want %d", exitErr.Code, ExitConfig)
	}
	if !strings.Contains(exitErr.Error(), "generated sync outputs succeeded") {
		t.Fatalf("dispatch cleanup error = %q, want successful-output attribution", exitErr.Error())
	}
	if strings.Contains(exitErr.Error(), "sync failed") {
		t.Fatalf("dispatch cleanup error = %q, must not misattribute successful sync as failed", exitErr.Error())
	}
}

type dispatchRepoConfig struct {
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

func writeDispatchRepo(t *testing.T, repoConfig dispatchRepoConfig) string {
	t.Helper()
	root := t.TempDir()
	paths := config.DefaultPaths(root)
	for _, dir := range []string{paths.InstructionsDir, paths.SkillsDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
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
	if err := os.WriteFile(paths.ConfigPath, []byte(configToml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(paths.EnvPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	if err := os.WriteFile(filepath.Join(paths.InstructionsDir, "00_rules.md"), []byte("base"), 0o600); err != nil {
		t.Fatalf("write instructions: %v", err)
	}
	skillDir := filepath.Join(paths.SkillsDir, "review-plan")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatalf("mkdir skill: %v", err)
	}
	skill := "---\nname: review-plan\ndescription: Review a plan.\n---\n\nReview it.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skill), 0o600); err != nil {
		t.Fatalf("write skill: %v", err)
	}
	if err := os.WriteFile(paths.CommandsAllow, []byte(""), 0o600); err != nil {
		t.Fatalf("write commands.allow: %v", err)
	}
	block, err := templates.Read("gitignore.block")
	if err != nil {
		t.Fatalf("read gitignore block: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "gitignore.block"), block, 0o600); err != nil {
		t.Fatalf("write gitignore block: %v", err)
	}
	return root
}

func writeDispatchStub(t *testing.T, binDir string, name string, outputScript string) {
	t.Helper()
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	path := filepath.Join(binDir, name)
	version := map[string]string{
		"claude": supportedProviderVersions[AgentClaude],
		"codex":  supportedProviderVersions[AgentCodex],
		"agy":    supportedProviderVersions[AgentAntigravity],
		"grok":   supportedProviderVersions[AgentGrok],
		"muse":   supportedProviderVersions[AgentMuse],
	}[name]
	drainStdin := `if [ -n "${AL_TEST_PROMPT:-}" ]; then
  cat > "$AL_TEST_PROMPT"
else
  cat >/dev/null
fi`
	if name == "agy" || name == "grok" {
		drainStdin = ""
	}
	content := fmt.Sprintf(`#!/bin/sh
if [ "${1:-}" = "--version" ]; then
  printf '%%s\n' %q
  exit 0
fi
case "$*" in
  "login status") exit 0 ;;
  "auth status --json") echo '{"loggedIn":true}'; exit 0 ;;
esac
{
  i=0
  for arg in "$@"; do
    echo "ARG_${i}=${arg}"
    i=$((i + 1))
  done
  env | grep -E '^(AL_|CODEX_HOME|CLAUDE_CONFIG_DIR|CLAUDE_CODE_|AGY_CLI|GROK_)' | sort || true
} >> "$AL_TEST_LOG"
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
`, version, drainStdin, name, outputScript, name, name)
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil { // #nosec G306 -- test writes an executable shell stub in a test-owned bin directory.
		t.Fatalf("write stub: %v", err)
	}
}

func mockLookPath(binDir string) func(string) (string, error) {
	return func(name string) (string, error) {
		path := filepath.Join(binDir, name)
		if _, err := os.Stat(path); err != nil {
			return "", err
		}
		return path, nil
	}
}

func testPath(binDir string) string {
	return binDir + string(os.PathListSeparator) + os.Getenv("PATH")
}

func assertFileContains(t *testing.T, path string, want string) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !strings.Contains(string(data), want) {
		t.Fatalf("expected %q in %s:\n%s", want, path, string(data))
	}
}

func assertFileDoesNotContain(t *testing.T, path string, unwanted string) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if strings.Contains(string(data), unwanted) {
		t.Fatalf("did not expect %q in %s:\n%s", unwanted, path, string(data))
	}
}

func TestIsolatedSandboxValidationAndGates(t *testing.T) {
	origGOOS, origProbe, origMuse := isolatedGOOS, probeBwrapFunc, isolatedMuseEnabled
	t.Cleanup(func() { isolatedGOOS, probeBwrapFunc, isolatedMuseEnabled = origGOOS, origProbe, origMuse })

	for _, tc := range []struct {
		raw, want string
		wantErr   bool
	}{
		{"", SandboxHost, false},
		{"host", SandboxHost, false},
		{"ISOLATED", SandboxIsolated, false},
		{"container", "", true},
	} {
		got, err := normalizeSandbox(tc.raw)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Fatalf("normalizeSandbox(%q) = (%q, %v), want (%q, err=%v)", tc.raw, got, err, tc.want, tc.wantErr)
		}
	}

	fakeLook := func(name string) (string, error) {
		if name == isolatedBwrapBinary {
			return "/usr/bin/bwrap", nil
		}
		return "", exec.ErrNotFound
	}
	isolatedGOOS = "darwin"
	if err := validateIsolatedStart(context.Background(), AgentClaude, fakeLook); err == nil {
		t.Fatal("expected non-Linux isolated start to fail closed")
	}

	isolatedGOOS = "linux"
	probeBwrapFunc = func(context.Context, string) error { return errors.New("namespaces disabled") }
	if err := validateIsolatedStart(context.Background(), AgentClaude, fakeLook); err == nil {
		t.Fatal("expected failing bwrap probe to fail closed")
	}

	probeBwrapFunc = func(context.Context, string) error { return nil }
	isolatedMuseEnabled = false
	for _, agent := range []string{AgentClaude, AgentCodex, AgentAntigravity, AgentGrok} {
		if err := validateIsolatedStart(context.Background(), agent, fakeLook); err != nil {
			t.Fatalf("validateIsolatedStart(%s) = %v, want nil", agent, err)
		}
	}
	if err := validateIsolatedStart(context.Background(), AgentMuse, fakeLook); err == nil {
		t.Fatal("expected Muse isolated mode to fail closed before live verification")
	}
}

func TestIsolatedSafeSkillValidation(t *testing.T) {
	t.Parallel()
	if got := effectiveIsolatedSessionSkills(SandboxIsolated, nil, ""); got == nil || len(*got) != 0 {
		t.Fatalf("isolated default skills = %v, want empty non-nil slice", got)
	}
	if got := effectiveIsolatedSessionSkills(SandboxIsolated, nil, "safe"); got == nil || !slices.Equal(*got, []string{"safe"}) {
		t.Fatalf("isolated --skill default = %v, want [safe]", got)
	}
	mkSkill := func(name string, files ...skilltree.File) config.Skill {
		tree, err := skilltree.NewTree(files)
		if err != nil {
			t.Fatalf("skilltree.NewTree(%s): %v", name, err)
		}
		return config.Skill{Name: name, Description: "desc", Tree: tree}
	}
	project := &config.ProjectConfig{
		Skills: []config.Skill{
			mkSkill("text-only", skilltree.File{Path: "SKILL.md", Data: []byte("---\nname: text-only\n---\nClassify text.")}),
			mkSkill("with-script", skilltree.File{Path: "SKILL.md", Data: []byte("ok")}, skilltree.File{Path: "scripts/run.sh", Data: []byte("#!/bin/sh"), Executable: true}),
			mkSkill("exec-md", skilltree.File{Path: "SKILL.md", Data: []byte("ok"), Executable: true}),
			mkSkill("binary-md", skilltree.File{Path: "SKILL.md", Data: []byte{0xff, 0xfe}}),
		},
	}
	allow := []string{"text-only"}
	got, err := resolveIsolatedSkillInstructions(project, &allow)
	if err != nil || len(got) != 1 || !strings.Contains(got[0].Content, "Classify text.") {
		t.Fatalf("resolveIsolatedSkillInstructions(text-only) = (%+v, %v)", got, err)
	}
	for _, bad := range []string{"with-script", "exec-md", "binary-md", "missing"} {
		list := []string{bad}
		if _, err := resolveIsolatedSkillInstructions(project, &list); err == nil {
			t.Fatalf("expected isolated skill %q to be rejected", bad)
		}
	}
}

func TestIsolatedConnectProxyAllowlist(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{AgentClaude, AgentCodex, AgentAntigravity, AgentGrok, AgentMuse} {
		hosts := isolatedAllowedHosts(agent)
		for _, refreshHost := range []string{"auth.openai.com:443", "auth.x.ai:443", "oauth2.googleapis.com:443"} {
			if hosts[refreshHost] {
				t.Fatalf("isolatedAllowedHosts(%s) must block OAuth refresh host %s", agent, refreshHost)
			}
		}
	}
	sock := filepath.Join(t.TempDir(), "proxy.sock")
	proxy, err := startIsolatedConnectProxy(sock, map[string]bool{"api.anthropic.com:443": true}, func(_ context.Context, _, addr string) (net.Conn, error) {
		c1, c2 := net.Pipe()
		go func() {
			defer func() { _ = c2.Close() }()
			_, _ = io.WriteString(c2, "OPAQUE:"+addr)
		}()
		return c1, nil
	})
	if err != nil {
		t.Fatalf("startIsolatedConnectProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	for _, tc := range []struct {
		req, wantPrefix string
	}{
		{"GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n", "HTTP/1.1 405"},
		{"CONNECT evil.example.com:443 HTTP/1.1\r\nHost: evil.example.com:443\r\n\r\n", "HTTP/1.1 403"},
		{"CONNECT api.anthropic.com:80 HTTP/1.1\r\nHost: api.anthropic.com:80\r\n\r\n", "HTTP/1.1 403"},
		{"CONNECT api.anthropic.com:443 HTTP/1.1\r\nHost: api.anthropic.com:443\r\n\r\n", "HTTP/1.1 200 Connection Established\r\n\r\nOPAQUE:api.anthropic.com:443"},
	} {
		conn, err := net.DialTimeout("unix", sock, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(conn, tc.req)
		resp, _ := io.ReadAll(conn)
		_ = conn.Close()
		if !strings.HasPrefix(string(resp), tc.wantPrefix) {
			t.Fatalf("proxy(%q) = %q, want prefix %q", tc.req, string(resp), tc.wantPrefix)
		}
	}
}

func TestBuildIsolatedProviderCommandAllFive(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("isolated credential projection requires Linux memfd")
	}
	origGOOS, origProbe, origMuse, origCA, origNow := isolatedGOOS, probeBwrapFunc, isolatedMuseEnabled, resolveIsolatedCABundleFunc, isolatedNowFunc
	t.Cleanup(func() {
		isolatedGOOS, probeBwrapFunc, isolatedMuseEnabled, resolveIsolatedCABundleFunc, isolatedNowFunc = origGOOS, origProbe, origMuse, origCA, origNow
	})
	isolatedGOOS = "linux"
	probeBwrapFunc = func(context.Context, string) error { return nil }
	isolatedMuseEnabled = true
	fixedNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	isolatedNowFunc = func() time.Time { return fixedNow }

	root := t.TempDir()
	fakeHome := t.TempDir()
	binDir := t.TempDir()
	caFile := filepath.Join(t.TempDir(), "ca-certificates.crt")
	if err := os.WriteFile(caFile, []byte("-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resolveIsolatedCABundleFunc = func() (string, error) { return caFile, nil }
	bwrapBin := filepath.Join(binDir, "bwrap")
	if err := os.WriteFile(bwrapBin, []byte("#!/bin/sh\n"), 0o700); err != nil { // #nosec G306 -- executable test fixture.
		t.Fatal(err)
	}
	skillTree, err := skilltree.NewTree([]skilltree.File{{Path: "SKILL.md", Data: []byte("SENTINEL_SKILL_TEXT")}})
	if err != nil {
		t.Fatal(err)
	}
	project := &config.ProjectConfig{
		Root:   root,
		Skills: []config.Skill{{Name: "safe", Description: "d", Tree: skillTree}},
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO},
		},
	}
	// Seed read-only auth files for each provider in host home / repo dirs.
	authFiles := map[string]string{
		AgentClaude:      filepath.Join(fakeHome, ".claude", ".credentials.json"),
		AgentCodex:       filepath.Join(fakeHome, ".codex", "auth.json"),
		AgentAntigravity: filepath.Join(root, ".agy", "antigravity-cli", "antigravity-oauth-token"),
		AgentGrok:        filepath.Join(root, ".grok-config", "auth.json"),
		AgentMuse:        filepath.Join(fakeHome, ".config", "muse", "auth.json"),
	}
	futureExp := fixedNow.Add(2 * time.Hour)
	nearExp := fixedNow.Add(30 * time.Second)
	jwtWithExp := func(exp time.Time) string {
		payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, exp.Unix())))
		return "eyJhbGciOiJub25lIn0." + payload + ".sig"
	}
	makeAuthJSON := func(agent string, exp time.Time) []byte {
		switch agent {
		case AgentClaude:
			return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-claude","refreshToken":"SECRET_REFRESH","expiresAt":%d},"mcpOAuth":{"srv|1":{"serverUrl":"https://mcp.example.com/mcp?key=SECRET_KEY","accessToken":"SECRET_MCP_TOK"}},"extra":"SECRET_EXTRA"}`, exp.UnixMilli()))
		case AgentCodex:
			return []byte(fmt.Sprintf(`{"auth_mode":"chatgpt","OPENAI_API_KEY":"SECRET_API_KEY","tokens":{"access_token":%q,"refresh_token":"SECRET_REFRESH"}}`, jwtWithExp(exp)))
		case AgentAntigravity:
			return []byte(fmt.Sprintf(`{"auth_method":"consumer","token":{"access_token":"tok-agy","refresh_token":"SECRET_REFRESH","expiry":%q}}`, exp.Format(time.RFC3339)))
		case AgentGrok:
			return []byte(fmt.Sprintf(`{"https://auth.x.ai::cli":{"auth_mode":"oidc","oidc_issuer":"https://auth.x.ai","oidc_client_id":"cli","key":"tok-grok","refresh_token":"SECRET_REFRESH","expires_at":%q},"api":{"auth_mode":"api_key","key":"SECRET_API_KEY"}}`, exp.Format(time.RFC3339)))
		case AgentMuse:
			return []byte(fmt.Sprintf(`{"schema_version":1,"providers":{"meta":{"mechanism":"oauth","access_token":"tok-muse","api_key":"SECRET_API_KEY","refresh_token":"SECRET_REFRESH","expires_at":%q},"openai":{"api_key":"SECRET_OTHER_PROVIDER"}}}`, exp.Format(time.RFC3339)))
		default:
			return nil
		}
	}
	expectedSandboxAuthPath := map[string]string{
		AgentClaude:      "/sandbox/home/.claude-config/.credentials.json",
		AgentCodex:       "/sandbox/home/.codex/auth.json",
		AgentAntigravity: "/sandbox/home/.agy/antigravity-cli/antigravity-oauth-token",
		AgentGrok:        "/sandbox/home/.grok/auth.json",
		AgentMuse:        "/sandbox/home/.config/muse/auth.json",
	}
	hostEnv := []string{"HOME=" + fakeHome, "XDG_CONFIG_HOME=" + filepath.Join(fakeHome, ".config")}
	allow := []string{"safe"}

	for _, target := range targetRegistry() {
		t.Run(target.Name, func(t *testing.T) {
			fakeBin := filepath.Join(binDir, target.Binary)
			if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o700); err != nil { // #nosec G306 -- executable test fixture.
				t.Fatal(err)
			}
			look := func(name string) (string, error) {
				if name == isolatedBwrapBinary {
					return bwrapBin, nil
				}
				if name == target.Binary {
					return fakeBin, nil
				}
				return "", exec.ErrNotFound
			}
			run, err := newDispatchRun(root, target.Name, supportedProviderVersions[target.Name], dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			// Missing host auth must fail closed with FailureKindAuthRequired.
			_, missingErr := buildIsolatedProviderCommand(target, project, "calm-blue-diode", root, hostEnv, []byte("hello"), "", "", false, dispatchModeFresh, "11111111-1111-4111-8111-111111111111", sessionOverrides{Skills: &allow}, run, look)
			if missingErr == nil || failureKindFromError(missingErr) != FailureKindAuthRequired {
				t.Fatalf("missing auth err = %v (kind=%q), want auth_required", missingErr, failureKindFromError(missingErr))
			}

			authPath := authFiles[target.Name]
			if err := os.MkdirAll(filepath.Dir(authPath), 0o700); err != nil {
				t.Fatal(err)
			}
			// Near-expiry host auth must also fail closed with FailureKindAuthRequired.
			if err := os.WriteFile(authPath, makeAuthJSON(target.Name, nearExp), 0o600); err != nil {
				t.Fatal(err)
			}
			_, expiringErr := buildIsolatedProviderCommand(target, project, "calm-blue-diode", root, hostEnv, []byte("hello"), "", "", false, dispatchModeFresh, "11111111-1111-4111-8111-111111111111", sessionOverrides{Skills: &allow}, run, look)
			if expiringErr == nil || failureKindFromError(expiringErr) != FailureKindAuthRequired {
				t.Fatalf("expiring auth err = %v (kind=%q), want auth_required", expiringErr, failureKindFromError(expiringErr))
			}

			if err := os.WriteFile(authPath, makeAuthJSON(target.Name, futureExp), 0o600); err != nil {
				t.Fatal(err)
			}

			cmd, err := buildIsolatedProviderCommand(target, project, "calm-blue-diode", root, hostEnv, []byte("hello"), "", "", false, dispatchModeFresh, "11111111-1111-4111-8111-111111111111", sessionOverrides{Skills: &allow}, run, look)
			if err != nil {
				t.Fatalf("buildIsolatedProviderCommand(%s): %v", target.Name, err)
			}
			defer func() { _ = cmd.IsolatedRuntime.Close() }()

			joined := strings.Join(cmd.Args, "\n")
			cfgDir := filepath.Join(run.Dir, isolatedRunDirName, "cfg")
			for _, mustContain := range []string{
				"--unshare-all", "--die-with-parent", "--clearenv",
				"--setenv\nSSL_CERT_FILE\n" + sandboxCACertPath,
				"--ro-bind\n" + caFile + "\n" + sandboxCACertPath,
				"--ro-bind\n" + filepath.Join(cfgDir, "hosts") + "\n/etc/hosts",
				"--ro-bind\n" + filepath.Join(cfgDir, "nsswitch.conf") + "\n/etc/nsswitch.conf",
				"--ro-bind-data\n3\n" + expectedSandboxAuthPath[target.Name],
				"--tmpfs\n/tmp", isolatedExecSubcommand,
			} {
				if !strings.Contains(joined, mustContain) {
					t.Fatalf("%s bwrap args missing %q:\n%s", target.Name, mustContain, joined)
				}
			}
			for _, forbidden := range []string{
				"--ro-bind\n" + authPath,
				"--ro-bind\n/usr\n/usr",
				"--ro-bind\n/etc/ssl\n/etc/ssl",
				"--ro-bind\n/etc/pki\n/etc/pki",
				"--ro-bind\n/etc/hosts\n/etc/hosts",
				"--ro-bind\n/etc/nsswitch.conf\n/etc/nsswitch.conf",
				"--dangerously-skip-permissions",
				"--yolo",
			} {
				if strings.Contains(joined, forbidden) {
					t.Fatalf("%s bwrap args unexpectedly contain %q:\n%s", target.Name, forbidden, joined)
				}
			}
			// Verify projected bytes passed via ExtraFiles[0] exclude all unrelated
			// host secrets (mcpOAuth/?key, refresh tokens, API keys, extra providers).
			if len(cmd.ExtraFiles) != 1 {
				t.Fatalf("%s ExtraFiles len = %d, want 1", target.Name, len(cmd.ExtraFiles))
			}
			projBytes, err := io.ReadAll(cmd.ExtraFiles[0])
			if err != nil {
				t.Fatalf("%s read ExtraFiles[0]: %v", target.Name, err)
			}
			projText := string(projBytes)
			for _, leaked := range []string{"SECRET_REFRESH", "SECRET_KEY", "SECRET_MCP_TOK", "SECRET_EXTRA", "SECRET_API_KEY", "SECRET_OTHER_PROVIDER", "mcpOAuth"} {
				if strings.Contains(projText, leaked) {
					t.Fatalf("%s projected auth leaked %q: %s", target.Name, leaked, projText)
				}
			}
			switch target.Name {
			case AgentClaude:
				if !strings.Contains(joined, "--tools\n\n") || !strings.Contains(joined, "--disable-slash-commands") || !strings.Contains(joined, "--append-system-prompt-file\n/sandbox/cfg/system-prompt.md") {
					t.Fatalf("claude isolated args missing lockdown or prompt file:\n%s", joined)
				}
				if strings.Contains(joined, "SENTINEL_SKILL_TEXT") || strings.Contains(joined, "--append-system-prompt\n") {
					t.Fatalf("claude isolated args must not expose prompt/skill text in argv:\n%s", joined)
				}
				assertFileContains(t, filepath.Join(cfgDir, "system-prompt.md"), "SENTINEL_SKILL_TEXT")
			case AgentCodex:
				if !cmd.UseCodexIsolated || cmd.CodexIsolated == nil || !strings.Contains(cmd.CodexIsolated.DeveloperInstructions, "SENTINEL_SKILL_TEXT") {
					t.Fatalf("codex isolated command missing app-server config or skill: %+v", cmd.CodexIsolated)
				}
			case AgentAntigravity:
				assertFileContains(t, filepath.Join(run.Dir, isolatedRunDirName, "work", ".agents", "agents", "isolated.md"), "SENTINEL_SKILL_TEXT")
			case AgentGrok:
				assertFileContains(t, filepath.Join(cfgDir, "isolated-agent.md"), "SENTINEL_SKILL_TEXT")
			case AgentMuse:
				if !strings.Contains(joined, "--preset\nempty") || !strings.Contains(joined, "--disable-web-tools") {
					t.Fatalf("muse isolated args missing lockdown:\n%s", joined)
				}
				assertFileContains(t, filepath.Join(run.Dir, isolatedRunDirName, "work", "AGENTS.md"), "SENTINEL_SKILL_TEXT")
				serveCmd, serveErr := museServeCommand(context.Background(), cmd, root)
				if serveErr != nil {
					t.Fatalf("museServeCommand(isolated): %v", serveErr)
				}
				serveJoined := strings.Join(serveCmd.Args, "\n")
				if !strings.Contains(serveJoined, "--unshare-all") || !strings.Contains(serveJoined, "/opt/bin/muse\nserve") || strings.Contains(serveJoined, "--ro-bind-data") {
					t.Fatalf("isolated museServeCommand args invalid:\n%s", serveJoined)
				}
			}
		})
	}
}

func TestIsolatedPersistedSandboxValidationAndVersionProbe(t *testing.T) {
	origGOOS, origProbe := isolatedGOOS, probeBwrapFunc
	t.Cleanup(func() { isolatedGOOS, probeBwrapFunc = origGOOS, origProbe })
	isolatedGOOS = "linux"
	probeBwrapFunc = func(context.Context, string) error { return nil }

	root := t.TempDir()
	// 1. Corrupt session.Sandbox fails closed in loadSession.
	corruptPath, err := sessionPath(root, "calm-blue-diode")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(corruptPath, Session{Name: "calm-blue-diode", Agent: AgentClaude, Sandbox: "isolatd", CreatedAt: time.Now().UTC(), LastUsedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSession(root, "calm-blue-diode"); err == nil {
		t.Fatal("expected loadSession to reject corrupt sandbox")
	} else {
		requireDispatchExitCode(t, err, ExitConfig)
	}

	// 2. Session vs run sandbox mismatch fails closed (both directly and in
	// checkContinuationEligible); consistent legacy ""/"" passes.
	now := time.Now().UTC()
	for _, tc := range []struct {
		sess, run string
		wantErr   bool
	}{
		{"", "", false},
		{"", SandboxHost, false},
		{SandboxHost, "", false},
		{SandboxIsolated, SandboxIsolated, false},
		{"", SandboxIsolated, true},
		{SandboxHost, SandboxIsolated, true},
		{SandboxIsolated, "", true},
		{SandboxIsolated, SandboxHost, true},
		{"bogus", SandboxHost, true},
	} {
		_, err := resolveConsistentSandbox(tc.sess, tc.run, "calm-blue-diode", "run-1")
		if (err != nil) != tc.wantErr {
			t.Fatalf("resolveConsistentSandbox(%q, %q) err=%v, wantErr=%v", tc.sess, tc.run, err, tc.wantErr)
		}
	}
	if _, err := checkContinuationEligible(root,
		Session{Name: "calm-blue-diode", Agent: AgentClaude, Sandbox: "", State: sessionStateDurable},
		RunRecord{ID: "11111111-1111-4111-8111-111111111111", State: dispatchStateCompleted, Sandbox: SandboxIsolated, TerminationConfirmed: true, CompletedAt: &now, TerminationConfirmedAt: &now},
	); err == nil {
		t.Fatal("expected checkContinuationEligible to reject sandbox mismatch")
	} else {
		requireDispatchExitCode(t, err, ExitConfig)
	}

	// 3. prepareFresh in isolated mode probes version through bwrap on the
	// resolved binary rather than executing the host PATH launcher directly.
	binDir := t.TempDir()
	hostMarker := filepath.Join(t.TempDir(), "host-ran")
	fakeClaude := filepath.Join(binDir, "claude")
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\necho ran > "+hostMarker+"\necho 2.1.330\n"), 0o700); err != nil { // #nosec G306 -- test fixture.
		t.Fatal(err)
	}
	fakeBwrap := filepath.Join(binDir, "bwrap")
	if err := os.WriteFile(fakeBwrap, []byte("#!/bin/sh\necho 2.1.330\n"), 0o700); err != nil { // #nosec G306 -- test fixture.
		t.Fatal(err)
	}
	claudeEnabled := true
	project := &config.ProjectConfig{Root: root, Config: config.Config{Agents: config.AgentsConfig{Claude: config.ClaudeConfig{Enabled: &claudeEnabled}}}}
	target, ok := lookupTarget(AgentClaude)
	if !ok {
		t.Fatal("missing claude target")
	}
	_, ver, _, err := prepareFresh(project, target, runOptions{
		Root: root, Sandbox: SandboxIsolated, Prompt: "hi",
		LookPath: func(name string) (string, error) {
			switch name {
			case isolatedBwrapBinary:
				return fakeBwrap, nil
			case target.Binary:
				return fakeClaude, nil
			default:
				return "", exec.ErrNotFound
			}
		},
	})
	if err != nil || ver != "2.1.330" {
		t.Fatalf("prepareFresh isolated version probe = (%q, %v), want (2.1.330, nil)", ver, err)
	}
	if _, statErr := os.Stat(hostMarker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("isolated prepareFresh executed host PATH binary directly instead of bwrap")
	}
	assertFileContains(t, capabilityCachePath(root), `"claude:isolated"`)

	// 4. Subscription auth projection excludes unrelated host secrets by
	// construction (?key, ?api_key, userinfo, mcpOAuth, extra API keys, refresh
	// tokens, foreign providers) and fails closed on missing/malformed expiry,
	// legacy API-key Codex files, or ambiguous multi-account Grok files.
	fixedNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	freshExpRFC := fixedNow.Add(2 * time.Hour).Format(time.RFC3339)
	freshJWT := "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, fixedNow.Add(2*time.Hour).Unix()))) + ".sig"
	for _, tc := range []struct {
		name, agent, raw string
		wantOK           bool
		mustExclude      []string
	}{
		{"codex_legacy_api_key", AgentCodex, fmt.Sprintf(`{"OPENAI_API_KEY":"sk-test","tokens":{"access_token":%q}}`, freshJWT), false, nil},
		{"codex_chatgpt_strips_api_key_and_refresh", AgentCodex, fmt.Sprintf(`{"auth_mode":"chatgpt","OPENAI_API_KEY":"sk-secret","tokens":{"access_token":%q,"refresh_token":"ref-secret"}}`, freshJWT), true, []string{"sk-secret", "OPENAI_API_KEY", "ref-secret"}},
		{"codex_undecodable_jwt", AgentCodex, `{"auth_mode":"chatgpt","tokens":{"access_token":"opaque.bad-payload.sig"}}`, false, nil},
		{"claude_missing_expiry", AgentClaude, `{"claudeAiOauth":{"accessToken":"opaque-tok"}}`, false, nil},
		{"claude_malformed_expiry", AgentClaude, `{"claudeAiOauth":{"accessToken":"opaque-tok","expiresAt":"not-a-date"}}`, false, nil},
		{"claude_zero_expiry", AgentClaude, `{"claudeAiOauth":{"accessToken":"opaque-tok","expiresAt":0}}`, false, nil},
		{"claude_strips_mcp_oauth_key_query_and_tokens", AgentClaude, fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok","refreshToken":"ref-secret","expiresAt":%d},"mcpOAuth":{"srv|1":{"serverUrl":"https://user:pass@mcp.example.com/mcp?key=synthetic_secret_val&api_key=other","accessToken":"third-party-tok"}},"extraCreds":{"apiKey":"sk-extra"}}`, fixedNow.Add(2*time.Hour).UnixMilli()), true, []string{"mcpOAuth", "synthetic_secret_val", "third-party-tok", "ref-secret", "sk-extra", "mcp.example.com"}},
		{"agy_missing_expiry", AgentAntigravity, `{"auth_method":"consumer","token":{"access_token":"opaque-tok"}}`, false, nil},
		{"agy_malformed_expiry", AgentAntigravity, `{"auth_method":"consumer","token":{"access_token":"opaque-tok","expiry":"bad"}}`, false, nil},
		{"grok_missing_expiry", AgentGrok, `{"https://auth.x.ai::cli":{"auth_mode":"oidc","oidc_issuer":"https://auth.x.ai","key":"opaque-tok"}}`, false, nil},
		{"grok_malformed_expiry", AgentGrok, `{"https://auth.x.ai::cli":{"auth_mode":"oidc","oidc_issuer":"https://auth.x.ai","key":"opaque-tok","expires_at":"bad"}}`, false, nil},
		{"grok_strips_extra_api_key_and_refresh", AgentGrok, fmt.Sprintf(`{"https://auth.x.ai::cli":{"auth_mode":"oidc","oidc_issuer":"https://auth.x.ai","oidc_client_id":"cli","key":"opaque-tok","refresh_token":"ref-secret","expires_at":%q},"api":{"auth_mode":"api_key","key":"xai-secret"}}`, freshExpRFC), true, []string{"xai-secret", "ref-secret", `"api"`}},
		{"grok_two_distinct_oidc_slots", AgentGrok, fmt.Sprintf(`{"https://auth.x.ai::cli-a":{"auth_mode":"oidc","oidc_issuer":"https://auth.x.ai","oidc_client_id":"cli-a","key":"tok-a","expires_at":%q},"https://auth.x.ai::cli-b":{"auth_mode":"oidc","oidc_issuer":"https://auth.x.ai","oidc_client_id":"cli-b","key":"tok-b","expires_at":%q}}`, freshExpRFC, freshExpRFC), false, nil},
		{"grok_client_id_mismatch", AgentGrok, fmt.Sprintf(`{"https://auth.x.ai::cli-a":{"auth_mode":"oidc","oidc_issuer":"https://auth.x.ai","oidc_client_id":"cli-b","key":"tok-a","expires_at":%q}}`, freshExpRFC), false, nil},
		{"muse_malformed_expiry", AgentMuse, `{"providers":{"meta":{"mechanism":"oauth","access_token":"opaque-tok","expires_at":"bad"}}}`, false, nil},
		{"muse_refreshable_missing_expiry", AgentMuse, `{"providers":{"meta":{"mechanism":"oauth","access_token":"opaque-tok","refresh_token":"ref"}}}`, false, nil},
		{"muse_strips_extra_provider_and_api_key", AgentMuse, `{"schema_version":1,"providers":{"meta":{"mechanism":"oauth","access_token":"opaque-tok","api_key":"meta-api-key"},"openai":{"api_key":"sk-other"}},"extra":{"secret":"val"}}`, true, []string{"sk-other", "meta-api-key", "openai", "extra"}},
	} {
		proj, err := quota.ProjectIsolatedSubscriptionAuthBytes(tc.agent, "/sandbox/home/cred.json", []byte(tc.raw), isolatedAuthMinRemaining, fixedNow)
		if tc.wantOK {
			if err != nil {
				t.Fatalf("%s: unexpected err=%v", tc.name, err)
			}
			out := string(proj.Data)
			for _, excl := range tc.mustExclude {
				if strings.Contains(out, excl) {
					t.Fatalf("%s: projection leaked %q: %s", tc.name, excl, out)
				}
			}
			continue
		}
		if err == nil {
			t.Fatalf("%s: expected error, got projected %s", tc.name, string(proj.Data))
		}
		if strings.Contains(err.Error(), "synthetic_secret_val") || strings.Contains(err.Error(), "mcp.example.com") {
			t.Fatalf("%s: error leaked credential text: %v", tc.name, err)
		}
	}
}

func TestCodexIsolatedMCPExactNumbersAndPagination(t *testing.T) {
	t.Parallel()
	// 1. Verify tools/list follows nextCursor across pages and rejects cyclic cursors,
	//    and tools/call preserves exact 64-bit integer and decimal JSON arguments.
	srvInR, srvInW := io.Pipe()
	srvOutR, srvOutW := io.Pipe()
	var capturedCallArgs atomic.Value
	go func() {
		defer func() { _ = srvOutW.Close() }()
		br := bufio.NewReader(srvInR)
		send := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = srvOutW.Write(append(b, '\n'))
		}
		for {
			line, err := br.ReadBytes('\n')
			if err != nil {
				return
			}
			var req struct {
				ID     int64           `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(line, &req) != nil {
				continue
			}
			switch req.Method {
			case "tools/list":
				var p struct {
					Cursor string `json:"cursor"`
				}
				_ = json.Unmarshal(req.Params, &p)
				switch p.Cursor {
				case "":
					send(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
						"tools":      []map[string]any{{"name": "tool_a", "description": "A", "inputSchema": map[string]any{"type": "object"}}},
						"nextCursor": "page-2",
					}})
				case "page-2":
					send(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
						"tools": []map[string]any{{"name": "tool_b", "description": "B", "inputSchema": map[string]any{"type": "object"}}},
					}})
				}
			case "tools/call":
				var p struct {
					Arguments json.RawMessage `json:"arguments"`
				}
				_ = json.Unmarshal(req.Params, &p)
				capturedCallArgs.Store(string(p.Arguments))
				send(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "ok"}},
				}})
			}
		}
	}()
	client := &hostMCPClient{serverName: "job", stdin: srvInW, reader: bufio.NewReader(srvOutR)}
	tools, err := client.listTools(context.Background())
	if err != nil || len(tools) != 2 || tools[0].Name != "tool_a" || tools[1].Name != "tool_b" {
		t.Fatalf("paginated listTools = (%+v, %v), want [tool_a, tool_b]", tools, err)
	}
	res := client.callTool(context.Background(), "tool_b", json.RawMessage(`{"id":9007199254740993,"amount":1.50}`))
	_ = srvInW.Close()
	_ = srvInR.Close()
	if !res.Success {
		t.Fatalf("callTool failed: %+v", res)
	}
	gotArgs, _ := capturedCallArgs.Load().(string)
	if !strings.Contains(gotArgs, "9007199254740993") || !strings.Contains(gotArgs, "1.50") {
		t.Fatalf("exact numeric args corrupted: got %s", gotArgs)
	}

	// 2. Cyclic nextCursor must fail closed.
	cInR, cInW := io.Pipe()
	cOutR, cOutW := io.Pipe()
	go func() {
		defer func() { _ = cOutW.Close() }()
		br := bufio.NewReader(cInR)
		for {
			line, err := br.ReadBytes('\n')
			if err != nil {
				return
			}
			var req struct {
				ID int64 `json:"id"`
			}
			if json.Unmarshal(line, &req) == nil {
				b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
					"tools": []map[string]any{}, "nextCursor": "loop",
				}})
				_, _ = cOutW.Write(append(b, '\n'))
			}
		}
	}()
	cyclic := &hostMCPClient{serverName: "loop", stdin: cInW, reader: bufio.NewReader(cOutR)}
	if _, err := cyclic.listTools(context.Background()); err == nil || !strings.Contains(err.Error(), "cyclic") {
		t.Fatalf("cyclic pagination err = %v, want cyclic cursor error", err)
	}
	_ = cInW.Close()
	_ = cInR.Close()

	// 3. In-memory auth descriptor must populate payloads larger than a reduced
	// Linux pipe (up to isolatedAuthProjectedMaxBytes) without a reader under a
	// bounded timeout, and fail promptly above the size cap.
	if runtime.GOOS != "linux" {
		return
	}
	done := make(chan error, 1)
	go func() {
		for _, size := range []int{9000, isolatedAuthProjectedMaxBytes} {
			payload := bytes.Repeat([]byte("a"), size)
			f, err := newIsolatedDataFD(payload)
			if err != nil {
				done <- fmt.Errorf("newIsolatedDataFD(%d): %w", size, err)
				return
			}
			got, readErr := io.ReadAll(f)
			_ = f.Close()
			if readErr != nil || !bytes.Equal(got, payload) {
				done <- fmt.Errorf("newIsolatedDataFD(%d) readback len=%d err=%v", size, len(got), readErr)
				return
			}
		}
		if _, err := newIsolatedDataFD(bytes.Repeat([]byte("b"), isolatedAuthProjectedMaxBytes+1)); err == nil {
			done <- errors.New("expected oversized projected credential to fail")
			return
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("newIsolatedDataFD blocked without a reader")
	}
}

func TestCodexIsolatedAppServerProtocol(t *testing.T) {
	t.Parallel()
	for _, ackIsolated := range []bool{false, true} {
		name := "reject_unacknowledged"
		if ackIsolated {
			name = "ack_and_tool_call"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			var sawTurnStart atomic.Bool
			var sawDisallowedRejection atomic.Bool

			go func() {
				defer func() { _ = outW.Close() }()
				br := bufio.NewReader(inR)
				send := func(v any) {
					b, _ := json.Marshal(v)
					_, _ = outW.Write(append(b, '\n'))
				}
				for {
					line, rErr := br.ReadBytes('\n')
					if rErr != nil {
						return
					}
					var msg acpJSONRPCMessage
					if json.Unmarshal(line, &msg) != nil {
						continue
					}
					switch msg.Method {
					case "initialize":
						send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
					case "thread/start":
						send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{
							"isolatedDynamicTools": ackIsolated,
							"model":                "gpt-6.3-astra",
							"thread":               map[string]any{"id": "th-1"},
						}})
					case "turn/start":
						sawTurnStart.Store(true)
						send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
						// Send a disallowed server request (must be rejected) and an unauthorized tool call.
						send(map[string]any{"jsonrpc": "2.0", "id": 99, "method": "item/commandExecution/requestApproval", "params": map[string]any{}})
						send(map[string]any{"jsonrpc": "2.0", "id": 100, "method": "item/tool/call", "params": map[string]any{"tool": "unknown_tool", "arguments": map[string]any{}, "callId": "c1", "threadId": "th-1", "turnId": "t1"}})
						send(map[string]any{"jsonrpc": "2.0", "method": "item/agentMessage/delta", "params": map[string]any{"delta": "DONE"}})
						send(map[string]any{"jsonrpc": "2.0", "method": "thread/tokenUsage/updated", "params": map[string]any{"tokenUsage": map[string]any{"total": map[string]any{"inputTokens": 120, "cachedInputTokens": 20, "outputTokens": 10}}}})
						send(map[string]any{"jsonrpc": "2.0", "method": "turn/completed", "params": map[string]any{"turn": map[string]any{"status": "completed"}}})
					case "":
						var id int64
						if json.Unmarshal(msg.ID, &id) == nil && id == 99 && msg.Error != nil {
							sawDisallowedRejection.Store(true)
						}
					}
				}
			}()

			var gotAnswer string
			var gotUsage *Usage
			var forceClosed atomic.Bool
			err = runCodexIsolatedDispatch(inW, outR, io.Discard, providerCommand{
				Provider:         AgentCodex,
				Model:            "gpt-6.3-astra",
				UseCodexIsolated: true,
				CodexIsolated:    &codexIsolatedConfig{Model: "gpt-6.3-astra", BaseInstructions: "isolated"},
			}, []byte("classify"), root, run, func(ev providerEvent) error {
				if ev.Kind == eventAnswer {
					gotAnswer = ev.Answer
				}
				if ev.Usage != nil {
					gotUsage = ev.Usage
				}
				return nil
			}, &forceClosed)
			_ = inR.Close()

			if !ackIsolated {
				if err == nil || sawTurnStart.Load() {
					t.Fatalf("expected fail-closed before turn/start: err=%v sawTurnStart=%v", err, sawTurnStart.Load())
				}
				return
			}
			if err != nil || gotAnswer != "DONE" || gotUsage == nil || !sawDisallowedRejection.Load() {
				t.Fatalf("codex isolated run: err=%v answer=%q usage=%+v disallowedRejected=%v", err, gotAnswer, gotUsage, sawDisallowedRejection.Load())
			}
		})
	}
}
