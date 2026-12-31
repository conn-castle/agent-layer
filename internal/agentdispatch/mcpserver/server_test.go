package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/dispatchtest"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
)

// newMCPTestSession serves the Agent Dispatch tools over the SDK's in-memory
// transports so tool behavior is exercised through real MCP round trips rather
// than by calling handlers directly.
func newMCPTestSession(t *testing.T, tools *dispatchToolServer) *mcp.ClientSession {
	t.Helper()
	return newMCPTestSessionWithClient(t, tools, mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil))
}

func newMCPTestTools(root string, env ...string) *dispatchToolServer {
	return &dispatchToolServer{
		root:          root,
		workspaceRoot: root,
		version:       "dev",
		workDir:       root,
		env:           env,
		waitTimeout:   200 * time.Millisecond,
		toolTimeout:   30 * time.Second,
		start:         selectReleaseForRoots(root, root, "dev"),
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
// receives exactly the eight Agent Dispatch tools, and that operations which
// can modify the repository or terminate provider work are advertised as
// destructive while discovery, waiting, inspect, and output remain read-only.
func TestMCPToolsDeclareTheCanonicalDispatchSurface(t *testing.T) {
	session := newMCPTestSession(t, newMCPTestTools(dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})))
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
	tools := newMCPTestTools(dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{}))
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
	session := newMCPTestSession(t, newMCPTestTools(dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})))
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
	session := newMCPTestSession(t, newMCPTestTools(root))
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
		if agent.Available != (agent.Agent == agentdispatch.AgentAntigravity) {
			t.Fatalf("%s availability = %v; want only the stub agy available", agent.Agent, agent.Available)
		}
		if agent.Available && !slices.Equal(agent.Model.Suggestions, []string{"live"}) {
			t.Fatalf("agy model suggestions = %v, want live discovery from the stub", agent.Model.Suggestions)
		}
	}
}

// TestMCPRequestCancellationLeavesTheDispatchRunning proves the central safety
// property of the long wait: a client that gives up on the MCP request stops
// only its own wait. Provider work keeps running and stays resumable.
func TestMCPRequestCancellationLeavesTheDispatchRunning(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	conversation := reserve(t, root)
	tools := newMCPTestTools(root)
	tools.waitTimeout = time.Minute
	session := newMCPTestSession(t, tools)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: ToolWait, Arguments: waitInput{Handle: conversation.Handle},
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
	current := loadRun(t, root, conversation.InvocationID)
	if current.State != dispatchcontract.StateReserved {
		t.Fatalf("invocation state = %q after MCP request cancellation, want it untouched", current.State)
	}
}

// TestMCPStartRejectsAmbiguousPromptSource proves the MCP start enforces the
// CLI's exactly-one-prompt-source contract instead of silently picking one.
func TestMCPStartRejectsAmbiguousPromptSource(t *testing.T) {
	session := newMCPTestSession(t, newMCPTestTools(dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})))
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
	session := newMCPTestSession(t, newMCPTestTools(dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})))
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
	tools := newMCPTestTools(root, policyEnv...)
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
	conversation := reserve(t, root)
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

	params := &mcp.CallToolParams{Name: ToolWait, Arguments: waitInput{Handle: conversation.Handle}}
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
	conversation := reserve(t, root)
	tools := newMCPTestTools(root)
	tools.waitTimeout = time.Hour
	tools.toolTimeout = 150 * time.Millisecond
	session := newMCPTestSession(t, tools)

	start := time.Now()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: ToolWait, Arguments: waitInput{Handle: conversation.Handle},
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
	current := loadRun(t, root, conversation.InvocationID)
	if current.State != dispatchcontract.StateReserved {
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
	session := newMCPTestSession(t, newMCPTestTools(root))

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

	t.Setenv("AL_TEST_HOLD", "1")
	next := launch(t, root, session, ToolContinue, continueInput{Handle: first.Handle, Prompt: "follow up"})
	require.Equal(t, first.Handle, next.Handle)
	require.Equal(t, first.InvocationID, loadRun(t, root, next.InvocationID).PreviousRunID)
	waited = decodeToolResult(t, callMCPTool(t, session, ToolWait, waitInput{Handle: first.Handle}))
	require.Equal(t, next.InvocationID, waited.InvocationID)
	require.Equal(t, new(false), waited.ConditionMet)
	cancelled := decodeToolResult(t, callMCPTool(t, session, ToolCancel, selectorInput{Handle: first.Handle}))
	require.Equal(t, dispatchcontract.StateCancelled, cancelled.State)
	require.Equal(t, dispatchcontract.StateCancelled, loadRun(t, root, next.InvocationID).State)
	t.Setenv("AL_TEST_HOLD", "")

	refused := launch(t, root, session, ToolStart, startInput{Agent: agentdispatch.AgentCodex, Prompt: "refuse"})
	awaitTerminal(t, root, refused.InvocationID)
	failed := decodeToolResult(t, callMCPTool(t, session, ToolWait, waitInput{InvocationID: refused.InvocationID, Condition: "termination_confirmed"}))
	require.Equal(t, dispatchcontract.StateFailed, failed.State)
	require.Contains(t, failed.Error, "provider refused")

	source := complete(t, root, session, startInput{Agent: agentdispatch.AgentClaude, Prompt: "one"})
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
	stubProviders(t)
	session := newMCPTestSession(t, newMCPTestTools(root))
	for _, allowed := range []*[]string{nil, {}, {"review-plan"}} {
		started := complete(t, root, session, startInput{Agent: agentdispatch.AgentCodex, Prompt: "x", AllowedSkills: allowed})
		var conversation agentdispatch.Session
		readRecord(t, filepath.Join(root, ".agent-layer/state/dispatch", started.Handle+".json"), &conversation)
		require.Equal(t, allowed, conversation.SessionSkills)
	}
}

