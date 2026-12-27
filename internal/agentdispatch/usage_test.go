package agentdispatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/pricing"
)

// dispatchUsage returns the usage that wait and inspect both report.
func dispatchUsage(t *testing.T, root, invocationID, wantState string) *Usage {
	t.Helper()
	var output bytes.Buffer
	_ = Wait(WaitRequest{Root: root, InvocationID: invocationID, Stdout: &output})
	var waited Result
	require.NoError(t, json.Unmarshal(output.Bytes(), &waited))
	require.Equal(t, wantState, waited.State)

	output.Reset()
	require.NoError(t, Inspect(InspectRequest{Root: root, InvocationID: invocationID, Stdout: &output}))
	var inspected inspectResult
	require.NoError(t, json.Unmarshal(output.Bytes(), &inspected))
	require.Equal(t, waited.Usage, inspected.Usage)
	return waited.Usage
}

func runUsageFixture(t *testing.T, agent, executable, script, wantError string) (dispatchExecRequest, Session) {
	t.Helper()
	root := writeDispatchRepo(t, dispatchRepoConfig{CodexLocalConfigDir: true})
	if agent == AgentGrok || agent == AgentMuse {
		heading := "[agents." + agent + "]\nenabled = "
		replaceDispatchConfigText(t, root, heading+"false", heading+"true")
	}
	if agent == AgentMuse {
		replaceDispatchConfigText(t, root, "[approvals]\nmode = \"all\"", "[approvals]\nmode = \"yolo\"")
	}
	binDir := t.TempDir()
	writeDispatchStub(t, binDir, executable, script)
	req := dispatchExecRequest{
		Root: root, Agent: agent, Prompt: "test usage",
		Env:      []string{"PATH=" + testPath(binDir), "AL_TEST_LOG=" + filepath.Join(t.TempDir(), "provider.log")},
		LookPath: mockLookPath(binDir),
	}
	err := executeFreshDispatch(req)
	if wantError == "" {
		require.NoError(t, err)
	} else {
		require.ErrorContains(t, err, wantError)
	}
	sessions, err := listSessions(root)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	return req, sessions[0]
}

func continueUsageFixture(t *testing.T, req dispatchExecRequest, session Session, wantError string) Session {
	t.Helper()
	err := executeContinueDispatch(req, session.Name)
	if wantError == "" {
		require.NoError(t, err)
	} else {
		require.ErrorContains(t, err, wantError)
	}
	resumed, err := loadSession(req.Root, session.Name)
	require.NoError(t, err)
	require.NotEqual(t, session.RunID, resumed.RunID)
	return resumed
}

const claudeUsageStub = `
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) session="$2"; shift ;;
    --resume) session="$2"; resumed=1; shift ;;
  esac
  shift
done
result() { printf '{"type":"result","session_id":"%s","result":"%s","is_error":%s,%s}\n' "$session" "$1" "$2" "$3"; }
`

