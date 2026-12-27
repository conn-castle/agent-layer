package agentdispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/pricing"
)

// newMCPTestSession serves the Agent Dispatch tools over the SDK's in-memory
// transports so tool behavior is exercised through real MCP round trips rather
// than by calling handlers directly.
func newMCPTestSession(t *testing.T, tools *dispatchToolServer) *mcp.ClientSession {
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
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil).
		Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("connect client: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func newMCPTestTools(root string, env ...string) *dispatchToolServer {
	return &dispatchToolServer{
		root:        root,
		version:     "dev",
		workDir:     root,
		env:         env,
		waitTimeout: 200 * time.Millisecond,
		toolTimeout: 30 * time.Second,
		start:       selectRelease(root, "dev"),
	}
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

func decodeToolResult(t *testing.T, result *mcp.CallToolResult) Result {
	t.Helper()
	if result.IsError {
		t.Fatalf("tool reported an error: %s", toolResultText(result))
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var decoded Result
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
// receives exactly the eight Agent Dispatch tools, and that operations which
// can modify the repository or terminate provider work are advertised as
// destructive while discovery, waiting, inspect, and output remain read-only.
func TestMCPToolsDeclareTheCanonicalDispatchSurface(t *testing.T) {
	session := newMCPTestSession(t, newMCPTestTools(writeDispatchRepo(t, dispatchRepoConfig{})))
	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	byName := make(map[string]*mcp.Tool, len(listed.Tools))
	for _, tool := range listed.Tools {
		byName[tool.Name] = tool
	}
	for _, name := range []string{ToolOptions, ToolStart, ToolWait, ToolContinue, ToolFork, ToolCancel, ToolInspect, ToolOutput} {
		if _, ok := byName[name]; !ok {
			t.Fatalf("tool %q is missing from %v", name, byName)
		}
	}
	if len(byName) != 8 {
		t.Fatalf("expected exactly eight dispatch tools, got %d", len(byName))
	}
	for _, name := range []string{ToolStart, ToolContinue, ToolFork, ToolCancel} {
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

// TestMCPStartLaunchFailureRemainsToolError proves a worker authorization
// failure stays an MCP tool error rather than leaking a provisional running
// result.
func TestMCPStartLaunchFailureRemainsToolError(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	writeDispatchStub(t, binDir, "codex", "exit 0")
	t.Setenv("PATH", testPath(binDir))
	tools := newMCPTestTools(root)
	tools.launchWorker = func(string, string, string) (launchedWorker, error) {
		read, write, err := os.Pipe()
		if err != nil {
			return launchedWorker{}, err
		}
		_ = read.Close()
		return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, nil
	}
	session := newMCPTestSession(t, tools)
	callResult := callMCPTool(t, session, ToolStart, startInput{Agent: AgentCodex, Prompt: "hello"})
	if !callResult.IsError || !strings.Contains(toolResultText(callResult), "authorize dispatch worker") {
		t.Fatalf("dispatch_start = (isError=%t, text=%q, content=%#v), want worker authorization tool error",
			callResult.IsError, toolResultText(callResult), callResult.StructuredContent)
	}
	if code := toolErrorExitCode(t, callResult); code != ExitUnavailable {
		t.Fatalf("dispatch_start exit_code = %d, want %d", code, ExitUnavailable)
	}
}

func toolErrorExitCode(t *testing.T, result *mcp.CallToolResult) int {
	t.Helper()
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatalf("marshal error structured content: %v", err)
	}
	var payload struct {
		ExitCode int `json:"exit_code"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("decode error structured content: %v", err)
	}
	return payload.ExitCode
}

// TestMCPToolDescriptionsComeFromTheEditableCatalog proves the dedicated TOML
// file drives tool copy and input help exposed to clients.
func TestMCPToolDescriptionsComeFromTheEditableCatalog(t *testing.T) {
	const waitMinutes = 7
	catalog, err := loadMCPToolDescriptions()
	if err != nil {
		t.Fatal(err)
	}
	tools := newMCPTestTools(writeDispatchRepo(t, dispatchRepoConfig{}))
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
	const maxSchemaBytes = 5500
	session := newMCPTestSession(t, newMCPTestTools(writeDispatchRepo(t, dispatchRepoConfig{})))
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

func checkOptionsPricing(t *testing.T, agents []AgentOption) {
	t.Helper()
	table, err := pricing.Load()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]CostKind{
		AgentClaude:      CostProviderReported,
		AgentMuse:        CostEstimatedAPIEquivalent,
		AgentCodex:       CostEstimatedAPIEquivalent,
		AgentAntigravity: CostEstimatedAPIEquivalent,
		AgentGrok:        CostEstimatedAPIEquivalent,
	}
	for _, agent := range agents {
		got := agent.Pricing
		kind, ok := want[agent.Agent]
		if !ok || got.Kind != kind || got.Models == nil || got.Reason != "" {
			t.Fatalf("%s pricing = %+v, want %q", agent.Agent, got, kind)
		}
		if got.ProviderReported != (agent.Agent == AgentClaude || agent.Agent == AgentGrok) {
			t.Errorf("%s pricing.provider_reported = %t", agent.Agent, got.ProviderReported)
		}
		delete(want, agent.Agent)
		if !slices.Equal(got.Models, slices.Sorted(maps.Keys(table.Providers[agent.Agent]))) {
			t.Fatalf("%s priced models = %v, want all table keys in order", agent.Agent, got.Models)
		}
		if agent.Agent == AgentMuse && !slices.Equal(got.Models, []string{
			"muse-ember-1.0", "muse-ember-1.1", "muse-spark-1.1", "muse-spark-1.2", "muse-spark-1.3", "muse-wonder-1.0",
		}) {
			t.Errorf("unexpected Muse pricing coverage: %v", got.Models)
		}
		if agent.Agent == AgentCodex && !slices.Contains(got.Models, "gpt-6.3-astra") {
			t.Error("missing canonical Codex price for gpt-6.3-astra")
		}
	}
	if len(want) != 0 {
		t.Errorf("missing providers: %v", want)
	}
}

// TestMCPOptionsReportsDiscovery proves dispatch_options answers from the same
// live discovery the CLI uses rather than a second static catalog.
func TestMCPOptionsReportsDiscovery(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	writeDispatchStub(t, binDir, "agy", `if [ "$2" = "models" ]; then printf 'live\tLive Model\n'; fi`)
	t.Setenv("PATH", testPath(binDir))
	t.Setenv("AL_TEST_LOG", filepath.Join(t.TempDir(), "agy.log"))
	session := newMCPTestSession(t, newMCPTestTools(root))
	result := callMCPTool(t, session, ToolOptions, map[string]any{})
	if result.IsError {
		t.Fatalf("dispatch_options failed: %s", toolResultText(result))
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var response OptionsResponse
	if err := json.Unmarshal(data, &response); err != nil {
		t.Fatal(err)
	}
	checkOptionsPricing(t, response.Agents)
	if response.Server == nil || response.Server.Version == "" || len(response.Server.SHA256) != 64 {
		t.Fatalf("MCP options omitted running code identity: %+v", response.Server)
	}
	if response.Server.Development != nil || response.Server.Snapshot {
		t.Fatalf("in-place non-dev server reported dev/snapshot identity: %+v", response.Server)
	}
	expected, err := buildOptions(OptionsRequest{Root: root})
	if err != nil {
		t.Fatalf("build reference options: %v", err)
	}
	checkOptionsPricing(t, expected.Agents)
	if expected.Server != nil {
		t.Fatalf("CLI options unexpectedly include long-lived server metadata: %+v", expected.Server)
	}
	if len(response.Agents) != len(expected.Agents) {
		t.Fatalf("dispatch_options returned %d agents, CLI discovery returned %d",
			len(response.Agents), len(expected.Agents))
	}
	for i, agent := range response.Agents {
		if agent.Available != expected.Agents[i].Available || agent.Available != (agent.Agent == AgentAntigravity) {
			t.Fatalf("%s availability = %v, CLI discovery = %v; want only the stub agy available",
				agent.Agent, agent.Available, expected.Agents[i].Available)
		}
		if agent.Agent == AgentAntigravity && !slices.Equal(agent.Model.Suggestions, []string{"live"}) {
			t.Fatalf("agy model suggestions = %v, want live discovery from the stub", agent.Model.Suggestions)
		}
	}
}

// TestMCPWaitReportsRunningWithoutTouchingTheDispatch proves the bounded MCP
// wait behaves like the CLI wait: expiry is reported as `running` and the
// provider invocation is left exactly as it was.
func TestMCPWaitReportsRunningWithoutTouchingTheDispatch(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, dispatchSession := newRunningMCPTestRun(t, root)
	session := newMCPTestSession(t, newMCPTestTools(root))

	result := decodeToolResult(t, callMCPTool(t, session, ToolWait, waitInput{Handle: dispatchSession.Name}))
	if result.Handle != dispatchSession.Name || result.State != dispatchStateRunning {
		t.Fatalf("dispatch_wait result = %#v, want running handle %q", result, dispatchSession.Name)
	}
	current, err := loadRunRecord(root, run.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != dispatchStateRunning {
		t.Fatalf("invocation state = %q, want running", current.State)
	}
}

// TestMCPWaitReturnsTheDurableCompletedResult proves the MCP surface hands back
// the same durable result path the CLI publishes, so an agent reads the answer
// from a file rather than from tool output.
func TestMCPWaitReturnsTheDurableCompletedResult(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, dispatchSession := newWaitTestRun(t, root)
	if err := os.WriteFile(run.Record.AnswerPath, []byte("done"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	run.Record.State = dispatchStateCompleted
	run.Record.RecoveryState = recoveryResumeRequired
	run.Record.CompletedAt = &now
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatal(err)
	}
	if err := releaseConversation(root, run.Record); err != nil {
		t.Fatal(err)
	}
	session := newMCPTestSession(t, newMCPTestTools(root))
	callResult := callMCPTool(t, session, ToolWait, waitInput{Handle: dispatchSession.Name})
	result := decodeToolResult(t, callResult)
	if result.State != dispatchStateCompleted || result.ResultPath != run.Record.AnswerPath {
		t.Fatalf("dispatch_wait result = %#v, want completed result path %q", result, run.Record.AnswerPath)
	}
	if !strings.Contains(toolResultText(callResult), run.Record.AnswerPath) {
		t.Fatalf("dispatch_wait text fallback omits completed result path %q", run.Record.AnswerPath)
	}
}

// TestMCPWaitReportsTerminalFailureAsData proves an expected provider failure
// reaches the agent as a structured `failed` result rather than as a tool
// error, so the coordinator can react instead of retrying blindly.
func TestMCPWaitReportsTerminalFailureAsData(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, dispatchSession := newWaitTestRun(t, root)
	now := time.Now().UTC()
	run.Record.State = dispatchStateFailed
	run.Record.CompletedAt = &now
	run.Record.TerminalReason = "authentication failed"
	run.Record.TerminalExitCode = ExitUnavailable
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatal(err)
	}
	session := newMCPTestSession(t, newMCPTestTools(root))
	result := decodeToolResult(t, callMCPTool(t, session, ToolWait, waitInput{Handle: dispatchSession.Name}))
	if result.State != dispatchStateFailed || result.Error != "authentication failed" {
		t.Fatalf("dispatch_wait result = %#v, want failed with the recorded reason", result)
	}
}

// TestCLIAndMCPWaitOutcomeParity proves CLI Wait and MCP dispatch_wait share
// the exact same typed outcomes while differing only at the transport boundary:
// terminal failures exit non-zero on CLI after writing JSON but return as data
// on MCP, timeouts and confirmed termination succeed on both, and invalid
// requests fail as tool errors with no CLI stdout.
func TestCLIAndMCPWaitOutcomeParity(t *testing.T) {
	now := time.Now().UTC()
	tests := []struct {
		name         string
		setup        func(t *testing.T, root string) string
		condition    string
		wantCLIExit  int
		wantMCPError bool
		wantState    string
		wantError    string
		wantMet      bool
		wantConfirm  bool
	}{
		{
			name: "terminal failure",
			setup: func(t *testing.T, root string) string {
				run, s := newWaitTestRun(t, root)
				run.Record.State, run.Record.CompletedAt, run.Record.TerminalReason, run.Record.TerminalExitCode = dispatchStateFailed, &now, "authentication failed", ExitUnavailable
				mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
				return s.Name
			},
			wantCLIExit: ExitUnavailable, wantState: dispatchStateFailed, wantError: "authentication failed", wantMet: true, wantConfirm: true,
		},
		{
			name: "interrupted default exit",
			setup: func(t *testing.T, root string) string {
				run, s := newWaitTestRun(t, root)
				run.Record.State, run.Record.CompletedAt = dispatchStateInterrupted, &now
				mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
				return s.Name
			},
			wantCLIExit: ExitTargetFailure, wantState: dispatchStateFailed, wantError: "dispatch invocation failed without a recorded reason", wantMet: true, wantConfirm: true,
		},
		{
			name: "timeout running",
			setup: func(t *testing.T, root string) string {
				_, s := newRunningMCPTestRun(t, root)
				return s.Name
			},
			wantState: dispatchStateRunning,
		},
		{
			name: "termination_confirmed failed",
			setup: func(t *testing.T, root string) string {
				run, s := newWaitTestRun(t, root)
				run.Record.State, run.Record.CompletedAt, run.Record.TerminalReason, run.Record.TerminalExitCode = dispatchStateFailed, &now, "provider crashed", ExitTargetFailure
				mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
				_, err := persistConfirmedTermination(run.Dir, nil)
				mustNoErr(t, err)
				return s.Name
			},
			condition: waitConditionTerminationConfirmed, wantState: dispatchStateFailed, wantError: "provider crashed", wantMet: true, wantConfirm: true,
		},
		{
			name: "termination_confirmed timeout",
			setup: func(t *testing.T, root string) string {
				run, s := newWaitTestRun(t, root)
				id := processStartIdentity(os.Getpid())
				run.Record.State, run.Record.CompletedAt, run.Record.TerminalReason = dispatchStateFailed, &now, "still stopping"
				run.Record.SupervisorPID, run.Record.SupervisorStartIdentity = os.Getpid(), id
				run.Record.PID, run.Record.ProcessGroupID, run.Record.ProcessStartIdentity, run.Record.ProviderLaunchIntent = os.Getpid(), os.Getpid(), id, true
				mustNoErr(t, writeRunRecord(run.Dir, &run.Record))
				return s.Name
			},
			condition: waitConditionTerminationConfirmed, wantState: dispatchStateFailed, wantError: "still stopping",
		},
		{
			name: "invalid condition",
			setup: func(t *testing.T, root string) string {
				_, s := newWaitTestRun(t, root)
				return s.Name
			},
			condition: "invalid", wantCLIExit: ExitUsage, wantMCPError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := writeDispatchRepo(t, dispatchRepoConfig{})
			handle := tc.setup(t, root)
			var stdout bytes.Buffer
			cliErr := Wait(WaitRequest{Root: root, Handle: handle, Condition: tc.condition, Stdout: &stdout, Timeout: 20 * time.Millisecond, PollInterval: 5 * time.Millisecond})
			tools := newMCPTestTools(root)
			tools.waitTimeout = 20 * time.Millisecond
			mcpCall := callMCPTool(t, newMCPTestSession(t, tools), ToolWait, waitInput{Handle: handle, Condition: tc.condition})

			if tc.wantMCPError {
				requireDispatchExitCode(t, cliErr, tc.wantCLIExit)
				if stdout.Len() != 0 || !mcpCall.IsError || toolErrorExitCode(t, mcpCall) != tc.wantCLIExit {
					t.Fatalf("stdout=%q isError=%t exit=%d", stdout.String(), mcpCall.IsError, toolErrorExitCode(t, mcpCall))
				}
				return
			}
			if tc.wantCLIExit != 0 {
				requireDispatchExitCode(t, cliErr, tc.wantCLIExit)
			} else {
				mustNoErr(t, cliErr)
			}
			var cliResult Result
			mustNoErr(t, json.Unmarshal(stdout.Bytes(), &cliResult))
			mcpResult := decodeToolResult(t, mcpCall)
			if cliResult.State != tc.wantState || cliResult.Error != tc.wantError ||
				cliResult.TerminationConfirmed != tc.wantConfirm || cliResult.ConditionMet == nil || *cliResult.ConditionMet != tc.wantMet {
				t.Fatalf("CLI result = %+v", cliResult)
			}
			if mcpResult.Handle != cliResult.Handle || mcpResult.InvocationID != cliResult.InvocationID ||
				mcpResult.State != cliResult.State || mcpResult.Error != cliResult.Error ||
				mcpResult.TerminationConfirmed != cliResult.TerminationConfirmed ||
				mcpResult.ConditionMet == nil || *mcpResult.ConditionMet != *cliResult.ConditionMet {
				t.Fatalf("MCP %+v != CLI %+v", mcpResult, cliResult)
			}
		})
	}
}

// TestMCPWaitRejectsUnknownHandleAsToolError proves malformed or unresolvable
// input is a tool error, keeping it distinct from a real dispatch failure.
func TestMCPWaitRejectsUnknownHandleAsToolError(t *testing.T) {
	session := newMCPTestSession(t, newMCPTestTools(writeDispatchRepo(t, dispatchRepoConfig{})))
	result := callMCPTool(t, session, ToolWait, waitInput{Handle: "missing-handle"})
	if !result.IsError {
		t.Fatalf("expected a tool error for an unknown handle, got %#v", result.StructuredContent)
	}
}

// TestMCPContinueStartsTheNextInvocation proves the fifth tool reaches the
// existing continuation backend, preserves the conversation handle, and
// durably links the next invocation to the terminal one.
func TestMCPContinueStartsTheNextInvocation(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, dispatchSession := newWaitTestRun(t, root)
	dispatchSession.ProviderSessionID = runtimeSessionID
	dispatchSession.State = sessionStateDurable
	if err := persistSession(root, dispatchSession); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run.Record.AnswerPath, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	run.Record.State = dispatchStateCompleted
	run.Record.RecoveryState = recoveryResumeRequired
	run.Record.CompletedAt = &now
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatal(err)
	}
	if _, err := persistConfirmedTermination(run.Dir, nil); err != nil {
		t.Fatal(err)
	}
	if err := releaseConversation(root, run.Record); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "codex.log")
	promptPath := filepath.Join(t.TempDir(), "prompt.txt")
	writeDispatchStub(t, binDir, "codex", "exec sleep 60")
	t.Setenv("PATH", testPath(binDir))
	env := append(os.Environ(), "AL_TEST_LOG="+logPath, "AL_TEST_PROMPT="+promptPath)
	session := newMCPTestSession(t, newMCPTestTools(root, env...))
	t.Cleanup(func() {
		current, err := resolveWaitRun(root, dispatchSession.Name)
		if err != nil {
			t.Fatal(err)
		}
		if current.ID == run.Record.ID {
			return
		}
		if current.SupervisorPID != 0 {
			defer waitForDetachedWorker(t, current.SupervisorPID)
		}
		if t.Failed() && current.TerminationConfirmed {
			return
		}
		cancelled := decodeToolResult(t, callMCPTool(t, session, ToolCancel, selectorInput{Handle: dispatchSession.Name}))
		if cancelled.State != dispatchStateCancelled {
			t.Fatalf("dispatch_cancel result = %#v, want cancelled cleanup", cancelled)
		}
	})

	started := decodeToolResult(t, callMCPTool(t, session, ToolContinue, continueInput{
		Handle: dispatchSession.Name,
		Prompt: "follow up",
	}))
	if started.Handle != dispatchSession.Name || started.State != dispatchStateRunning {
		t.Fatalf("dispatch_continue result = %#v, want running handle %q", started, dispatchSession.Name)
	}
	// Publication also records running before the worker enters starting.
	// Wait for the provider PID to distinguish the later running state.
	waitForProviderPID(t, root, started.InvocationID)
	current, err := resolveWaitRun(root, dispatchSession.Name)
	if err != nil {
		t.Fatal(err)
	}
	if current.ID != started.InvocationID || current.State != dispatchStateRunning || current.PreviousRunID != run.Record.ID {
		t.Fatalf("continued invocation = %#v, want running invocation %q linked to %q", current, started.InvocationID, run.Record.ID)
	}
}

// waitForDetachedWorker reaps a real detached worker so it cannot outlive the
// test. The worker is a released child of the test binary, so it is reaped
// directly rather than probed, which would report its zombie as alive.
func waitForDetachedWorker(t *testing.T, pid int) {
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

// TestMCPRequestCancellationLeavesTheDispatchRunning proves the central safety
// property of the long wait: a client that gives up on the MCP request stops
// only its own wait. Provider work keeps running and stays resumable.
func TestMCPRequestCancellationLeavesTheDispatchRunning(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, dispatchSession := newRunningMCPTestRun(t, root)
	tools := newMCPTestTools(root)
	tools.waitTimeout = time.Minute
	session := newMCPTestSession(t, tools)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: ToolWait, Arguments: waitInput{Handle: dispatchSession.Name},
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
	current, err := loadRunRecord(root, run.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != dispatchStateRunning {
		t.Fatalf("invocation state = %q after MCP request cancellation, want running", current.State)
	}
}

// TestMCPCancelTerminatesTheDispatch proves explicit cancellation reuses the
// CLI's ownership-safe path and publishes the same cancelled result.
func TestMCPCancelTerminatesTheDispatch(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, dispatchSession := newRunningMCPTestRun(t, root)
	session := newMCPTestSession(t, newMCPTestTools(root))

	result := decodeToolResult(t, callMCPTool(t, session, ToolCancel, selectorInput{Handle: dispatchSession.Name}))
	if result.State != dispatchStateCancelled || result.Handle != dispatchSession.Name {
		t.Fatalf("dispatch_cancel result = %#v, want cancelled", result)
	}
	current, err := loadRunRecord(root, run.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != dispatchStateCancelled {
		t.Fatalf("invocation state = %q, want cancelled", current.State)
	}
}

// TestMCPCancelRefusesCompletedWork proves cancellation cannot rewrite terminal
// evidence: a finished conversation stays finished.
func TestMCPCancelRefusesCompletedWork(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, dispatchSession := newWaitTestRun(t, root)
	now := time.Now().UTC()
	run.Record.State = dispatchStateCompleted
	run.Record.RecoveryState = recoveryResumeRequired
	run.Record.CompletedAt = &now
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatal(err)
	}
	session := newMCPTestSession(t, newMCPTestTools(root))
	result := callMCPTool(t, session, ToolCancel, selectorInput{Handle: dispatchSession.Name})
	if !result.IsError {
		t.Fatalf("expected cancelling completed work to fail, got %#v", result.StructuredContent)
	}
	current, err := loadRunRecord(root, run.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != dispatchStateCompleted {
		t.Fatalf("invocation state = %q, want completed", current.State)
	}
}

// TestMCPStartRejectsAmbiguousPromptSource proves the MCP start enforces the
// CLI's exactly-one-prompt-source contract instead of silently picking one.
func TestMCPStartRejectsAmbiguousPromptSource(t *testing.T) {
	session := newMCPTestSession(t, newMCPTestTools(writeDispatchRepo(t, dispatchRepoConfig{})))
	result := callMCPTool(t, session, ToolStart, startInput{
		Agent: AgentCodex, Prompt: "hello", PromptFile: "/tmp/prompt.md",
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
	session := newMCPTestSession(t, newMCPTestTools(writeDispatchRepo(t, dispatchRepoConfig{})))
	for name, args := range map[string]any{
		ToolStart:    startInput{Agent: AgentCodex, PromptFile: literal},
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
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	policyEnv := []string{
		config.EnvBenchmarkDispatchTargets + `=[{"agent":"claude","model":"locked-model","reasoning_effort":"low"}]`,
	}
	tools := newMCPTestTools(root, policyEnv...)
	session := newMCPTestSession(t, tools)

	data, err := json.Marshal(callMCPTool(t, session, ToolOptions, map[string]any{}).StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var options OptionsResponse
	if err := json.Unmarshal(data, &options); err != nil {
		t.Fatal(err)
	}
	if len(options.Agents) != 1 || options.Agents[0].Agent != AgentClaude || options.Agents[0].Model.Configured != "locked-model" {
		t.Fatalf("dispatch_options under benchmark policy = %#v", options.Agents)
	}
	if got := options.Agents[0].Pricing; got.Kind != CostProviderReported || got.Models == nil || len(got.Models) != 0 {
		t.Fatalf("locked Claude pricing = %+v", got)
	}
	if options.Reservations != nil {
		t.Fatalf("MCP dispatch_options unexpectedly exposed reservations: %#v", options.Reservations)
	}

	for _, input := range []startInput{
		{Agent: AgentCodex, Prompt: "hello"},
		{Agent: AgentClaude, Model: "other", Prompt: "hello"},
	} {
		result := callMCPTool(t, session, ToolStart, input)
		if !result.IsError || !strings.Contains(toolResultText(result), "benchmark dispatch constraint") {
			t.Fatalf("expected a benchmark constraint error for %#v, got %q", input, toolResultText(result))
		}
	}
}

// TestBenchmarkPolicyEnforcedInBuildOptionsAndStart proves AL_BENCHMARK_DISPATCH_TARGETS
// enforces real availability, preserves CLI capabilities, rejects malformed policies,
// and constrains both direct and reservation-backed Start calls (including normalized
// agent names and default injection).
func TestBenchmarkPolicyEnforcedInBuildOptionsAndStart(t *testing.T) {
	for _, raw := range []string{"", "not-json", "[]", `[{"agent":"codex","model":"m"}]`, `[{"agent":"unknown-agent","model":"m","reasoning_effort":"low"}]`} {
		if _, err := loadBenchmarkPolicy([]string{config.EnvBenchmarkDispatchTargets + "=" + raw}); err == nil {
			t.Fatalf("expected error for malformed policy %q", raw)
		} else {
			requireDispatchExitCode(t, err, ExitConfig)
		}
	}

	root := writeDispatchRepo(t, dispatchRepoConfig{})
	policyEnv := []string{
		config.EnvBenchmarkDispatchTargets + `=[{"agent":" codex ","model":" gpt-luna ","reasoning_effort":" high "},{"agent":"antigravity","model":"gemini-locked","reasoning_effort":"low"}]`,
	}
	var lookedUpMu sync.Mutex
	var lookedUp []string
	opts, err := buildOptions(OptionsRequest{
		Root: root,
		Env:  policyEnv,
		LookPath: func(binary string) (string, error) {
			lookedUpMu.Lock()
			lookedUp = append(lookedUp, binary)
			lookedUpMu.Unlock()
			if binary == "codex" {
				return "/usr/bin/codex", nil
			}
			return "", errors.New("missing")
		},
		VersionLookup: func(_, agent string) (string, error) { return supportedProviderVersions[agent], nil },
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
		if len(agent.Model.Suggestions) != 1 || agent.Pricing.Kind != CostEstimatedAPIEquivalent || !slices.Equal(agent.Pricing.Models, want) {
			t.Fatalf("locked %s suggestions = %v, pricing = %+v, want full table %v", agent.Agent, agent.Model.Suggestions, agent.Pricing, want)
		}
	}
	if slices.Contains(lookedUp, "grok") || slices.Contains(lookedUp, "claude") {
		t.Fatalf("BuildOptions probed non-policy binaries: %v", lookedUp)
	}

	singleTargetEnv := []string{
		config.EnvBenchmarkDispatchTargets + `=[{"agent":"codex","model":"gpt-locked","reasoning_effort":"high"}]`,
	}
	var resBuf bytes.Buffer
	if err := Reserve(ReserveOptions{Root: root, Stdout: &resBuf, Env: []string{}}); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	var reserved Result
	if err := json.Unmarshal(resBuf.Bytes(), &reserved); err != nil {
		t.Fatal(err)
	}
	launcher := func(string, string, string) (launchedWorker, error) {
		r, w, err := os.Pipe()
		if err != nil {
			return launchedWorker{}, err
		}
		go func() {
			defer func() { _ = r.Close() }()
			var b [1]byte
			_, _ = r.Read(b[:])
		}()
		return launchedWorker{gate: w, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, nil
	}
	// Disallowed target under benchmark policy fails immediately before opening PromptFile.
	err = Start(StartOptions{
		Root: root, WorkDir: root, Agent: "claude", PromptFile: filepath.Join(root, "does-not-exist.txt"),
		Env: singleTargetEnv, LookPath: alwaysFound,
	})
	requireDispatchExitCode(t, err, ExitUsage)
	if !strings.Contains(err.Error(), "benchmark dispatch constraint") {
		t.Fatalf("disallowed target with missing prompt file returned %v, want benchmark dispatch constraint", err)
	}

	// Off-target model on a reservation is rejected before launching.
	err = Start(StartOptions{
		Root: root, WorkDir: root, Agent: "CODEX", Model: "other", Prompt: "hi",
		Reservation: &reserved.Handle, Env: singleTargetEnv, LookPath: alwaysFound,
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker:  launcher,
	})
	requireDispatchExitCode(t, err, ExitUsage)

	// Normalized uppercase agent with omitted model/effort injects locked defaults into the reserved session.
	var startBuf bytes.Buffer
	err = Start(StartOptions{
		Root: root, WorkDir: root, Agent: "CODEX", Prompt: "hi",
		Reservation: &reserved.Handle, Stdout: &startBuf, Env: singleTargetEnv, LookPath: alwaysFound,
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker:  launcher,
	})
	if err != nil {
		t.Fatalf("Start reservation under policy: %v", err)
	}
	session, err := loadSession(root, reserved.Handle)
	if err != nil {
		t.Fatal(err)
	}
	if session.Model != "gpt-locked" || session.ReasoningEffort != "high" {
		t.Fatalf("injected reservation defaults = %q/%q, want gpt-locked/high", session.Model, session.ReasoningEffort)
	}
}

// TestMCPServerRejectsMissingRoot proves the stdio entry point fails before
// serving when it cannot resolve an Agent Layer root.
func TestMCPServerRejectsMissingRoot(t *testing.T) {
	_, err := newDispatchMCPServer(MCPServerOptions{Env: []string{}})
	requireDispatchExitCode(t, err, ExitConfig)
}

// TestMCPServerResolvesConfiguredTimeouts proves the configured minute settings
// reach the bounded wait and the hard handler guard.
func TestMCPServerResolvesConfiguredTimeouts(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	replaceDispatchConfigText(t, root, "[dispatch]", "[dispatch]\nmcp_wait_timeout_minutes = 3\nmcp_tool_timeout_minutes = 7")
	tools, err := newDispatchToolServer(MCPServerOptions{Root: root, Env: []string{}})
	if err != nil {
		t.Fatalf("new tool server: %v", err)
	}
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
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	_, dispatchSession := newRunningMCPTestRun(t, root)
	tools := newMCPTestTools(root)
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

	params := &mcp.CallToolParams{Name: ToolWait, Arguments: waitInput{Handle: dispatchSession.Name}}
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
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, dispatchSession := newRunningMCPTestRun(t, root)
	tools := newMCPTestTools(root)
	tools.waitTimeout = time.Hour
	tools.toolTimeout = 150 * time.Millisecond
	session := newMCPTestSession(t, tools)

	start := time.Now()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: ToolWait, Arguments: waitInput{Handle: dispatchSession.Name},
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
	current, loadErr := loadRunRecord(root, run.Record.ID)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if current.State != dispatchStateRunning {
		t.Fatalf("invocation state = %q after the hard guard fired, want running", current.State)
	}
}

func TestMCPGuardDoesNotCallHandlerWithCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := make(chan struct{}, 1)
	handler := guard(time.Second, func(context.Context, *mcp.CallToolRequest, optionsInput) (*mcp.CallToolResult, *OptionsResponse, error) {
		called <- struct{}{}
		return nil, &OptionsResponse{}, nil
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
	handler := guard(25*time.Millisecond, func(context.Context, *mcp.CallToolRequest, optionsInput) (*mcp.CallToolResult, *OptionsResponse, error) {
		<-release
		return nil, &OptionsResponse{}, nil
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

func newRunningMCPTestRun(t *testing.T, root string) (*dispatchRun, Session) {
	t.Helper()
	run, session := newWaitTestRun(t, root)
	run.Record.State = dispatchStateRunning
	run.Record.SupervisorPID = os.Getpid()
	run.Record.SupervisorStartIdentity = processStartIdentity(os.Getpid())
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatal(err)
	}
	return run, session
}
