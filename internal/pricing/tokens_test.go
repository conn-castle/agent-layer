package pricing

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStreamUsageDisjointInputAndPricing(t *testing.T) {
	table, err := Load()
	require.NoError(t, err)
	for _, tc := range []struct {
		read, write, wantInput *int
		wantCost               *float64
	}{
		{new(40), new(10), new(50), new((50*2 + 40*0.3 + 10*2 + 20*6) / 1e6)},
		{new(100), new(0), new(0), new(150.0 / 1e6)},
		{new(40), nil, nil, new(378.0 / 1e6)},
		{new(80), new(21), nil, nil},
		{new(40), new(-1), nil, nil},
	} {
		raw := StreamUsage{
			InputTokens: new(100), CacheReadInputTokens: tc.read, CacheCreationTokens: tc.write,
			OutputTokens: new(20), ReasoningTokens: new(8), InputIncludesCacheRead: true,
		}
		require.Equal(t, tc.wantInput, raw.Tokens().InputTokens)
		cost, err := table.PriceStream("fixture", "grok", "grok-4.5", raw)
		require.Equal(t, tc.wantCost == nil, err != nil)
		if tc.wantCost != nil {
			require.InDelta(t, *tc.wantCost, cost.Midpoint(), 1e-12)
		}
	}
	require.Nil(t, (StreamUsage{InputTokens: new(-1)}).Tokens().InputTokens)
}

func TestCodexUsageAndPricing(t *testing.T) {
	table, err := Load()
	require.NoError(t, err)
	for _, tc := range []struct {
		name, model                   string
		writes, wantInput, wantWrites *int
		wantCost                      CostRange
	}{
		{"missing", "gpt-6.2-sol", nil, new(60), nil, CostRange{324.0 / 1e6, 354.0 / 1e6}},
		{"placeholder", "gpt-6.2-sol", new(0), new(60), nil, CostRange{324.0 / 1e6, 354.0 / 1e6}},
		{"negative", "gpt-6.2-sol", new(-1), new(60), nil, CostRange{324.0 / 1e6, 354.0 / 1e6}},
		{"populated", "gpt-6.2-sol", new(10), new(50), new(10), CostRange{329.0 / 1e6, 329.0 / 1e6}},
		// Official GPT-6.3 Astra rates: $8 input, $10 cache write, $0.40 cached input, $40 output.
		{"gpt-6.3-astra", "openai/gpt-6.3-astra", new(10), new(50), new(10), CostRange{1316.0 / 1e6, 1316.0 / 1e6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := CodexTokens{
				InputTokens: new(100), CachedInputTokens: new(40),
				CacheWriteInputTokens: tc.writes, OutputTokens: new(20),
			}
			require.Equal(t, tc.wantInput, raw.Tokens().InputTokens)
			require.Equal(t, tc.wantWrites, raw.Tokens().CacheCreationTokens)
			var cost CodexCost
			require.NoError(t, cost.AddRequest(table, "fixture", tc.model, raw))
			require.Equal(t, tc.wantCost, cost.Range())
		})
	}
	require.Nil(t, CodexUncachedInput(new(100), new(101), nil))
}