func TestMCPRejectsInvalidInput(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	stubProviders(t)
	conversation := reserve(t, root)
	session := newMCPTestSession(t, newMCPTestTools(root))
	for _, tc := range []struct {
		tool, want string
		args       map[string]any
	}{
		{ToolWait, "missing-handle", map[string]any{"handle": "missing-handle"}},
		{ToolWait, "condition", map[string]any{"handle": conversation.Handle, "condition": "finished"}},
		{ToolInspect, "exactly one", map[string]any{"handle": conversation.Handle, "invocation_id": conversation.InvocationID}},
		{ToolStart, "--max-depth", map[string]any{"agent": "codex", "prompt": "x", "max_depth": 0}},
		{ToolStart, "--max-depth", map[string]any{"agent": "codex", "prompt": "x", "max_depth": -1}},
		{ToolStart, "unknown", map[string]any{"agent": "codex", "prompt": "x", "allowed_skills": []string{"unknown"}}},
		{ToolStart, "review-plan", map[string]any{"agent": "codex", "prompt": "x", "allowed_skills": []string{}, "skill": "review-plan"}},
		{ToolFork, "model", map[string]any{"handle": conversation.Handle, "prompt": "x", "model": "opus"}},
		{ToolFork, "sandbox", map[string]any{"handle": conversation.Handle, "prompt": "x", "sandbox": "isolated"}},
		{ToolContinue, "sandbox", map[string]any{"handle": conversation.Handle, "prompt": "x", "sandbox": "host"}},
	} {
		call := callMCPTool(t, session, tc.tool, tc.args)
		require.True(t, call.IsError, "%s accepted %v", tc.tool, tc.args)
		require.Contains(t, toolResultText(call), tc.want)
	}
	requireToolError(t, callMCPTool(t, session, ToolWait, waitInput{Handle: conversation.Handle, Condition: "finished"}), agentdispatch.ExitUsage)
}

// TestMCPDepthCap proves the nested-dispatch cap rejects state changes while
// every tool stays listed and the read-only ones keep working.
func TestMCPDepthCap(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{DispatchMaxDepth: 3})
	conversation := reserve(t, root)
	freshnessWrite(t, loadRun(t, root, conversation.InvocationID).EventsPath, "hello")
	capped := newMCPTestSession(t, newMCPTestTools(root, clients.EnvDispatchActive+"=1", clients.EnvDispatchMaxDepth+"=1"))
	listed, err := capped.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, listed.Tools, 8)
	requireNested := func(session *mcp.ClientSession, tool string, args any) {
		t.Helper()
		call := callMCPTool(t, session, tool, args)
		require.Contains(t, toolResultText(call), "nested dispatch is blocked", tool)
		requireToolError(t, call, agentdispatch.ExitNested)
	}
	requireNested(capped, ToolStart, startInput{Agent: agentdispatch.AgentCodex, Prompt: "x"})
	requireNested(capped, ToolContinue, continueInput{Handle: conversation.Handle, Prompt: "x"})
	requireNested(capped, ToolFork, forkInput{Handle: conversation.Handle, Prompt: "x"})
	requireNested(capped, ToolCancel, selectorInput{Handle: conversation.Handle})
	// The tool argument lowers the configured cap.
	requireNested(newMCPTestSession(t, newMCPTestTools(root, clients.EnvDispatchActive+"=1")), ToolStart,
		startInput{Agent: agentdispatch.AgentCodex, Prompt: "x", MaxDepth: new(1)})

	require.False(t, callMCPTool(t, capped, ToolOptions, optionsInput{}).IsError)
	require.False(t, callMCPTool(t, capped, ToolWait, waitInput{Handle: conversation.Handle}).IsError)
	inspected := decodeToolResult(t, callMCPTool(t, capped, ToolInspect, selectorInput{InvocationID: conversation.InvocationID}))
	require.Equal(t, conversation.Handle, inspected.Handle)
	for _, tc := range []struct {
		input outputInput
		want  string
	}{{outputInput{}, "hello"}, {outputInput{Offset: 2}, "llo"}, {outputInput{Tail: true}, "hello"}} {
		tc.input.InvocationID, tc.input.Artifact = conversation.InvocationID, "events"
		call := callMCPTool(t, capped, ToolOutput, tc.input)
		var page agentdispatch.OutputResult
		require.NoError(t, json.Unmarshal([]byte(toolResultText(call)), &page))
		require.Equal(t, tc.want, page.Content)
		require.Equal(t, tc.input.Offset, page.Offset)
	}
}

// TestMCPUnconfirmedCancellationIsAnError proves a terminal state alone does
// not make cancellation succeed while the provider may still be running.
func TestMCPUnconfirmedCancellationIsAnError(t *testing.T) {
	root := dispatchtest.WriteRepo(t, dispatchtest.RepoConfig{})
	session := newMCPTestSession(t, newMCPTestTools(root))
	t.Setenv("PATH", t.TempDir()) // without Docker the isolated worker stays unconfirmed
	for _, state := range []string{dispatchcontract.StateCancelled, dispatchcontract.StateFailed} {
		record := loadRun(t, root, reserve(t, root).InvocationID)
		record.State, record.CompletedAt = state, new(time.Now().UTC())
		record.Sandbox, record.IsolatedCreateIntent = agentdispatch.SandboxIsolated, true
		data, err := json.Marshal(record)
		require.NoError(t, err)
		freshnessWrite(t, runPath(root, record.ID), string(data))
		requireToolError(t, callMCPTool(t, session, ToolCancel, selectorInput{InvocationID: record.ID}), agentdispatch.ExitTargetFailure)
	}
}
