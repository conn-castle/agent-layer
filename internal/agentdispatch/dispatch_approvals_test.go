package agentdispatch

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/config"
)

// loadApprovalsTestProject loads a dispatch project and asserts the dispatch
// context is the inert one these tests assume, so an unexpected inherited
// environment or depth cannot silently change what is being measured.
func loadApprovalsTestProject(t *testing.T, root string) *config.ProjectConfig {
	t.Helper()
	project, stderr, env, depth, err := loadDispatchProject(root, io.Discard, []string{})
	if err != nil {
		t.Fatalf("load project: %v", err)
	}
	if stderr != io.Discard || len(env) != 0 || depth != 0 {
		t.Fatalf("unexpected dispatch context: stderr=%T env=%v depth=%d", stderr, env, depth)
	}
	return project
}

// dispatchCommandForMode builds one provider command for the given approvals mode.
func dispatchCommandForMode(t *testing.T, agent string, mode string, dispatchMode string) providerCommand {
	t.Helper()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project := loadApprovalsTestProject(t, root)
	project.Config.Approvals.Mode = mode
	target, ok := lookupTarget(agent)
	if !ok {
		t.Fatalf("%s target missing from registry", agent)
	}
	run, err := newDispatchRun(root, agent, supportedProviderVersions[agent], dispatchMode)
	if err != nil {
		t.Fatalf("new run: %v", err)
	}
	command, err := buildProviderCommand(target, project, []string{}, []byte("prompt"), "", "", false, dispatchMode, runtimeSessionID, run, io.Discard)
	if err != nil {
		t.Fatalf("build %s command: %v", agent, err)
	}
	if agent == AgentClaude && command.ClaudeYOLO != (mode == config.ApprovalModeYOLO) {
		t.Errorf("Claude %s/%s: ClaudeYOLO = %t", mode, dispatchMode, command.ClaudeYOLO)
	}
	return command
}

// dispatchArgsForMode builds one provider command for the given approvals mode
// and returns its argv joined for substring assertions.
func dispatchArgsForMode(t *testing.T, agent string, mode string, dispatchMode string) string {
	t.Helper()
	return strings.Join(dispatchCommandForMode(t, agent, mode, dispatchMode).Args, " ")
}

