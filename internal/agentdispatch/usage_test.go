package agentdispatch

import (
	"bytes"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func readDispatchUsage(t *testing.T, root, invocationID string) *Usage {
	t.Helper()
	var output bytes.Buffer
	require.NoError(t, Wait(WaitRequest{Root: root, InvocationID: invocationID, Stdout: &output}))
	var waited Result
	require.NoError(t, json.Unmarshal(output.Bytes(), &waited))
	require.Equal(t, dispatchStateCompleted, waited.State)
	require.NotNil(t, waited.Usage)

	output.Reset()
	require.NoError(t, Inspect(InspectRequest{Root: root, InvocationID: invocationID, Stdout: &output}))
	var inspected InspectResult
	require.NoError(t, json.Unmarshal(output.Bytes(), &inspected))
	require.Equal(t, waited.Usage, inspected.Usage)
	return waited.Usage
}

func startUsageFixture(t *testing.T, agent, executable, script string) (dispatchExecRequest, Session) {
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
	require.NoError(t, executeFreshDispatch(req))
	sessions, err := listSessions(root)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	return req, sessions[0]
}

func TestDispatchClaudeUsageOnCLIAndMCP(t *testing.T) {
	req, session := startUsageFixture(t, AgentClaude, "claude", `
while [ "$#" -gt 0 ]; do
  case "$1" in --session-id) session="$2"; shift ;; esac
  shift
done
printf '{"type":"system","subtype":"init","model":"claude-opus-5"}\n'
printf '{"type":"result","session_id":"%s","result":"done","is_error":false,"total_cost_usd":0,"usage":{"input_tokens":17,"cache_read_input_tokens":0,"output_tokens":23,"output_tokens_details":{"thinking_tokens":7}}}\n' "$session"
exit 0
`)
	usage := readDispatchUsage(t, req.Root, session.RunID)
	require.Equal(t, "claude-opus-5", usage.Model)
	require.Equal(t, new(17), usage.InputTokens)
	require.Equal(t, new(0), usage.CachedInputTokens)
	require.Nil(t, usage.CacheCreationTokens)
	require.Equal(t, new(23), usage.OutputTokens)
	require.Equal(t, new(7), usage.ThinkingTokens)
	require.Equal(t, new(0.0), usage.ProviderCostUSD)
	require.Nil(t, usage.EstimatedCostUSD)
	require.Equal(t, new(0.0), usage.CostUSD)
	require.Equal(t, CostProviderReported, usage.CostKind)

	client := newMCPTestSession(t, newMCPTestTools(req.Root))
	for _, name := range []string{ToolWait, ToolInspect} {
		got := decodeToolResult(t, callMCPTool(t, client, name, SelectorInput{InvocationID: session.RunID}))
		require.Equal(t, usage, got.Usage, name)
	}
}

func TestDispatchACPUsage(t *testing.T) {
	for _, test := range []struct {
		agent, executable, model, promptTelemetry string
		wantInput, wantCached, wantOutput         int
		wantReported                              *float64
		wantEstimate                              float64
	}{
		{
			AgentGrok, "grok", "grok-4.5",
			`"_meta":{"usage":{"inputTokens":120,"cachedReadTokens":80,"cacheCreationTokens":0,"outputTokens":30,"reasoningTokens":10,"costUsdTicks":500000000}}`,
			120, 80, 30, new(0.05), (40*2 + 80*0.3 + 30*6) / 1e6,
		},
		{
			AgentAntigravity, "agy", "gemini-4-neon-low",
			`"usage":{"inputTokens":100,"cachedReadTokens":800,"cachedWriteTokens":0,"outputTokens":30,"thoughtTokens":10,"totalTokens":930}`,
			100, 800, 30, nil, (100*3 + 800*0.15 + 30*15) / 1e6,
		},
	} {
		t.Run(test.agent, func(t *testing.T) {
			script := strings.NewReplacer(
				`"protocolVersion":1`, `"protocolVersion":1,"authMethods":[{"id":"cached_token"}]`,
				`*'"method":"session/set_model"'*`, `*'"method":"authenticate"'*|*'"method":"session/set_model"'*`,
				`"sessionId":"22222222-2222-4222-8222-222222222222"}}`, `"sessionId":"22222222-2222-4222-8222-222222222222","configOptions":[{"category":"model","currentValue":"`+test.model+`"}]}}`,
				`"usage":{"inputTokens":1,"outputTokens":2,"thoughtTokens":1,"cachedReadTokens":0}`, test.promptTelemetry,
			).Replace(antigravityStructuredOK)
			req, session := startUsageFixture(t, test.agent, test.executable, script)
			usage := readDispatchUsage(t, req.Root, session.RunID)
			require.Equal(t, test.model, usage.Model)
			require.Equal(t, new(test.wantInput), usage.InputTokens)
			require.Equal(t, new(test.wantCached), usage.CachedInputTokens)
			require.Equal(t, new(0), usage.CacheCreationTokens)
			require.Equal(t, new(test.wantOutput), usage.OutputTokens)
			require.Equal(t, new(10), usage.ThinkingTokens)
			require.Equal(t, test.wantReported, usage.ProviderCostUSD)
			require.NotNil(t, usage.EstimatedCostUSD)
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

func TestDispatchMuseUsesOnlyLinkedRunUsage(t *testing.T) {
	req, session := startUsageFixture(t, AgentMuse, "muse", `
while [ "$#" -gt 0 ]; do
  case "$1" in --session-id) session="$2"; shift ;; esac
  shift
done
printf '{"schema_version":1,"stream":{"kind":"session","id":"%s"},"payload_type":"session.run.linked","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"}}}\n' "$session"
printf '{"schema_version":1,"stream":{"kind":"session","id":"%s"},"payload_type":"run.model.configured","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"},"model_id":"muse-spark-1.3"}}\n' "$session"
printf '{"schema_version":1,"stream":{"kind":"exec.usage","id":"%s"},"payload_type":"run.usage","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"},"models":[{"input_tokens":100,"cached_tokens":40,"output_tokens":12,"reasoning_tokens":3,"model":"muse-spark-1.3"},{"input_tokens":20,"cached_tokens":2,"output_tokens":8,"reasoning_tokens":0,"model":"muse-other"}]}}\n' "$session"
printf '{"schema_version":1,"stream":{"kind":"exec.usage","id":"%s"},"payload_type":"run.usage","payload":{"command_id":"prior","run_stream":{"kind":"run","id":"prior"},"models":[{"input_tokens":900,"cached_tokens":0,"output_tokens":900,"model":"muse-other"}]}}\n' "$session"
printf '{"schema_version":1,"stream":{"kind":"session","id":"%s"},"payload_type":"run.terminal.completed","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"},"terminal":"completed","text":"done","_meta":{"usage":{"costUsdTicks":500000000}}}}\n' "$session"
`)
	usage := readDispatchUsage(t, req.Root, session.RunID)
	require.Equal(t, "muse-spark-1.3", usage.Model)
	require.Equal(t, new(120), usage.InputTokens)
	require.Equal(t, new(42), usage.CachedInputTokens)
	require.Equal(t, new(20), usage.OutputTokens)
	require.Equal(t, new(3), usage.ThinkingTokens)
	require.Nil(t, usage.CacheCreationTokens)
	require.Equal(t, new(0.05), usage.ProviderCostUSD)
	require.Equal(t, CostProviderReported, usage.CostKind)
	require.Nil(t, usage.EstimatedCostUSD)
}

func TestMuseRecoveredRootRetainsOnlyItsUsage(t *testing.T) {
	const rootTelemetry = `{"schema_version":1,"stream":{"kind":"session","id":"session"},"payload_type":"run.model.configured","payload":{"command_id":"recovered","run_stream":{"kind":"run","id":"recovered"},"model_id":"muse-spark-1.3"}}
{"schema_version":1,"stream":{"kind":"exec.usage","id":"session"},"payload_type":"run.usage","payload":{"command_id":"recovered","run_stream":{"kind":"run","id":"recovered"},"models":[{"model":"other-model","input_tokens":120,"cached_tokens":42,"output_tokens":20,"reasoning_tokens":0}]}}
`
	const foreignTelemetry = `{"schema_version":1,"stream":{"kind":"session","id":"session"},"payload_type":"task.stream.linked","payload":{"command_id":"foreign","run_stream":{"kind":"run","id":"foreign"}}}
{"schema_version":1,"stream":{"kind":"session","id":"session"},"payload_type":"run.model.configured","payload":{"command_id":"foreign","run_stream":{"kind":"run","id":"foreign"},"model_id":"foreign-model"}}
{"schema_version":1,"stream":{"kind":"exec.usage","id":"session"},"payload_type":"run.usage","payload":{"command_id":"foreign","run_stream":{"kind":"run","id":"foreign"},"models":[{"model":"foreign-model","input_tokens":900}]}}
`
	const terminal = `{"schema_version":1,"stream":{"kind":"session","id":"session"},"payload_type":"run.terminal.completed","payload":{"command_id":"recovered","run_stream":{"kind":"run","id":"recovered"},"terminal":"completed","text":"done"}}
`
	for _, tc := range []struct{ name, extra string }{
		{"without a root link", ""},
		{"with an unrelated candidate", foreignTelemetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseline := &museRecoveryBaseline{SessionID: "session", RootID: "recovered", ViewCursor: "cursor"}
			var answer providerEvent
			err := readStructuredEventsWithLineage(strings.NewReader(rootTelemetry+tc.extra+terminal), io.Discard, AgentMuse, baseline.SessionID, false, func(event providerEvent) error {
				if event.Kind == eventAnswer {
					answer = event
				}
				return nil
			}, nil, baseline)
			require.NoError(t, err)
			require.Equal(t, "done", answer.Answer)
			require.Equal(t, museSessionRead, answer.LineageSource)
			require.NotNil(t, answer.Usage)
			require.Equal(t, "muse-spark-1.3", answer.Usage.Model)
			require.Equal(t, new(120), answer.Usage.InputTokens)
			require.Equal(t, new(42), answer.Usage.CachedInputTokens)
			require.Equal(t, new(20), answer.Usage.OutputTokens)
			require.Equal(t, new(0), answer.Usage.ThinkingTokens)
		})
	}
}

func TestDispatchCodexRolloutUsageOnlyCountsCurrentInvocation(t *testing.T) {
	req, session := startUsageFixture(t, AgentCodex, "codex", `
dir="$CODEX_HOME/sessions/2026/12/08"
mkdir -p "$dir"
rollout="$dir/rollout-2026-12-08T06-30-34-11111111-1111-4111-8111-111111111111.jsonl"
if [ ! -e "$rollout" ]; then
  cat > "$rollout" <<'JSONL'
{"type":"session_meta","payload":{"id":"11111111-1111-4111-8111-111111111111"}}
{"type":"turn_context","payload":{"model":"gpt-6.2-sol"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":10,"output_tokens":10,"reasoning_output_tokens":4}}}}
JSONL
else
  cat >> "$rollout" <<'JSONL'
{"type":"turn_context","payload":{"model":"gpt-6.2-sol"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":10,"output_tokens":10,"reasoning_output_tokens":4}}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":135,"cached_input_tokens":55,"cache_write_input_tokens":14,"output_tokens":16,"reasoning_output_tokens":4}}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":135,"cached_input_tokens":55,"cache_write_input_tokens":14,"output_tokens":16,"reasoning_output_tokens":4}}}}
JSONL
fi
printf '{"type":"item.completed","item":{"type":"agent_message","text":"done"}}\n'
`)
	fresh := readDispatchUsage(t, req.Root, session.RunID)
	require.Equal(t, "gpt-6.2-sol", fresh.Model)
	require.Equal(t, new(100), fresh.InputTokens)
	require.Equal(t, new(4), fresh.ThinkingTokens)
	require.NotNil(t, fresh.EstimatedCostUSD)
	require.InDelta(t, 0.000229, *fresh.EstimatedCostUSD, 1e-12)

	require.NoError(t, executeContinueDispatch(req, session.Name))
	resumed, err := loadSession(req.Root, session.Name)
	require.NoError(t, err)
	require.Equal(t, session.ProviderSessionID, resumed.ProviderSessionID)
	require.NotEqual(t, session.RunID, resumed.RunID)
	usage := readDispatchUsage(t, req.Root, resumed.RunID)
	require.Equal(t, "gpt-6.2-sol", usage.Model)
	require.Equal(t, new(35), usage.InputTokens)
	require.Equal(t, new(15), usage.CachedInputTokens)
	require.Equal(t, new(4), usage.CacheCreationTokens)
	require.Equal(t, new(6), usage.OutputTokens)
	require.Equal(t, new(0), usage.ThinkingTokens)
	require.NotNil(t, usage.EstimatedCostUSD)
	require.InDelta(t, (16*2+15*0.10+4*2.50+6*10)/1e6, *usage.EstimatedCostUSD, 1e-12)
	require.Equal(t, fresh, readDispatchUsage(t, req.Root, session.RunID))
}

func TestDispatchUnknownModelPreservesUsageWithoutCost(t *testing.T) {
	script := strings.NewReplacer(
		`"sessionId":"22222222-2222-4222-8222-222222222222"}}`,
		`"sessionId":"22222222-2222-4222-8222-222222222222","models":{"currentModelId":"unpriced-test-model"}}}`,
	).Replace(antigravityStructuredOK)
	req, session := startUsageFixture(t, AgentAntigravity, "agy", script)
	usage := readDispatchUsage(t, req.Root, session.RunID)
	require.Equal(t, "unpriced-test-model", usage.Model)
	require.Equal(t, new(1), usage.InputTokens)
	require.Equal(t, new(0), usage.CachedInputTokens)
	require.Equal(t, new(2), usage.OutputTokens)
	require.Equal(t, new(1), usage.ThinkingTokens)
	require.Nil(t, usage.EstimatedCostUSD)
	require.Nil(t, usage.ProviderCostUSD)
	require.Nil(t, usage.CostUSD)
	require.Empty(t, usage.CostKind)
}

func TestDispatchMalformedUsageKeepsCompletedResult(t *testing.T) {
	script := strings.Replace(antigravityStructuredOK,
		`"usage":{"inputTokens":1,"outputTokens":2,"thoughtTokens":1,"cachedReadTokens":0}`,
		`"usage":"malformed"`, 1)
	req, session := startUsageFixture(t, AgentAntigravity, "agy", script)
	var output bytes.Buffer
	require.NoError(t, Wait(WaitRequest{Root: req.Root, InvocationID: session.RunID, Stdout: &output}))
	var waited Result
	require.NoError(t, json.Unmarshal(output.Bytes(), &waited))
	require.Equal(t, dispatchStateCompleted, waited.State)
	require.NotContains(t, output.String(), `"usage"`)
}
