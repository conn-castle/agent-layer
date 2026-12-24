package agentdispatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

// TestProviderCommandArgv pins each provider's complete argv for fresh and
// resumed runs. FRESH: and RESUME: mark arguments present only in that mode.
func TestProviderCommandArgv(t *testing.T) {
	templates := map[string]string{
		AgentClaude:      "--print --output-format stream-json --verbose --include-partial-messages FRESH:--session-id RESUME:--resume SESSION --model argv-model --effort argv-effort --dangerously-skip-permissions",
		AgentCodex:       "exec RESUME:resume --json RESUME:SESSION --model argv-model -c model_reasoning_effort=argv-effort -c approval_policy=never -c sandbox_mode=danger-full-access -c web_search=live -",
		AgentAntigravity: "acp --stdio --gemini_dir=ROOT/.agy --dangerously-skip-permissions",
		AgentGrok:        "--no-auto-update agent --no-leader --model argv-model --reasoning-effort argv-effort --always-approve stdio",
		AgentMuse:        "exec --json --prompt-file PROMPT --workspace ROOT --trust-workspace --session-id SESSION --user-input-auto-resolve --model argv-model --reasoning-effort argv-effort --yolo",
	}
	for agent, template := range templates {
		for _, mode := range []string{dispatchModeFresh, dispatchModeResume} {
			t.Run(agent+"/"+mode, func(t *testing.T) {
				root := t.TempDir()
				project := &config.ProjectConfig{Root: root}
				project.Config.Approvals.Mode = config.ApprovalModeYOLO
				run, err := newDispatchRun(root, agent, supportedProviderVersions[agent], mode)
				if err != nil {
					t.Fatal(err)
				}
				target, _ := lookupTarget(agent)
				command, err := buildProviderCommand(target, project, []string{"TEST_ENV=kept"}, []byte("argv-prompt"), "argv-model", "argv-effort", false, mode, runtimeSessionID, run, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				placeholders := strings.NewReplacer("ROOT", root, "SESSION", runtimeSessionID, "PROMPT", filepath.Join(run.Dir, "prompt.txt"), "LOG", filepath.Join(run.Dir, "antigravity.log"))
				var want []string
				for _, arg := range strings.Fields(template) {
					if rest, ok := strings.CutPrefix(arg, "FRESH:"); ok {
						if mode != dispatchModeFresh {
							continue
						}
						arg = rest
					}
					if rest, ok := strings.CutPrefix(arg, "RESUME:"); ok {
						if mode != dispatchModeResume {
							continue
						}
						arg = rest
					}
					want = append(want, placeholders.Replace(arg))
				}
				if !slices.Equal(command.Args, want) {
					t.Fatalf("argv = %q, want %q", command.Args, want)
				}
				wantACP := agent == AgentAntigravity || agent == AgentGrok
				if command.Path != target.Binary || command.Provider != agent || command.RunMode != mode || command.SessionID != runtimeSessionID || command.LogPath != "" || command.UseACP != wantACP || (wantACP && command.ACP == nil) || command.ClaudeLineage || command.ObserveMuseApprovals {
					t.Fatalf("command metadata = %#v", command)
				}
			})
		}
	}
}

// TestProviderCommandResolvesModelAndEffort covers when an omitted model or
// effort inherits the configured value: never when the target is pinned
// (except Antigravity's model), and never past a provider passthrough key,
// even an empty one.
func TestProviderCommandResolvesModelAndEffort(t *testing.T) {
	type resolved struct{ model, effort string }
	rows := []struct {
		name                string
		model, effort       string
		pinned, passthrough bool
		want                map[string]resolved
	}{
		{name: "explicit wins", model: " explicit-model ", effort: " explicit-effort ", pinned: true, passthrough: true, want: map[string]resolved{
			AgentClaude: {"explicit-model", "explicit-effort"}, AgentCodex: {"explicit-model", "explicit-effort"}, AgentAntigravity: {"explicit-model", "explicit-effort"},
			AgentGrok: {"explicit-model", "explicit-effort"}, AgentMuse: {"explicit-model", "explicit-effort"},
		}},
		{name: "whitespace inherits", model: " \t ", effort: " ", want: map[string]resolved{
			AgentClaude: {"configured-model", "configured-effort"}, AgentCodex: {"configured-model", "configured-effort"}, AgentAntigravity: {"configured-model", ""},
			AgentGrok: {"configured-model", "configured-effort"}, AgentMuse: {"configured-model", "configured-effort"},
		}},
		{name: "pinned target", pinned: true, want: map[string]resolved{
			AgentClaude: {}, AgentCodex: {}, AgentAntigravity: {"configured-model", ""}, AgentGrok: {}, AgentMuse: {},
		}},
		{name: "passthrough keys", passthrough: true, want: map[string]resolved{
			AgentClaude: {"configured-model", ""}, AgentCodex: {}, AgentAntigravity: {"configured-model", ""},
			AgentGrok: {"configured-model", "configured-effort"}, AgentMuse: {"configured-model", "configured-effort"},
		}},
	}
	for _, row := range rows {
		for agent, want := range row.want {
			t.Run(row.name+"/"+agent, func(t *testing.T) {
				root := t.TempDir()
				project := &config.ProjectConfig{Root: root}
				project.Config.Approvals.Mode = config.ApprovalModeYOLO
				agents := &project.Config.Agents
				agents.Claude.Model, agents.Claude.ReasoningEffort = " configured-model ", " configured-effort "
				agents.Codex.Model, agents.Codex.ReasoningEffort = " configured-model ", " configured-effort "
				agents.Antigravity.Model = " configured-model "
				agents.Grok.Model, agents.Grok.ReasoningEffort = " configured-model ", " configured-effort "
				agents.Muse.Model, agents.Muse.ReasoningEffort = " configured-model ", " configured-effort "
				if row.passthrough {
					agents.Claude.AgentSpecific = map[string]any{"effortLevel": ""}
					agents.Codex.AgentSpecific = map[string]any{config.CodexModelKey: "", config.CodexReasoningEffortKey: ""}
				}
				run, err := newDispatchRun(root, agent, supportedProviderVersions[agent], dispatchModeFresh)
				if err != nil {
					t.Fatal(err)
				}
				target, _ := lookupTarget(agent)
				command, err := buildProviderCommand(target, project, nil, []byte("resolution prompt"), row.model, row.effort, row.pinned, dispatchModeFresh, runtimeSessionID, run, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				if command.Model != want.model || command.Effort != want.effort {
					t.Fatalf("resolved model %q effort %q, want %q %q", command.Model, command.Effort, want.model, want.effort)
				}
				if agent != AgentAntigravity && slices.Contains(command.Args, "--model") != (want.model != "") {
					t.Fatalf("argv %q does not match resolved model %q", command.Args, want.model)
				}
			})
		}
	}
}

func TestProviderCommandRequiresFreshSessionBeforeStagingPrompt(t *testing.T) {
	for _, provider := range []struct{ agent, name string }{{AgentClaude, "Claude"}, {AgentMuse, "Muse"}} {
		t.Run(provider.agent, func(t *testing.T) {
			root := t.TempDir()
			run := &dispatchRun{Dir: root}
			target, _ := lookupTarget(provider.agent)
			_, err := buildProviderCommand(target, &config.ProjectConfig{Root: root}, nil, []byte("prompt"), "", "", false, dispatchModeFresh, "", run, io.Discard)
			requireDispatchExitCode(t, err, ExitConfig)
			if err.Error() != "new "+provider.name+" dispatch requires a caller-assigned session ID" {
				t.Fatalf("missing session error = %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, "prompt.txt")); !os.IsNotExist(err) {
				t.Fatalf("prompt staged without session ID: %v", err)
			}
		})
	}
}

func TestClaudeLineageCapabilityGatesFreshAndResumeCommands(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project, stderr, env, depth, err := loadDispatchProject(root, io.Discard, []string{})
	if err != nil {
		t.Fatal(err)
	}
	if stderr != io.Discard || len(env) != 0 || depth != 0 {
		t.Fatalf("unexpected dispatch context: stderr=%T env=%v depth=%d", stderr, env, depth)
	}
	target, ok := lookupTarget(AgentClaude)
	if !ok {
		t.Fatal("Claude target missing")
	}
	for _, providerVersion := range []string{"2.1.207", "2.1.210", "2.1.211", "2.1.212"} {
		for _, mode := range []string{dispatchModeFresh, dispatchModeResume} {
			t.Run(providerVersion+"/"+mode, func(t *testing.T) {
				run, runErr := newDispatchRun(root, AgentClaude, providerVersion, mode)
				if runErr != nil {
					t.Fatal(runErr)
				}
				command, commandErr := buildProviderCommand(target, project, nil, []byte("prompt"), "", "", false, mode, runtimeSessionID, run, io.Discard)
				if commandErr != nil {
					t.Fatal(commandErr)
				}
				want := providerVersion == "2.1.211" || providerVersion == "2.1.212"
				if got := slices.Contains(command.Args, "--forward-subagent-text"); got != want || command.ClaudeLineage != want {
					t.Fatalf("command lineage gate = args:%t bit:%t, want %t: %#v", got, command.ClaudeLineage, want, command.Args)
				}
				if got := run.Record.LineagePath != ""; got != want {
					t.Fatalf("lineage path present = %t, want %t", got, want)
				}
			})
		}
	}
	if _, err := newDispatchRun(root, AgentClaude, "malformed", dispatchModeFresh); err == nil {
		t.Fatal("malformed Claude version created a run")
	}
	if supportedProviderVersions[AgentClaude] != claudeTestedVersion {
		t.Fatalf("Claude tested baseline changed to %q", supportedProviderVersions[AgentClaude])
	}
}

func buildClaudeCommandWithEnvSetting(setting any, inherited []string) (providerCommand, error) {
	project := &config.ProjectConfig{}
	project.Config.Agents.Claude.AgentSpecific = config.ProviderPassthrough{"env": setting}
	run := &dispatchRun{Record: RunRecord{ProviderVersion: supportedProviderVersions[AgentClaude]}}
	target, _ := lookupTarget(AgentClaude)
	return buildProviderCommand(target, project, dispatchEnvironment(inherited, project, run, 2, 3), nil, "", "", false, dispatchModeFresh, runtimeSessionID, run, io.Discard)
}

func TestClaudeDispatchStartupEnvironmentPrecedenceAndBoundaries(t *testing.T) {
	const configured = "configured-fixture"
	// Protected keys keep their managed or inherited value.
	want := map[string][]string{
		"AL_DISPATCH_ACTIVE":                   {"2"},
		"AL_DISPATCH_MAX_DEPTH":                {"3"},
		"HERDR_OTHER":                          nil,
		"GIT_DIR":                              nil,
		"CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS": {"0"},
		"CLAUDE_CONFIG_DIR":                    {"/inherited"},
		"CLAUDE_SECURESTORAGE_CONFIG_DIR":      {"/inherited"},
		"HOME":                                 {"/inherited"},
		"LD_LIBRARY_PATH":                      {"/inherited"},
		"DYLD_LIBRARY_PATH":                    {"/inherited"},
	}
	setting := map[string]any{"DISPATCH_FIXTURE_NEW": configured, "DISPATCH_FIXTURE_CLEAR": ""}
	inherited := []string{"DISPATCH_FIXTURE_CLEAR=/inherited"}
	for key := range want {
		setting[key] = configured
		inherited = append(inherited, key+"=/inherited")
	}
	want["DISPATCH_FIXTURE_NEW"], want["DISPATCH_FIXTURE_CLEAR"] = []string{configured}, []string{""}
	command, err := buildClaudeCommandWithEnvSetting(setting, inherited)
	if err != nil {
		t.Fatal(err)
	}
	for key, values := range want {
		if got := envValues(command.Env, key); !slices.Equal(got, values) {
			t.Errorf("worker environment %s = %q, want %q", key, got, values)
		}
	}
}

func TestClaudeDispatchRejectsMalformedStartupEnvironment(t *testing.T) {
	const value = "malformed-fixture"
	for name, setting := range map[string]any{
		"non-table":    value,
		"non-string":   map[string]any{"FIXTURE": []any{value}},
		"invalid key":  map[string]any{"BAD=KEY": value},
		"NUL in value": map[string]any{"FIXTURE": value + "\x00"},
	} {
		_, err := buildClaudeCommandWithEnvSetting(setting, nil)
		requireDispatchExitCode(t, err, ExitConfig)
		if msg := err.Error(); !strings.Contains(msg, "agents.claude.agent_specific.env") || strings.Contains(msg, value) {
			t.Errorf("%s: unexpected diagnostic %q", name, msg)
		}
	}
}

func TestClaudeDispatchPrintBackgroundWaitCeilingIsAuthoritative(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	project, stderr, env, depth, err := loadDispatchProject(root, io.Discard, []string{})
	if err != nil {
		t.Fatalf("load project: %v", err)
	}
	if stderr != io.Discard || len(env) != 0 || depth != 0 {
		t.Fatalf("unexpected dispatch context: stderr=%T env=%v depth=%d", stderr, env, depth)
	}
	claudeTarget, ok := lookupTarget(AgentClaude)
	if !ok {
		t.Fatal("Claude target missing from registry")
	}

	tests := []struct {
		name          string
		mode          string
		baseEnv       []string
		projectValue  string
		inputKeyCount int
		depth         int
	}{
		{
			name:          "fresh replaces project value",
			mode:          dispatchModeFresh,
			projectValue:  "600000",
			inputKeyCount: 1,
		},
		{
			name:          "resume replaces duplicate caller values",
			mode:          dispatchModeResume,
			baseEnv:       []string{claudePrintBackgroundWaitCeilingEnv + "=600000", claudePrintBackgroundWaitCeilingEnv + "=1"},
			projectValue:  "900000",
			inputKeyCount: 2,
		},
		{
			name:    "depth two dispatch removes every HerdR value",
			baseEnv: []string{"HERDR_ENV=1", "HERDR_SOCKET_PATH=/socket", "HERDR_PANE_ID=w1:p1", "HERDR_OTHER=fixture"},
			depth:   2,
		},
		{
			name:    "depth three dispatch removes every HerdR value",
			baseEnv: []string{"HERDR_ENV=1", "HERDR_SOCKET_PATH=/socket", "HERDR_PANE_ID=w1:p1", "HERDR_OTHER=fixture"},
			depth:   3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			project.Env = map[string]string{claudePrintBackgroundWaitCeilingEnv: tt.projectValue}
			run, err := newDispatchRun(root, AgentClaude, supportedProviderVersions[AgentClaude], tt.mode)
			if err != nil {
				t.Fatalf("new dispatch run: %v", err)
			}
			depth := tt.depth
			if depth == 0 {
				depth = 1
			}
			childEnv := dispatchEnvironment(tt.baseEnv, project, run, depth, 3)
			for _, entry := range childEnv {
				if strings.HasPrefix(entry, "HERDR_") {
					t.Fatalf("dispatched environment retained HerdR value %q", entry)
				}
			}
			if got := envValues(childEnv, clients.EnvDispatchActive); len(got) != 1 || got[0] != strconv.Itoa(depth) {
				t.Fatalf("dispatch depth marker = %#v, want %d", got, depth)
			}
			if got := len(envValues(childEnv, claudePrintBackgroundWaitCeilingEnv)); got != tt.inputKeyCount {
				t.Fatalf("dispatch environment %q entries = %d, want %d: %#v", claudePrintBackgroundWaitCeilingEnv, got, tt.inputKeyCount, childEnv)
			}
			command, err := buildProviderCommand(claudeTarget, project, childEnv, []byte("prompt"), "", "", false, tt.mode, runtimeSessionID, run, io.Discard)
			if err != nil {
				t.Fatalf("build Claude command: %v", err)
			}
			if values := envValues(command.Env, claudePrintBackgroundWaitCeilingEnv); len(values) != 1 || values[0] != claudePrintBackgroundWaitCeilingValue {
				t.Fatalf("Claude environment %q entries = %#v, want exactly [%q]", claudePrintBackgroundWaitCeilingEnv, values, claudePrintBackgroundWaitCeilingValue)
			}
		})
	}

	for _, agent := range []string{AgentCodex, AgentAntigravity} {
		t.Run(agent+" does not receive Claude override", func(t *testing.T) {
			target, ok := lookupTarget(agent)
			if !ok {
				t.Fatalf("%s target missing from registry", agent)
			}
			run, err := newDispatchRun(root, agent, supportedProviderVersions[agent], dispatchModeFresh)
			if err != nil {
				t.Fatalf("new dispatch run: %v", err)
			}
			command, err := buildProviderCommand(target, project, []string{"KEEP=1"}, []byte("prompt"), "", "", false, dispatchModeFresh, "", run, io.Discard)
			if err != nil {
				t.Fatalf("build %s command: %v", agent, err)
			}
			if values := envValues(command.Env, claudePrintBackgroundWaitCeilingEnv); len(values) != 0 {
				t.Fatalf("%s environment unexpectedly includes %q: %#v", agent, claudePrintBackgroundWaitCeilingEnv, values)
			}
		})
	}
}

func envValues(env []string, key string) []string {
	prefix := key + "="
	values := make([]string, 0, 1)
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			values = append(values, strings.TrimPrefix(entry, prefix))
		}
	}
	return values
}

