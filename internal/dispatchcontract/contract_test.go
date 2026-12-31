package dispatchcontract

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/pricing"
)

func TestParseTargets(t *testing.T) {
	got, err := ParseTargets(` [{"agent":" codex ","model":"m\n","reasoning_effort":"high"}] `)
	require.NoError(t, err)
	require.Equal(t, []Target{{Agent: "codex", Model: "m", ReasoningEffort: "high"}}, got)

	for raw, want := range map[string]string{
		"": "non-empty JSON array", "[]": "non-empty JSON array", "{}": "non-empty JSON array",
		`[{"agent":"codex","model":"m"}]`:                           "incomplete target",
		`[{"agent":"codex","model":" ","reasoning_effort":"high"}]`: "incomplete target",
	} {
		_, err := ParseTargets(raw)
		require.ErrorContains(t, err, want, raw)
	}
	require.False(t, Target{Agent: "codex ", Model: "m", ReasoningEffort: "high"}.Complete())
}

func TestCodexScanner(t *testing.T) {
	// Rollout lines can exceed bufio.Scanner's default 64 KiB limit.
	scanner := NewCodexScanner(strings.NewReader(`{"type":"turn_context","payload":{"model":"first"}}
{"type":"event_msg","payload":{"type":"agent_message","model":"ignored","info":{},"text":"` + strings.Repeat("x", 128*1024) + `"}}
{"type":"event_msg","payload":{"type":"token_count","info":null}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":7}}}}
{"type":"turn_context","payload":{"model":"second"}}
{"type":"turn_con`))
	check := func(model string, count *pricing.CodexTokenCount) {
		t.Helper()
		require.True(t, scanner.Scan())
		event, err := scanner.Event()
		require.NoError(t, err)
		require.Equal(t, model, scanner.Model)
		require.Equal(t, count, event.TokenCount())
	}
	for range 3 {
		check("first", nil)
	}
	check("first", &pricing.CodexTokenCount{Last: &pricing.CodexTokens{InputTokens: new(7)}})
	check("second", nil)
	require.True(t, scanner.Scan())
	_, err := scanner.Event()
	require.Error(t, err)
	require.Equal(t, "second", scanner.Model)
	require.False(t, scanner.Scan())
	require.NoError(t, scanner.Err())
}