func TestDispatchClaudeUsageOnCLIAndMCP(t *testing.T) {
	// A resumed Claude session reports session totals beside the usage of the
	// result. A counter of the wrong type must not fail the result.
	sessionTotals := `"total_cost_usd":0.75,"modelUsage":{"claude-opus-5-5":{"inputTokens":67,"outputTokens":53,"costUSD":"` + strings.Repeat("x", 300) + `"}}`
	req, session := runUsageFixture(t, AgentClaude, "claude", claudeUsageStub+`
printf '{"type":"system","subtype":"init","model":"claude-opus-5-5"}\n'
if [ -n "$resumed" ]; then
  result continued false '`+sessionTotals+`,"model_usage_since_last_result":{"claude-opus-5-5":{"inputTokens":50,"outputTokens":30,"costUSD":0.5}}'
else
  result done false '"total_cost_usd":0.25,"model_usage_since_last_result":{"claude-opus-5-5":{"inputTokens":17,"outputTokens":23,"cacheReadInputTokens":5,"cacheCreationInputTokens":0,"thinkingTokens":7,"costUSD":0.25}}'
fi
exit 0
`, "")
	usage := dispatchUsage(t, req.Root, session.RunID, dispatchStateCompleted)
	require.Equal(t, "claude-opus-5-5", usage.Model)
	require.Equal(t, new(17), usage.InputTokens)
	require.Equal(t, new(5), usage.CachedInputTokens)
	require.Equal(t, new(0), usage.CacheCreationTokens)
	require.Equal(t, new(23), usage.OutputTokens)
	require.Equal(t, new(7), usage.ThinkingTokens)
	require.Equal(t, new(0.25), usage.ProviderCostUSD)
	require.Nil(t, usage.EstimatedCostUSD)
	require.Equal(t, new(0.25), usage.CostUSD)
	require.Equal(t, CostProviderReported, usage.CostKind)

	client := newMCPTestSession(t, newMCPTestTools(req.Root))
	for _, name := range []string{ToolWait, ToolInspect} {
		got := decodeToolResult(t, callMCPTool(t, client, name, selectorInput{InvocationID: session.RunID}))
		require.Equal(t, usage, got.Usage, name)
	}

	resumed := continueUsageFixture(t, req, session, "")
	usage = dispatchUsage(t, req.Root, resumed.RunID, dispatchStateCompleted)
	require.Equal(t, new(50), usage.InputTokens)
	require.Equal(t, new(30), usage.OutputTokens)
	require.Equal(t, new(0.5), usage.ProviderCostUSD)
}

func TestDispatchClaudeUsageAcrossResults(t *testing.T) {
	for _, tc := range []struct {
		name, first, last, wantModel string
		resume, wantUsage            bool
	}{
		{"usage of each result is summed",
			`"model_usage_since_last_result":{"test":{"inputTokens":10,"outputTokens":3,"costUSD":0.1}}`,
			`"model_usage_since_last_result":{"test":{"inputTokens":20,"outputTokens":4,"costUSD":0.2}}`, "test", false, true},
		{"a later single-model result cannot relabel a mixed total",
			`"model_usage_since_last_result":{"test":{"inputTokens":6,"outputTokens":2,"costUSD":0.06},"other":{"inputTokens":4,"outputTokens":1,"costUSD":0.04}}`,
			`"model_usage_since_last_result":{"test":{"inputTokens":20,"outputTokens":4,"costUSD":0.2}}`, "", false, true},
		{"session totals from an older Claude count for a fresh invocation",
			`"modelUsage":{"test":{"inputTokens":10,"outputTokens":3,"costUSD":0.1}}`,
			`"modelUsage":{"test":{"inputTokens":30,"outputTokens":7,"costUSD":0.3}}`, "test", false, true},
		{"session totals from an older Claude are omitted on resume",
			`"modelUsage":{"test":{"inputTokens":110,"outputTokens":13,"costUSD":10.1}}`,
			`"modelUsage":{"test":{"inputTokens":130,"outputTokens":17,"costUSD":10.3}}`, "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The background task keeps the first result from completing the run.
			turns := `
printf '{"type":"system","subtype":"task_started","task_id":"background"}\n'
result initial false '` + tc.first + `'
result 'turn limit' true '` + tc.last + `'
exit 0
`
			script, wantStartError := claudeUsageStub+turns, "turn limit"
			if tc.resume {
				script = claudeUsageStub + `if [ -z "$resumed" ]; then result starter false '"num_turns":1'; exit 0; fi` + turns
				wantStartError = ""
			}
			req, session := runUsageFixture(t, AgentClaude, "claude", script, wantStartError)
			if tc.resume {
				session = continueUsageFixture(t, req, session, "turn limit")
			}
			usage := dispatchUsage(t, req.Root, session.RunID, dispatchStateFailed)
			if !tc.wantUsage {
				require.Nil(t, usage)
				return
			}
			require.Equal(t, new(30), usage.InputTokens)
			require.Equal(t, tc.wantModel, usage.Model)
			require.Equal(t, new(7), usage.OutputTokens)
			require.InDelta(t, 0.3, *usage.ProviderCostUSD, 1e-12)
		})
	}
}