// TestDispatchGrantsWriteCapabilityOnlyWhenCommandsAreApproved pins the headless
// capability contract for every approvals mode. Both providers deny writes by
// default in their headless entry points (`codex exec` starts read-only, and
// `claude -p` denies Edit/Write), so without an explicit setting an approved
// command runs and then fails on its first write.
func TestDispatchGrantsWriteCapabilityOnlyWhenCommandsAreApproved(t *testing.T) {
	t.Parallel()
	cases := []struct {
		mode           string
		codexSandbox   string
		claudePermMode string
		grokSandbox    string
		allowCommands  bool
	}{
		{config.ApprovalModeNone, config.CodexSandboxReadOnly, claudePermissionModeDontAsk, grok.SandboxReadOnly, false},
		{config.ApprovalModeMCP, config.CodexSandboxReadOnly, claudePermissionModeDontAsk, grok.SandboxReadOnly, false},
		{config.ApprovalModeCommands, config.CodexSandboxWorkspaceWrite, claudePermissionModeAcceptEdits, grok.SandboxWorkspace, true},
		{config.ApprovalModeAll, config.CodexSandboxWorkspaceWrite, claudePermissionModeAcceptEdits, grok.SandboxWorkspace, true},
	}
	for _, testCase := range cases {
		for _, dispatchMode := range []string{dispatchModeFresh, dispatchModeResume} {
			codexArgs := dispatchArgsForMode(t, AgentCodex, testCase.mode, dispatchMode)
			wantCodex := "-c " + config.CodexSandboxModeKey + "=" + testCase.codexSandbox
			if !strings.Contains(codexArgs, wantCodex) {
				t.Errorf("Codex %s/%s args %q omitted %q", testCase.mode, dispatchMode, codexArgs, wantCodex)
			}
			if strings.Contains(codexArgs, config.CodexSandboxDangerFullAccess) {
				t.Errorf("Codex %s/%s args %q escalated to full access", testCase.mode, dispatchMode, codexArgs)
			}

			claudeArgs := dispatchArgsForMode(t, AgentClaude, testCase.mode, dispatchMode)
			wantClaude := "--permission-mode " + testCase.claudePermMode
			if !strings.Contains(claudeArgs, wantClaude) {
				t.Errorf("Claude %s/%s args %q omitted %q", testCase.mode, dispatchMode, claudeArgs, wantClaude)
			}
			if strings.Contains(claudeArgs, "--dangerously-skip-permissions") {
				t.Errorf("Claude %s/%s args %q skipped permissions outside yolo", testCase.mode, dispatchMode, claudeArgs)
			}

			grokCmd := dispatchCommandForMode(t, AgentGrok, testCase.mode, dispatchMode)
			gotSandbox, _ := clients.GetEnv(grokCmd.Env, grokSandboxEnv)
			if gotSandbox != testCase.grokSandbox {
				t.Errorf("Grok %s/%s GROK_SANDBOX=%q, want %q", testCase.mode, dispatchMode, gotSandbox, testCase.grokSandbox)
			}
			if !grokCmd.UseACP || grokCmd.ACP == nil || grokCmd.ACP.AllowCommands != testCase.allowCommands {
				t.Errorf("Grok %s/%s ACP config = %#v, want AllowCommands=%t", testCase.mode, dispatchMode, grokCmd.ACP, testCase.allowCommands)
			}
			if slices.Contains(grokCmd.Args, "--always-approve") {
				t.Errorf("Grok %s/%s passed --always-approve outside yolo: %v", testCase.mode, dispatchMode, grokCmd.Args)
			}

			museArgs := dispatchArgsForMode(t, AgentMuse, testCase.mode, dispatchMode)
			if !strings.Contains(museArgs, "--approval-judge off") {
				t.Errorf("Muse %s/%s args %q did not preserve human approval policy", testCase.mode, dispatchMode, museArgs)
			}
			if !strings.Contains(museArgs, "--user-input-auto-resolve") {
				t.Errorf("Muse %s/%s args %q did not bound request_user_input", testCase.mode, dispatchMode, museArgs)
			}
			for _, forbidden := range []string{"--yolo", "--disable-approval", "--disable-sandbox"} {
				if strings.Contains(museArgs, forbidden) {
					t.Errorf("Muse %s/%s args %q contained %s", testCase.mode, dispatchMode, museArgs, forbidden)
				}
			}
		}
	}
}

// TestYOLODispatchKeepsFullBypassWithoutSandboxDowngrade guards the one mode
// that already worked, so filling in the other modes cannot narrow it.
func TestYOLODispatchKeepsFullBypassWithoutSandboxDowngrade(t *testing.T) {
	t.Parallel()
	for _, dispatchMode := range []string{dispatchModeFresh, dispatchModeResume} {
		codexArgs := dispatchArgsForMode(t, AgentCodex, config.ApprovalModeYOLO, dispatchMode)
		for _, want := range []string{"approval_policy=never", config.CodexSandboxModeKey + "=" + config.CodexSandboxDangerFullAccess, "web_search=live"} {
			if !strings.Contains(codexArgs, want) {
				t.Errorf("Codex yolo/%s args %q omitted %q", dispatchMode, codexArgs, want)
			}
		}
		if strings.Contains(codexArgs, config.CodexSandboxWorkspaceWrite) {
			t.Errorf("Codex yolo/%s args %q downgraded the sandbox", dispatchMode, codexArgs)
		}

		claudeArgs := dispatchArgsForMode(t, AgentClaude, config.ApprovalModeYOLO, dispatchMode)
		if !strings.Contains(claudeArgs, "--dangerously-skip-permissions") {
			t.Errorf("Claude yolo/%s args %q dropped the bypass flag", dispatchMode, claudeArgs)
		}
		// bypassPermissions already allows everything; a narrower mode or an
		// allowlist would only re-introduce prompts yolo exists to remove.
		if strings.Contains(claudeArgs, "--permission-mode") || strings.Contains(claudeArgs, "--allowedTools") {
			t.Errorf("Claude yolo/%s args %q constrained a full bypass", dispatchMode, claudeArgs)
		}

		grokCmd := dispatchCommandForMode(t, AgentGrok, config.ApprovalModeYOLO, dispatchMode)
		if !slices.Contains(grokCmd.Args, "--always-approve") {
			t.Errorf("Grok yolo/%s args %v dropped --always-approve", dispatchMode, grokCmd.Args)
		}
		if gotSandbox, present := clients.GetEnv(grokCmd.Env, grokSandboxEnv); present && gotSandbox != "" {
			t.Errorf("Grok yolo/%s set GROK_SANDBOX=%q", dispatchMode, gotSandbox)
		}

		museArgs := dispatchArgsForMode(t, AgentMuse, config.ApprovalModeYOLO, dispatchMode)
		if !strings.Contains(museArgs, "--yolo") || strings.Contains(museArgs, "--approval-judge") {
			t.Errorf("Muse yolo/%s args %q did not use only native yolo", dispatchMode, museArgs)
		}
		if !strings.Contains(museArgs, "--user-input-auto-resolve") {
			t.Errorf("Muse yolo/%s args %q did not bound request_user_input", dispatchMode, museArgs)
		}
	}
}

