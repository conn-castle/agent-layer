package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// ProbeCommand prepares a non-interactive Claude initialization without a model
// turn. shutdownGrace bounds how long Claude may keep running once ctx ends. It
// runs in its own process group so Probe can also stop a launcher's children.
func ProbeCommand(ctx context.Context, path string, shutdownGrace time.Duration) *exec.Cmd {
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--no-session-persistence", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
		"--settings", `{"disableAllHooks":true}`, "--tools", ""}
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- PATH-resolved harness; fixed print-protocol initialization arguments, no prompt.
	cmd.WaitDelay = shutdownGrace
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

// Probe initializes Claude, closes stdin to allow credential persistence, and
// waits for native exit, killing Claude's process group if it outlives ctx by
// the shutdown grace. cmd must be created by ProbeCommand. A caller may consume
// the catalog before shutdown. Keep shutdown errors separate for callers that
// own background cleanup.
func Probe(ctx context.Context, cmd *exec.Cmd, ready func([]string) error) (lookupErr, shutdownErr error) {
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
	// replacement is saved. Use EOF on cancellation too, leaving SIGKILL to
	// WaitDelay for a Claude that is wedged and never reads EOF.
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
	wait := waitForProbe(ctx, cmd, stdout)

	const maxReply = 2 << 20
	models, err := readClaudeModels(json.NewDecoder(io.LimitReader(stdout, maxReply+1)), json.NewEncoder(stdin))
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
func waitForProbe(ctx context.Context, cmd *exec.Cmd, stdout io.ReadCloser) func() error {
	lookup, finish := context.WithCancel(ctx)
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		var exit *exec.ExitError
		if ctx.Err() != nil && errors.As(err, &exit) && !exit.Exited() {
			err = fmt.Errorf("claude did not finish shutting down (limit %s): %w", cmd.WaitDelay, err)
			// WaitDelay killed only the leader. A launcher's surviving children
			// keep the group ID reserved, so it still names the owned group.
			if killErr := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); killErr != nil && !errors.Is(killErr, syscall.ESRCH) {
				err = errors.Join(err, fmt.Errorf("stop claude process group: %w", killErr))
			}
		}
		<-lookup.Done()
		_ = stdout.Close()
		exited <- err
	}()
	return func() error {
		finish()
		// Drain even after a protocol error so a full pipe cannot block exit.
		_, drainErr := io.Copy(io.Discard, stdout)
		if errors.Is(drainErr, os.ErrClosed) {
			drainErr = nil
		}
		waitErr := <-exited
		if ctx.Err() != nil && errors.Is(waitErr, ctx.Err()) {
			waitErr = nil
		}
		return errors.Join(drainErr, waitErr)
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