const acpPromptUsage = `"usage":{"inputTokens":1,"outputTokens":2,"thoughtTokens":1,"cachedReadTokens":0}`

func acpUsageStub(model string, replacements ...string) string {
	const session = `"sessionId":"22222222-2222-4222-8222-222222222222"}}`
	return strings.NewReplacer(append(replacements,
		`"protocolVersion":1`, `"protocolVersion":1,"authMethods":[{"id":"cached_token"}]`,
		`*'"method":"session/set_model"'*`, `*'"method":"authenticate"'*|*'"method":"session/set_model"'*`,
		session, strings.TrimSuffix(session, "}}")+`,"models":{"currentModelId":"`+model+`"}}}`,
	)...).Replace(antigravityStructuredOK)
}

func TestDispatchACPUsage(t *testing.T) {
	for _, test := range []struct {
		agent, executable, model, promptUsage string
		wantInput, wantCached                 int
		wantReported                          *float64
		wantEstimate                          float64
	}{
		// Grok counts cache reads in its input total and reports its own cost.
		{AgentGrok, "grok", "grok-4.5",
			`"_meta":{"usage":{"inputTokens":120,"cachedReadTokens":80,"cacheCreationTokens":10,"outputTokens":30,"reasoningTokens":10,"modelCalls":1,"costUsdTicks":500000000}}`,
			30, 80, new(0.05), (40*2 + 80*0.3 + 30*6) / 1e6},
		// Antigravity reports cache reads separately from input.
		{AgentAntigravity, "agy", "gemini-4-neon-low",
			`"usage":{"inputTokens":100,"cachedReadTokens":800,"cachedWriteTokens":10,"outputTokens":30,"thoughtTokens":10,"totalTokens":940},"_meta":{"usage":{"inputTokens":999}}`,
			100, 800, nil, (100*3 + 800*0.15 + 10*3 + 30*15) / 1e6},
	} {
		t.Run(test.agent, func(t *testing.T) {
			req, session := runUsageFixture(t, test.agent, test.executable, acpUsageStub(test.model, acpPromptUsage, test.promptUsage), "")
			usage := dispatchUsage(t, req.Root, session.RunID, dispatchStateCompleted)
			require.Equal(t, test.model, usage.Model)
			require.Equal(t, new(test.wantInput), usage.InputTokens)
			require.Equal(t, new(test.wantCached), usage.CachedInputTokens)
			require.Equal(t, new(10), usage.CacheCreationTokens)
			require.Equal(t, new(30), usage.OutputTokens)
			require.Equal(t, new(10), usage.ThinkingTokens)
			require.Equal(t, test.wantReported, usage.ProviderCostUSD)
			require.InDelta(t, test.wantEstimate, *usage.EstimatedCostUSD, 1e-12)
			if test.wantReported != nil {
				require.Equal(t, CostProviderReported, usage.CostKind)
				require.Equal(t, test.wantReported, usage.CostUSD)
			} else {
				require.Equal(t, CostEstimatedAPIEquivalent, usage.CostKind)
				require.Equal(t, usage.EstimatedCostUSD, usage.CostUSD)
			}
		})
	}
}