// reduceStructuredTestEvent routes one raw provider record through the whole
// production path — the selective parser and then the per-provider reducer —
// so reducer contracts stay testable from raw JSON fixtures.
//
// It must not parse with encoding/json. The selective parser retains only the
// fields in retainedStructuredPath and does not extend the path for array
// elements, so the two produce different shapes for nested fields: a record
// encoding/json turns into a []any can reach the reducer as a map. A reducer
// test fed by encoding/json therefore proves nothing about the input the
// reducer actually receives.
func reduceStructuredTestEvent(agent string, expectedSession string, raw []byte) ([]providerEvent, error) {
	var events []providerEvent
	if err := readStructuredEventsWithLineage(bytes.NewReader(append(raw, '\n')), io.Discard, agent, expectedSession, false, func(event providerEvent) error {
		events = append(events, event)
		return nil
	}, nil); err != nil {
		return nil, err
	}
	return events, nil
}

func TestStructuredEventsRejectChangedProviderContracts(t *testing.T) {
	claudeEvents, err := reduceStructuredTestEvent(AgentClaude, runtimeSessionID, []byte(`{"type":"result","session_id":"22222222-2222-4222-8222-222222222222","is_error":false}`))
	if err != nil || len(claudeEvents) != 1 || claudeEvents[0].Kind != eventFailure {
		t.Fatalf("Claude events = %#v, %v", claudeEvents, err)
	}
	codexEvents, err := reduceStructuredTestEvent(AgentCodex, "", []byte(`{"type":"item.completed","item":{"type":"agent_message","text":"final answer"}}`))
	if err != nil || len(codexEvents) != 1 || codexEvents[0].Answer != "final answer" {
		t.Fatalf("Codex events = %#v, %v", codexEvents, err)
	}
	progressEvents, err := reduceStructuredTestEvent(AgentCodex, "", []byte(`{"type":"item.completed","item":{"type":"command_execution","command":"pwd"}}`))
	if err != nil || len(progressEvents) != 1 || progressEvents[0].Kind != eventProgress || progressEvents[0].Activity != "item.completed" {
		t.Fatalf("Codex non-agent item.completed events = %#v, %v", progressEvents, err)
	}
	flatEvents, err := reduceStructuredTestEvent(AgentCodex, "", []byte(`{"type":"agent_message","message":"compatible answer"}`))
	if err != nil || len(flatEvents) != 1 || flatEvents[0].Answer != "compatible answer" {
		t.Fatalf("Codex flat compatibility events = %#v, %v", flatEvents, err)
	}
	escapedSlashEvents, err := reduceStructuredTestEvent(AgentCodex, "", []byte(`{"type":"agent_message","message":"https:\/\/example.com\/answer"}`))
	if err != nil || len(escapedSlashEvents) != 1 || escapedSlashEvents[0].Answer != "https://example.com/answer" {
		t.Fatalf("Codex escaped-slash events = %#v, %v", escapedSlashEvents, err)
	}
	failureEvents, err := reduceStructuredTestEvent(AgentCodex, "", []byte(`{"type":"turn.failed","error":{"message":"model quota exhausted"}}`))
	if err != nil || len(failureEvents) != 1 || failureEvents[0].Kind != eventFailure || failureEvents[0].Reason != "model quota exhausted" {
		t.Fatalf("Codex nested failure events = %#v, %v", failureEvents, err)
	}
	stringFailureEvents, err := reduceStructuredTestEvent(AgentCodex, "", []byte(`{"type":"turn.failed","error":"quota exhausted"}`))
	if err != nil || len(stringFailureEvents) != 1 || stringFailureEvents[0].Kind != eventFailure || stringFailureEvents[0].Reason != "quota exhausted" {
		t.Fatalf("Codex string failure events = %#v, %v", stringFailureEvents, err)
	}
	diagnosticEvents, err := reduceStructuredTestEvent(AgentCodex, "", []byte(`{"type":"error","error":{"message":"Reconnecting... 2/5 (request timed out)"}}`))
	if err != nil || len(diagnosticEvents) != 1 || diagnosticEvents[0].Kind != eventProgress || diagnosticEvents[0].Activity != jsonErrorKey || diagnosticEvents[0].Reason != "Reconnecting... 2/5 (request timed out)" {
		t.Fatalf("Codex error diagnostic events = %#v, %v", diagnosticEvents, err)
	}
	var raw bytes.Buffer
	var recovered []providerEvent
	invalidThenValid := "not-json\n" + `{"type":"turn.completed"}` + "\n"
	if err := readStructuredEventsWithLineage(strings.NewReader(invalidThenValid), &raw, AgentCodex, "", false, func(event providerEvent) error {
		recovered = append(recovered, event)
		return nil
	}, nil); err != nil {
		t.Fatalf("invalid provider JSON prevented later record recovery: %v", err)
	}
	if len(recovered) != 2 || recovered[0].Kind != eventProgress || recovered[0].Activity != "invalid_structured_event" || recovered[1].Kind != eventComplete {
		t.Fatalf("recovered events = %#v", recovered)
	}
	if raw.String() != invalidThenValid {
		t.Fatalf("raw evidence = %q", raw.String())
	}
	raw.Reset()
	if err := readStructuredEventsWithLineage(strings.NewReader("\n  \n"), &raw, AgentCodex, "", false, func(providerEvent) error { return nil }, nil); err != nil {
		t.Fatalf("blank provider lines failed: %v", err)
	}
	if raw.String() != "\n  \n" {
		t.Fatalf("blank raw evidence = %q", raw.String())
	}
	raw.Reset()
	const skippedOutputBytes = 16 * 1024 * 1024
	largeEvent := io.MultiReader(
		strings.NewReader(`{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"`),
		io.LimitReader(repeatingByteReader('x'), skippedOutputBytes),
		strings.NewReader(`"}}`+"\n"),
	)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var largeEvents []providerEvent
	retainedBytes := int64(0)
	if err := readStructuredEventsWithLineage(largeEvent, countingWriter{count: &retainedBytes}, AgentCodex, "", false, func(event providerEvent) error {
		largeEvents = append(largeEvents, event)
		return nil
	}, nil); err != nil {
		t.Fatalf("large valid provider event failed: %v", err)
	}
	runtime.ReadMemStats(&after)
	if len(largeEvents) != 1 || largeEvents[0].Kind != eventProgress || largeEvents[0].Activity != codexItemCompletedType {
		t.Fatalf("large provider events = %#v", largeEvents)
	}
	wantRetained := int64(skippedOutputBytes + len(`{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"`+`"}}`+"\n"))
	if retainedBytes != wantRetained {
		t.Fatalf("large raw evidence retained %d bytes, want %d", retainedBytes, wantRetained)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 4*1024*1024 {
		t.Fatalf("parsing %d skipped bytes allocated %d bytes; memory use must not scale with command output", skippedOutputBytes, allocated)
	}
}

func TestStructuredProviderStreamBoundsNestingAndRecovers(t *testing.T) {
	depth := structuredJSONMaxDepth + 8
	tooDeep := `{"message":` + strings.Repeat(`{"message":`, depth) + `"deep"` + strings.Repeat(`}`, depth+1)
	stream := tooDeep + "\n" + `{"type":"turn.completed"}` + "\n"
	var raw bytes.Buffer
	var events []providerEvent
	if err := readStructuredEventsWithLineage(strings.NewReader(stream), &raw, AgentCodex, "", false, func(event providerEvent) error {
		events = append(events, event)
		return nil
	}, nil); err != nil {
		t.Fatalf("read provider stream: %v", err)
	}
	if len(events) != 2 || events[0].Kind != eventProgress || events[0].Activity != "invalid_structured_event" || events[1].Kind != eventComplete {
		t.Fatalf("bounded stream events = %#v", events)
	}
	if raw.String() != stream {
		t.Fatalf("raw evidence = %q, want %q", raw.String(), stream)
	}
}

func TestClaudeStructuredEventsNormalizeBoundedLineageSeparately(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"assistant","parent_tool_use_id":null,"message":{"content":[{"type":"text","text":"ignored"},{"type":"tool_use","id":"unrelated","name":"Read","input":{"huge":"ignored"}},{"type":"tool_use","id":"parent","name":"Agent","input":{"prompt":"private"}}]}}`,
		`{"type":"system","subtype":"task_started","task_id":"task-parent","tool_use_id":"parent","task_type":"local_agent","description":"ignored"}`,
		`{"type":"assistant","parent_tool_use_id":"parent","message":{"content":[{"type":"tool_use","id":"child","name":"Agent"}]}}`,
		`{"type":"system","subtype":"task_started","task_id":"task-child","tool_use_id":"child","task_type":"local_agent"}`,
		`{"type":"system","subtype":"task_started","task_id":"bash-task","tool_use_id":"bash-tool","task_type":"local_bash"}`,
		`{"type":"system","subtype":"task_notification","task_id":"bash-task","tool_use_id":"bash-tool","status":"completed"}`,
		`{"type":"system","subtype":"task_notification","task_id":"task-child","tool_use_id":"child","status":"stopped"}`,
		`{"type":"system","subtype":"task_notification","task_id":"task-parent","status":"completed"}`,
	}, "\n") + "\n"
	var raw bytes.Buffer
	var ordinary []providerEvent
	var lineage []claudeLineageEvidence
	err := readStructuredEventsWithLineage(strings.NewReader(input), &raw, AgentClaude, runtimeSessionID, true, func(event providerEvent) error {
		ordinary = append(ordinary, event)
		return nil
	}, func(evidence claudeLineageEvidence) error {
		lineage = append(lineage, evidence)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []claudeLineageEvidence{
		{Kind: lineageKindToolUse, ToolUseID: "parent"},
		{Kind: lineageKindTaskStarted, TaskID: "task-parent", ToolUseID: "parent", TaskType: "local_agent"},
		{Kind: lineageKindToolUse, ToolUseID: "child", ParentToolUseID: "parent"},
		{Kind: lineageKindTaskStarted, TaskID: "task-child", ToolUseID: "child", TaskType: "local_agent"},
		{Kind: lineageKindTaskTerminal, TaskID: "task-child", ToolUseID: "child", Status: "stopped"},
		{Kind: lineageKindTaskTerminal, TaskID: "task-parent", Status: "completed"},
	}
	if !slices.Equal(lineage, want) {
		t.Fatalf("lineage = %#v, want %#v", lineage, want)
	}
	encoded, err := json.Marshal(ordinary)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"task-parent", "task-child", "child", "parent", "bash-task"} {
		if bytes.Contains(encoded, []byte(private)) {
			t.Fatalf("ordinary events leaked lineage identifier %q: %s", private, encoded)
		}
	}
	if raw.String() != input {
		t.Fatal("raw stream changed")
	}
}

func TestClaudeStructuredEventsInvokeOrdinaryCallbacksBeforeLineage(t *testing.T) {
	input := `{"type":"system","subtype":"task_started","task_id":"task","tool_use_id":"tool","task_type":"unknown"}` + "\n"
	var order []string
	err := readStructuredEventsWithLineage(strings.NewReader(input), io.Discard, AgentClaude, runtimeSessionID, true, func(providerEvent) error {
		order = append(order, "ordinary")
		return nil
	}, func(claudeLineageEvidence) error {
		order = append(order, "lineage")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(order, []string{"ordinary", "lineage"}) {
		t.Fatalf("callback order = %#v", order)
	}

	ordinaryErr := errors.New("ordinary callback failed")
	lineageCalled := false
	err = readStructuredEventsWithLineage(strings.NewReader(input), io.Discard, AgentClaude, runtimeSessionID, true, func(providerEvent) error {
		return ordinaryErr
	}, func(claudeLineageEvidence) error {
		lineageCalled = true
		return nil
	})
	if !errors.Is(err, ordinaryErr) || lineageCalled {
		t.Fatalf("ordinary failure = %v, lineage called = %t", err, lineageCalled)
	}

	lineageErr := errors.New("lineage callback failed")
	err = readStructuredEventsWithLineage(strings.NewReader(input), io.Discard, AgentClaude, runtimeSessionID, true, func(providerEvent) error {
		return nil
	}, func(claudeLineageEvidence) error {
		return lineageErr
	})
	if !errors.Is(err, lineageErr) {
		t.Fatalf("lineage failure = %v", err)
	}
}

func TestClaudeStructuredEventsRecoverWithStableInvalidLineage(t *testing.T) {
	var blocks strings.Builder
	for index := 0; index <= claudeLineageContentLimit; index++ {
		if index > 0 {
			blocks.WriteByte(',')
		}
		blocks.WriteString(`{"type":"text","text":"ignored"}`)
	}
	input := "not-json\n" + `{"type":"assistant","message":{"content":[` + blocks.String() + `]}}` + "\n" +
		`{"type":"system","subtype":"task_started","task_id":"task","tool_use_id":"tool","task_type":"unknown"}` + "\n"
	var lineage []claudeLineageEvidence
	err := readStructuredEventsWithLineage(strings.NewReader(input), io.Discard, AgentClaude, runtimeSessionID, true, func(providerEvent) error { return nil }, func(evidence claudeLineageEvidence) error {
		lineage = append(lineage, evidence)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantReasons := []string{lineageReasonEvidenceMalformed, lineageReasonLimitExceeded, lineageReasonTaskTypeUnknown}
	var gotReasons []string
	for _, evidence := range lineage {
		if evidence.Kind == lineageKindInvalid {
			gotReasons = append(gotReasons, evidence.Reason)
		}
	}
	if !slices.Equal(gotReasons, wantReasons) {
		t.Fatalf("invalid reasons = %#v, want %#v (all %#v)", gotReasons, wantReasons, lineage)
	}
}

func TestClaudeStructuredNullRequiredFieldsUseExistingReasons(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		reason string
	}{
		{name: "task identifier", input: `{"type":"system","subtype":"task_started","task_id":null,"tool_use_id":"tool","task_type":"local_agent"}`, reason: lineageReasonTaskIdentifierMissing},
		{name: "tool identifier", input: `{"type":"system","subtype":"task_started","task_id":"task","tool_use_id":null,"task_type":"local_agent"}`, reason: lineageReasonTaskIdentifierMissing},
		{name: "task type", input: `{"type":"system","subtype":"task_started","task_id":"task","tool_use_id":"tool","task_type":null}`, reason: lineageReasonTaskTypeMissing},
		{name: "terminal task identifier", input: `{"type":"system","subtype":"task_notification","task_id":null,"status":"completed"}`, reason: lineageReasonTaskIdentifierMissing},
		{name: "terminal status", input: `{"type":"system","subtype":"task_notification","task_id":"task","status":null}`, reason: lineageReasonTaskStatusUnknown},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var lineage []claudeLineageEvidence
			err := readStructuredEventsWithLineage(strings.NewReader(tc.input+"\n"), io.Discard, AgentClaude, runtimeSessionID, true, func(providerEvent) error { return nil }, func(evidence claudeLineageEvidence) error {
				lineage = append(lineage, evidence)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			want := []claudeLineageEvidence{{Kind: lineageKindInvalid, Reason: tc.reason}}
			if !slices.Equal(lineage, want) {
				t.Fatalf("lineage = %#v, want %#v", lineage, want)
			}
		})
	}
}

func TestClaudeStructuredProjectionRejectsDuplicateAndCrossPairedBlocks(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"one"},{"name":"Agent","id":"two"},{"type":"tool_use","type":"tool_use","id":"three","name":"Agent"}]}}`,
		`{"type":"system","subtype":"task_started","task_id":false,"tool_use_id":"tool","task_type":"local_agent"}`,
	}, "\n") + "\n"
	var lineage []claudeLineageEvidence
	if err := readStructuredEventsWithLineage(strings.NewReader(input), io.Discard, AgentClaude, runtimeSessionID, true, func(providerEvent) error { return nil }, func(evidence claudeLineageEvidence) error {
		lineage = append(lineage, evidence)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := []claudeLineageEvidence{
		{Kind: lineageKindInvalid, Reason: lineageReasonStructureInvalid},
		{Kind: lineageKindInvalid, Reason: lineageReasonStructureInvalid},
	}
	if !slices.Equal(lineage, want) {
		t.Fatalf("lineage = %#v", lineage)
	}
}

func TestSelectiveJSONReaderTruncatesRetainedAnswerAndConsumesRecord(t *testing.T) {
	parser := newSelectiveJSONReader()
	parser.retainedStringBytes = 8
	parser.reset(strings.NewReader(`{"type":"agent_message","message":"abcdefghijk","ignored":"complete"}`))
	value, err := parser.next()
	if err != nil {
		t.Fatalf("parse oversized retained answer: %v", err)
	}
	events := reduceCodexEvent(value.Fields)
	if len(events) != 1 || events[0].Answer != "abcdefgh"+truncatedAnswerNotice {
		t.Fatalf("truncated structured answer events = %#v", events)
	}
	if _, err := parser.next(); err != io.EOF {
		t.Fatalf("parser did not consume complete oversized record: %v", err)
	}
}

func TestRetainedAnswerTruncationDropsIncompleteUTF8Rune(t *testing.T) {
	parser := newSelectiveJSONReader()
	parser.retainedStringBytes = 1
	parser.reset(strings.NewReader(`{"type":"agent_message","message":"éx"}`))
	value, err := parser.next()
	if err != nil {
		t.Fatalf("parse UTF-8 answer at boundary: %v", err)
	}
	events := reduceCodexEvent(value.Fields)
	if len(events) != 1 || events[0].Answer != truncatedAnswerNotice {
		t.Fatalf("UTF-8 structured truncation events = %#v", events)
	}
}

type repeatingByteReader byte

func (r repeatingByteReader) Read(data []byte) (int, error) {
	for i := range data {
		data[i] = byte(r)
	}
	return len(data), nil
}

type countingWriter struct {
	count *int64
}

func (w countingWriter) Write(data []byte) (int, error) {
	*w.count += int64(len(data))
	return len(data), nil
}

func TestRunnerBuffersOnlyCompletedAnswer(t *testing.T) {
	root := t.TempDir()
	successfulRun, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], "fresh")
	if err != nil {
		t.Fatalf("new successful run: %v", err)
	}
	var persisted string
	result, err := executeProvider(providerCommand{
		Path:      "/bin/sh",
		Args:      []string{"-c", `printf '{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}\n{"type":"agent_message","message":"answer"}\n{"type":"turn.completed"}\n'`},
		Env:       os.Environ(),
		Provider:  AgentCodex,
		SessionID: runtimeSessionID,
	}, []byte("prompt"), successfulRun, root, nil, func(id string) error {
		persisted = id
		return nil
	})
	if err != nil || !result.Complete || !result.AnswerSeen || persisted != runtimeSessionID {
		t.Fatalf("success result=%#v err=%v persisted=%q", result, err, persisted)
	}
	if result.Answer != "answer" {
		t.Fatalf("terminal answer candidate = %q", result.Answer)
	}
	if _, statErr := os.Stat(successfulRun.Record.AnswerPath); !os.IsNotExist(statErr) {
		t.Fatalf("runner published answer before provider-specific terminal validation: %v", statErr)
	}

	incompleteRun, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], "fresh")
	if err != nil {
		t.Fatalf("new incomplete run: %v", err)
	}
	_, err = executeProvider(providerCommand{
		Path:      "/bin/sh",
		Args:      []string{"-c", `printf '{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}\n{"type":"agent_message","message":"partial"}\n'`},
		Env:       os.Environ(),
		Provider:  AgentCodex,
		SessionID: runtimeSessionID,
	}, []byte("prompt"), incompleteRun, root, nil, func(string) error { return nil })
	requireDispatchExitCode(t, err, ExitTargetFailure)
	if _, readErr := os.Stat(incompleteRun.Record.AnswerPath); !os.IsNotExist(readErr) {
		t.Fatalf("incomplete turn published a terminal answer: %v", readErr)
	}
	raw, readErr := os.ReadFile(incompleteRun.Record.StdoutPath)
	if readErr != nil || !bytes.Contains(raw, []byte("partial")) {
		t.Fatalf("raw progress evidence = %q, %v", raw, readErr)
	}
}

