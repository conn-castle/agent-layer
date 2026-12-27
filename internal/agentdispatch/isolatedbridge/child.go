package isolatedbridge

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"
)

// Child relays one process's stdio over a mux stream: the provider in the
// container, or a session MCP server on the host.
//
// It owns stdout independently of cmd.Wait so a fast exit cannot truncate a
// response. Descendants may inherit the writer and keep it open after exit.
type Child struct {
	stream                *yamux.Stream
	stdin                 io.WriteCloser
	stdout                *os.File
	stdoutErr             error
	stdinDone, stdoutDone chan struct{}
}

// StartChild starts cmd with its stdin and stdout relayed over stream. Stream
// EOF closes stdin, and stdout EOF half-closes the stream. The caller waits for
// cmd and then calls Drain.
func StartChild(cmd *exec.Cmd, stream *yamux.Stream) (*Child, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open stdin: %w", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("open stdout: %w", err)
	}
	cmd.Stdout = w
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		_ = stdin.Close()
		_ = r.Close()
		return nil, err
	}
	child := &Child{stream: stream, stdin: stdin, stdout: r, stdinDone: make(chan struct{}), stdoutDone: make(chan struct{})}
	go func() {
		defer close(child.stdinDone)
		_, _ = io.Copy(stdin, stream)
		_ = stdin.Close()
	}()
	go func() {
		defer close(child.stdoutDone)
		_, child.stdoutErr = io.Copy(stream, r)
		_ = r.Close()
		_ = stream.Close()
	}()
	return child, nil
}

// Abort stops the relay without waiting for the process.
func (c *Child) Abort() {
	_ = c.stream.SetDeadline(time.Now())
	_ = c.stream.Close()
	_ = c.stdin.Close()
}

// Drain ends the relay after the process exits and reports whether all of its
// output was delivered. Past DrainGrace it kills containerPGID, when positive,
// to release output held open by descendants.
func (c *Child) Drain(cancelled <-chan struct{}, containerPGID int) bool {
	var drained bool
	select {
	case <-c.stdoutDone:
		drained = c.stdoutErr == nil
	case <-cancelled:
	case <-time.After(DrainGrace):
		if containerPGID > 0 {
			_ = syscall.Kill(-containerPGID, syscall.SIGKILL)
		}
	}
	_ = c.stream.SetDeadline(time.Now())
	_ = c.stdout.Close()
	_ = c.stdin.Close()
	<-c.stdoutDone
	<-c.stdinDone
	return drained
}
