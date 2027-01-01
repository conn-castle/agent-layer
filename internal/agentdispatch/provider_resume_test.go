package agentdispatch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFreshCodexThenResumeUsesOnlyDurableMapping(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "codex.log")
	writeDispatchStub(t, binDir, "codex", `answer 'first answer'`)
	env := []string{"PATH=" + testPath(binDir), "AL_TEST_LOG=" + logPath, "CODEX_API_KEY= inherited-key "}

	var freshOut bytes.Buffer
	var freshErr bytes.Buffer
	if err := executeFreshDispatch(dispatchExecRequest{
		Root:     root,
		Agent:    AgentCodex,
		Prompt:   "first",
		Env:      env,
		Stdout:   &freshOut,
		Stderr:   &freshErr,
		LookPath: mockLookPath(binDir),
	}); err != nil {
		t.Fatalf("fresh dispatch: %v", err)
	}
	if freshOut.String() != "first answer" {
		t.Fatalf("fresh stdout = %q", freshOut.String())
	}
	name := identityName(t, freshErr.String())
	session := mustLoadSession(t, root, name)
	if session.Agent != AgentCodex || session.ProviderSessionID != "11111111-1111-4111-8111-111111111111" || session.State != "durable" {
		t.Fatalf("unexpected fresh mapping: %#v", session)
	}

	var resumeOut bytes.Buffer
	var resumeErr bytes.Buffer
	workDir := filepath.Join(root, "sub")
	mustNoErr(t, os.Mkdir(workDir, 0o700))
	if err := executeContinueDispatch(dispatchExecRequest{
		Root:     root,
		WorkDir:  workDir,
		Prompt:   "revision",
		Env:      env,
		Stdout:   &resumeOut,
		Stderr:   &resumeErr,
		LookPath: mockLookPath(binDir),
	}, name); err != nil {
		t.Fatalf("continue dispatch: %v", err)
	}
	if resumeOut.String() != "first answer" {
		t.Fatalf("resume stdout = %q", resumeOut.String())
	}
	if !strings.Contains(resumeErr.String(), "["+name+"] codex · resumed · durable") {
		t.Fatalf("resume identity = %q", resumeErr.String())
	}
	assertFileContains(t, logPath, `cli_auth_credentials_store="ephemeral"`)
	assertFileContains(t, logPath, `"method":"account/login/start","params":{"apiKey":"inherited-key","type":"apiKey"}`)
	assertFileContains(t, logPath, `"method":"turn/start","params":{"approvalPolicy":"never",`)
	// Sending cwd here would make Codex save the project as trusted.
	assertFileContains(t, logPath, `"method":"thread/start","params":{"sandbox":"workspace-write"}`)
	assertFileContains(t, logPath, `"method":"thread/resume","params":{"cwd":"`+workDir+`","excludeTurns":true,"sandbox":"workspace-write","threadId":"11111111-1111-4111-8111-111111111111"}`)

	resumed := mustLoadSession(t, root, name)
	if resumed.ProviderSessionID != "11111111-1111-4111-8111-111111111111" || resumed.State != "durable" {
		t.Fatalf("resumed mapping = %#v", resumed)
	}

	// Codex's automatic reviewer needs approval requests to stay enabled.
	require.False(t, fileContains(logPath, `"method":"turn/start","params":{"input"`))
	mustNoErr(t, executeContinueDispatch(dispatchExecRequest{
		Root: root, Prompt: "reviewed", Env: append(env, "AL_TEST_REVIEWER=auto_review"), LookPath: mockLookPath(binDir),
	}, name))
	assertFileContains(t, logPath, `"method":"turn/start","params":{"input"`)

	// Permissions pinned after the first turn replace the saved ones.
	replaceDispatchConfigText(t, root, "\n[agents.vscode]", `
[agents.codex.agent_specific]
approval_policy = "on-request"
approvals_reviewer = "user"
sandbox_mode = "read-only"

[agents.vscode]`)
	mustNoErr(t, executeContinueDispatch(dispatchExecRequest{Root: root, Prompt: "pinned", Env: env, LookPath: mockLookPath(binDir)}, name))
	assertFileContains(t, logPath, `"method":"thread/resume","params":{"config":{"approval_policy":"on-request","approvals_reviewer":"user","sandbox_mode":"read-only"},`)
}