func TestDispatchACPUsageSurvivesMalformedTelemetryAndFailure(t *testing.T) {
	// Even empty or malformed direct usage takes precedence over metadata.
	for _, raw := range []string{`"malformed"`, "{}", "null"} {
		script := acpUsageStub("gemini-4-neon-low", acpPromptUsage, `"usage":`+raw+`,"_meta":{"usage":{"inputTokens":999}}`)
		req, session := runUsageFixture(t, AgentAntigravity, "agy", script, "")
		require.Nil(t, dispatchUsage(t, req.Root, session.RunID, dispatchStateCompleted))
	}

	// Non-string unused sessionId fields in a prompt result must not fail live dispatch.
	nonStringSession := acpUsageStub("gemini-4-neon-low", acpPromptUsage, `"sessionId":123,"_meta":{"sessionId":{"nested":true}},`+acpPromptUsage)
	req, session := runUsageFixture(t, AgentAntigravity, "agy", nonStringSession, "")
	usage := dispatchUsage(t, req.Root, session.RunID, dispatchStateCompleted)
	require.NotNil(t, usage)
	require.Equal(t, new(1), usage.InputTokens)

	// An unpriced model keeps its token counts without a cost.
	stopped := acpUsageStub("unpriced-test-model", `"stopReason":"end_turn"`, `"stopReason":"max_tokens"`)
	req, session = runUsageFixture(t, AgentAntigravity, "agy", stopped, "max_tokens")
	usage = dispatchUsage(t, req.Root, session.RunID, dispatchStateFailed)
	require.Equal(t, "unpriced-test-model", usage.Model)
	require.Equal(t, new(1), usage.InputTokens)
	require.Equal(t, new(2), usage.OutputTokens)
	require.Nil(t, usage.CostUSD)
	require.Empty(t, usage.CostKind)
}

const museUsageStub = `
while [ "$#" -gt 0 ]; do
  case "$1" in --session-id) session="$2"; shift ;; esac
  shift
done
emit() { printf '{"schema_version":1,"stream":{"kind":"%s","id":"%s"},"payload_type":"%s","payload":%s}\n' "$1" "$session" "$2" "$3"; }
run() { printf '"command_id":"%s","run_stream":{"kind":"run","id":"%s"}' "$1" "$1"; }
`

func TestDispatchMuseUsageCountsOnlyInvocationRuns(t *testing.T) {
	req, session := runUsageFixture(t, AgentMuse, "muse", museUsageStub+`
emit session session.run.linked "{$(run root)}"
emit exec.usage run.usage "{$(run prior),\"models\":[{\"model\":\"muse-wonder-1.0\",\"input_tokens\":900,\"output_tokens\":900}]}"
emit exec.usage run.usage "{$(run root),\"calls\":1,\"models\":[{\"model\":\"muse-wonder-1.0\",\"input_tokens\":100,\"cached_tokens\":40,\"output_tokens\":12,\"reasoning_tokens\":3}]}"
emit session run.terminal.completed "{$(run root),\"terminal\":\"completed\",\"text\":\"done\"}"
`, "")
	usage := dispatchUsage(t, req.Root, session.RunID, dispatchStateCompleted)
	require.Equal(t, "muse-wonder-1.0", usage.Model)
	require.Equal(t, new(60), usage.InputTokens)
	require.Nil(t, usage.CacheCreationTokens)
	require.Equal(t, new(40), usage.CachedInputTokens)
	require.Equal(t, new(12), usage.OutputTokens)
	require.Equal(t, new(3), usage.ThinkingTokens)
	require.Equal(t, new(0.000488), usage.EstimatedCostUSD)
	require.Equal(t, usage.EstimatedCostUSD, usage.CostUSD)
	require.Equal(t, CostEstimatedAPIEquivalent, usage.CostKind)
}

func TestDispatchMuseUsageAcrossBackgroundRuns(t *testing.T) {
	const firstUsage = `emit exec.usage run.usage "{$(run first),\"models\":[{\"model\":\"muse\",\"input_tokens\":10,\"output_tokens\":2}]}"
`
	for _, tc := range []struct {
		name, first string
	}{
		{"each run's usage is summed, even when the first arrives late", firstUsage},
		{"a run without usage leaves the totals unknown", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, session := runUsageFixture(t, AgentMuse, "muse", museUsageStub+`
emit session session.run.linked "{$(run first)}"
emit session run.terminal.completed "{$(run first),\"terminal\":\"completed\",\"text\":\"\"}"
emit session runtime.command.accepted '{"client_id":"muse-runtime-background-terminal","command_kind":"turn.submit","command_id":"second"}'
emit session session.run.linked "{$(run second)}"
emit exec.usage run.usage "{$(run second),\"models\":[{\"model\":\"muse\",\"input_tokens\":20,\"output_tokens\":3}]}"
`+tc.first+`emit session run.terminal.failed "{$(run second),\"terminal\":\"failed\",\"reason\":\"tool failed\"}"
`, "tool failed")
			usage := dispatchUsage(t, req.Root, session.RunID, dispatchStateFailed)
			if tc.first == "" {
				require.Nil(t, usage)
				return
			}
			require.Equal(t, "muse", usage.Model)
			require.Nil(t, usage.InputTokens)
			require.Equal(t, new(5), usage.OutputTokens)
		})
	}
}

