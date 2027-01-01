package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/dispatchtest"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/internal/sessionruntime"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/sessionmcp"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/pricing"
)

// newMCPTestSession serves the Agent Dispatch tools over the SDK's in-memory
// transports so tool behavior is exercised through real MCP round trips rather
// than by calling handlers directly.
func newMCPTestSession(t *testing.T, tools *dispatchToolServer) *mcp.ClientSession {
	t.Helper()
	return newMCPTestSessionWithClient(t, tools, mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil))
}

func newMCPTestTools(t *testing.T, root string, env ...string) *dispatchToolServer {
	t.Helper()
	tools, err := newDispatchToolServer(Options{Root: root, Version: "dev", Env: env})
	require.NoError(t, err)
	tools.waitTimeout = 200 * time.Millisecond
	return tools
}

// newMCPTestSessionWithClient serves the tools to a caller-supplied client so a
// test can observe client-side notifications.
func newMCPTestSessionWithClient(t *testing.T, tools *dispatchToolServer, client *mcp.Client) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: mcpServerName, Version: "test"}, nil)
	if err := tools.register(server); err != nil {
		t.Fatalf("register tools: %v", err)
	}
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatalf("connect server: %v", err)
	}
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("connect client: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callMCPTool(t *testing.T, session *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	return result
}

func decodeToolResult(t *testing.T, result *mcp.CallToolResult) agentdispatch.Result {
	t.Helper()
	if result.IsError {
		t.Fatalf("tool reported an error: %s", toolResultText(result))
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var decoded agentdispatch.Result
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("decode structured content: %v", err)
	}
	return decoded
}

func toolResultText(result *mcp.CallToolResult) string {
	var parts []string
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// TestMCPToolsDeclareTheCanonicalDispatchSurface proves every enabled caller
// receives exactly the nine Agent Dispatch tools, and that operations which
// can modify the repository or terminate provider work are advertised as
// destructive while discovery, waiting, inspect, and output remain read-only.
func TestMCPToolsDeclareTheCanonicalDispatchSurface(t *testing.T) {
	session := newMCPTestSession(t, newMCPTestTools(t, dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})))
	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	byName := make(map[string]*mcp.Tool, len(listed.Tools))
	for _, tool := range listed.Tools {
		byName[tool.Name] = tool
	}
	for _, name := range []string{ToolOptions, ToolStart, ToolWait, ToolContinue, ToolFork, ToolSteer, ToolCancel, ToolInspect, ToolOutput} {
		if _, ok := byName[name]; !ok {
			t.Fatalf("tool %q is missing from %v", name, byName)
		}
	}
	if len(byName) != 9 {
		t.Fatalf("expected exactly nine dispatch tools, got %d", len(byName))
	}
	for _, name := range []string{ToolStart, ToolContinue, ToolFork, ToolSteer, ToolCancel} {
		annotations := byName[name].Annotations
		if annotations == nil || annotations.ReadOnlyHint ||
			annotations.DestructiveHint == nil || !*annotations.DestructiveHint {
			t.Fatalf("%s annotations = %#v, want destructive and not read-only", name, annotations)
		}
	}
	for _, name := range []string{ToolOptions, ToolWait, ToolInspect, ToolOutput} {
		annotations := byName[name].Annotations
		if annotations == nil || !annotations.ReadOnlyHint {
			t.Fatalf("%s annotations = %#v, want read-only", name, annotations)
		}
	}
}

func requireToolError(t *testing.T, call *mcp.CallToolResult, code int) {
	t.Helper()
	require.True(t, call.IsError, toolResultText(call))
	require.Equal(t, map[string]any{"exit_code": float64(code)}, call.StructuredContent)
}

// TestMCPToolDescriptionsComeFromTheEditableCatalog proves the dedicated TOML
// file drives tool copy and input help exposed to clients.
func TestMCPToolDescriptionsComeFromTheEditableCatalog(t *testing.T) {
	const waitMinutes = 7
	catalog, err := loadMCPToolDescriptions()
	if err != nil {
		t.Fatal(err)
	}
	tools := newMCPTestTools(t, dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{}))
	tools.waitTimeout = waitMinutes * time.Minute
	session := newMCPTestSession(t, tools)
	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	for _, tool := range listed.Tools {
		description, ok := catalog.Tools[tool.Name]
		if !ok {
			t.Fatalf("runtime tool %q is absent from the description catalog", tool.Name)
		}
		wantToolDescription := renderMCPToolDescription(description.Description, waitMinutes)
		if tool.Description != wantToolDescription {
			t.Fatalf("tool %q description = %q, want %q", tool.Name, tool.Description, wantToolDescription)
		}
		schemaJSON, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("marshal %q schema: %v", tool.Name, err)
		}
		var schema struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(schemaJSON, &schema); err != nil {
			t.Fatalf("decode %q schema: %v", tool.Name, err)
		}
		for parameter, wantParameterDescription := range description.Parameters {
			property, ok := schema.Properties[parameter]
			if !ok {
				t.Fatalf("tool %q schema lacks parameter %q", tool.Name, parameter)
			}
			if property.Description != wantParameterDescription {
				t.Fatalf("tool %q parameter %q description = %q, want %q",
					tool.Name, parameter, property.Description, wantParameterDescription)
			}
		}
		if tool.OutputSchema != nil {
			t.Fatalf("tool %q publishes an optional output schema in always-loaded context", tool.Name)
		}
	}
}