func TestMuseDispatchObservesApprovalsOnlyOutsideYOLO(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project := loadApprovalsTestProject(t, root)
	target, ok := lookupTarget(AgentMuse)
	if !ok {
		t.Fatal("Muse target missing from registry")
	}
	for _, testCase := range []struct {
		mode string
		want bool
	}{
		{mode: config.ApprovalModeNone, want: true},
		{mode: config.ApprovalModeMCP, want: true},
		{mode: config.ApprovalModeCommands, want: true},
		{mode: config.ApprovalModeAll, want: true},
		{mode: config.ApprovalModeYOLO, want: false},
	} {
		project.Config.Approvals.Mode = testCase.mode
		run, err := newDispatchRun(root, AgentMuse, supportedProviderVersions[AgentMuse], dispatchModeFresh)
		if err != nil {
			t.Fatalf("new %s run: %v", testCase.mode, err)
		}
		env := []string{"XDG_CONFIG_HOME=/native/config", "XDG_DATA_HOME=/native/data"}
		command, err := buildProviderCommand(target, project, env, []byte("prompt"), "", "", false, dispatchModeFresh, runtimeSessionID, run, io.Discard)
		if err != nil {
			t.Fatalf("build %s Muse command: %v", testCase.mode, err)
		}
		if strings.Join(command.Env, "\n") != strings.Join(env, "\n") {
			t.Fatalf("Muse changed caller environment: %v", command.Env)
		}
		if command.ObserveMuseApprovals != testCase.want {
			t.Errorf("Muse %s approval observer = %t, want %t", testCase.mode, command.ObserveMuseApprovals, testCase.want)
		}
	}
}

// TestClaudeDispatchDeliversApprovalsOnCommandLine covers the reason dispatch
// cannot rely on the generated settings file: Claude applies a project's
// permissions.allow rules only after the workspace trust dialog is accepted,
// and that dialog never appears under --print.
func TestClaudeDispatchDeliversApprovalsOnCommandLine(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project := loadApprovalsTestProject(t, root)
	enabled := true
	project.Config.Approvals.Mode = config.ApprovalModeAll
	project.CommandsAllow = []string{"git status", "npm test"}
	project.Config.MCP.Servers = append(project.Config.MCP.Servers,
		config.MCPServer{ID: "custom-server", Enabled: &enabled, Command: "custom-mcp"},
		config.MCPServer{ID: "docs.internal", Enabled: &enabled, Command: "docs-mcp"},
	)

	target, ok := lookupTarget(AgentClaude)
	if !ok {
		t.Fatal("Claude target missing from registry")
	}
	run, err := newDispatchRun(root, AgentClaude, supportedProviderVersions[AgentClaude], dispatchModeFresh)
	if err != nil {
		t.Fatalf("new run: %v", err)
	}
	command, err := buildProviderCommand(target, project, []string{}, []byte("prompt"), "", "", false, dispatchModeFresh, runtimeSessionID, run, io.Discard)
	if err != nil {
		t.Fatalf("build Claude command: %v", err)
	}

	// Claude names a server's tools with its normalized name, so the dotted ID
	// must be granted as docs_internal for the rule to match.
	for _, want := range []string{"Bash(git status:*)", "Bash(npm test:*)", "mcp__custom-server__*", "mcp__docs_internal__*"} {
		if !argPairPresent(command.Args, "--allowedTools", want) {
			t.Errorf("Claude args %v omitted --allowedTools %q", command.Args, want)
		}
	}

	// A pattern containing a comma must survive intact; a comma-joined list
	// would split it into two unusable rules.
	project.CommandsAllow = []string{"awk -F, {print}"}
	project.Config.MCP.Servers = nil
	command, err = buildProviderCommand(target, project, []string{}, []byte("prompt"), "", "", false, dispatchModeFresh, runtimeSessionID, run, io.Discard)
	if err != nil {
		t.Fatalf("build Claude command with comma pattern: %v", err)
	}
	if !argPairPresent(command.Args, "--allowedTools", "Bash(awk -F, {print}:*)") {
		t.Errorf("Claude args %v split a comma-bearing command pattern", command.Args)
	}
}

