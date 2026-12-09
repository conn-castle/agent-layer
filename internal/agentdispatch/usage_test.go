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

	"github.com/klauspost/compress/zstd"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/pricing"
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
	return runUsageFixture(t, agent, executable, script, "")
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

func TestDispatchClaudeUsageOnCLIAndMCP(t *testing.T) {
	req, session := startUsageFixture(t, AgentClaude, "claude", `
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) session="$2"; shift ;;
    --resume) session="$2"; resumed=1; shift ;;
  esac
  shift
done
printf '{"type":"system","subtype":"init","model":"claude-opus-5"}\n'
if [ -n "$resumed" ]; then
  printf '{"type":"result","session_id":"%s","result":"continued","is_error":false,"total_cost_usd":1.2,"usage":{"input_tokens":50,"output_tokens":30}}\n' "$session"
else
  printf '{"type":"result","session_id":"%s","result":"done","is_error":false,"total_cost_usd":0,"modelUsage":{"claude-opus-5":{"inputTokens":17,"outputTokens":23,"cacheCreationInputTokens":0}},"usage":{"input_tokens":99,"cache_read_input_tokens":0,"cache_creation_input_tokens":5,"output_tokens_details":{"thinking_tokens":7}}}\n' "$session"
fi
exit 0
`)
	usage := readDispatchUsage(t, req.Root, session.RunID)
	require.Equal(t, "claude-opus-5", usage.Model)
	require.Equal(t, new(17), usage.InputTokens)
	require.Equal(t, new(0), usage.CachedInputTokens)
	require.Equal(t, new(0), usage.CacheCreationTokens)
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

	t.Run("single unscoped result on resume", func(t *testing.T) {
		require.NoError(t, executeContinueDispatch(req, session.Name))
		resumed, err := loadSession(req.Root, session.Name)
		require.NoError(t, err)
		require.NotEqual(t, session.RunID, resumed.RunID)

		var output bytes.Buffer
		require.NoError(t, Wait(WaitRequest{Root: req.Root, InvocationID: resumed.RunID, Stdout: &output}))
		var waited Result
		require.NoError(t, json.Unmarshal(output.Bytes(), &waited))
		require.Equal(t, dispatchStateCompleted, waited.State)
		require.Nil(t, waited.Usage)

		output.Reset()
		require.NoError(t, Inspect(InspectRequest{Root: req.Root, InvocationID: resumed.RunID, Stdout: &output}))
		var inspected InspectResult
		require.NoError(t, json.Unmarshal(output.Bytes(), &inspected))
		require.Nil(t, inspected.Usage)
	})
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
			`"_meta":{"usage":{"inputTokens":120,"cachedReadTokens":80,"cacheCreationTokens":0,"cachedWriteTokens":8,"outputTokens":30,"reasoningTokens":10,"costUsdTicks":500000000}}`,
			120, 80, 30, new(0.05), (40*2 + 80*0.3 + 30*6) / 1e6,
		},
		{
			AgentAntigravity, "agy", "gemini-4-neon-low",
			`"usage":{"inputTokens":100,"cachedReadTokens":800,"cacheCreationTokens":-1,"cachedWriteTokens":0,"outputTokens":30,"reasoningTokens":-1,"thoughtTokens":10,"totalTokens":930,"costUsdTicks":"unavailable"},"_meta":{"usage":{"inputTokens":-1}}`,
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
	script := `
while [ "$#" -gt 0 ]; do
  case "$1" in --session-id) session="$2"; shift ;; esac
  shift
done
printf '{"schema_version":1,"stream":{"kind":"session","id":"%s"},"payload_type":"session.run.linked","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"}}}\n' "$session"
printf '{"schema_version":1,"stream":{"kind":"session","id":"%s"},"payload_type":"run.model.configured","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"},"model_id":"muse-spark-1.3"}}\n' "$session"
printf '{"schema_version":1,"stream":{"kind":"exec.usage","id":"%s"},"payload_type":"run.usage","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"},"models":[{"input_tokens":100,"cached_tokens":40,"output_tokens":12,"reasoning_tokens":3,"model":"muse-spark-1.3"},{"input_tokens":20,"cached_tokens":2,"output_tokens":8,"reasoning_tokens":0,"model":"muse-other"}]}}\n' "$session"
printf '{"schema_version":1,"stream":{"kind":"exec.usage","id":"%s"},"payload_type":"run.usage","payload":{"command_id":"prior","run_stream":{"kind":"run","id":"prior"},"models":[{"input_tokens":900,"cached_tokens":0,"output_tokens":900,"model":"muse-other"}]}}\n' "$session"
printf '{"schema_version":1,"stream":{"kind":"session","id":"%s"},"payload_type":"run.terminal.completed","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"},"terminal":"completed","text":"done","_meta":{"usage":{"cacheCreationTokens":[91],"cachedWriteTokens":0,"costUsdTicks":500000000,"modelCalls":"OVERSIZED","inputTokens":"OVERSIZED"}}}}\n' "$session"
`
	req, session := startUsageFixture(t, AgentMuse, "muse", strings.ReplaceAll(script, "OVERSIZED", strings.Repeat("x", 257)))
	usage := readDispatchUsage(t, req.Root, session.RunID)
	require.Equal(t, "muse-spark-1.3", usage.Model)
	require.Equal(t, new(120), usage.InputTokens)
	require.Equal(t, new(42), usage.CachedInputTokens)
	require.Equal(t, new(20), usage.OutputTokens)
	require.Equal(t, new(3), usage.ThinkingTokens)
	require.Equal(t, new(0), usage.CacheCreationTokens)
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
{"type":"session_meta","payload":{"id":"22222222-2222-4222-8222-222222222222"}}
{"type":"turn_context","payload":{"model":"gpt-6.2-sol"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":10,"output_tokens":10,"reasoning_output_tokens":4},"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":10,"output_tokens":10,"reasoning_output_tokens":4}}}}
JSONL
else
  cat >> "$rollout" <<'JSONL'
{"type":"turn_context","payload":{"model":"gpt-6.2-sol"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":10,"output_tokens":10,"reasoning_output_tokens":4},"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":10,"output_tokens":10,"reasoning_output_tokens":4}}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":35,"cached_input_tokens":15,"cache_write_input_tokens":4,"output_tokens":6,"reasoning_output_tokens":0},"total_token_usage":{"input_tokens":135,"cached_input_tokens":55,"cache_write_input_tokens":14,"output_tokens":16,"reasoning_output_tokens":4}}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":35,"cached_input_tokens":15,"cache_write_input_tokens":4,"output_tokens":6,"reasoning_output_tokens":0},"total_token_usage":{"input_tokens":135,"cached_input_tokens":55,"cache_write_input_tokens":14,"output_tokens":16,"reasoning_output_tokens":4}}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":10,"output_tokens":10,"reasoning_output_tokens":4},"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":10,"output_tokens":10,"reasoning_output_tokens":4}}}}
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