func TestClaudeResumeKeepsFreshTargetAfterConfigurationChanges(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{ClaudeModel: "configured-model", ClaudeReasoningEffort: "medium"})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "claude.log")
	writeDispatchStub(t, binDir, "claude", "")
	env := []string{"PATH=" + testPath(binDir), "AL_TEST_LOG=" + logPath}

	var stderr bytes.Buffer
	if err := executeFreshDispatch(dispatchExecRequest{
		Root:            root,
		Agent:           AgentClaude,
		Model:           "fable",
		ReasoningEffort: "medium",
		Prompt:          "fresh",
		Env:             env,
		Stderr:          &stderr,
		LookPath:        mockLookPath(binDir),
	}); err != nil {
		t.Fatalf("fresh Claude dispatch: %v", err)
	}
	name := identityName(t, stderr.String())
	session := mustLoadSession(t, root, name)
	if session.Model != "fable" || session.ReasoningEffort != "medium" {
		t.Fatalf("fresh target metadata = %#v", session)
	}

	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	configData, err := os.ReadFile(configPath) // #nosec G304 -- path is inside the test-owned temporary repository.
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	changedConfig := strings.ReplaceAll(string(configData), `model = "configured-model"`, `model = "opus"`)
	changedConfig = strings.ReplaceAll(changedConfig, `reasoning_effort = "medium"`, `reasoning_effort = "high"`)
	if changedConfig == string(configData) {
		t.Fatal("test config rewrite made no changes")
	}
	if err := os.WriteFile(configPath, []byte(changedConfig), 0o600); err != nil { // #nosec G703 -- path is inside the test-owned temporary repository.
		t.Fatalf("change config: %v", err)
	}
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatalf("reset provider log: %v", err)
	}

	if err := executeContinueDispatch(dispatchExecRequest{
		Root:     root,
		Prompt:   "resume",
		Env:      env,
		LookPath: mockLookPath(binDir),
	}, name); err != nil {
		t.Fatalf("continue Claude dispatch: %v", err)
	}
	assertFileContains(t, logPath, "ARG_7=--model")
	assertFileContains(t, logPath, "ARG_8=fable")
	assertFileContains(t, logPath, "ARG_9=--effort")
	assertFileContains(t, logPath, "ARG_10=medium")
	assertFileDoesNotContain(t, logPath, "opus")
	assertFileDoesNotContain(t, logPath, "high")
}

func TestClaudeResumeKeepsProviderDefaultsAfterConfigurationChanges(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "claude.log")
	writeDispatchStub(t, binDir, "claude", "")
	env := []string{"PATH=" + testPath(binDir), "AL_TEST_LOG=" + logPath}

	var stderr bytes.Buffer
	if err := executeFreshDispatch(dispatchExecRequest{
		Root:     root,
		Agent:    AgentClaude,
		Prompt:   "fresh",
		Env:      env,
		Stderr:   &stderr,
		LookPath: mockLookPath(binDir),
	}); err != nil {
		t.Fatalf("fresh Claude dispatch: %v", err)
	}
	name := identityName(t, stderr.String())
	session := mustLoadSession(t, root, name)
	if !session.TargetPinned || session.Model != "" || session.ReasoningEffort != "" {
		t.Fatalf("fresh default target metadata = %#v", session)
	}

	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	configData, err := os.ReadFile(configPath) // #nosec G304 -- path is inside the test-owned temporary repository.
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	changedConfig := strings.ReplaceAll(string(configData), `model = ""`, `model = "opus"`)
	changedConfig = strings.ReplaceAll(changedConfig, `reasoning_effort = ""`, `reasoning_effort = "high"`)
	if changedConfig == string(configData) {
		t.Fatal("test config rewrite made no changes")
	}
	if err := os.WriteFile(configPath, []byte(changedConfig), 0o600); err != nil { // #nosec G703 -- path is inside the test-owned temporary repository.
		t.Fatalf("change config: %v", err)
	}
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatalf("reset provider log: %v", err)
	}

	if err := executeContinueDispatch(dispatchExecRequest{
		Root:     root,
		Prompt:   "resume",
		Env:      env,
		LookPath: mockLookPath(binDir),
	}, name); err != nil {
		t.Fatalf("continue Claude dispatch: %v", err)
	}
	assertFileDoesNotContain(t, logPath, "--model")
	assertFileDoesNotContain(t, logPath, "--effort")
	assertFileDoesNotContain(t, logPath, "opus")
	assertFileDoesNotContain(t, logPath, "high")
}