// TestMCPToolSchemaFootprintStaysSmall guards the cost this interface trades
// against. These schemas sit in the always-present context of every
// enabled caller, on every turn, whether or not dispatch is used. Replacing
// polling turns with a permanently larger prompt would be a bad trade, so the
// budget is asserted rather than assumed. The ceiling leaves room for concise
// wording changes but not a verbose schema.
func TestMCPToolSchemaFootprintStaysSmall(t *testing.T) {
	const maxSchemaBytes = 5800
	session := newMCPTestSession(t, newMCPTestTools(t, dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})))
	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	encoded, err := json.Marshal(listed.Tools)
	if err != nil {
		t.Fatalf("marshal tool schemas: %v", err)
	}
	if len(encoded) > maxSchemaBytes {
		t.Fatalf("dispatch tool schemas are %d bytes, over the %d byte always-present context budget",
			len(encoded), maxSchemaBytes)
	}
}

// TestMCPOptionsReportsDiscovery proves dispatch_options answers from the same
// live discovery the CLI uses rather than a second static catalog.
func TestMCPOptionsReportsDiscovery(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	binDir := t.TempDir()
	dispatchtest.WriteExecutable(t, filepath.Join(binDir, "agy"), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 1.5.1; fi\nif [ \"$2\" = models ]; then printf 'live\\tLive Model\\n'; fi\n")
	t.Setenv("PATH", testPath(binDir))
	session := newMCPTestSession(t, newMCPTestTools(t, root))
	result := callMCPTool(t, session, ToolOptions, map[string]any{})
	if result.IsError {
		t.Fatalf("dispatch_options failed: %s", toolResultText(result))
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var response agentdispatch.OptionsResponse
	if err := json.Unmarshal(data, &response); err != nil {
		t.Fatal(err)
	}
	require.Equal(t, "all", response.ApprovalsMode)
	// CLI-only capabilities are absent.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || len(fields) != 3 || fields["approvals_mode"] == nil || fields["agents"] == nil || fields["server"] == nil {
		t.Fatalf("expected only approvals_mode, agents, and server in dispatch_options: %s", data)
	}
	if response.Server == nil || response.Server.Version == "" || len(response.Server.SHA256) != 64 {
		t.Fatalf("MCP options omitted running code identity: %+v", response.Server)
	}
	if response.Server.Development != nil || response.Server.Snapshot {
		t.Fatalf("in-place non-dev server reported dev/snapshot identity: %+v", response.Server)
	}
	expected, err := agentdispatch.BuildOptions(agentdispatch.OptionsRequest{Root: root})
	if err != nil {
		t.Fatalf("build reference options: %v", err)
	}
	if expected.Server != nil {
		t.Fatalf("CLI options unexpectedly include long-lived server metadata: %+v", expected.Server)
	}
	agents, err := json.Marshal(expected.Agents)
	require.NoError(t, err)
	require.JSONEq(t, string(agents), string(fields["agents"]))
	for _, agent := range response.Agents {
		require.True(t, agent.SessionSkills.Supported, agent.Agent)
		if agent.Available != (agent.Agent == agentdispatch.AgentAntigravity) {
			t.Fatalf("%s availability = %v; want only the stub agy available", agent.Agent, agent.Available)
		}
		if agent.Available && !slices.Equal(agent.Model.Suggestions, []string{"live"}) {
			t.Fatalf("agy model suggestions = %v, want live discovery from the stub", agent.Model.Suggestions)
		}
	}
}

func checkWaitParity(t *testing.T, root, handle, condition string, exit int) agentdispatch.Result {
	t.Helper()
	var out bytes.Buffer
	err := agentdispatch.Wait(agentdispatch.WaitRequest{Root: root, Handle: handle, Condition: condition, Stdout: &out, Timeout: 50 * time.Millisecond})
	if exit == 0 {
		require.NoError(t, err)
	} else {
		require.Equal(t, exit, dispatchcontract.ExitCode(err))
	}
	session := newMCPTestSession(t, newMCPTestTools(t, root))
	call := callMCPTool(t, session, ToolWait, waitInput{Handle: handle, Condition: condition})
	got := decodeToolResult(t, call)
	var expected agentdispatch.Result
	require.NoError(t, json.Unmarshal(out.Bytes(), &expected))
	require.Equal(t, expected, got)
	return got
}

// TestMCPWaitReportsRunningWithoutTouchingTheDispatch proves the bounded MCP
// wait behaves like the CLI wait: expiry is reported as `running` and the
// provider invocation is left exactly as it was.
func TestMCPWaitReportsRunningWithoutTouchingTheDispatch(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	run := newRunningMCPTestRun(t, root)
	result := checkWaitParity(t, root, run.Name, "", 0)
	require.Equal(t, new(false), result.ConditionMet)
	require.False(t, result.TerminationConfirmed)
	if result.Handle != run.Name || result.State != dispatchcontract.StateRunning {
		t.Fatalf("dispatch_wait result = %#v, want running handle %q", result, run.Name)
	}
	current := loadRun(t, root, run.ID)
	if current.State != dispatchcontract.StateRunning {
		t.Fatalf("invocation state = %q, want running", current.State)
	}
}

func TestMCPWaitReportsTerminalFailureAsData(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	now := time.Now().UTC()
	run := reserve(t, root)
	run.State, run.CompletedAt = dispatchcontract.StateFailed, &now
	run.TerminalReason, run.TerminalExitCode = "authentication failed", agentdispatch.ExitUnavailable
	require.NoError(t, writeRunRecord(root, run))
	failed := checkWaitParity(t, root, run.Name, "", agentdispatch.ExitUnavailable)
	require.Equal(t, dispatchcontract.StateFailed, failed.State)
	require.Equal(t, "authentication failed", failed.Error)
	require.Equal(t, new(true), failed.ConditionMet)
	require.True(t, failed.TerminationConfirmed)
	require.Equal(t, failed, checkWaitParity(t, root, run.Name, "termination_confirmed", 0))

	run = reserve(t, root)
	run.State, run.CompletedAt = dispatchcontract.StateInterrupted, &now
	require.NoError(t, writeRunRecord(root, run))
	interrupted := checkWaitParity(t, root, run.Name, "", agentdispatch.ExitTargetFailure)
	require.Equal(t, dispatchcontract.StateFailed, interrupted.State)
	require.Equal(t, "dispatch invocation failed without a recorded reason", interrupted.Error)
	require.Equal(t, new(true), interrupted.ConditionMet)
	require.True(t, interrupted.TerminationConfirmed)
}

func TestMCPWaitTerminationTimeoutKeepsFailure(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	run := newRunningMCPTestRun(t, root)
	now := time.Now().UTC()
	run.State, run.CompletedAt, run.TerminalReason = dispatchcontract.StateFailed, &now, "still stopping"
	run.PID, run.ProcessGroupID = os.Getpid(), os.Getpid()
	run.ProcessStartIdentity, run.ProviderLaunchIntent = ownedprocess.StartIdentity(os.Getpid()), true
	require.NoError(t, writeRunRecord(root, run))
	got := checkWaitParity(t, root, run.Name, "termination_confirmed", 0)
	require.Equal(t, dispatchcontract.StateFailed, got.State)
	require.Equal(t, "still stopping", got.Error)
	require.Equal(t, new(false), got.ConditionMet)
	require.False(t, got.TerminationConfirmed)
}

// TestWaitHonorsTransitionDuringFinalPoll changes the record while the CLI wait
// sleeps in its only poll. The result must match the MCP wait that follows,
// which starts after the transition.
func TestWaitHonorsTransitionDuringFinalPoll(t *testing.T) {
	for _, tc := range []struct {
		name, condition, state string
		exit                   int
		confirmed, met         bool
	}{
		{"completed", "terminal", dispatchcontract.StateCompleted, 0, false, true},
		{"failed", "terminal", dispatchcontract.StateFailed, agentdispatch.ExitUnavailable, false, true},
		{"termination confirmed", "termination_confirmed", dispatchcontract.StateCompleted, 0, true, true},
		{"termination unconfirmed", "termination_confirmed", dispatchcontract.StateFailed, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
				run := newRunningMCPTestRun(t, root)
				require.NoError(t, os.WriteFile(run.AnswerPath, []byte("done"), 0o600))
				// A live provider keeps termination unconfirmed unless the record says otherwise.
				run.PID, run.ProcessGroupID = os.Getpid(), os.Getpid()
				run.ProcessStartIdentity, run.ProviderLaunchIntent = ownedprocess.StartIdentity(os.Getpid()), true
				time.AfterFunc(25*time.Millisecond, func() {
					now := time.Now().UTC()
					run.State, run.CompletedAt, run.RecoveryState = tc.state, &now, "resume_required"
					run.TerminalExitCode = tc.exit
					if tc.confirmed {
						run.LaunchFenced, run.TerminationConfirmed, run.TerminationConfirmedAt = true, true, &now
					}
					if err := writeRunRecord(root, run); err != nil {
						t.Error(err)
					}
				})
				got := checkWaitParity(t, root, run.Name, tc.condition, tc.exit)
				require.Equal(t, tc.state, got.State)
				require.Equal(t, &tc.met, got.ConditionMet)
				require.Equal(t, tc.confirmed, got.TerminationConfirmed)
				require.Equal(t, tc.state == dispatchcontract.StateCompleted, got.ResultPath == run.AnswerPath)
			})
		})
	}
}