func TestMuseRunUsage(t *testing.T) {
	event := func(kind, payloadType, payload string) string {
		return `{"schema_version":1,"stream":{"kind":"` + kind + `","id":"session"},"payload_type":"` + payloadType + `","payload":{` + payload + `}}` + "\n"
	}
	run := func(id string) string {
		return `"command_id":"` + id + `","run_stream":{"kind":"run","id":"` + id + `"}`
	}
	answerUsage := func(t *testing.T, stream string, baseline ...*museRecoveryBaseline) *Usage {
		t.Helper()
		var answer providerEvent
		require.NoError(t, readStructuredEventsWithLineage(strings.NewReader(stream), io.Discard, AgentMuse, "session", false, func(event providerEvent) error {
			if event.Kind == eventAnswer {
				answer = event
			}
			return nil
		}, nil, baseline...))
		require.Equal(t, "done", answer.Answer)
		return summarizeUsage(answer.Usage)
	}
	terminal := event("session", "run.terminal.completed", run("root")+`,"terminal":"completed","text":"done"`)

	const ember = `{"model":"muse-ember-1.0","input_tokens":210000,"cached_tokens":10000,"output_tokens":20}`
	const wonder = `{"model":"muse-wonder-1.0","input_tokens":100,"cached_tokens":40,"output_tokens":12}`
	for _, tc := range []struct {
		payload string
		input   *int
		cost    *float64
	}{
		{`"models":[{"model":"muse-wonder-full-1.0","input_tokens":100,"cached_tokens":40,"output_tokens":12}]`, new(60), nil},
		{`"models":[{"model":"muse-wonder-full-1.0","input_tokens":100,"output_tokens":12}]`, nil, nil},
		{`"models":[{"model":"muse-wonder-1.0","input_tokens":10,"cached_tokens":11,"output_tokens":12}]`, nil, nil},
		{`"models":[{"model":"muse-wonder-1.0","input_tokens":100,"output_tokens":12}]`, nil, nil},
		{`"calls":1,"models":[{"model":"muse-ember-1.0","input_tokens":210000,"output_tokens":20}]`, nil, nil},
		{`"models":[{"model":"muse-ember-1.0","input_tokens":200000,"cached_tokens":10000,"output_tokens":20}]`, new(190000), new(0.01905)},
		{`"models":[` + ember + `]`, new(200000), new(0.0401)},
		{`"calls":0,"models":[` + ember + `]`, new(200000), new(0.0401)},
		{`"calls":[1],"models":[` + ember + `]`, new(200000), new(0.0401)},
		{`"calls":2,"models":[` + ember + `]`, new(200000), new(0.0401)},
		{`"calls":1,"models":[` + ember + `]`, new(200000), new(0.06015)},
		{`"calls":2,"models":[` + ember + "," + wonder + `]`, new(200060), new(0.06015 + 0.000488)},
		{`"calls":3,"models":[` + ember + "," + wonder + `]`, new(200060), new(0.0401 + 0.000488)},
	} {
		stream := event("session", "session.run.linked", run("root")) + event("exec.usage", "run.usage", run("root")+","+tc.payload) + terminal
		usage := answerUsage(t, stream)
		require.Equal(t, tc.input, usage.InputTokens)
		require.Nil(t, usage.CacheCreationTokens)
		if tc.cost == nil {
			require.Nil(t, usage.EstimatedCostUSD, tc.payload)
		} else {
			require.NotNil(t, usage.EstimatedCostUSD, tc.payload)
			require.InDelta(t, *tc.cost, *usage.EstimatedCostUSD, 1e-12, tc.payload)
		}
		require.Equal(t, usage.EstimatedCostUSD, usage.CostUSD)
	}

	// Resumed output can start after the root link, beside another run's events.
	recovered := event("exec.usage", "run.usage", run("root")+`,"models":[{"model":"muse","input_tokens":120,"output_tokens":2},{"model":"other","input_tokens":30,"output_tokens":3}]`) +
		event("session", "task.stream.linked", run("foreign")) +
		event("exec.usage", "run.usage", run("foreign")+`,"models":[{"model":"muse","input_tokens":900}]`) + terminal
	usage := answerUsage(t, recovered, &museRecoveryBaseline{SessionID: "session", RootID: "root", ViewCursor: "cursor"})
	require.Empty(t, usage.Model)
	require.Equal(t, new(5), usage.OutputTokens)

	models := strings.Repeat(`{"model":"muse","output_tokens":1},`, museUsageModelsLimit) + `{"model":"muse","output_tokens":1}`
	oversized := event("session", "session.run.linked", run("root")) +
		event("exec.usage", "run.usage", run("root")+`,"models":[`+models+`]`) + terminal
	require.Nil(t, answerUsage(t, oversized))
}