// TestGrokDispatchKeepsConfiguredMCPServerIDs verifies Grok ACP retains
// configured project MCP server IDs verbatim for permission matching.
func TestGrokDispatchKeepsConfiguredMCPServerIDs(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project := loadApprovalsTestProject(t, root)
	enabled := true
	project.Config.Approvals.Mode = config.ApprovalModeMCP
	project.Config.MCP.Servers = append(project.Config.MCP.Servers,
		config.MCPServer{ID: "docs.internal", Enabled: &enabled, Command: "docs-mcp"},
	)

	target, ok := lookupTarget(AgentGrok)
	if !ok {
		t.Fatal("Grok target missing from registry")
	}
	run, err := newDispatchRun(root, AgentGrok, supportedProviderVersions[AgentGrok], dispatchModeFresh)
	if err != nil {
		t.Fatalf("new run: %v", err)
	}
	command, err := buildProviderCommand(target, project, []string{}, []byte("prompt"), "", "", false, dispatchModeFresh, runtimeSessionID, run, io.Discard)
	if err != nil {
		t.Fatalf("build Grok command: %v", err)
	}
	if !command.UseACP || command.ACP == nil || !command.ACP.AllowMCP || !slices.Contains(command.ACP.ProjectMCPServers, "docs.internal") {
		t.Errorf("Grok ACP config %#v omitted AllowMCP/docs.internal", command.ACP)
	}
}

// TestDispatchRespectsExplicitProviderPermissionPins keeps provider-native
// passthrough authoritative so a project can still choose its own policy.
func TestDispatchRespectsExplicitProviderPermissionPins(t *testing.T) {
	t.Parallel()
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project := loadApprovalsTestProject(t, root)
	project.Config.Approvals.Mode = config.ApprovalModeAll
	project.CommandsAllow = []string{"git status"}
	project.Config.Agents.Codex.AgentSpecific = config.ProviderPassthrough{
		config.CodexSandboxModeKey: config.CodexSandboxReadOnly,
	}
	project.Config.Agents.Claude.AgentSpecific = config.ProviderPassthrough{
		claudePermissionsPassthroughKey: map[string]any{claudeDefaultModePassthroughKey: "plan"},
	}
	run, err := newDispatchRun(root, AgentClaude, supportedProviderVersions[AgentClaude], dispatchModeFresh)
	if err != nil {
		t.Fatalf("new run: %v", err)
	}

	codexTarget, _ := lookupTarget(AgentCodex)
	codexCommand, err := buildProviderCommand(codexTarget, project, []string{}, []byte("prompt"), "", "", false, dispatchModeFresh, runtimeSessionID, run, io.Discard)
	if err != nil {
		t.Fatalf("build Codex command: %v", err)
	}
	if strings.Contains(strings.Join(codexCommand.Args, " "), config.CodexSandboxModeKey+"=") {
		t.Errorf("Codex args %v overrode a pinned sandbox_mode", codexCommand.Args)
	}

	claudeTarget, _ := lookupTarget(AgentClaude)
	claudeCommand, err := buildProviderCommand(claudeTarget, project, []string{}, []byte("prompt"), "", "", false, dispatchModeFresh, runtimeSessionID, run, io.Discard)
	if err != nil {
		t.Fatalf("build Claude command: %v", err)
	}
	claudeArgs := strings.Join(claudeCommand.Args, " ")
	if strings.Contains(claudeArgs, "--permission-mode") {
		t.Errorf("Claude args %q overrode a pinned permissions.defaultMode", claudeArgs)
	}
	// The pinned mode replaces only the mode. The allowlist still has to reach
	// the CLI, because the settings file it lives in stays untrusted under -p.
	if !argPairPresent(claudeCommand.Args, "--allowedTools", "Bash(git status:*)") {
		t.Errorf("Claude args %v dropped the allowlist alongside a pinned mode", claudeCommand.Args)
	}
}

