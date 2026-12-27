package testutil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// probeDeadline expires only after the client finishes writing both pipes.
type probeDeadline struct {
	context.Context
	done chan struct{}
}

func (c probeDeadline) Done() <-chan struct{} { return c.done }
func (c probeDeadline) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// CheckProbeOutput exercises the same overflow and cleanup cases for both clients.
func CheckProbeOutput(t *testing.T, binary, label string, run func(*testing.T, context.Context, int) (string, string, []string)) {
	const key = "fixture+probe=secret-token-99"
	marker := "\n[Agent Layer truncated " + label + " probe output.]\n"
	prefix := strings.Repeat("x", 256-len(marker)-12)
	for _, tc := range []struct {
		streams, body, failure string
		exit                   int
	}{
		{"stdout", "printf '%s' '" + prefix + key + "PAST_CUTOFF" + key + "'", "", 0},
		{"stderr", `echo '{"type":"end","stopReason":"end_turn","sessionId":"probe"}'; noisy >&2; exit 5`, "exit status 5", 5},
		{"stdout, stderr", `noisy; noisy >&2; : > "$READY"; exec /bin/sleep 30`, "deadline exceeded", 124},
	} {
		t.Run(tc.streams, func(t *testing.T) {
			bin := t.TempDir()
			t.Setenv("PATH", bin)
			ready := filepath.Join(bin, "ready")
			t.Setenv("READY", ready)
			t.Setenv("AL_CLAUDE_API_KEY", key)
			script := `#!/bin/sh
if [ "$1" = --version ]; then printf '%65520s' v; printf '%s' '` + key + `' >&2; exit 0; fi
case "$0" in */grok) test -f "$GROK_HOME/auth.json" || exit 8;; esac
pwd > "$READY.cwd"
noisy() { printf '%s%262144s' '` + prefix + key + `' x; }
` + tc.body
			require.NoError(t, os.WriteFile(filepath.Join(bin, binary), []byte(script), 0o700)) // #nosec G306 -- fake client.
			ctx := t.Context()
			if tc.exit == 124 {
				deadline := probeDeadline{ctx, make(chan struct{})}
				go func() {
					defer close(deadline.done)
					for {
						if _, err := os.Stat(ready); err == nil || t.Context().Err() != nil {
							return
						}
						time.Sleep(5 * time.Millisecond)
					}
				}()
				ctx = deadline
			}
			dir, message, evidence := run(t, ctx, tc.exit)
			want := strings.ToLower(label) + " probe output exceeded the 256-byte retention limit: " + tc.streams
			require.Contains(t, message, want)
			require.Contains(t, evidence, want)
			require.NotContains(t, message, key)
			if tc.failure != "" {
				require.Contains(t, message, tc.failure)
			}
			for _, stream := range []string{"stdout", "stderr"} {
				data, err := os.ReadFile(filepath.Join(dir, stream+".txt")) // #nosec G304 -- probe artifact.
				require.NoError(t, err)
				if strings.Contains(tc.streams, stream) {
					require.Equal(t, prefix+"[REDACTED]"+marker, string(data))
				} else {
					require.NotContains(t, string(data), marker)
				}
			}
			cwd, err := os.ReadFile(ready + ".cwd") // #nosec G304 -- test fixture.
			require.NoError(t, err)
			require.NoDirExists(t, filepath.Dir(strings.TrimSpace(string(cwd))))
		})
	}
}