func TestWaitRejectsInvalidCondition(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	run := reserve(t, root)
	var out bytes.Buffer
	err := agentdispatch.Wait(agentdispatch.WaitRequest{Root: root, Handle: run.Name, Condition: "invalid", Stdout: &out})
	require.Equal(t, agentdispatch.ExitUsage, dispatchcontract.ExitCode(err))
	require.Empty(t, out.String())
	call := callMCPTool(t, newMCPTestSession(t, newMCPTestTools(t, root)), ToolWait, waitInput{Handle: run.Name, Condition: "invalid"})
	requireToolError(t, call, agentdispatch.ExitUsage)
	require.Contains(t, toolResultText(call), "condition")
}

// TestMCPWaitRejectsUnknownHandleAsToolError proves malformed or unresolvable
// input is a tool error, keeping it distinct from a real dispatch failure.
func TestMCPWaitRejectsUnknownHandleAsToolError(t *testing.T) {
	session := newMCPTestSession(t, newMCPTestTools(t, dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})))
	result := callMCPTool(t, session, ToolWait, waitInput{Handle: "missing-handle"})
	if !result.IsError {
		t.Fatalf("expected a tool error for an unknown handle, got %#v", result.StructuredContent)
	}
}

// TestMCPRequestCancellationLeavesTheDispatchRunning proves the central safety
// property of the long wait: a client that gives up on the MCP request stops
// only its own wait. Provider work keeps running and stays resumable.
func TestMCPRequestCancellationLeavesTheDispatchRunning(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	conversation := newRunningMCPTestRun(t, root)
	tools := newMCPTestTools(t, root)
	tools.waitTimeout = time.Minute
	session := newMCPTestSession(t, tools)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: ToolWait, Arguments: waitInput{Handle: conversation.Name},
		})
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled dispatch_wait returned success")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled dispatch_wait did not return")
	}
	current := loadRun(t, root, conversation.ID)
	if current.State != dispatchcontract.StateRunning {
		t.Fatalf("invocation state = %q after MCP request cancellation, want it untouched", current.State)
	}
}

