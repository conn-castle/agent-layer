package dispatchcontract

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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
	scanner := NewCodexScanner(strings.NewReader(strings.Join([]string{
		`{"type":"turn_context","payload":{"model":"first"}}`,
		// Rollout lines can exceed bufio.Scanner's default 64 KiB limit.
		`{"type":"event_msg","payload":{"type":"agent_message","model":"ignored","info":{},"text":"` + strings.Repeat("x", 128*1024) + `"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":null}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":7}}}}`,
		`{"type":"turn_context","payload":{"model":"second"}}`,
		`{"type":"turn_con`,
	}, "\n")))
	for i, want := range []struct {
		model   string
		counted bool
	}{{"first", false}, {"first", false}, {"first", false}, {"first", true}, {"second", false}} {
		require.True(t, scanner.Scan(), i)
		event, err := scanner.Event()
		require.NoError(t, err, i)
		require.Equal(t, want.model, scanner.Model, i)
		count := event.TokenCount()
		require.Equal(t, want.counted, count != nil, i)
		if want.counted {
			require.Equal(t, 7, *count.Last.InputTokens)
		}
	}
	require.True(t, scanner.Scan())
	_, err := scanner.Event()
	require.Error(t, err)
	require.Equal(t, "second", scanner.Model)
	require.False(t, scanner.Scan())
	require.NoError(t, scanner.Err())
}
