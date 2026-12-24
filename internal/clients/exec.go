package clients

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"

	"golang.org/x/term"
)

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

// RunHandoff runs the target binary as a child process inheriting stdio and
// waits for exit so callers can clean up private temporary files afterward.
func RunHandoff(path string, argv []string, env []string) error {
	// #nosec G204 -- launchers resolve the target path with LookPath before handoff.
	//nolint:noctx // interactive child handoff inherits terminal lifecycle and signal handling.
	cmd := exec.Command(path)
	cmd.Args = argv
	cmd.Env = env
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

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