func identityName(t *testing.T, stderr string) string {
	t.Helper()
	trimmed := strings.TrimSpace(stderr)
	if !strings.HasPrefix(trimmed, "[") {
		t.Fatalf("missing identity line: %q", stderr)
	}
	end := strings.Index(trimmed, "]")
	if end <= 1 {
		t.Fatalf("invalid identity line: %q", stderr)
	}
	return trimmed[1:end]
}

func TestAntigravityPlainOutputIsRejected(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	path := filepath.Join(binDir, "agy")
	stub := fmt.Sprintf(`#!/bin/sh
if [ "${1:-}" = "--version" ]; then
  printf '%s\n'
  exit 0
fi
printf 'answer without a provider id'
`, supportedProviderVersions[AgentAntigravity])
	writeExecutable(t, path, stub)
	var stdout bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root:     root,
		Agent:    AgentAntigravity,
		Prompt:   "fresh",
		Env:      []string{"PATH=" + testPath(binDir)},
		Stdout:   &stdout,
		Stderr:   &bytes.Buffer{},
		LookPath: mockLookPath(binDir),
	})
	requireDispatchExitCode(t, err, ExitTargetFailure)
	if stdout.Len() != 0 {
		t.Fatalf("plain provider output leaked to caller: %q", stdout.String())
	}
}

func TestAntigravityResumePlainOutputFailsAndRetainsDurableMapping(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, err := newDispatchRun(root, AgentAntigravity, supportedProviderVersions[AgentAntigravity], dispatchModeFresh)
	if err != nil {
		t.Fatalf("new run: %v", err)
	}
	session, err := reserveSession(root, run, testDispatchSessionRetention)
	if err != nil {
		t.Fatalf("reserve session: %v", err)
	}
	session.ProviderSessionID = runtimeSessionID
	session.State = "durable"
	session.ActiveRunID = ""
	session.ActiveClaimKnown = false
	completed := time.Now().UTC()
	run.Record.State = dispatchStateCompleted
	run.Record.RecoveryState = recoveryResumeRequired
	run.Record.CompletedAt = &completed
	mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
	mustNoErr(t, persistSession(root, session))

	binDir := t.TempDir()
	path := filepath.Join(binDir, "agy")
	stub := fmt.Sprintf(`#!/bin/sh
if [ "${1:-}" = "--version" ]; then
  printf '%s\n'
  exit 0
fi
printf 'resumed answer without a provider id'
`, supportedProviderVersions[AgentAntigravity])
	writeExecutable(t, path, stub)
	if err := executeContinueDispatch(dispatchExecRequest{
		Root:     root,
		Prompt:   "resume",
		Env:      []string{"PATH=" + testPath(binDir)},
		LookPath: mockLookPath(binDir),
	}, session.Name); err == nil {
		t.Fatal("continue Antigravity dispatch accepted plain provider output")
	}
	retained := mustLoadSession(t, root, session.Name)
	if retained.ProviderSessionID != runtimeSessionID || retained.State != "durable" {
		t.Fatalf("retained session = %#v", retained)
	}
	if err := executeContinueDispatch(dispatchExecRequest{
		Root:     root,
		Prompt:   "resume again",
		Env:      []string{"PATH=" + testPath(binDir)},
		LookPath: mockLookPath(binDir),
	}, session.Name); err == nil {
		t.Fatal("second continue Antigravity dispatch accepted plain provider output")
	}
}