func readFailedUsage(t *testing.T, req dispatchExecRequest, session Session, wantError string) *Usage {
	t.Helper()
	var output bytes.Buffer
	require.ErrorContains(t, Wait(WaitRequest{Root: req.Root, InvocationID: session.RunID, Stdout: &output}), wantError)
	var waited Result
	require.NoError(t, json.Unmarshal(output.Bytes(), &waited))
	require.Equal(t, dispatchStateFailed, waited.State)
	require.NotNil(t, waited.Usage)
	output.Reset()
	require.NoError(t, Inspect(InspectRequest{Root: req.Root, InvocationID: session.RunID, Stdout: &output}))
	var inspected InspectResult
	require.NoError(t, json.Unmarshal(output.Bytes(), &inspected))
	require.Equal(t, waited.Usage, inspected.Usage)
	return waited.Usage
}

func TestDispatchClaudeFailedResultIncludesAllTurnUsage(t *testing.T) {
	const scoped = `"model_usage_since_last_result":{"test":{"inputTokens":10,"outputTokens":3,"costUSD":0.1}}`
	for _, tc := range []struct {
		name, first, last string
		resume            bool
		wantTokens        bool
		wantCost          *float64
	}{
		{"cumulative fallback", `"total_cost_usd":0.1,"modelUsage":{"test":{"inputTokens":10,"outputTokens":3}}`,
			`"total_cost_usd":0.2,"modelUsage":{"test":{"inputTokens":30,"outputTokens":7}}`, false, true, new(0.2)},
		{"unscoped fallback on resume", `"total_cost_usd":10.1,"usage":{"input_tokens":10,"output_tokens":3}`,
			`"total_cost_usd":10.2,"usage":{"input_tokens":30,"output_tokens":7}`, true, false, nil},
		{"result-scoped usage on resume",
			`"total_cost_usd":10.1,` + scoped,
			`"total_cost_usd":10.3,"model_usage_since_last_result":{"test":{"inputTokens":20,"outputTokens":4,"costUSD":0.2}}`,
			true, true, new(0.3)},
		{"query-local legacy counters after scoped result",
			`"total_cost_usd":0.1,` + scoped,
			`"total_cost_usd":0.3,"usage":{"input_tokens":20,"output_tokens":4},"modelUsage":{"test":{"inputTokens":30,"outputTokens":7}}`,
			false, true, new(0.3)},
		{"session-cumulative legacy counters after scoped resume result",
			`"total_cost_usd":10.1,"modelUsage":{"test":{"inputTokens":110,"outputTokens":13}},` + scoped,
			`"total_cost_usd":10.3,"usage":{"input_tokens":130,"output_tokens":17},"modelUsage":{"test":{"inputTokens":130,"outputTokens":17}}`,
			true, true, new(0.3)},
		{"ambiguous counters after scoped result",
			`"total_cost_usd":0.1,` + scoped,
			`"total_cost_usd":0.3,"usage":{"input_tokens":20,"output_tokens":4}`,
			false, false, new(0.3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := `
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) session="$2"; shift ;;
    --resume) session="$2"; resumed=1; shift ;;
  esac
  shift
done
`
			if tc.resume {
				script += `
if [ -z "$resumed" ]; then
  printf '{"type":"result","session_id":"%s","result":"starter","is_error":false}\n' "$session"
  exit 0
fi
`
			}
			script += `
printf '{"type":"system","subtype":"task_started","task_id":"background"}\n'
printf '{"type":"result","session_id":"%s","result":"initial","is_error":false,` + tc.first + `}\n' "$session"
printf '{"type":"result","session_id":"%s","result":"turn limit","is_error":true,` + tc.last + `}\n' "$session"
exit 0
`
			wantStartError := "turn limit"
			if tc.resume {
				wantStartError = ""
			}
			req, session := runUsageFixture(t, AgentClaude, "claude", script, wantStartError)
			if tc.resume {
				require.ErrorContains(t, executeContinueDispatch(req, session.Name), "turn limit")
				resumed, err := loadSession(req.Root, session.Name)
				require.NoError(t, err)
				require.NotEqual(t, session.RunID, resumed.RunID)
				session = resumed
			}
			if !tc.wantTokens && tc.wantCost == nil {
				var output bytes.Buffer
				require.NoError(t, Inspect(InspectRequest{Root: req.Root, InvocationID: session.RunID, Stdout: &output}))
				var result InspectResult
				require.NoError(t, json.Unmarshal(output.Bytes(), &result))
				require.Nil(t, result.Usage)
				return
			}
			usage := readFailedUsage(t, req, session, "turn limit")
			if tc.wantTokens {
				require.Equal(t, new(30), usage.InputTokens)
				require.Equal(t, new(7), usage.OutputTokens)
			} else {
				require.Nil(t, usage.InputTokens)
				require.Nil(t, usage.OutputTokens)
			}
			if tc.wantCost == nil {
				require.Nil(t, usage.ProviderCostUSD)
			} else {
				require.NotNil(t, usage.ProviderCostUSD)
				require.InDelta(t, *tc.wantCost, *usage.ProviderCostUSD, 1e-12)
			}
		})
	}
}