// TestMCPStartRejectsAmbiguousPromptSource proves the MCP start enforces the
// CLI's exactly-one-prompt-source contract instead of silently picking one.
func TestMCPStartRejectsAmbiguousPromptSource(t *testing.T) {
	session := newMCPTestSession(t, newMCPTestTools(t, dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})))
	result := callMCPTool(t, session, ToolStart, startInput{
		Agent: agentdispatch.AgentCodex, Prompt: "hello", PromptFile: "/tmp/prompt.md",
	})
	if !result.IsError {
		t.Fatal("expected a tool error when both prompt sources are supplied")
	}
	if !strings.Contains(toolResultText(result), "exactly one") {
		t.Fatalf("unexpected error text: %s", toolResultText(result))
	}
}

// TestMCPPromptFileKeepsLiteralPath proves the MCP handlers pass prompt_file
// through verbatim. The selected literal file is whitespace-only, so reading it
// fails before launch; a trimmed sibling with real content must not be used.
func TestMCPPromptFileKeepsLiteralPath(t *testing.T) {
	dir := t.TempDir()
	literal := filepath.Join(dir, "question.txt ")
	for path, content := range map[string]string{literal: " \n", filepath.Join(dir, "question.txt"): "WRONG"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	session := newMCPTestSession(t, newMCPTestTools(t, dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})))
	for name, args := range map[string]any{
		ToolStart:    startInput{Agent: agentdispatch.AgentCodex, PromptFile: literal},
		ToolContinue: continueInput{Handle: "missing-handle", PromptFile: literal},
	} {
		result := callMCPTool(t, session, name, args)
		if !result.IsError || !strings.Contains(toolResultText(result), "empty or whitespace") {
			t.Fatalf("%s result = %s, want the selected literal file's empty-prompt error", name, toolResultText(result))
		}
	}
}