func TestAntigravityStructuredResumeReturnsPlainAnswerAndRetainsDurableMapping(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "agy.log")
	writeDispatchStub(t, binDir, "agy", antigravityStructuredOK)
	env := []string{"PATH=" + testPath(binDir), "AL_TEST_LOG=" + logPath}

	var freshErr bytes.Buffer
	if err := executeFreshDispatch(dispatchExecRequest{
		Root:     root,
		Agent:    AgentAntigravity,
		Prompt:   "fresh",
		Env:      env,
		Stderr:   &freshErr,
		LookPath: mockLookPath(binDir),
	}); err != nil {
		t.Fatalf("fresh Antigravity dispatch: %v", err)
	}
	name := identityName(t, freshErr.String())
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatalf("reset provider log: %v", err)
	}

	var resumeOut bytes.Buffer
	if err := executeContinueDispatch(dispatchExecRequest{
		Root:     root,
		Prompt:   "resume",
		Env:      env,
		Stdout:   &resumeOut,
		Stderr:   &bytes.Buffer{},
		LookPath: mockLookPath(binDir),
	}, name); err != nil {
		t.Fatalf("continue Antigravity dispatch: %v", err)
	}
	if resumeOut.String() != "agy ok" {
		t.Fatalf("resume stdout = %q", resumeOut.String())
	}
	assertFileContains(t, logPath, "ARG_0=acp")
	assertFileContains(t, logPath, "ARG_1=--stdio")
	assertFileHasACPSessionResume(t, logPath, "22222222-2222-4222-8222-222222222222")

	retained := mustLoadSession(t, root, name)
	if retained.ProviderSessionID != "22222222-2222-4222-8222-222222222222" || retained.State != "durable" {
		t.Fatalf("retained session = %#v", retained)
	}
}

func assertFileHasACPSessionResume(t *testing.T, path string, wantSessionID string) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test-owned provider log path.
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimPrefix(strings.TrimSpace(line), "ACP=")
		if !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var req struct {
			Method string `json:"method"`
			Params struct {
				SessionID string `json:"sessionId"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(trimmed), &req) == nil && req.Method == acpMethodSessionResume && req.Params.SessionID == wantSessionID {
			return
		}
	}
	t.Fatalf("%s missing JSON-RPC session/resume request with params.sessionId=%q:\n%s", path, wantSessionID, string(data))
}

func TestSupportedVersionFixturesReduceOnlyRequiredEvents(t *testing.T) {
	t.Parallel()
	claudeData, err := os.ReadFile(filepath.Join("testdata", "claude", "v0.13-2.1.207.jsonl"))
	if err != nil {
		t.Fatalf("read Claude fixture: %v", err)
	}
	var claudeRaw bytes.Buffer
	var claudeEvents []providerEvent
	if err := readStructuredEventsWithLineage(bytes.NewReader(claudeData), &claudeRaw, AgentClaude, "11111111-1111-4111-8111-111111111111", false, func(event providerEvent) error {
		claudeEvents = append(claudeEvents, event)
		return nil
	}, nil); err != nil {
		t.Fatalf("reduce Claude fixture: %v", err)
	}
	if len(claudeEvents) != 4 || claudeEvents[0].Kind != eventProgress || claudeEvents[1].Kind != eventSession || claudeEvents[2].Answer != "Claude final answer." || claudeEvents[3].Kind != eventComplete {
		t.Fatalf("Claude events = %#v", claudeEvents)
	}
}