func TestDispatchACPAbnormalStopPreservesValidUsage(t *testing.T) {
	script := strings.NewReplacer(`"stopReason":"end_turn"`, `"stopReason":"max_tokens"`, `"outputTokens":2`, `"outputTokens":-2`).Replace(antigravityStructuredOK)
	req, session := runUsageFixture(t, AgentAntigravity, "agy", script, "max_tokens")
	usage := readFailedUsage(t, req, session, "max_tokens")
	require.Equal(t, new(1), usage.InputTokens)
	require.Equal(t, new(0), usage.CachedInputTokens)
	require.Nil(t, usage.OutputTokens)
}

func TestDispatchMuseBackgroundAndFailedTurnUsage(t *testing.T) {
	const script = `
while [ "$#" -gt 0 ]; do
  case "$1" in --session-id) session="$2"; shift ;; esac
  shift
done
emit_session() { printf '{"schema_version":1,"stream":{"kind":"session","id":"%s"},"payload_type":"%s","payload":%s}\n' "$session" "$1" "$2"; }
emit_usage() { printf '{"schema_version":1,"stream":{"kind":"exec.usage","id":"%s"},"payload_type":"run.usage","payload":%s}\n' "$session" "$1"; }
emit_session session.run.linked '{"command_id":"first","run_stream":{"kind":"run","id":"first"}}'
`
	const firstUsage = `emit_usage '{"command_id":"first","run_stream":{"kind":"run","id":"first"},"models":[{"model":"muse","input_tokens":10,"output_tokens":2,"cached_tokens":1}],"_meta":{"usage":{"costUsdTicks":100000000}}}'
`
	const accepted = `
emit_session run.terminal.completed '{"command_id":"first","run_stream":{"kind":"run","id":"first"},"terminal":"completed","text":""}'
emit_session runtime.command.accepted '{"client_id":"muse-runtime-background-terminal","command_kind":"turn.submit","command_id":"second"}'
`
	const linked = `
emit_usage '{"command_id":"second","run_stream":{"kind":"run","id":"second"},"models":[{"model":"muse","input_tokens":20,"output_tokens":3}],"_meta":{"usage":{"costUsdTicks":200000000}}}'
emit_session session.run.linked '{"command_id":"second","run_stream":{"kind":"run","id":"second"}}'
`
	const failed = `emit_session run.terminal.failed '{"command_id":"second","run_stream":{"kind":"run","id":"second"},"terminal":"failed","reason":"tool failed","_meta":{"usage":{"cachedReadTokens":2}}}'
`
	for _, tc := range []struct {
		name, first           string
		wantInput, wantCached *int
		wantCost              *float64
	}{
		{
			"late first-turn usage after relink",
			firstUsage,
			new(30), new(3), new(0.03),
		},
		{"missing first-turn counters", "", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := script + accepted + linked + tc.first + failed
			req, session := runUsageFixture(t, AgentMuse, "muse", body, "tool failed")
			if tc.wantInput == nil {
				var output bytes.Buffer
				require.NoError(t, Inspect(InspectRequest{Root: req.Root, InvocationID: session.RunID, Stdout: &output}))
				require.NotContains(t, output.String(), `"usage"`)
				return
			}
			usage := readFailedUsage(t, req, session, "tool failed")
			require.Equal(t, tc.wantInput, usage.InputTokens)
			require.Equal(t, tc.wantCached, usage.CachedInputTokens)
			require.NotNil(t, usage.ProviderCostUSD)
			require.InDelta(t, *tc.wantCost, *usage.ProviderCostUSD, 1e-12)
		})
	}
	t.Run("accepted background without link", func(t *testing.T) {
		const failure = "Muse completed without a final answer"
		req, session := runUsageFixture(t, AgentMuse, "muse", script+firstUsage+accepted, failure)
		var output bytes.Buffer
		require.ErrorContains(t, Wait(WaitRequest{Root: req.Root, InvocationID: session.RunID, Stdout: &output}), failure)
		var waited Result
		require.NoError(t, json.Unmarshal(output.Bytes(), &waited))
		require.Equal(t, dispatchStateFailed, waited.State)
		require.Nil(t, waited.Usage)
		output.Reset()
		require.NoError(t, Inspect(InspectRequest{Root: req.Root, InvocationID: session.RunID, Stdout: &output}))
		var inspected InspectResult
		require.NoError(t, json.Unmarshal(output.Bytes(), &inspected))
		require.Nil(t, inspected.Usage)
	})
}