// TestMCPBenchmarkPolicyLocksTheExecutionTarget proves a benchmark container's
// root-owned policy enforces targets through the unified Go BuildOptions and
// Start paths for both CLI and MCP callers.
func TestMCPBenchmarkPolicyLocksTheExecutionTarget(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	policyEnv := []string{
		config.EnvBenchmarkDispatchTargets + `=[{"agent":"claude","model":"locked-model","reasoning_effort":"low"}]`,
	}
	tools := newMCPTestTools(t, root, policyEnv...)
	session := newMCPTestSession(t, tools)

	data, err := json.Marshal(callMCPTool(t, session, ToolOptions, map[string]any{}).StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var options agentdispatch.OptionsResponse
	if err := json.Unmarshal(data, &options); err != nil {
		t.Fatal(err)
	}
	if len(options.Agents) != 1 || options.Agents[0].Agent != agentdispatch.AgentClaude || options.Agents[0].Model.Configured != "locked-model" {
		t.Fatalf("dispatch_options under benchmark policy = %#v", options.Agents)
	}
	if got := options.Agents[0].Pricing; got.Kind != agentdispatch.CostProviderReported || got.Models == nil || len(got.Models) != 0 {
		t.Fatalf("locked Claude pricing = %+v", got)
	}
	if options.Reservations != nil {
		t.Fatalf("MCP dispatch_options unexpectedly exposed reservations: %#v", options.Reservations)
	}

	for _, input := range []startInput{
		{Agent: agentdispatch.AgentCodex, Prompt: "hello"},
		{Agent: agentdispatch.AgentClaude, Model: "other", Prompt: "hello"},
	} {
		result := callMCPTool(t, session, ToolStart, input)
		if !result.IsError || !strings.Contains(toolResultText(result), "benchmark dispatch constraint") {
			t.Fatalf("expected a benchmark constraint error for %#v, got %q", input, toolResultText(result))
		}
	}
}

func TestMCPBenchmarkOptionsMatchCLI(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	for _, raw := range []string{"", "not-json", "[]", `[{"agent":"codex","model":"m"}]`, `[{"agent":"unknown-agent","model":"m","reasoning_effort":"low"}]`} {
		_, err := newDispatchToolServer(Options{Root: root, Env: []string{config.EnvBenchmarkDispatchTargets + "=" + raw}})
		require.Equal(t, agentdispatch.ExitConfig, dispatchcontract.ExitCode(err), "malformed policy %q", raw)
	}

	stubProviders(t)
	policyEnv := []string{
		config.EnvBenchmarkDispatchTargets + `=[{"agent":" codex ","model":" gpt-luna ","reasoning_effort":" high "},{"agent":"antigravity","model":"gemini-locked","reasoning_effort":"low"}]`,
	}
	var lookedUpMu sync.Mutex
	var lookedUp []string
	opts, err := agentdispatch.BuildOptions(agentdispatch.OptionsRequest{
		Root: root,
		Env:  policyEnv,
		LookPath: func(binary string) (string, error) {
			lookedUpMu.Lock()
			lookedUp = append(lookedUp, binary)
			lookedUpMu.Unlock()
			return exec.LookPath(binary)
		},
	})
	if err != nil {
		t.Fatalf("BuildOptions: %v", err)
	}
	if opts.Reservations == nil || !opts.Reservations.Start || !opts.Reservations.Continue {
		t.Fatalf("CLI BuildOptions missing reservations: %#v", opts.Reservations)
	}
	if len(opts.Agents) != 2 || !opts.Agents[0].Available || opts.Agents[1].Available || opts.Agents[1].UnavailableReason == "" {
		t.Fatalf("BuildOptions real availability mismatch: %#v", opts.Agents)
	}
	if !opts.Agents[0].Model.OverrideSupported || !opts.Agents[0].ReasoningEffort.OverrideSupported ||
		!opts.Agents[1].Model.OverrideSupported || opts.Agents[1].ReasoningEffort.OverrideSupported {
		t.Fatalf("BuildOptions override support mismatch: %#v", opts.Agents)
	}
	table, err := pricing.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range opts.Agents {
		want := slices.Sorted(maps.Keys(table.Providers[agent.Agent]))
		if len(agent.Model.Suggestions) != 1 || agent.Pricing.Kind != agentdispatch.CostEstimatedAPIEquivalent || !slices.Equal(agent.Pricing.Models, want) {
			t.Fatalf("locked %s suggestions = %v, pricing = %+v, want full table %v", agent.Agent, agent.Model.Suggestions, agent.Pricing, want)
		}
	}
	if slices.Contains(lookedUp, "grok") || slices.Contains(lookedUp, "claude") {
		t.Fatalf("BuildOptions probed non-policy binaries: %v", lookedUp)
	}

	session := newMCPTestSession(t, newMCPTestTools(t, root, policyEnv...))
	result := callMCPTool(t, session, ToolOptions, optionsInput{})
	require.False(t, result.IsError, toolResultText(result))
	var response agentdispatch.OptionsResponse
	require.NoError(t, json.Unmarshal([]byte(toolResultText(result)), &response))
	require.Equal(t, opts.Agents, response.Agents)
	require.Nil(t, response.Reservations)
}

// TestMCPServerRejectsMissingRoot proves the stdio entry point fails before
// serving when it cannot resolve an Agent Layer root.
func TestMCPServerRejectsMissingRoot(t *testing.T) {
	_, err := newDispatchMCPServer(Options{Env: []string{}})
	require.Equal(t, agentdispatch.ExitConfig, dispatchcontract.ExitCode(err))
}

// TestMCPServerResolvesConfiguredTimeouts proves the configured minute settings
// reach the bounded wait and the hard handler guard.
func TestMCPServerResolvesConfiguredTimeouts(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	configPath := config.DefaultPaths(root).ConfigPath
	data, err := os.ReadFile(configPath) // #nosec G304 -- test-owned config.
	require.NoError(t, err)
	freshnessWrite(t, configPath, strings.Replace(string(data), "[dispatch]", "[dispatch]\nmcp_wait_timeout_minutes = 3\nmcp_tool_timeout_minutes = 7", 1))
	tools, err := newDispatchToolServer(Options{Root: root, Env: []string{}})
	if err != nil {
		t.Fatalf("new tool server: %v", err)
	}
	require.Len(t, tools.sha256, 64, "server must capture its image before discovery")
	if tools.waitTimeout != 3*time.Minute {
		t.Fatalf("wait timeout = %s, want 3m", tools.waitTimeout)
	}
	if tools.toolTimeout != 7*time.Minute {
		t.Fatalf("tool timeout = %s, want 7m", tools.toolTimeout)
	}
}

// TestMCPWaitRelaysProgressWhenTheClientAsksForIt proves a 30-minute block is
// not silent for clients that supply a progress token: without periodic
// notifications a caller cannot distinguish a working dispatch from a hung
// tool call.
func TestMCPWaitRelaysProgressWhenTheClientAsksForIt(t *testing.T) {
	t.Parallel()
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	conversation := newRunningMCPTestRun(t, root)
	tools := newMCPTestTools(t, root)
	tools.waitTimeout = 2 * time.Second
	tools.progressInterval = 20 * time.Millisecond

	notified := make(chan struct{}, 1)
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(context.Context, *mcp.ProgressNotificationClientRequest) {
			select {
			case notified <- struct{}{}:
			default:
			}
		},
	})
	session := newMCPTestSessionWithClient(t, tools, client)

	params := &mcp.CallToolParams{Name: ToolWait, Arguments: waitInput{Handle: conversation.Name}}
	params.SetProgressToken("probe-token")
	if _, err := session.CallTool(context.Background(), params); err != nil {
		t.Fatalf("dispatch_wait: %v", err)
	}
	select {
	case <-notified:
	default:
		t.Fatal("a long dispatch_wait relayed no progress to a client that supplied a progress token")
	}
}