func TestRunnerDerivesMissingEventsPath(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatalf("new run: %v", err)
	}
	run.Record.EventsPath = ""
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatalf("write legacy run record: %v", err)
	}

	result, err := executeProvider(providerCommand{
		Path:      "/bin/sh",
		Args:      []string{"-c", `printf '{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}\n{"type":"agent_message","message":"answer"}\n{"type":"turn.completed"}\n'`},
		Env:       os.Environ(),
		Provider:  AgentCodex,
		SessionID: runtimeSessionID,
	}, []byte("prompt"), run, root, nil, func(string) error { return nil })
	if err != nil || !result.Complete {
		t.Fatalf("legacy run result=%#v err=%v", result, err)
	}
	wantPath := filepath.Join(run.Dir, "provider.events")
	if run.Record.EventsPath != wantPath {
		t.Fatalf("events path = %q, want %q", run.Record.EventsPath, wantPath)
	}
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("stat derived events capture: %v", err)
	}
}

func TestClaudeRunnerReadsLineageAndLatestResultThroughEOF(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentClaude, "2.1.212", dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := filepath.Abs(filepath.Join("testdata", "claude", "v0.13-2.1.212-lineage.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	result, err := executeProvider(providerCommand{
		Path:          "/bin/sh",
		Args:          []string{"-c", `cat "$1"`, "sh", fixture},
		Env:           os.Environ(),
		Provider:      AgentClaude,
		SessionID:     runtimeSessionID,
		ClaudeLineage: true,
	}, []byte("prompt"), run, root, nil, func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if result.Answer != "final" || !result.Complete || result.SessionID != runtimeSessionID {
		t.Fatalf("result = %#v", result)
	}
	lineage, err := os.ReadFile(run.Record.LineagePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`{"kind":"task_started","task_id":"task-parent","tool_use_id":"agent-parent","task_type":"local_agent"}`,
		`{"kind":"task_terminal","task_id":"task-parent","status":"completed"}`,
		`{"kind":"task_terminal","task_id":"task-child","tool_use_id":"agent-child","status":"failed"}`,
	} {
		if !bytes.Contains(lineage, []byte(want)) {
			t.Fatalf("lineage evidence missing %q: %s", want, lineage)
		}
	}
	events, err := os.ReadFile(run.Record.EventsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"task-parent", "agent-parent", "task-child"} {
		if bytes.Contains(events, []byte(private)) {
			t.Fatalf("ordinary events leaked %q: %s", private, events)
		}
	}
}

func TestClaudeResultWaitsForOutstandingTasksBeforeCompleting(t *testing.T) {
	result := func(answer string) string {
		return `{"type":"result","session_id":"` + runtimeSessionID + `","is_error":false,"result":"` + answer + `"}` + "\n"
	}
	started := func(id, taskType string) string {
		return `{"type":"system","subtype":"task_started","task_id":"` + id + `","tool_use_id":"tool-` + id + `","task_type":"` + taskType + `","is_backgrounded":true}` + "\n"
	}
	notifiedWithStatus := func(id, status string) string {
		return `{"type":"system","subtype":"task_notification","task_id":"` + id + `","status":"` + status + `"}` + "\n"
	}
	notified := func(id string) string {
		return notifiedWithStatus(id, dispatchStateCompleted)
	}
	updated := func(id, status string) string {
		return `{"type":"system","subtype":"task_updated","task_id":"` + id + `","patch":{"status":"` + status + `"}}` + "\n"
	}
	for _, test := range []struct {
		name        string
		stream      string
		want        []string
		wantWaiting int
	}{
		{
			name:        "background bash completes before the final result",
			stream:      started("bash", "local_bash") + result("ci is running in the background") + notified("bash") + result("ci passed"),
			want:        []string{"answer:ci is running in the background", "answer:ci passed", "complete"},
			wantWaiting: 1,
		},
		{
			name:        "background agent completes before the final result",
			stream:      started("agent", "local_agent") + result("review is running") + notified("agent") + result("review done"),
			want:        []string{"answer:review is running", "answer:review done", "complete"},
			wantWaiting: 1,
		},
		{
			name:        "task finished before the result",
			stream:      started("bash", "local_bash") + notified("bash") + result("done"),
			want:        []string{"answer:done", "complete"},
			wantWaiting: 0,
		},
		{
			name:        "task killed before the result without a notification",
			stream:      started("bash", "local_bash") + updated("bash", "killed") + result("server stopped as requested"),
			want:        []string{"answer:server stopped as requested", "complete"},
			wantWaiting: 0,
		},
		{
			name:        "task completed update without a notification",
			stream:      started("agent", "local_agent") + result("review is running") + updated("agent", dispatchStateCompleted) + result("review done"),
			want:        []string{"answer:review is running", "answer:review done", "complete"},
			wantWaiting: 1,
		},
		{
			name:        "task failed update without a notification",
			stream:      started("agent", "local_agent") + result("review is running") + updated("agent", dispatchStateFailed),
			want:        []string{"answer:review is running", "failure:Claude background task reported failed after the latest successful result; Claude exited without a later result"},
			wantWaiting: 1,
		},
		{
			name:        "task killed update without a notification",
			stream:      started("bash", "local_bash") + result("ci is running") + updated("bash", "killed"),
			want:        []string{"answer:ci is running", "failure:Claude background task reported stopped after the latest successful result; Claude exited without a later result"},
			wantWaiting: 1,
		},
		{
			name:        "task stopped update without a notification",
			stream:      started("bash", "local_bash") + result("ci is running") + updated("bash", claudeTaskStatusStopped),
			want:        []string{"answer:ci is running", "failure:Claude background task reported stopped after the latest successful result; Claude exited without a later result"},
			wantWaiting: 1,
		},
		{
			name:        "nonterminal update still waits for the task",
			stream:      started("bash", "local_bash") + updated("bash", "running") + result("ci is running") + notified("bash") + result("ci passed"),
			want:        []string{"answer:ci is running", "answer:ci passed", "complete"},
			wantWaiting: 1,
		},
		{
			name:        "stream ends while a task is outstanding",
			stream:      started("bash", "local_bash") + result("interim"),
			want:        []string{"answer:interim", "complete"},
			wantWaiting: 1,
		},
		{
			name:        "Claude stops background bash at exit without a later result",
			stream:      started("bash", "local_bash") + result("ci is running in the background") + notifiedWithStatus("bash", claudeTaskStatusStopped),
			want:        []string{"answer:ci is running in the background", "failure:Claude background task reported stopped after the latest successful result; Claude exited without a later result"},
			wantWaiting: 1,
		},
		{
			name:        "background agent fails without a later result",
			stream:      started("agent", "local_agent") + result("review is running") + notifiedWithStatus("agent", dispatchStateFailed),
			want:        []string{"answer:review is running", "failure:Claude background task reported failed after the latest successful result; Claude exited without a later result"},
			wantWaiting: 1,
		},
		{
			name:        "another task completing does not hide a stopped task",
			stream:      started("bash", "local_bash") + started("agent", "local_agent") + result("work is running") + notifiedWithStatus("bash", claudeTaskStatusStopped) + notified("agent"),
			want:        []string{"answer:work is running", "failure:Claude background task reported stopped after the latest successful result; Claude exited without a later result"},
			wantWaiting: 1,
		},
		{
			name:        "completed task without a later result retains the answer",
			stream:      started("bash", "local_bash") + result("interim") + notified("bash"),
			want:        []string{"answer:interim", "complete"},
			wantWaiting: 1,
		},
		{
			name:        "later result acknowledges a stopped task",
			stream:      started("bash", "local_bash") + result("ci is running") + notifiedWithStatus("bash", claudeTaskStatusStopped) + result("ci retried in the foreground and passed"),
			want:        []string{"answer:ci is running", "answer:ci retried in the foreground and passed", "complete"},
			wantWaiting: 1,
		},
		{
			name:        "later pending result acknowledges a failed task",
			stream:      started("bash", "local_bash") + started("agent", "local_agent") + result("work is running") + notifiedWithStatus("bash", dispatchStateFailed) + result("ci retried and passed; review is running") + notified("agent"),
			want:        []string{"answer:work is running", "answer:ci retried and passed; review is running", "complete"},
			wantWaiting: 2,
		},
		{
			name:        "untracked stopped notification does not invalidate the answer",
			stream:      started("bash", "local_bash") + result("interim") + notifiedWithStatus("unknown", claudeTaskStatusStopped) + notified("bash"),
			want:        []string{"answer:interim", "complete"},
			wantWaiting: 1,
		},
		{
			name:        "error result while a task is outstanding",
			stream:      started("bash", "local_bash") + `{"type":"result","session_id":"` + runtimeSessionID + `","is_error":true,"result":"boom"}` + "\n",
			want:        []string{"failure:boom"},
			wantWaiting: 0,
		},
	} {
		for _, lineage := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/lineage=%t", test.name, lineage), func(t *testing.T) {
				var got []string
				var waiting int
				if err := readStructuredEventsWithLineage(strings.NewReader(test.stream), io.Discard, AgentClaude, runtimeSessionID, lineage, func(event providerEvent) error {
					switch event.Kind {
					case eventAnswer:
						got = append(got, "answer:"+event.Answer)
					case eventComplete:
						got = append(got, "complete")
					case eventFailure:
						got = append(got, "failure:"+event.Reason)
					case eventProgress:
						if event.Activity == "claude_waiting_for_background_tasks" {
							waiting++
						}
					}
					return nil
				}, func(claudeLineageEvidence) error { return nil }); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, test.want) {
					t.Fatalf("events = %q, want %q", got, test.want)
				}
				if waiting != test.wantWaiting {
					t.Fatalf("waiting events = %d, want %d", waiting, test.wantWaiting)
				}
			})
		}
	}
}

