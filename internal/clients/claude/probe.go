package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

const exitPollInterval = 10 * time.Millisecond

// ProbeCommand prepares a non-interactive Claude initialization without a model turn.
func ProbeCommand(ctx context.Context, path string) *exec.Cmd {
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--no-session-persistence", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
		"--settings", `{"disableAllHooks":true}`, "--tools", ""}
	return exec.CommandContext(ctx, path, args...) // #nosec G204 -- PATH-resolved harness; fixed print-protocol initialization arguments, no prompt.
}

// Probe initializes Claude, closes stdin to allow credential persistence, and
// waits for native exit, killing Claude's process group if it outlives ctx by
// shutdownGrace. cmd must be created by ProbeCommand or exec.CommandContext with
// the same ctx. A caller may consume the catalog before shutdown. Keep shutdown
// errors separate for callers that own background cleanup.
func Probe(ctx context.Context, cmd *exec.Cmd, shutdownGrace time.Duration, ready func([]string) error) (lookupErr, shutdownErr error) {
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return err, nil
	}
	defer func() { _ = stdout.Close(); _ = stdoutWriter.Close() }()
	cmd.Stdout = stdoutWriter
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err, nil
	}
	// EOF enters Claude's graceful shutdown, which waits for a held OAuth
	// refresh before exiting. SIGKILL can spend the refresh token before its
	// replacement is saved. Use EOF on cancellation too, leaving SIGKILL for a
	// Claude that is wedged and never reads EOF. waitForProbe sends it to the
	// whole group; WaitDelay is the backstop if exit cannot be observed.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = shutdownGrace + time.Second
	cmd.Cancel = func() error {
		err := stdin.Close()
		if errors.Is(err, os.ErrClosed) {
			return os.ErrProcessDone
		}
		return err
	}
	if err := cmd.Start(); err != nil {
		return err, nil
	}
	_ = stdoutWriter.Close()
	var replied atomic.Bool
	wait := waitForProbe(ctx, cmd, stdout, shutdownGrace, &replied)

	const maxReply = 2 << 20
	models, err := readClaudeModels(json.NewDecoder(io.LimitReader(stdout, maxReply+1)), json.NewEncoder(stdin))
	replied.Store(err == nil)
	// The lookup deadline ends at the reply, not at native shutdown.
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	_ = stdin.Close()
	if err == nil && ready != nil {
		err = ready(models)
	}
	return err, wait()
}

// waitForProbe reaps Claude independently of descendants that inherit stdout.
// Close the reader only after both native exit and the end of the lookup.
// This keeps buffered replies readable and lets Claude finish saving a login.
func waitForProbe(ctx context.Context, cmd *exec.Cmd, stdout io.ReadCloser, grace time.Duration, replied *atomic.Bool) func() error {
	lookup, finish := context.WithCancel(ctx)
	exited := make(chan error, 1)
	go func() {
		stopErr := finishProbeGroup(ctx, cmd.Process.Pid, grace, replied)
		waitErr := cmd.Wait()
		// Wait reports ctx's end even for a clean exit; the lookup reports it too.
		if ctx.Err() != nil && errors.Is(waitErr, ctx.Err()) {
			waitErr = nil
		}
		<-lookup.Done()
		_ = stdout.Close()
		exited <- errors.Join(stopErr, waitErr)
	}()
	return func() error {
		finish()
		// Drain even after a protocol error so a full pipe cannot block exit.
		_, drainErr := io.Copy(io.Discard, stdout)
		if errors.Is(drainErr, os.ErrClosed) {
			drainErr = nil
		}
		return errors.Join(drainErr, <-exited)
	}
}

// finishProbeGroup returns once the unreaped leader exits, or kills its group
// when grace expires after ctx. Call it before Wait: until the leader is reaped,
// no unrelated group can take its ID. Without a reply, a launcher may have exited
// ahead of a wedged Claude, so its children must finish too. After a reply,
// helpers that a launcher left running are not Claude and are left alone.
func finishProbeGroup(ctx context.Context, pgid int, grace time.Duration, replied *atomic.Bool) error {
	ended := ctx.Done()
	var expired <-chan time.Time
	for {
		observe := ownedprocess.GroupLive
		if replied.Load() {
			observe = ownedprocess.PIDLive
		}
		if live, err := observe(pgid); err != nil || !live {
			return err
		}
		select {
		case <-ended:
			ended, expired = nil, time.After(grace)
		case <-expired:
			err := fmt.Errorf("claude did not finish shutting down within %s", grace)
			if killErr := syscall.Kill(-pgid, syscall.SIGKILL); killErr != nil {
				err = errors.Join(err, fmt.Errorf("stop claude process group: %w", killErr))
			}
			return err
		case <-time.After(exitPollInterval):
		}
	}
}

func readClaudeModels(decoder *json.Decoder, encoder *json.Encoder) ([]string, error) {
	if err := encoder.Encode(map[string]any{"type": "control_request", "request_id": "models", "request": map[string]any{"subtype": "initialize"}}); err != nil {
		return nil, err
	}
	for {
		var msg struct {
			Type     string `json:"type"`
			Response struct {
				ID       string `json:"request_id"`
				Subtype  string `json:"subtype"`
				Response struct {
					Models []struct {
						Value string `json:"value"`
					} `json:"models"`
				} `json:"response"`
			} `json:"response"`
		}
		if err := decoder.Decode(&msg); err != nil {
			return nil, fmt.Errorf("read initialization response: %w", err)
		}
		if msg.Type != "control_response" || msg.Response.ID != "models" {
			continue
		}
		if msg.Response.Subtype != "success" {
			return nil, errors.New("harness rejected initialization; check Claude authentication and configuration")
		}
		models := make([]string, 0, len(msg.Response.Response.Models))
		for _, model := range msg.Response.Response.Models {
			models = append(models, model.Value)
		}
		return models, nil
	}
}