const codexHistory = `{"type":"session_meta","payload":{"id":"11111111-1111-4111-8111-111111111111"}}
{"type":"turn_context","payload":{"model":"gpt-6.2-sol"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":10,"output_tokens":10,"reasoning_output_tokens":4},"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":10,"output_tokens":10,"reasoning_output_tokens":4}}}}
`

// Codex repeats the latest snapshot when a session resumes and after a request.
const codexResumed = `{"type":"turn_context","payload":{"model":"gpt-6.2-sol"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":10,"output_tokens":10,"reasoning_output_tokens":4},"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":10,"output_tokens":10,"reasoning_output_tokens":4}}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":35,"cached_input_tokens":15,"cache_write_input_tokens":4,"output_tokens":6,"reasoning_output_tokens":0},"total_token_usage":{"input_tokens":135,"cached_input_tokens":55,"cache_write_input_tokens":14,"output_tokens":16,"reasoning_output_tokens":4}}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":35,"cached_input_tokens":15,"cache_write_input_tokens":4,"output_tokens":6,"reasoning_output_tokens":0},"total_token_usage":{"input_tokens":135,"cached_input_tokens":55,"cache_write_input_tokens":14,"output_tokens":16,"reasoning_output_tokens":4}}}}
`

func TestDispatchCodexUsageCountsOnlyCurrentInvocation(t *testing.T) {
	// Official short-context rates in USD per 1M tokens.
	for _, tc := range []struct {
		model                      string
		input, write, read, output float64
	}{
		{"gpt-6.2-sol", 2, 2.50, 0.10, 10},
		{"gpt-6.3-astra", 8, 10, 0.40, 40},
	} {
		t.Run(tc.model, func(t *testing.T) {
			model := strings.NewReplacer("gpt-6.2-sol", tc.model)
			req, session := runUsageFixture(t, AgentCodex, "codex", `
dir="$CODEX_HOME/sessions/2026/12/08"
mkdir -p "$dir"
rollout="$dir/rollout-2026-12-08T06-30-34-11111111-1111-4111-8111-111111111111.jsonl"
if [ ! -e "$rollout" ]; then
  cat > "$rollout" <<'JSONL'
`+model.Replace(codexHistory)+`JSONL
else
  cat >> "$rollout" <<'JSONL'
`+model.Replace(codexResumed)+`JSONL
fi
printf '{"type":"item.completed","item":{"type":"agent_message","text":"done"}}\n'
`, "")
			fresh := dispatchUsage(t, req.Root, session.RunID, dispatchStateCompleted)
			require.Equal(t, tc.model, fresh.Model)
			require.Equal(t, new(50), fresh.InputTokens)
			require.Equal(t, new(4), fresh.ThinkingTokens)
			require.InDelta(t, (50*tc.input+40*tc.read+10*tc.write+10*tc.output)/1e6, *fresh.EstimatedCostUSD, 1e-12)
			require.Equal(t, CostEstimatedAPIEquivalent, fresh.CostKind)

			resumed := continueUsageFixture(t, req, session, "")
			require.Equal(t, session.ProviderSessionID, resumed.ProviderSessionID)
			usage := dispatchUsage(t, req.Root, resumed.RunID, dispatchStateCompleted)
			require.Equal(t, tc.model, usage.Model)
			require.Equal(t, new(16), usage.InputTokens)
			require.Equal(t, new(15), usage.CachedInputTokens)
			require.Equal(t, new(4), usage.CacheCreationTokens)
			require.Equal(t, new(6), usage.OutputTokens)
			require.Equal(t, new(0), usage.ThinkingTokens)
			require.InDelta(t, (16*tc.input+15*tc.read+4*tc.write+6*tc.output)/1e6, *usage.EstimatedCostUSD, 1e-12)
			require.Equal(t, CostEstimatedAPIEquivalent, usage.CostKind)
			require.Equal(t, fresh, dispatchUsage(t, req.Root, session.RunID, dispatchStateCompleted))
		})
	}
}