func TestClaudeRunnerRejectsStoppedBackgroundBashWithoutLaterResult(t *testing.T) {
	// Claude 2.1.288 emits this sequence with the wait ceiling set to zero:
	// Bash has its own exit grace and is stopped without another result.
	stream := `{"type":"system","subtype":"task_started","task_id":"bash","tool_use_id":"tool-bash","task_type":"local_bash","is_backgrounded":true}` + "\n" +
		`{"type":"result","session_id":"` + runtimeSessionID + `","is_error":false,"result":"Background command started."}` + "\n" +
		`{"type":"system","subtype":"task_updated","task_id":"bash","patch":{"status":"killed"}}` + "\n" +
		`{"type":"system","subtype":"task_notification","task_id":"bash","status":"stopped"}` + "\n"
	for _, lineage := range []bool{false, true} {
		t.Run(fmt.Sprintf("lineage=%t", lineage), func(t *testing.T) {
			root := t.TempDir()
			providerVersion := claudeTestedVersion
			if lineage {
				providerVersion = "2.1.288"
			}
			run, err := newDispatchRun(root, AgentClaude, providerVersion, dispatchModeFresh)
			if err != nil {
				t.Fatal(err)
			}
			fixture := filepath.Join(root, "claude.jsonl")
			if err := os.WriteFile(fixture, []byte(stream), 0o600); err != nil {
				t.Fatal(err)
			}
			result, err := executeProvider(providerCommand{
				Path:          "/bin/sh",
				Args:          []string{"-c", `cat "$1"`, "sh", fixture},
				Env:           os.Environ(),
				Provider:      AgentClaude,
				SessionID:     runtimeSessionID,
				ClaudeLineage: lineage,
			}, []byte("prompt"), run, root, nil, func(string) error { return nil })
			requireDispatchExitCode(t, err, ExitTargetFailure)
			if !strings.Contains(err.Error(), "background task reported stopped") {
				t.Fatalf("failure lost the stopped task evidence: %v", err)
			}
			if result.Complete || result.Answer != "" {
				t.Fatalf("stopped task result = %#v", result)
			}
			var unproven *unprovenProviderTerminationError
			if errors.As(err, &unproven) {
				t.Fatalf("provider termination was not proven: %v", err)
			}
			if _, err := os.Stat(run.Record.AnswerPath); !os.IsNotExist(err) {
				t.Fatalf("stopped task published an answer: %v", err)
			}
		})
	}
}

