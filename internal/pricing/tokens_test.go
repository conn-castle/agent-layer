package pricing

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStreamUsageDisjointInputAndPricing(t *testing.T) {
	table, err := Load()
	require.NoError(t, err)
	for _, tc := range []struct {
		name                   string
		read, write, wantInput *int
		wantCost               *float64
	}{
		{"cache reads and writes", new(40), new(10), new(50), new((50*2 + 40*0.3 + 10*2 + 20*6) / 1e6)},
		{"all input cached", new(100), new(0), new(0), new(150.0 / 1e6)},
		{"missing read count", nil, new(10), nil, new(480.0 / 1e6)},
		{"missing write count", new(40), nil, nil, new(378.0 / 1e6)},
		{"reads exceed input", new(101), new(0), nil, nil},
		{"combined cache exceeds input", new(80), new(21), nil, nil},
		{"negative cache count", new(40), new(-1), nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := StreamUsage{
				InputTokens: new(100), CacheReadInputTokens: tc.read, CacheCreationTokens: tc.write,
				OutputTokens: new(20), ReasoningTokens: new(8), InputIncludesCacheRead: true,
			}
			usage := raw.Tokens()
			require.Equal(t, tc.wantInput, usage.InputTokens)
			require.Equal(t, tc.read, usage.CachedInputTokens)
			require.Equal(t, tc.write, usage.CacheCreationTokens)

			cost, err := table.PriceStream("fixture", "grok", "grok-4.5", raw)
			if tc.wantCost == nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.InDelta(t, *tc.wantCost, cost.Midpoint(), 1e-12)
			}
		})
	}
}