// TestMCPHardGuardReleasesAWedgedHandler proves the configured hard timeout
// bounds every handler regardless of the wait setting. Claude has no
// per-server tool timeout, so this server-side guard is its only recovery
// bound — and it must not touch the dispatch itself.
func TestMCPHardGuardReleasesAWedgedHandler(t *testing.T) {
	t.Parallel()
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	conversation := newRunningMCPTestRun(t, root)
	tools := newMCPTestTools(t, root)
	tools.waitTimeout = time.Hour
	tools.toolTimeout = 150 * time.Millisecond
	session := newMCPTestSession(t, tools)

	start := time.Now()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: ToolWait, Arguments: waitInput{Handle: conversation.Name},
	})
	if err != nil {
		t.Fatalf("dispatch_wait: %v", err)
	}
	if !result.IsError {
		t.Fatalf("expected the hard guard to end the wait as a tool error, got %#v", result.StructuredContent)
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Fatalf("hard guard took %s to release the caller", elapsed)
	}
	current := loadRun(t, root, conversation.ID)
	if current.State != dispatchcontract.StateRunning {
		t.Fatalf("invocation state = %q after the hard guard fired, want it untouched", current.State)
	}
}

func TestMCPGuardDoesNotCallHandlerWithCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := make(chan struct{}, 1)
	handler := guard(time.Second, func(context.Context, *mcp.CallToolRequest, optionsInput) (*mcp.CallToolResult, *agentdispatch.OptionsResponse, error) {
		called <- struct{}{}
		return nil, &agentdispatch.OptionsResponse{}, nil
	})
	result, output, err := handler(ctx, nil, optionsInput{})
	if result != nil || output != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled guard returned %v, %v, %v", result, output, err)
	}
	select {
	case <-called:
		t.Fatal("guard called handler with a cancelled context")
	case <-time.After(25 * time.Millisecond):
	}
}