func TestVersionGateFailsLoudly(t *testing.T) {
	_, err := requireSupportedVersion("ignored", AgentCodex, func(string, string) (string, error) { return "0.1.0", nil })
	requireDispatchExitCode(t, err, ExitUnavailable)
	_, err = requireSupportedVersion("ignored", AgentAntigravity, func(string, string) (string, error) { return "1.1.21", nil })
	requireDispatchExitCode(t, err, ExitUnavailable)
	_, err = requireSupportedVersion("ignored", AgentGrok, func(string, string) (string, error) { return "1.0.5", nil })
	requireDispatchExitCode(t, err, ExitUnavailable)
}

func TestRunnerThrottlesProgressRecordWritesForTokenStreams(t *testing.T) {
	root := t.TempDir()
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	startRevision := run.Record.Revision
	const chunks = 5000
	fixture := `{"type":"thread.started","thread_id":"` + runtimeSessionID + `"}` + "\n" +
		strings.Repeat(`{"type":"progress"}`+"\n", chunks) +
		`{"type":"agent_message","message":"done"}` + "\n" +
		`{"type":"turn.completed"}` + "\n"
	fixturePath := filepath.Join(t.TempDir(), "stream.jsonl")
	if err := os.WriteFile(fixturePath, []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := executeProvider(providerCommand{
		Path:      "/bin/sh",
		Args:      []string{"-c", `cat "$1"`, "sh", fixturePath},
		Env:       os.Environ(),
		Provider:  AgentCodex,
		SessionID: runtimeSessionID,
	}, []byte("prompt"), run, root, nil, func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !result.Complete || result.Answer != "done" {
		t.Fatalf("complete = %v, answer = %q", result.Complete, result.Answer)
	}
	// A record write per token stalled this stream past providerShutdownGrace;
	// a bounded count proves progress writes are throttled without timing them.
	if writes := run.Record.Revision - startRevision; writes > 50 {
		t.Fatalf("run record written %d times for %d progress events", writes, chunks)
	}
}

func TestDispatchClearsDisabledCodexHome(t *testing.T) {
	root := t.TempDir()
	physicalRoot := testutil.PhysicalPath(t, root)
	t.Setenv("HOME", t.TempDir())
	t.Chdir(root)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	target, _ := lookupTarget(AgentCodex)
	run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{filepath.Join(root, ".codex"), ".codex", filepath.Join(alias, ".codex"), "elsewhere"} {
		command, err := buildProviderCommand(target, &config.ProjectConfig{Root: root}, []string{"CODEX_HOME=" + value}, []byte("prompt"), "", "", false, dispatchModeFresh, "", run, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		got, present := clients.GetEnv(command.Env, "CODEX_HOME")
		if value == "elsewhere" {
			if got != filepath.Join(physicalRoot, value) {
				t.Fatalf("dispatch home=%q", got)
			}
		} else if present {
			t.Fatalf("dispatch retained stale home %q", got)
		}
	}
}

func TestDispatchEnsuresSelectedCodexHome(t *testing.T) {
	for _, mode := range []string{dispatchModeFresh, dispatchModeResume} {
		for _, tc := range []struct {
			name, override           string
			enabled, blocked, create bool
		}{
			{name: "missing default", enabled: true, create: true},
			{name: "missing dot alias", override: "project-dot", enabled: true, create: true},
			{name: "relative shorthand from subfolder", override: "relative-project-dot", enabled: true, create: true},
			{name: "symlinked root dot alias", override: "aliased-project-dot", enabled: true, create: true},
			{name: "foreign home", override: "foreign", enabled: true},
			{name: "disabled"},
			{name: "blocking file", enabled: true, blocked: true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				root := t.TempDir()
				t.Setenv("HOME", t.TempDir())
				home := filepath.Join(root, ".codex")
				if tc.blocked {
					if err := os.WriteFile(home, []byte("fixture"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				var env []string
				wantHome := home
				foreign := filepath.Join(t.TempDir(), "foreign-home")
				switch tc.override {
				case "project-dot":
					wantHome = home + "/."
					env = []string{"CODEX_HOME=" + wantHome}
				case "relative-project-dot":
					caller := filepath.Join(root, "caller")
					if err := os.Mkdir(caller, 0o700); err != nil {
						t.Fatal(err)
					}
					t.Chdir(caller)
					env = []string{"CODEX_HOME=.codex/."}
				case "aliased-project-dot":
					alias := filepath.Join(t.TempDir(), "alias")
					if err := os.Symlink(root, alias); err != nil {
						t.Fatal(err)
					}
					wantHome = filepath.Join(alias, ".codex") + "/."
					env = []string{"CODEX_HOME=" + wantHome}
				case "foreign":
					env = []string{"CODEX_HOME=" + foreign}
				}
				project := &config.ProjectConfig{Root: root}
				project.Config.Agents.Codex.LocalConfigDir = &tc.enabled
				run, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], mode)
				if err != nil {
					t.Fatal(err)
				}
				target, _ := lookupTarget(AgentCodex)
				command, err := buildProviderCommand(target, project, env, []byte("prompt"), "", "", false, mode, runtimeSessionID, run, io.Discard)
				if tc.blocked {
					requireDispatchExitCode(t, err, ExitConfig)
					if want := fmt.Sprintf(messages.ClientsCodexHomeNotDirectoryFmt, home); err.Error() != want {
						t.Fatalf("error=%q, want provider error %q", err, want)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(home)
				if tc.create {
					if got, present := clients.GetEnv(command.Env, "CODEX_HOME"); !present || got != wantHome {
						t.Fatalf("child home=%q (present=%t), want %q", got, present, wantHome)
					}
					if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
						t.Fatalf("selected home=%v err=%v, want private directory", info, err)
					}
				} else if !os.IsNotExist(err) {
					t.Fatalf("unselected project home was created: %v", err)
				}
				if tc.override == "foreign" {
					if got, _ := clients.GetEnv(command.Env, "CODEX_HOME"); got != foreign {
						t.Fatalf("foreign home changed: %q", got)
					}
					if _, err := os.Stat(foreign); !os.IsNotExist(err) {
						t.Fatalf("foreign home was created: %v", err)
					}
				}
			})
		}
	}
}

func TestBenchmarkPolicyDisablesProviderWebSearch(t *testing.T) {
	root := t.TempDir()
	project := &config.ProjectConfig{Root: root}
	project.Config.Approvals.Mode = config.ApprovalModeYOLO
	gatedEnv := []string{config.EnvBenchmarkDispatchTargets + `=[{"agent":"codex","model":"gpt-6-luna","reasoning_effort":"medium"},{"agent":"claude","model":"claude-sonnet-5","reasoning_effort":"medium"},{"agent":"grok","model":"grok-4.6","reasoning_effort":"medium"}]`}
	ungatedEnv := []string{config.EnvBenchmarkWorkspace + "=" + root}

	for _, tc := range []struct {
		name, agent, mode string
		env, wantFlags    []string
		denyFlag          string
	}{
		{"gated Codex fresh", AgentCodex, dispatchModeFresh, gatedEnv, []string{"-c", "web_search=disabled"}, "web_search=live"},
		{"gated Codex resume", AgentCodex, dispatchModeResume, gatedEnv, []string{"-c", "web_search=disabled"}, "web_search=live"},
		{"ungated Codex fresh", AgentCodex, dispatchModeFresh, ungatedEnv, []string{"-c", "web_search=disabled"}, "web_search=live"},
		{"ungated Codex resume", AgentCodex, dispatchModeResume, ungatedEnv, []string{"-c", "web_search=disabled"}, "web_search=live"},
		{"gated Claude", AgentClaude, dispatchModeFresh, gatedEnv, []string{"--disallowedTools", "WebSearch,WebFetch"}, ""},
		{"gated Grok", AgentGrok, dispatchModeFresh, gatedEnv, []string{"--disable-web-search"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, ok := lookupTarget(tc.agent)
			if !ok {
				t.Fatalf("unknown target %s", tc.agent)
			}
			run, err := newDispatchRun(root, tc.agent, supportedProviderVersions[tc.agent], tc.mode)
			if err != nil {
				t.Fatal(err)
			}
			cmd, err := buildProviderCommand(target, project, tc.env, []byte("task"), "", "", false, tc.mode, "11111111-1111-4111-8111-111111111111", run, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for i := 0; i+len(tc.wantFlags) <= len(cmd.Args); i++ {
				if slices.Equal(cmd.Args[i:i+len(tc.wantFlags)], tc.wantFlags) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("args %q missing %q", cmd.Args, tc.wantFlags)
			}
			if tc.denyFlag != "" && slices.Contains(cmd.Args, tc.denyFlag) {
				t.Fatalf("args %q unexpectedly contain %q", cmd.Args, tc.denyFlag)
			}
		})
	}
}

func TestAPIKeyHostDispatchCredentialsRedactionAndOptions(t *testing.T) {
	const testKey = "fixture-dispatch-key-987654321"
	root := t.TempDir()
	enabled := true
	cases := []struct {
		agent, alVar, nativeVar, wantArg string
		setAuth                          func(*config.Config)
		extraEnv, wantACPAuth            []string
	}{
		{AgentClaude, config.EnvClaudeAPIKey, "ANTHROPIC_API_KEY", "", func(c *config.Config) { c.Agents.Claude.AuthMethod = config.AuthMethodAPIKey }, []string{"CLAUDE_CODE_OAUTH_TOKEN=sub"}, nil},
		{AgentCodex, config.EnvCodexAPIKey, "CODEX_API_KEY", `cli_auth_credentials_store="ephemeral"`, func(c *config.Config) { c.Agents.Codex.AuthMethod = config.AuthMethodAPIKey }, []string{"OPENAI_API_KEY=stale"}, nil},
		{AgentAntigravity, config.EnvAntigravityAPIKey, "GEMINI_API_KEY", "", func(c *config.Config) { c.Agents.Antigravity.AuthMethod = config.AuthMethodAPIKey }, nil, []string{"gemini-api-key"}},
		{AgentGrok, config.EnvGrokAPIKey, "XAI_API_KEY", "", func(c *config.Config) { c.Agents.Grok.AuthMethod = config.AuthMethodAPIKey }, []string{"GROK_AUTH=sub"}, []string{"xai.api_key", "api_key"}},
		{AgentMuse, config.EnvMuseAPIKey, "META_API_KEY", "", func(c *config.Config) { c.Agents.Muse.AuthMethod = config.AuthMethodAPIKey }, nil, nil},
	}
	for _, tc := range cases {
		t.Run("credentials/"+tc.agent, func(t *testing.T) {
			project := &config.ProjectConfig{Root: root, Config: config.Config{Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO}}}
			tc.setAuth(&project.Config)
			target, _ := lookupTarget(tc.agent)
			run, err := newDispatchRun(root, tc.agent, supportedProviderVersions[tc.agent], dispatchModeFresh)
			mustNoErr(t, err)
			t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(run.Dir) })
			if tc.agent == AgentAntigravity {
				agyApp := filepath.Join(root, ".agy", "antigravity-cli")
				mustNoErr(t, os.MkdirAll(filepath.Join(agyApp, "cache"), 0o700))
				mustNoErr(t, os.WriteFile(filepath.Join(agyApp, "antigravity-oauth-token.json"), []byte(`{"token":"sub"}`), 0o600))
				mustNoErr(t, os.WriteFile(filepath.Join(agyApp, "settings.json"), []byte(`{"modelProvider":"antigravity"}`), 0o600))
			}
			_, err = buildProviderCommand(target, project, nil, []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, run, io.Discard)
			requireDispatchExitCode(t, err, ExitConfig)
			if !strings.Contains(err.Error(), tc.alVar) || !strings.Contains(err.Error(), "auth_method") {
				t.Fatalf("%s missing-key error = %v", tc.agent, err)
			}
			cmd, err := buildProviderCommand(target, project, append([]string{tc.alVar + "=" + testKey}, tc.extraEnv...), []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, run, io.Discard)
			mustNoErr(t, err)
			if tc.agent == AgentAntigravity {
				var overlayDir string
				for _, arg := range cmd.Args {
					if rest, ok := strings.CutPrefix(arg, "--gemini_dir="); ok {
						overlayDir = rest
					}
				}
				if overlayDir == "" || overlayDir == filepath.Join(root, ".agy") {
					t.Fatalf("antigravity api_key did not isolate --gemini_dir: %v", cmd.Args)
				}
				if _, err := os.Lstat(filepath.Join(overlayDir, "antigravity-cli", "antigravity-oauth-token.json")); !os.IsNotExist(err) {
					t.Fatalf("antigravity api_key overlay exposed oauth token: %v", err)
				}
				cacheInfo, err := os.Lstat(filepath.Join(overlayDir, "antigravity-cli", "cache"))
				if err != nil || !cacheInfo.IsDir() || cacheInfo.Mode()&os.ModeSymlink != 0 {
					t.Fatalf("antigravity api_key cache must be private dir, got err=%v mode=%v", err, cacheInfo)
				}
				settingsBytes, err := os.ReadFile(filepath.Join(overlayDir, "antigravity-cli", "settings.json")) // #nosec G304 -- test-owned overlay.
				mustNoErr(t, err)
				if !strings.Contains(string(settingsBytes), `"modelProvider": "gemini"`) && !strings.Contains(string(settingsBytes), `"modelProvider":"gemini"`) {
					t.Fatalf("overlay settings missing gemini provider: %s", settingsBytes)
				}
				canonSettings, err := os.ReadFile(filepath.Join(root, ".agy", "antigravity-cli", "settings.json")) // #nosec G304 -- test-owned fixture.
				mustNoErr(t, err)
				if !strings.Contains(string(canonSettings), `"antigravity"`) {
					t.Fatalf("canonical settings mutated: %s", canonSettings)
				}
			}
			if strings.Contains(strings.Join(cmd.Args, " "), testKey) {
				t.Fatalf("%s leaked key into argv: %v", tc.agent, cmd.Args)
			}
			if got, ok := clients.GetEnv(cmd.Env, tc.nativeVar); !ok || got != testKey {
				t.Fatalf("%s %s = %q (%v)", tc.agent, tc.nativeVar, got, ok)
			}
			for _, stripped := range tc.extraEnv {
				if k, _, _ := strings.Cut(stripped, "="); len(envValues(cmd.Env, k)) != 0 {
					t.Fatalf("%s did not clear conflicting env %s", tc.agent, k)
				}
			}
			if tc.wantArg != "" && !slices.Contains(cmd.Args, tc.wantArg) {
				t.Fatalf("%s args %v missing %q", tc.agent, cmd.Args, tc.wantArg)
			}
			if len(tc.wantACPAuth) > 0 && (cmd.ACP == nil || !cmd.ACP.Authenticate || !cmd.ACP.APIKeyAuth || !slices.Equal(cmd.ACP.AuthMethods, tc.wantACPAuth)) {
				t.Fatalf("%s ACP auth = %#v, want %v", tc.agent, cmd.ACP, tc.wantACPAuth)
			}
		})
	}

	if got := failureKindFromError(&acpRPCError{Code: -32603, Message: "unauthorized", Data: json.RawMessage(`{"http_status":401}`)}); got != FailureKindAuthRequired {
		t.Fatalf("ACP 401 failure kind = %q", got)
	}
	if !codexErrorInfoIsUnauthorized(map[string]any{"httpConnectionFailed": map[string]any{"httpStatusCode": float64(401)}}) {
		t.Fatal("Codex 401 error info not classified as unauthorized")
	}
	acpSubOnly := &acpClient{provider: AgentGrok, cfg: acpLaunchConfig{APIKeyAuth: true, Authenticate: true, AuthMethods: []string{"xai.api_key", "api_key"}}}
	if err := acpSubOnly.authenticate(json.RawMessage(`{"authMethods":[{"id":"cached_token"}]}`)); err == nil || failureKindFromError(err) != FailureKindAuthRequired || strings.Contains(err.Error(), "sign in") || !strings.Contains(err.Error(), config.EnvGrokAPIKey) {
		t.Fatalf("ACP api_key fallback/hint error = %v", err)
	}
	// Antigravity executor errors arrive as an agent_message_chunk prefixed with "⚠ agent executor error:".
	for _, tc := range []struct {
		name, msgID, text, wantKind string
		wantErr                     bool
	}{
		{"invalid_key", "step-1", "\n⚠ agent executor error: Error 400, Message: API key not valid., reason:API_KEY_INVALID\n", FailureKindAuthRequired, true},
		{"quota_error", "step-1", "\n⚠ agent executor error: Error 429, RESOURCE_EXHAUSTED\n", "", true},
		{"real_answer", "step-1", "Note: agy prints ⚠ agent executor error: when a key fails.", "", false},
	} {
		var emitted []providerEvent
		client := &acpClient{provider: AgentAntigravity, promptActive: true, consume: func(e providerEvent) error { emitted = append(emitted, e); return nil }}
		chunk, _ := json.Marshal(map[string]any{"update": map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": tc.msgID, "content": map[string]any{"type": "text", "text": tc.text}}})
		mustNoErr(t, client.handleSessionUpdate(chunk))
		err := client.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`))
		if (err != nil) != tc.wantErr || failureKindFromError(err) != tc.wantKind {
			t.Fatalf("antigravity executor %s: err=%v kind=%q wantErr=%v wantKind=%q", tc.name, err, failureKindFromError(err), tc.wantErr, tc.wantKind)
		}
		if tc.wantErr && slices.ContainsFunc(emitted, func(e providerEvent) bool { return e.Kind == eventComplete || e.Kind == eventAnswer }) {
			t.Fatalf("antigravity executor %s emitted answer/complete: %+v", tc.name, emitted)
		}
	}

	repo := writeDispatchRepo(t, dispatchRepoConfig{})
	cfgPath := filepath.Join(repo, ".agent-layer", "config.toml")
	rawCfg, err := os.ReadFile(cfgPath) // #nosec G304 -- test-owned dispatch fixture repo.
	mustNoErr(t, err)
	mustNoErr(t, os.WriteFile(cfgPath, []byte(strings.Replace(string(rawCfg), "[agents.codex]\nenabled = true", "[agents.codex]\nenabled = true\nauth_method = \"api_key\"", 1)), 0o600)) // #nosec G703 -- test-owned dispatch fixture repo.

	var reserveOut bytes.Buffer
	mustNoErr(t, Reserve(ReserveOptions{Root: repo, Stdout: &reserveOut, Env: []string{"PATH=" + os.Getenv("PATH")}}))
	var reserved Result
	mustNoErr(t, json.Unmarshal(reserveOut.Bytes(), &reserved))
	for _, res := range []*string{nil, &reserved.Handle} {
		err := Start(StartOptions{Root: repo, Agent: AgentCodex, Prompt: "hi", Reservation: res, Env: []string{"PATH=" + os.Getenv("PATH")}})
		requireDispatchExitCode(t, err, ExitConfig)
		if !strings.Contains(err.Error(), config.EnvCodexAPIKey) {
			t.Fatalf("Start missing-key error = %v", err)
		}
	}
	if rec, err := loadRunRecord(repo, reserved.InvocationID); err != nil || rec.State != dispatchStateReserved {
		t.Fatalf("reservation was consumed on missing key: rec=%+v err=%v", rec, err)
	}

	opts, err := BuildOptions(OptionsRequest{
		Root: repo, Env: []string{config.EnvCodexAPIKey + "=" + testKey, "AL_NO_NETWORK=1"},
		LookPath:      func(string) (string, error) { return "/bin/true", nil },
		VersionLookup: func(_, agent string) (string, error) { return supportedProviderVersions[agent], nil },
	})
	mustNoErr(t, err)
	if optsJSON, _ := json.Marshal(opts); bytes.Contains(optsJSON, []byte(testKey)) {
		t.Fatalf("options JSON leaked API key: %s", optsJSON)
	}
	for _, a := range opts.Agents {
		if a.Agent == AgentCodex && (a.SubscriptionQuota.Supported || !strings.Contains(a.SubscriptionQuota.Reason, config.AuthMethodAPIKey)) {
			t.Fatalf("Codex subscription_quota = %#v", a.SubscriptionQuota)
		}
	}

	proj, err := config.LoadProjectConfig(repo)
	mustNoErr(t, err)
	proj.Config.Agents.Codex.Enabled = &enabled
	run, err := newDispatchRun(repo, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	mustNoErr(t, err)
	half := len(testKey) / 2
	stub := filepath.Join(t.TempDir(), "codex")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s' '{\"type\":\"turn.failed\",\"error\":{\"message\":\"rejected %s'; printf '%%s\\n' '%s\"}}'\nprintf 'stderr leak %s\\n' >&2\nexit 1\n", testKey[:half], testKey[half:], testKey)
	mustNoErr(t, os.WriteFile(stub, []byte(script), 0o700)) // #nosec G306 -- test fixture script.
	execErr := executeDispatch(dispatchExecution{
		Root: repo, WorkDir: repo, Project: proj, Target: targetMeta{Name: AgentCodex, Binary: stub},
		Version: supportedProviderVersions[AgentCodex], Prompt: []byte("hi"), Mode: dispatchModeFresh,
		Run: run, Session: Session{Name: run.Record.Name, Agent: AgentCodex, RunID: run.Record.ID},
		Stdout: io.Discard, Stderr: io.Discard, Env: []string{"PATH=" + os.Getenv("PATH"), config.EnvCodexAPIKey + "=" + testKey},
	})
	if execErr == nil || strings.Contains(execErr.Error(), testKey) {
		t.Fatalf("executeDispatch error leaked or missing: %v", execErr)
	}
	var inspectBuf, outputBuf bytes.Buffer
	mustNoErr(t, Inspect(InspectRequest{Root: repo, InvocationID: run.Record.ID, Stdout: &inspectBuf}))
	mustNoErr(t, Output(OutputRequest{Root: repo, InvocationID: run.Record.ID, Artifact: artifactEvents, Stdout: &outputBuf}))
	for name, blob := range map[string]string{"inspect": inspectBuf.String(), "output": outputBuf.String()} {
		if strings.Contains(blob, testKey) || !strings.Contains(blob, "[REDACTED]") {
			t.Fatalf("%s redaction check failed: %s", name, blob)
		}
	}
	for _, path := range []string{run.Record.StdoutPath, run.Record.StderrPath, run.Record.EventsPath, filepath.Join(run.Dir, dispatchRunFile)} {
		data, err := os.ReadFile(path) // #nosec G304 -- test-owned dispatch run artifact.
		mustNoErr(t, err)
		if bytes.Contains(data, []byte(testKey)) || !bytes.Contains(data, []byte("[REDACTED]")) {
			t.Fatalf("%s leaked or missed redaction: %s", filepath.Base(path), data)
		}
	}

	// Subscription dispatch redacts other AL_*_API_KEY values from child output, and
	// secret-bearing provider session IDs are rejected before persisting anywhere.
	const otherKey = "fixture-other-claude-key-44444"
	subProj := *proj
	subProj.Config.Agents.Codex.AuthMethod = config.AuthMethodSubscription
	for _, tc := range []struct {
		name, handle, script string
		wantErr              bool
	}{
		{"subscription_redacts_other_key", "sub-redacts-other-key", fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '{\"type\":\"thread.started\",\"thread_id\":\"tid-ok\"}'\nprintf '%%s\\n' '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"leaked %s\"}}'\nprintf '%%s\\n' '{\"type\":\"turn.completed\"}'\n", otherKey), false},
		{"reject_secret_thread_id", "reject-secret-thread-id", fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '{\"type\":\"thread.started\",\"thread_id\":\"tid-%s\"}'\nprintf '%%s\\n' '{\"type\":\"turn.completed\"}'\n", otherKey), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := newDispatchRun(repo, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
			mustNoErr(t, err)
			r.Record.Name = tc.handle
			mustNoErr(t, writeRunRecord(r.Dir, &r.Record))
			mustNoErr(t, persistSession(repo, Session{Name: tc.handle, Agent: AgentCodex, RunID: r.Record.ID, State: sessionStatePending}))
			sPath := filepath.Join(t.TempDir(), "codex")
			mustNoErr(t, os.WriteFile(sPath, []byte(tc.script), 0o700)) // #nosec G306 -- test fixture script.
			err = executeDispatch(dispatchExecution{
				Root: repo, WorkDir: repo, Project: &subProj, Target: targetMeta{Name: AgentCodex, Binary: sPath},
				Version: supportedProviderVersions[AgentCodex], Prompt: []byte("hi"), Mode: dispatchModeFresh,
				Run: r, Session: Session{Name: tc.handle, Agent: AgentCodex, RunID: r.Record.ID},
				Stdout: io.Discard, Stderr: io.Discard, Env: []string{"PATH=" + os.Getenv("PATH"), config.EnvClaudeAPIKey + "=" + otherKey},
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("%s err=%v wantErr=%v", tc.name, err, tc.wantErr)
			}
			for _, p := range []string{r.Record.StdoutPath, r.Record.EventsPath, filepath.Join(r.Dir, dispatchRunFile), filepath.Join(dispatchStatePath(repo), tc.handle+".json")} {
				if data, readErr := os.ReadFile(p); readErr == nil && bytes.Contains(data, []byte(otherKey)) { // #nosec G304 -- test-owned dispatch artifact.
					t.Fatalf("%s leaked other key into %s: %s", tc.name, filepath.Base(p), data)
				}
			}
		})
	}

	// Version probes must strip billing keys and never echo unparseable output verbatim.
	t.Setenv(config.EnvCodexAPIKey, otherKey)
	t.Setenv("OPENAI_API_KEY", otherKey)
	probeDir := t.TempDir()
	probeEnvFile := filepath.Join(probeDir, "seen.env")
	probeStub := filepath.Join(probeDir, "codex-probe")
	mustNoErr(t, os.WriteFile(probeStub, []byte(fmt.Sprintf("#!/bin/sh\nprintf '%%s,%%s' \"$AL_CODEX_API_KEY\" \"$OPENAI_API_KEY\" > %q\necho \"raw=sentinel-probe-secret\"\n", probeEnvFile)), 0o700)) // #nosec G306 -- test fixture script.
	if _, verErr := providerVersion(probeStub, AgentCodex); verErr == nil || strings.Contains(verErr.Error(), otherKey) || strings.Contains(verErr.Error(), "sentinel-probe-secret") {
		t.Fatalf("providerVersion leaked probe output or key: %v", verErr)
	}
	if seen, readErr := os.ReadFile(probeEnvFile); readErr != nil || string(seen) != "," { // #nosec G304 -- test-owned fixture output.
		t.Fatalf("providerVersion child saw billing env = %q (err=%v)", seen, readErr)
	}
}