// claudeStreamEvents runs one Claude JSONL record through the production path.
// It goes through reduceStructuredTestEvent, which parses with the selective
// parser rather than encoding/json; the two disagree on shape for nested
// fields, so a reducer change has to be proven against the parser that
// actually feeds it.
func claudeStreamEvents(t *testing.T, record string) []providerEvent {
	t.Helper()
	events, err := reduceStructuredTestEvent(AgentClaude, runtimeSessionID, []byte(record))
	if err != nil {
		t.Fatalf("read structured events: %v", err)
	}
	return events
}

// TestClaudeDeniedToolCallsFailDispatch covers the silent-failure case: Claude
// reports a run whose tool calls were denied as a success, with is_error false
// and a fluent final answer, so accepting that answer would report work that
// never happened as complete.
func TestClaudeDeniedToolCallsFailDispatch(t *testing.T) {
	t.Parallel()
	denied := claudeStreamEvents(t, `{"type":"result","session_id":"`+runtimeSessionID+`","is_error":false,`+
		`"result":"I attempted to create hello.txt, but the write needs your permission.",`+
		`"permission_denials":[{"tool_name":"Write","tool_use_id":"toolu_01"}]}`)
	var failure *providerEvent
	for index, event := range denied {
		if event.Kind == eventFailure {
			failure = &denied[index]
		}
		if event.Kind == eventComplete {
			t.Fatalf("denied result completed the dispatch: %#v", denied)
		}
	}
	if failure == nil {
		t.Fatalf("denied result events = %#v, want a failure", denied)
	}
	if !strings.Contains(failure.Reason, "Write") {
		t.Errorf("failure reason %q did not name the denied tool", failure.Reason)
	}

	// The denied tool name is an example, not the signal. A denial reported
	// without one still has to fail, or a provider change that drops the field
	// would silently restore the success this test exists to prevent.
	unnamed := claudeStreamEvents(t, `{"type":"result","session_id":"`+runtimeSessionID+`","is_error":false,`+
		`"result":"I could not create hello.txt.","permission_denials":[{"tool_use_id":"toolu_01"}]}`)
	for _, event := range unnamed {
		if event.Kind == eventComplete {
			t.Fatalf("denial without a tool name completed the dispatch: %#v", unnamed)
		}
	}
	if !slices.ContainsFunc(unnamed, func(event providerEvent) bool { return event.Kind == eventFailure }) {
		t.Fatalf("denial without a tool name events = %#v, want a failure", unnamed)
	}

	// Claude reports an empty list on a clean run, which must stay a success or
	// every dispatch would fail.
	clean := claudeStreamEvents(t, `{"type":"result","session_id":"`+runtimeSessionID+`","is_error":false,`+
		`"result":"Created hello.txt.","permission_denials":[]}`)
	var answer string
	for _, event := range clean {
		if event.Kind == eventFailure {
			t.Fatalf("clean result produced a failure: %#v", clean)
		}
		if event.Kind == eventAnswer {
			answer = event.Answer
		}
	}
	if answer != "Created hello.txt." {
		t.Errorf("clean result answer = %q, want the final answer", answer)
	}
}