func TestTerminalStateUpdatesKeepCollectedUsage(t *testing.T) {
	for _, state := range []string{dispatchStateCancelled, dispatchStateFailed} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			run, _ := newWaitTestRun(t, root)
			if state == dispatchStateCancelled {
				_, _, _, err := beginCancellation(root, run.Record.ID)
				require.NoError(t, err)
			}
			run.Record.Usage = summarizeUsage(&Usage{ProviderCostUSD: new(0.05)}, "test-model")
			cause := errors.New("provider stopped")
			if state == dispatchStateFailed {
				cause = newUnprovenProviderTerminationError(cause, "shutdown", errors.New("missing proof"))
			}
			req := dispatchExecution{Root: root, Run: run}
			require.Error(t, recordDispatchFailure(req, cause))
			var output bytes.Buffer
			require.NoError(t, Inspect(InspectRequest{Root: root, InvocationID: run.Record.ID, Stdout: &output}))
			var inspected InspectResult
			require.NoError(t, json.Unmarshal(output.Bytes(), &inspected))
			require.Equal(t, state, inspected.State)
			require.NotNil(t, inspected.Usage)
			require.Equal(t, new(0.05), inspected.Usage.CostUSD)
		})
	}
}

func TestCodexResumeReadsMaterializedRolloutRevision(t *testing.T) {
	const id = "f1111111-1111-4111-8111-111111111111"
	const revision = "22222222-2222-7222-8222-222222222222"
	root := t.TempDir()
	home := filepath.Join(root, "physical", "home")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "sessions"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "physical", "sub"), 0o700))
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(filepath.Join(root, "physical", "sub"), link))
	const history = `{"type":"session_meta","payload":{"id":"` + id + `"}}
{"type":"turn_context","payload":{"model":"gpt-6.2-sol"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":10}}}}
`
	const appended = `{"type":"session_meta","payload":{"id":"` + id + `"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":150000,"cached_input_tokens":50000,"cache_write_input_tokens":0,"output_tokens":10},"total_token_usage":{"input_tokens":150100,"cached_input_tokens":50040,"output_tokens":20}}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":150000,"cached_input_tokens":50000,"cache_write_input_tokens":0,"output_tokens":10},"total_token_usage":{"input_tokens":300100,"cached_input_tokens":100040,"output_tokens":30}}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":150100,"cached_input_tokens":50040,"output_tokens":20}}}}
`
	stale := filepath.Join(home, "sessions", "rollout-2026-12-08T06-30-34-"+id+".jsonl")
	require.NoError(t, os.WriteFile(stale, []byte(history), 0o600))
	active := filepath.Join(home, "sessions", "rollout-2026-12-08T06-30-34-"+id+"_"+revision+".jsonl")
	encoder, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, encoder.Close()) })
	require.NoError(t, os.WriteFile(active+".zst", encoder.EncodeAll([]byte(history), nil), 0o600))
	command := providerCommand{Provider: AgentCodex, RunMode: dispatchModeResume, SessionID: id,
		Env: []string{"CODEX_HOME=" + link + "/../home"},
	}
	run, _ := newWaitTestRun(t, root)
	run.Record.ProviderSessionID = id
	baseline := captureCodexUsageBaseline(command, run.Dir)
	// The provider materializes the same history in the revision's plain
	// file, then appends new events. The older rollout remains on disk.
	require.NoError(t, os.WriteFile(active, []byte(history+appended), 0o600))
	usage := collectCodexUsage(command, run, baseline)
	require.NotNil(t, usage)
	require.Equal(t, new(300000), usage.InputTokens)
	require.Equal(t, new(100000), usage.CachedInputTokens)
	require.Equal(t, new(20), usage.OutputTokens)
	require.NotNil(t, usage.EstimatedCostUSD)
	require.InDelta(t, 2*(100000*2.25+50000*0.10+10*10)/1e6, *usage.EstimatedCostUSD, 1e-12)

	// The revision ID identifies the file, so it cannot stand in for the
	// stable thread ID in metadata.
	wrongThread := strings.Replace(appended, id, revision, 1)
	require.NoError(t, os.WriteFile(active, []byte(history+wrongThread), 0o600))
	require.Nil(t, collectCodexUsage(command, run, baseline))

	// A sparse rollout or a request with missing cached-input telemetry can
	// still expose factual totals without publishing an invocation estimate.
	for _, tc := range []struct{ name, tail string }{
		{"sparse snapshots", strings.Split(strings.TrimSpace(appended), "\n")[2] + "\n"},
		{"missing cached input", strings.ReplaceAll(appended, `"cached_input_tokens":50000,`, "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(active, []byte(history), 0o600))
			baseline := captureCodexUsageBaseline(command, run.Dir)
			require.NoError(t, os.WriteFile(active, []byte(history+tc.tail), 0o600))
			usage := collectCodexUsage(command, run, baseline)
			require.NotNil(t, usage)
			require.Equal(t, new(300000), usage.InputTokens)
			require.Equal(t, new(100000), usage.CachedInputTokens)
			require.Nil(t, usage.EstimatedCostUSD)
		})
	}
}