func TestCodexResumeUsesNewestRolloutAndReconcilesEstimate(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	root := t.TempDir()
	sessions := filepath.Join(root, "provider", ".codex", "sessions")
	require.NoError(t, os.MkdirAll(sessions, 0o700))
	// Codex continues a revised thread in a later file with a revision suffix.
	stale := filepath.Join(sessions, "rollout-2026-12-08T06-30-34-"+id+".jsonl")
	active := filepath.Join(sessions, "rollout-2026-12-09T06-30-34-"+id+"_22222222-2222-7222-8222-222222222222.jsonl")
	require.NoError(t, os.WriteFile(stale, []byte(codexHistory), 0o600))
	command := providerCommand{Provider: AgentCodex, RunMode: dispatchModeResume, SessionID: id,
		WorkDir: filepath.Join(root, "provider"), Env: []string{"CODEX_HOME=.codex"},
	}
	run, _ := newWaitTestRun(t, root)
	run.Record.ProviderSessionID = id
	negativeWrites := strings.NewReplacer(
		`"cache_write_input_tokens":10,`, `"cache_write_input_tokens":-2,`,
		`"cache_write_input_tokens":14,`, `"cache_write_input_tokens":-1,`,
	)
	for _, tc := range []struct {
		name, history, appended, wantModel string
		wantInput, wantCacheCreation       *int
		wantOutput                         int
		wantEstimate                       bool
	}{
		{"every request recorded", codexHistory, codexResumed, "gpt-6.2-sol", new(16), new(4), 6, true},
		// Without the request that explains the totals, tokens are still factual.
		{"missing request snapshot", codexHistory, strings.Replace(codexResumed, `"last_token_usage":{"input_tokens":35,`, `"last_token_usage":{"input_tokens":20,`, 2), "gpt-6.2-sol", new(16), new(4), 6, false},
		{"missing cache writes", codexHistory, strings.ReplaceAll(codexResumed, `"cache_write_input_tokens":14,`, ""), "gpt-6.2-sol", new(20), nil, 6, true},
		{"zero writes in the invocation despite earlier session writes", codexHistory, strings.NewReplacer(
			`"cache_write_input_tokens":4,`, `"cache_write_input_tokens":0,`,
			`"cache_write_input_tokens":14,`, `"cache_write_input_tokens":10,`,
		).Replace(codexResumed), "gpt-6.2-sol", new(20), nil, 6, true},
		{"negative session cache writes", negativeWrites.Replace(codexHistory), negativeWrites.Replace(codexResumed), "gpt-6.2-sol", new(20), nil, 6, true},
		{"observed model change", codexHistory, codexResumed + `{"type":"turn_context","payload":{"model":"gpt-6.2-astra"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":7,"cached_input_tokens":2,"cache_write_input_tokens":1,"output_tokens":1},"total_token_usage":{"input_tokens":142,"cached_input_tokens":57,"cache_write_input_tokens":15,"output_tokens":17}}}}
`, "", new(20), new(5), 7, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(active, []byte(tc.history), 0o600))
			baseline := captureCodexUsageBaseline(command, run.Dir)
			require.NoError(t, os.WriteFile(active, []byte(tc.history+tc.appended), 0o600))
			usage := collectCodexUsage(command, run, baseline)
			require.Equal(t, tc.wantModel, usage.Model)
			require.Equal(t, tc.wantInput, usage.InputTokens)
			require.Equal(t, tc.wantCacheCreation, usage.CacheCreationTokens)
			require.Equal(t, new(tc.wantOutput), usage.OutputTokens)
			require.Equal(t, tc.wantEstimate, usage.EstimatedCostUSD != nil)
		})
	}
	// A resumed invocation whose history could not be read reports no usage.
	require.Nil(t, collectCodexUsage(command, run, nil))
}