func TestClaudeSafetyCheckDenials(t *testing.T) {
	t.Parallel()
	const (
		session = `"session_id":"` + runtimeSessionID + `"`
		safety  = `"decision_reason_type":"safetyCheck",`
		a       = `{"tool_name":"Bash","tool_use_id":"a","tool_input":{"tool_use_id":"x"}}`
		b       = `{"tool_use_id":"b"}`
		blocked = "Claude denied"
	)
	denied := func(id, reason string) string {
		return `{"type":"system","subtype":"permission_denied","tool_name":"Bash","tool_use_id":"` + id + `",` + reason + session + `}` + "\n"
	}
	result := func(entries string) string {
		return `{"type":"result","is_error":false,"result":"done","permission_denials":[` + entries + `],` + session + `}` + "\n"
	}
	first, second := denied("a", safety), denied("b", safety)
	rule := denied("b", `"decision_reason_type":"rule",`)
	both := result(a + "," + b)
	success := first + second + both
	check := func(t *testing.T, yolo bool, stream, wantEvents, wantFailure string) {
		t.Helper()
		var got []string
		var failure string
		err := readStructuredEventsWithSessionMCP(strings.NewReader(stream), io.Discard, AgentClaude, runtimeSessionID, false, yolo, nil, func(event providerEvent) error {
			if d := event.ToleratedDenial; d != nil {
				if d.ToolName != "Bash" || d.ReasonType != "safetyCheck" {
					t.Errorf("tolerated denial = %#v", d)
				}
				got = append(got, d.ToolUseID)
			}
			if event.Kind == eventComplete || event.Kind == eventFailure {
				got = append(got, event.Kind)
				failure = event.Reason
			}
			return nil
		}, nil)
		if err != nil || strings.Join(got, " ") != wantEvents || !strings.Contains(failure, wantFailure) {
			t.Errorf("got events %q, failure %q, error %v, want %q with %q", got, failure, err, wantEvents, wantFailure)
		}
	}
	notification := strings.Replace(result(a), `"result":"done"`, `"result":"","origin":{"kind":"task-notification"},"num_turns":0`, 1)
	check(t, true, notification, "failure", blocked)
	check(t, true, first+strings.Replace(notification, `"result":""`, `"result":"ci passed"`, 1)+result(""), "a complete", "")
	check(t, true, first+strings.Replace(notification, runtimeSessionID, "other", 1), "a failure", "session ID")
	check(t, true, first+strings.Replace(notification, `"num_turns":0`, `"num_turns":1`, 1), "a failure", "final answer")
	check(t, true, success, "a b complete", "")
	check(t, false, success, "failure", blocked)
	check(t, false, first+result(""), "failure", blocked)
	check(t, true, first+result(a)+second+result(b), "a complete b complete", "")
	check(t, true, success+rule+result(""), "a b complete failure", blocked)
	check(t, true, result("")+rule, "complete failure", blocked)
	check(t, true, rule, "", "")
	check(t, true, strings.Replace(success, "done", "", 1), "a b failure", "final answer")
	check(t, true, first+second+strings.Replace(both, runtimeSessionID, "other", 1), "a b failure", "session ID")
	for name, stream := range map[string]string{
		"other last":            first + rule + both,
		"other first":           first + rule + result(b+","+a),
		"missing reason":        denied("a", "") + result(a),
		"unlisted rule":         first + rule + result(a),
		"unlisted safety check": first + second + result(a),
		"empty list":            rule + result(""),
		"pending task":          `{"type":"system","subtype":"task_started","task_id":"t"}` + "\n" + result("") + rule,
		"missing event":         first + both,
		"other session":         strings.Replace(first, runtimeSessionID, "other", 1) + result(a),
		"session array":         strings.Replace(first, session, `"session_id":["`+runtimeSessionID+`"]`, 1) + result(a),
		"missing ID":            first + result(`{},`+a),
		"malformed ID":          first + result(`{"tool_use_id":["a"]}`),
		"malformed list":        first + strings.Replace(result(a), "["+a+"]", a, 1),
	} {
		t.Run(name, func(t *testing.T) { check(t, true, stream, "failure", blocked) })
	}
}

// argPairPresent reports whether args contains flag immediately followed by value.
func argPairPresent(args []string, flag string, value string) bool {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == flag && args[index+1] == value {
			return true
		}
	}
	return false
}
