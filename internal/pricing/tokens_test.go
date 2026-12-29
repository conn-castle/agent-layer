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
		require.Equal(t, tc.wantInput, raw.Tokens("grok").InputTokens)
		cost, err := table.PriceStream("fixture", "grok", "grok-4.5", raw)
		require.Equal(t, tc.wantCost == nil, err != nil)
		if tc.wantCost != nil {
			require.InDelta(t, *tc.wantCost, cost.Midpoint(), 1e-12)
		}
	}
	require.Nil(t, (StreamUsage{InputTokens: new(-1)}).Tokens("antigravity").InputTokens)
}

func TestHeliumPricing(t *testing.T) {
	table, err := Load()
	require.NoError(t, err)
	for _, effort := range []string{"low", "medium", "high", "xhigh"} {
		cost, err := table.PriceStream("fixture", "antigravity", "gemini-helium-"+effort, StreamUsage{
			InputTokens: new(300_000), CacheCreationTokens: new(10_000),
			CacheReadInputTokens: new(40_000), OutputTokens: new(20_000),
		})
		require.NoError(t, err, effort)
		const want = (300_000*1.50 + 10_000*1.50 + 40_000*0.075 + 20_000*7.50) / 1e6
		require.Equal(t, CostRange{want, want}, cost, effort)
	}
}

func TestGrokLongContextBoundary(t *testing.T) {
	table, err := Load()
	require.NoError(t, err)
	for _, model := range []string{"grok-4.5", "grok-4.6", "grok-4.7", "grok-4.7-build-fast"} {
		short, long := 2, 4
		if model == "grok-4.7-build-fast" {
			short, long = 4, 6
		}
		for input, rate := range map[int]int{199_999: short, 200_000: long} {
			cost, err := table.PriceStream("fixture", "grok", model, StreamUsage{
				InputTokens: &input, CacheCreationTokens: new(0), CacheReadInputTokens: new(0), OutputTokens: new(0),
			})
			require.NoError(t, err, model)
			want := float64(input*rate) / 1e6
			require.Equal(t, CostRange{want, want}, cost, model)
		}
	}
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
		{"placeholder", new(0), new(60), nil, CostRange{324.0 / 1e6, 354.0 / 1e6}},
		{"negative", new(-1), new(60), nil, CostRange{324.0 / 1e6, 354.0 / 1e6}},
		{"populated", new(10), new(50), new(10), CostRange{329.0 / 1e6, 329.0 / 1e6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := CodexTokens{
				InputTokens: new(100), CachedInputTokens: new(40),
				CacheWriteInputTokens: tc.writes, OutputTokens: new(20),
			}
			require.Equal(t, tc.wantInput, raw.Tokens().InputTokens)
			require.Equal(t, tc.wantWrites, raw.Tokens().CacheCreationTokens)
			var cost CodexCost
			require.NoError(t, cost.AddRequest(table, "fixture", "gpt-6.2-sol", raw))
			require.Equal(t, tc.wantCost, cost.Range())
		})
	}
	// Official rates (input / cache write / cached input / output per 1M tokens);
	// input above 272K tokens prices the whole request at the long-context rates.
	for _, tc := range []struct {
		name, model                   string
		input, cached, writes, output int
		want                          float64
	}{
		{"gpt-6.3-astra short", "openai/gpt-6.3-astra", 100, 40, 10, 20, (50*8 + 10*10 + 40*0.40 + 20*40) / 1e6},
		{"gpt-6.3-astra long", "gpt-6.3-astra", 300_000, 100_000, 50_000, 10_000, (150_000*16 + 50_000*20 + 100_000*0.80 + 10_000*60) / 1e6},
		{"gpt-5.6-terra short", "gpt-5.6-terra", 100, 40, 10, 20, (50*2 + 10*2.50 + 40*0.20 + 20*12) / 1e6},
		{"gpt-5.6-terra long", "gpt-5.6-terra", 300_000, 100_000, 50_000, 10_000, (150_000*4 + 50_000*5 + 100_000*0.40 + 10_000*18) / 1e6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, exact, err := table.PriceCodexRequest("fixture", tc.model, CodexTokens{
				InputTokens: new(tc.input), CachedInputTokens: new(tc.cached),
				CacheWriteInputTokens: new(tc.writes), OutputTokens: new(tc.output),
			})
			require.NoError(t, err)
			require.InDelta(t, tc.want, *exact, 1e-9)
		})
	}
	require.Nil(t, CodexUncachedInput(new(100), new(101), nil))
}