func TestTerminalStateUpdatesKeepCollectedUsage(t *testing.T) {
	for _, state := range []string{dispatchStateCancelled, dispatchStateFailed} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			run, _ := newWaitTestRun(t, root)
			if state == dispatchStateCancelled {
				_, _, _, err := beginCancellation(root, run.Record.ID, nil)
				require.NoError(t, err)
			}
			run.Record.setUsage(summarizeUsage(&Usage{Model: "test-model", ProviderCostUSD: new(0.05)}))
			cause := errors.New("provider stopped")
			if state == dispatchStateFailed {
				cause = newUnprovenProviderTerminationError(cause, "shutdown", errors.New("missing proof"))
			}
			require.Error(t, recordDispatchFailure(dispatchExecution{Root: root, Run: run}, cause))
			var output bytes.Buffer
			require.NoError(t, Inspect(InspectRequest{Root: root, InvocationID: run.Record.ID, Stdout: &output}))
			var inspected inspectResult
			require.NoError(t, json.Unmarshal(output.Bytes(), &inspected))
			require.Equal(t, state, inspected.State)
			require.Equal(t, new(0.05), inspected.Usage.CostUSD)
		})
	}
}

func TestDispatchUsageFromLegacyRecords(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		agent, wantModel      string
		cacheWrite, wantInput *int
	}{
		{AgentClaude, "", new(5), new(70)},
		{AgentAntigravity, "legacy-model", new(5), new(70)},
		{AgentCodex, "", new(5), new(45)},
		{AgentCodex, "", new(0), new(50)},
		{AgentCodex, "", nil, new(50)},
		{AgentGrok, "legacy-model", new(5), new(45)},
		{AgentMuse, "", nil, new(50)},
	} {
		run, _ := newWaitTestRun(t, root)
		run.Record.Agent = tc.agent
		tokens := pricing.Tokens{InputTokens: new(70), CachedInputTokens: new(20), CacheCreationTokens: tc.cacheWrite, OutputTokens: new(8)}
		run.Record.Usage = &Usage{Model: "legacy-model", Tokens: tokens, EstimatedCostUSD: new(0.05)}
		setDispatchFailure(&run.Record, errors.New("legacy failure"), recoveryAcceptanceUnknown, run.Record.StartedAt)
		require.NoError(t, writeRunRecord(run.Dir, &run.Record))
		usage := dispatchUsage(t, root, run.Record.ID, dispatchStateFailed)
		require.Equal(t, tc.wantInput, usage.InputTokens, tc.agent)
		if tc.agent == AgentCodex && (tc.cacheWrite == nil || *tc.cacheWrite == 0) {
			require.Nil(t, usage.CacheCreationTokens)
		}
		require.Equal(t, tc.wantModel, usage.Model, tc.agent)
		require.Equal(t, new(0.05), usage.CostUSD, tc.agent)
	}
}
