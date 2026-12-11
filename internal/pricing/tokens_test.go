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
		name                          string
		writes, wantInput, wantWrites *int
		wantCost                      CostRange
	}{
		{"missing", nil, new(60), nil, CostRange{324.0 / 1e6, 354.0 / 1e6}},
		{"negative", new(-1), new(60), nil, CostRange{324.0 / 1e6, 354.0 / 1e6}},
		{"zero", new(0), new(60), nil, CostRange{324.0 / 1e6, 354.0 / 1e6}},
		{"populated", new(10), new(50), new(10), CostRange{329.0 / 1e6, 329.0 / 1e6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := CodexTokens{
				InputTokens: new(100), CachedInputTokens: new(40),
				CacheWriteInputTokens: tc.writes, OutputTokens: new(20), ReasoningOutputTokens: new(5),
			}
			require.Equal(t, Tokens{
				InputTokens: tc.wantInput, CachedInputTokens: new(40), CacheCreationTokens: tc.wantWrites,
				OutputTokens: new(20), ThinkingTokens: new(5),
			}, raw.Tokens())
			var cost CodexCost
			require.NoError(t, cost.AddRequest(table, "fixture", "gpt-6.2-sol", raw))
			require.Equal(t, tc.wantCost, cost.Range())
		})
	}
}

func TestCodexUncachedInputValidatesCounters(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		input, reads, writes, want *int
	}{
		{"missing input", nil, new(40), nil, nil},
		{"missing cache reads", new(100), nil, new(0), nil},
		{"negative cache reads", new(100), new(-1), nil, nil},
		{"cache reads exceed input", new(100), new(101), nil, nil},
		{"cache writes exceed remaining input", new(100), new(40), new(61), nil},
		{"fully cached", new(100), new(100), new(0), new(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, CodexUncachedInput(tc.input, tc.reads, tc.writes))
		})
	}
}