func TestMuseReportsOversizedUsageWithoutTruncatingTotals(t *testing.T) {
	const root = `{"schema_version":1,"stream":{"kind":"session","id":"session"},"payload_type":"session.run.linked","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"}}}
`
	const terminal = `{"schema_version":1,"stream":{"kind":"session","id":"session"},"payload_type":"run.terminal.completed","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"},"terminal":"completed","text":"done"}}
`
	models := strings.Repeat(`{"model":"model","input_tokens":1},`, museUsageModelsLimit) + `{"model":"extra","input_tokens":1}`
	usage := `{"schema_version":1,"stream":{"kind":"exec.usage","id":"session"},"payload_type":"run.usage","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"},"models":[` + models + `]}}` + "\n"
	var diagnosed, completed bool
	err := readStructuredEventsWithLineage(strings.NewReader(root+usage+terminal), io.Discard, AgentMuse, "session", false, func(event providerEvent) error {
		diagnosed = diagnosed || strings.Contains(event.Reason, "exceeded the number of model entries")
		completed = completed || event.Kind == eventComplete
		require.Nil(t, summarizeUsage(event.Usage, ""))
		return nil
	}, nil)
	require.NoError(t, err)
	require.True(t, diagnosed)
	require.True(t, completed)
}

func TestCodexResumeReconcilesResetAndCacheWrites(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	root := t.TempDir()
	sessions := filepath.Join(root, "provider", ".codex", "sessions")
	require.NoError(t, os.MkdirAll(sessions, 0o700))
	path := filepath.Join(sessions, "rollout-2026-12-08T06-30-34-"+id+".jsonl")
	const historicalSnapshot = `{"timestamp":"2026-12-08T06:30:34.1Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":10},"last_token_usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":10}}}}
`
	const history = `{"type":"session_meta","payload":{"id":"` + id + `"}}
{"type":"turn_context","payload":{"model":"gpt-6.2-sol"}}
` + historicalSnapshot + `{"timestamp":"2026-12-08T06:30:35Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":200,"cached_input_tokens":80,"output_tokens":20}}}}
`
	const reset = `{"timestamp":"2026-12-08T06:30:36Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":10,"cache_write_input_tokens":5},"last_token_usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":10,"cache_write_input_tokens":5}}}}
`
	command := providerCommand{Provider: AgentCodex, RunMode: dispatchModeResume, SessionID: id,
		WorkDir: filepath.Join(root, "provider"), Env: []string{"CODEX_HOME=.codex"},
	}
	run, _ := newWaitTestRun(t, root)
	run.Record.ProviderSessionID = id
	require.NoError(t, os.WriteFile(path, []byte(history), 0o600))
	baseline := captureCodexUsageBaseline(command, run.Dir)

	const continued = `{"timestamp":"2026-12-08T06:30:36Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":300,"cached_input_tokens":120,"output_tokens":30,"cache_write_input_tokens":20},"last_token_usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":10,"cache_write_input_tokens":5}}}}
`
	for _, replay := range []string{historicalSnapshot, strings.Replace(historicalSnapshot, `"timestamp":"2026-12-08T06:30:34.1Z",`, "", 1)} {
		require.NoError(t, os.WriteFile(path, []byte(history+replay), 0o600))
		require.Nil(t, collectCodexUsage(command, run, baseline))
		require.NoError(t, os.WriteFile(path, []byte(history+replay+continued), 0o600))
		usage := collectCodexUsage(command, run, baseline)
		require.NotNil(t, usage)
		require.Equal(t, new(100), usage.InputTokens)
		require.Nil(t, usage.CacheCreationTokens)
		require.NotNil(t, usage.EstimatedCostUSD)
		require.InDelta(t, (60*2.25+40*.10+10*10)/1e6, *usage.EstimatedCostUSD, 1e-12)
	}

	require.NoError(t, os.WriteFile(path, []byte(history+reset), 0o600))
	for range 2 {
		usage := collectCodexUsage(command, run, baseline)
		require.NotNil(t, usage)
		require.Equal(t, new(100), usage.InputTokens)
		require.NotNil(t, usage.EstimatedCostUSD)
		require.InDelta(t, (55*2+40*.10+5*2.50+10*10)/1e6, *usage.EstimatedCostUSD, 1e-12)
		require.Len(t, baseline.seen, 2)
	}

	mismatch := strings.Replace(reset, `"cache_write_input_tokens":5`, `"cache_write_input_tokens":20`, 1)
	require.NoError(t, os.WriteFile(path, []byte(history+mismatch), 0o600))
	usage := collectCodexUsage(command, run, baseline)
	require.NotNil(t, usage)
	require.Equal(t, new(20), usage.CacheCreationTokens)
	require.NotNil(t, usage.EstimatedCostUSD)
	require.InDelta(t, (60*2.25+40*.10+10*10)/1e6, *usage.EstimatedCostUSD, 1e-12)

	const unrelated = `{"type":"session_meta","payload":{"id":"99999999-9999-4999-8999-999999999999"}}
`
	require.NoError(t, os.WriteFile(path, []byte(history+unrelated+reset), 0o600))
	require.Nil(t, collectCodexUsage(command, run, baseline))
}

