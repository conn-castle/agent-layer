package jsontime

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOptionalTime(t *testing.T) {
	for raw, want := range map[string]string{
		`"2026-12-03T12:00:00.5+02:00"`: "2026-12-03T10:00:00.5Z",
		`1795701600`:                    "2026-11-26T14:00:00Z",
		`99999999999`:                   "5138-11-16T09:46:39Z", // Largest value read as seconds.
		`100000000000`:                  "1973-03-03T09:46:40Z", // Smallest value read as milliseconds.
		`253402300799999`:               "9999-12-31T23:59:59.999Z",
		`253402300800000`:               "", // Year 10000 cannot be encoded as JSON.
		`"tomorrow"`:                    "", `0`: "", `-1`: "", `1.5`: "", `null`: "", `{}`: "", ``: "",
	} {
		got := OptionalTime(json.RawMessage(raw))
		if want == "" {
			require.Nil(t, got, raw)
			continue
		}
		require.NotNil(t, got, raw)
		require.Equal(t, want, got.Format(time.RFC3339Nano), raw)
	}
}