// TestMCPHardGuardBoundsAContextFreeHandler proves the guard itself releases
// callers even when an operation cannot observe context cancellation.
func TestMCPHardGuardBoundsAContextFreeHandler(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	handler := guard(25*time.Millisecond, func(context.Context, *mcp.CallToolRequest, optionsInput) (*mcp.CallToolResult, *agentdispatch.OptionsResponse, error) {
		<-release
		return nil, &agentdispatch.OptionsResponse{}, nil
	})

	started := time.Now()
	_, _, err := handler(context.Background(), nil, optionsInput{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("guard error = %v, want context deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("context-free handler blocked caller for %s", elapsed)
	}
}

// TestMCPConversationLifecycle drives real workers through every
// state-changing tool: results and provider failures come back as data, and
// finished work cannot be cancelled.
func TestMCPConversationLifecycle(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	stubProviders(t)
	session := newMCPTestSession(t, newMCPTestTools(t, root))

	first := complete(t, root, session, startInput{Agent: agentdispatch.AgentCodex, Prompt: "hello"})
	call := callMCPTool(t, session, ToolWait, waitInput{Handle: first.Handle})
	waited := decodeToolResult(t, call)
	require.Equal(t, dispatchcontract.StateCompleted, waited.State)
	require.Equal(t, new(true), waited.ConditionMet)
	require.Contains(t, toolResultText(call), waited.ResultPath)
	answer, err := os.ReadFile(waited.ResultPath)
	require.NoError(t, err)
	require.Equal(t, "ok", string(answer))
	require.True(t, callMCPTool(t, session, ToolCancel, selectorInput{Handle: first.Handle}).IsError)
	require.Equal(t, dispatchcontract.StateCompleted, loadRun(t, root, first.InvocationID).State)

	next := launch(t, root, session, ToolContinue, continueInput{Handle: first.Handle, Prompt: "follow up"})
	require.Equal(t, first.Handle, next.Handle)
	// Wait for the provider to take the prompt before steering.
	current := loadRun(t, root, next.InvocationID)
	for deadline := time.Now().Add(15 * time.Second); current.PromptDelivery != "delivered" && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		current = loadRun(t, root, next.InvocationID)
	}
	require.Positive(t, current.PID, current.TerminalReason)
	require.Equal(t, first.InvocationID, current.PreviousRunID)
	call = callMCPTool(t, session, ToolSteer, steerInput{InvocationID: next.InvocationID, Prompt: "second follow up"})
	require.Contains(t, toolResultText(call), `"delivery":"continuation"`)
	require.Equal(t, dispatchcontract.StateCancelled, loadRun(t, root, next.InvocationID).State)
	next = decodeToolResult(t, call)
	require.Equal(t, current.ID, loadRun(t, root, next.InvocationID).PreviousRunID)
	t.Cleanup(func() { dispatchtest.ReapWorker(t, loadRun(t, root, next.InvocationID).SupervisorPID) })
	requireToolError(t, callMCPTool(t, session, ToolSteer, steerInput{InvocationID: current.ID, Prompt: "late"}), agentdispatch.ExitUnavailable)
	waited = decodeToolResult(t, callMCPTool(t, session, ToolWait, waitInput{Handle: first.Handle}))
	require.Equal(t, next.InvocationID, waited.InvocationID)
	require.Equal(t, new(false), waited.ConditionMet)
	cancelled := decodeToolResult(t, callMCPTool(t, session, ToolCancel, selectorInput{Handle: first.Handle}))
	require.Equal(t, dispatchcontract.StateCancelled, cancelled.State)
	require.Equal(t, dispatchcontract.StateCancelled, loadRun(t, root, next.InvocationID).State)

	refused := launch(t, root, session, ToolStart, startInput{Agent: agentdispatch.AgentCodex, Prompt: "refuse"})
	awaitTerminal(t, root, refused.InvocationID)
	failed := decodeToolResult(t, callMCPTool(t, session, ToolWait, waitInput{InvocationID: refused.InvocationID, Condition: "termination_confirmed"}))
	require.Equal(t, dispatchcontract.StateFailed, failed.State)
	require.Contains(t, failed.Error, "provider refused")

	// The worker must stage Claude's skill settings under the test runtime root.
	require.NotEqual(t, sessionmcp.DefaultRuntimeRoot(), sessionruntime.Root)
	source := complete(t, root, session, startInput{Agent: agentdispatch.AgentClaude, Prompt: "one", AllowedSkills: &[]string{}})
	args, err := os.ReadFile(filepath.Join(filepath.Dir(source.ResultPath), "observed-args.txt"))
	require.NoError(t, err)
	require.Contains(t, string(args), "--settings "+string(sessionruntime.Root)+"/")

	require.NotNil(t, source.Usage)
	require.Equal(t, new(0.25), source.Usage.CostUSD)
	for _, name := range []string{ToolWait, ToolInspect} {
		got := decodeToolResult(t, callMCPTool(t, session, name, selectorInput{InvocationID: source.InvocationID}))
		require.Equal(t, source.Usage, got.Usage, name)
	}
	for _, from := range []*string{nil, &source.InvocationID} {
		child := launch(t, root, session, ToolFork, forkInput{Handle: source.Handle, FromInvocationID: from, Prompt: "two"})
		require.NotEqual(t, source.Handle, child.Handle)
		require.Equal(t, source.InvocationID, child.ForkedFrom.InvocationID)
		answer, err := os.ReadFile(awaitTerminal(t, root, child.InvocationID).ResultPath)
		require.NoError(t, err)
		require.Equal(t, "fork two", string(answer))
	}
}

// TestMCPStartPersistsAllowedSkills proves an omitted allowlist stays distinct
// from an empty one across the JSON boundary.
func TestMCPStartPersistsAllowedSkills(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	other := filepath.Join(config.DefaultPaths(root).SkillsDir, "other")
	require.NoError(t, os.MkdirAll(other, 0o700))
	freshnessWrite(t, filepath.Join(other, "SKILL.md"), "---\nname: other\ndescription: Other skill.\n---\nTest.\n")
	stubProviders(t)
	session := newMCPTestSession(t, newMCPTestTools(t, root))
	for _, allowed := range []*[]string{nil, {}, {"review-plan"}} {
		started := complete(t, root, session, startInput{Agent: agentdispatch.AgentCodex, Prompt: "x", AllowedSkills: allowed})
		var conversation agentdispatch.Session
		readRecord(t, filepath.Join(root, ".agent-layer/state/dispatch", started.Handle+".json"), &conversation)
		require.Equal(t, allowed, conversation.SessionSkills)
		args, err := os.ReadFile(filepath.Join(filepath.Dir(started.ResultPath), "observed-args.txt"))
		require.NoError(t, err)
		if allowed == nil {
			require.NotContains(t, string(args), "skills.config=")
		} else {
			require.Contains(t, string(args), `{path=".agents/skills/other/SKILL.md",enabled=false}`)
			require.Contains(t, string(args), fmt.Sprintf(`{path=".agents/skills/review-plan/SKILL.md",enabled=%t}`, len(*allowed) > 0))
		}
	}
}

func TestMCPRejectsInvalidInput(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	conversation := reserve(t, root)
	session := newMCPTestSession(t, newMCPTestTools(t, root))
	for _, tc := range []struct {
		tool, want string
		args       map[string]any
	}{
		{ToolInspect, "exactly one", map[string]any{"handle": conversation.Name, "invocation_id": conversation.ID}},
		{ToolStart, "--max-depth", map[string]any{"agent": "codex", "prompt": "x", "max_depth": 0}},
		{ToolStart, "--max-depth", map[string]any{"agent": "codex", "prompt": "x", "max_depth": -1}},
		{ToolStart, "unknown", map[string]any{"agent": "codex", "prompt": "x", "allowed_skills": []string{"unknown"}}},
		{ToolStart, "review-plan", map[string]any{"agent": "codex", "prompt": "x", "allowed_skills": []string{}, "skill": "review-plan"}},
		{ToolFork, "model", map[string]any{"handle": conversation.Name, "prompt": "x", "model": "opus"}},
		{ToolFork, "sandbox", map[string]any{"handle": conversation.Name, "prompt": "x", "sandbox": "isolated"}},
		{ToolContinue, "sandbox", map[string]any{"handle": conversation.Name, "prompt": "x", "sandbox": "host"}},
	} {
		call := callMCPTool(t, session, tc.tool, tc.args)
		require.True(t, call.IsError, "%s accepted %v", tc.tool, tc.args)
		require.Contains(t, toolResultText(call), tc.want)
	}
}

// TestMCPDepthCap proves the nested-dispatch cap rejects state changes while
// every tool stays listed and the read-only ones keep working.
func TestMCPDepthCap(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{DispatchMaxDepth: 3})
	conversation := reserve(t, root)
	freshnessWrite(t, conversation.EventsPath, "hello")
	capped := newMCPTestSession(t, newMCPTestTools(t, root, clients.EnvDispatchActive+"=1", clients.EnvDispatchMaxDepth+"=1"))
	listed, err := capped.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, listed.Tools, 9)
	requireNested := func(session *mcp.ClientSession, tool string, args any) {
		t.Helper()
		call := callMCPTool(t, session, tool, args)
		require.Contains(t, toolResultText(call), "nested dispatch is blocked", tool)
		requireToolError(t, call, agentdispatch.ExitNested)
	}
	requireNested(capped, ToolStart, startInput{Agent: agentdispatch.AgentCodex, Prompt: "x"})
	requireNested(capped, ToolContinue, continueInput{Handle: conversation.Name, Prompt: "x"})
	requireNested(capped, ToolFork, forkInput{Handle: conversation.Name, Prompt: "x"})
	requireNested(capped, ToolSteer, steerInput{Handle: conversation.Name, Prompt: "x"})
	requireNested(capped, ToolCancel, selectorInput{Handle: conversation.Name})
	// The tool argument lowers the configured cap.
	requireNested(newMCPTestSession(t, newMCPTestTools(t, root, clients.EnvDispatchActive+"=1")), ToolStart,
		startInput{Agent: agentdispatch.AgentCodex, Prompt: "x", MaxDepth: new(1)})

	require.False(t, callMCPTool(t, capped, ToolOptions, optionsInput{}).IsError)
	require.False(t, callMCPTool(t, capped, ToolWait, waitInput{Handle: conversation.Name}).IsError)
	inspect := callMCPTool(t, capped, ToolInspect, selectorInput{InvocationID: conversation.ID})
	inspected := decodeToolResult(t, inspect)
	require.Equal(t, conversation.Name, inspected.Handle)
	require.Equal(t, conversation.ID, inspected.InvocationID)
	require.NotContains(t, inspect.StructuredContent, "launch_protocol")
	for _, tc := range []struct {
		input outputInput
		want  string
	}{{outputInput{}, "hello"}, {outputInput{Offset: 2}, "llo"}, {outputInput{Tail: true}, "hello"}} {
		tc.input.InvocationID, tc.input.Artifact = conversation.ID, "events"
		call := callMCPTool(t, capped, ToolOutput, tc.input)
		var page agentdispatch.OutputResult
		require.NoError(t, json.Unmarshal([]byte(toolResultText(call)), &page))
		require.Equal(t, conversation.ID, page.InvocationID)
		require.Equal(t, int64(5), page.NextOffset)
		require.Equal(t, page.NextOffset, page.SizeBytes)
		require.Equal(t, tc.want, page.Content)
		require.Equal(t, tc.input.Offset, page.Offset)
	}
}