func TestMuseAggregateMetadataPreservesPerModelEstimate(t *testing.T) {
	turn := museRunUsage{
		usage:         &Usage{Tokens: pricing.Tokens{InputTokens: new(42)}, EstimatedCostUSD: new(0.25)},
		terminalUsage: pricing.ACPUsage{ModelCalls: 3},
	}
	require.Equal(t, new(0.25), turn.summary().EstimatedCostUSD)
	turn.usage.Model = "unpriced-model"
	// The native point estimate is stale once we learn it spans several calls.
	require.Nil(t, turn.summary().EstimatedCostUSD)
	require.Equal(t, new(42), turn.summary().InputTokens)
}

func TestMuseDoesNotUsePartialTurnTotalsAfterLinkOrSupersession(t *testing.T) {
	const root = `{"schema_version":1,"stream":{"kind":"session","id":"session"},"payload_type":"session.run.linked","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"}}}
`
	const prefix = `{"schema_version":1,"stream":{"kind":"exec.usage","id":"session"},"payload_type":"run.usage","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"},"models":[`
	const usage = prefix + `{"model":"muse","input_tokens":10}]}}
`
	const accepted = `{"schema_version":1,"stream":{"kind":"session","id":"session"},"payload_type":"run.terminal.completed","payload":{"command_id":"root","run_stream":{"kind":"run","id":"root"},"terminal":"completed","text":""}}
{"schema_version":1,"stream":{"kind":"session","id":"session"},"payload_type":"runtime.command.accepted","payload":{"client_id":"muse-runtime-background-terminal","command_kind":"turn.submit","command_id":"background"}}
`
	const linked = `{"schema_version":1,"stream":{"kind":"session","id":"session"},"payload_type":"session.run.linked","payload":{"command_id":"background","run_stream":{"kind":"run","id":"background"}}}
`
	oversized := prefix + strings.Repeat(`{"model":"muse","input_tokens":1},`, museUsageModelsLimit) + `{"model":"extra","input_tokens":1}]}}` + "\n"
	for _, tc := range []struct {
		name, tail string
		wantRoot   string
	}{
		{"linked background without telemetry", accepted + linked, "background"},
		{"late first-turn usage preserves active root", accepted + linked + usage, "background"},
		{"oversized usage supersedes prior snapshot", oversized, "root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tally invocationUsage
			var sawUsage bool
			var lastEvent providerEvent
			err := readStructuredEventsWithLineage(strings.NewReader(root+usage+tc.tail), io.Discard, AgentMuse, "session", false,
				func(event providerEvent) error {
					lastEvent = event
					tally.record(AgentMuse, dispatchModeFresh, event)
					if observed := tally.total(); observed != nil && observed.InputTokens != nil {
						sawUsage = sawUsage || *observed.InputTokens == 10
					}
					return nil
				}, nil)
			require.NoError(t, err)
			require.True(t, sawUsage)
			require.Equal(t, tc.wantRoot, lastEvent.RootID)
			require.Nil(t, summarizeUsage(tally.total(), ""))
		})
	}
}
