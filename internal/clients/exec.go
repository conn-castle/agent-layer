package clients

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"

	"golang.org/x/term"

	"github.com/conn-castle/agent-layer/internal/messages"
)

// HandoffDeps injects executable lookup and process replacement into client
// launchers. Zero-value fields use exec.LookPath and ExecHandoff.
type HandoffDeps struct {
	LookPath func(file string) (string, error)
	Exec     func(path string, argv []string, env []string) error
}

// LookupExecutable resolves binary on PATH using deps.
func (d HandoffDeps) LookupExecutable(binary string) (string, error) {
	if d.LookPath != nil {
		return d.LookPath(binary)
	}
	return exec.LookPath(binary)
}

// Handoff replaces the current process with path. When keepAliveForCleanup is
// true, it instead runs path as a child via RunHandoff so the caller can remove
// private temporary files after exit. label names the client in wrapped errors.
func (d HandoffDeps) Handoff(label, path string, argv, env []string, keepAliveForCleanup bool) error {
	handoff := ExecHandoff
	if keepAliveForCleanup {
		handoff = RunHandoff
	} else if d.Exec != nil {
		handoff = d.Exec
	}
	if err := handoff(path, argv, env); err != nil {
		var exitCode *ExitCodeError
		if keepAliveForCleanup && errors.As(err, &exitCode) {
			return err
		}
		return fmt.Errorf(messages.ClientsExecHandoffErrorFmt, label, err)
	}
	return nil
}

// ExecHandoff replaces the current al process with the target binary.
// On success it never returns. argv[0] must be the program name.
func ExecHandoff(path string, argv []string, env []string) error {
	return syscall.Exec(path, argv, env) // #nosec G204 -- launchers resolve the target path with LookPath before exec handoff.
}

// ExitCodeError reports a non-zero exit status from a child handoff process.
type ExitCodeError struct {
	Code int
	Err  error
}

func (e *ExitCodeError) Error() string { return e.Err.Error() }
func (e *ExitCodeError) Unwrap() error { return e.Err }

// childCommand prepares path to run as a child process inheriting stdio.
func childCommand(path string, argv, env []string) *exec.Cmd {
	// #nosec G204 -- launchers resolve the target path with LookPath before handoff.
	//nolint:noctx // interactive children inherit terminal lifecycle and signal handling.
	cmd := exec.Command(path)
	cmd.Args = argv
	cmd.Env = env
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd
}

// RunChild runs path in dir as a child process inheriting stdio and waits for
// it. Unlike RunHandoff, it neither forwards signals nor translates the exit
// error, so callers can report the failure themselves.
func RunChild(dir, path string, argv, env []string) error {
	cmd := childCommand(path, argv, env)
	cmd.Dir = dir
	return cmd.Run()
}

// RunHandoff runs the target binary as a child process inheriting stdio and
// waits for exit so callers can clean up private temporary files afterward.
func RunHandoff(path string, argv []string, env []string) error {
	cmd := childCommand(path, argv, env)

	sigCh := make(chan os.Signal, 8)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)

	if err := cmd.Start(); err != nil {
		return err
	}
	isTTY := term.IsTerminal(int(os.Stdin.Fd())) // #nosec G115 -- stdin file descriptor fits in int.
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case sig := <-sigCh:
				// On a TTY the terminal already sends SIGINT to the foreground
				// process group; forward it only when non-interactive.
				if sig == syscall.SIGINT && isTTY {
					continue
				}
				_ = cmd.Process.Signal(sig)
			case <-done:
				return
			}
		}
	}()
	err := cmd.Wait()
	signal.Stop(sigCh)
	close(done)
	wg.Wait()
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode()
		if code < 0 {
			if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				code = 128 + int(status.Signal())
			} else {
				code = 1
			}
		}
		return &ExitCodeError{Code: code, Err: err}
	}
	return err
}