// TestMCPUnconfirmedCancellationIsAnError proves a terminal state alone does
// not make cancellation succeed while the provider may still be running.
func TestMCPUnconfirmedCancellationIsAnError(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	t.Setenv("PATH", t.TempDir()) // without Docker the isolated worker stays unconfirmed
	session := newMCPTestSession(t, newMCPTestTools(t, root))
	for _, state := range []string{dispatchcontract.StateCancelled, dispatchcontract.StateFailed} {
		record := reserve(t, root)
		record.State, record.CompletedAt = state, new(time.Now().UTC())
		record.Sandbox, record.IsolatedCreateIntent = agentdispatch.SandboxIsolated, true
		require.NoError(t, writeRunRecord(root, record))
		requireToolError(t, callMCPTool(t, session, ToolCancel, selectorInput{InvocationID: record.ID}), agentdispatch.ExitTargetFailure)
	}
}

func writeRunRecord(root string, run agentdispatch.RunRecord) error {
	data, err := json.Marshal(run)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(runPath(root, run.ID), data, 0o600)
}

func newRunningMCPTestRun(t *testing.T, root string) agentdispatch.RunRecord {
	t.Helper()
	run := reserve(t, root)
	run.State = dispatchcontract.StateRunning
	run.SupervisorPID = os.Getpid()
	run.SupervisorStartIdentity = ownedprocess.StartIdentity(os.Getpid())
	require.NoError(t, writeRunRecord(root, run))
	return run
}
