package updatewarn

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/update"
)

func TestWarnIfOutdated(t *testing.T) {
	suppressors := []string{EnvSuppress, alenv.EnvNoNetwork, alenv.EnvVersionOverride}
	for _, env := range suppressors {
		t.Setenv(env, "")
	}
	var out bytes.Buffer
	// Invalid versions fail before any network I/O.
	WarnIfOutdated(t.Context(), "invalid", &out)
	require.Contains(t, out.String(), "failed to check for updates")

	cases := []struct {
		name   string
		result update.CheckResult
		err    error
		want   string
	}{
		{name: "error", result: update.CheckResult{Outdated: true}, err: errors.New("boom"), want: "failed to check for updates"},
		{name: "dev", result: update.CheckResult{CurrentIsDev: true, Latest: "2.0.0"}, want: "running dev build"},
		{name: "outdated", result: update.CheckResult{Outdated: true, Latest: "2.0.0", Current: "1.0.0"}, want: "update available"},
		{name: "rate limit", err: &update.RateLimitError{StatusCode: 429}},
		{name: "current", result: update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			check := func(context.Context, string) (update.CheckResult, error) {
				return tc.result, tc.err
			}

			var stderr, cached bytes.Buffer
			WarnIfOutdatedWithOptions(t.Context(), "1.0.0", &stderr, Options{Check: check})
			refreshed := false
			warnCached(t.Context(), "1.0.0", &cached, check, func() { refreshed = true })
			require.True(t, refreshed)
			if tc.err != nil {
				require.Empty(t, cached.String())
			} else {
				require.Equal(t, stderr.String(), cached.String())
			}
			if tc.want == "" {
				require.Empty(t, stderr.String())
			} else {
				require.Contains(t, stderr.String(), tc.want)
			}
			if tc.result.Outdated && tc.err == nil {
				require.Contains(t, stderr.String(), "version_update_on_sync = false")
				WarnIfOutdatedWithOptions(t.Context(), "1.0.0", nil, Options{Check: check})
			}
		})
	}

	for _, env := range suppressors {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, "1")
			check := func(context.Context, string) (update.CheckResult, error) {
				t.Fatal("suppressed update check")
				return update.CheckResult{}, nil
			}
			var stderr bytes.Buffer
			WarnIfOutdatedWithOptions(t.Context(), "1.0.0", &stderr, Options{Check: check})
			warnCached(t.Context(), "1.0.0", &stderr, check, func() { t.Fatal("suppressed refresh") })
			require.Empty(t, stderr.String())

			checked := false
			WarnIfOutdatedWithOptions(t.Context(), "1.0.0", &stderr, Options{IgnoreSuppress: true, Check: func(context.Context, string) (update.CheckResult, error) {
				checked = true
				return update.CheckResult{}, nil
			}})
			require.Equal(t, env == EnvSuppress, checked)
		})
	}
}
