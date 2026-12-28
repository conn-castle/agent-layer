package claude

import (
	"context"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProbeInheritedStdout(t *testing.T) {
	for _, script := range []string{"exit 0", "head -c 2097152 /dev/zero"} {
		t.Run(script, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			require.NoError(t, err)
			// Keep the writer open as if inherited by a descendant.
			defer func() { _ = reader.Close(); _ = writer.Close() }()
			cmd := exec.Command("/bin/sh", "-c", script)
			cmd.Stdout = writer
			require.NoError(t, cmd.Start())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wait := waitForProbe(ctx, cmd, reader, time.Second, new(atomic.Bool))
			done := make(chan error, 1)
			go func() {
				if script == "exit 0" {
					cancel()
					_, err := io.ReadAll(reader)
					assert.ErrorIs(t, err, os.ErrClosed)
				}
				done <- wait()
			}()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(3 * time.Second):
				_ = writer.Close()
				<-done
				t.Fatal("probe waited for inherited stdout after native exit")
			}
		})
	}
}

func TestProbeLeavesLauncherHelperAfterReply(t *testing.T) {
	const reply = `{"type":"control_response","response":{"request_id":"models","subtype":"success"}}`
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "sleep 4 & echo '"+reply+"'; cat >/dev/null")
	start := time.Now()
	lookupErr, shutdownErr := Probe(ctx, cmd, time.Second, nil)
	require.NoError(t, lookupErr)
	require.NoError(t, shutdownErr)
	assert.Less(t, time.Since(start), 3*time.Second, "healthy probe waited for a background helper")
}
