package update

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func writeExecutable(t *testing.T, path, script string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil { // #nosec G306 -- test executable.
		t.Fatal(err)
	}
}

func TestSelfUpdateHomebrew(t *testing.T) {
	root := testutil.PhysicalPath(t, t.TempDir())
	old := root + "/Cellar/agent-layer/1.2.3"
	next := root + "/Cellar/agent-layer/4.5.6"
	opt := root + "/opt"
	t.Setenv("PATH", t.TempDir()) // Only the brew associated with this Cellar can work.
	t.Setenv("ROOT", root)
	t.Setenv("PGID", strconv.Itoa(syscall.Getpgrp()))
	writeExecutable(t, old+"/bin/al", "echo 1.2.3")
	writeExecutable(t, root+"/bin/brew", `set -e
test "$2" = conn-castle/tap/agent-layer
if test "$1" = --prefix; then
    printf 'Downloading\r%s/opt\n==> Auto-updated!\n' "$ROOT"
    echo /unrelated >&2
    exit 0
fi
test "$1" = upgrade
test "$(/bin/ps -o pgid= -p $$)" -eq "$PGID"
read -r answer
echo "$answer"
echo progress >&2
test "$answer" = yes || exit 7
/bin/rm "$ROOT/opt"
/bin/ln -s "$ROOT/Cellar/agent-layer/4.5.6" "$ROOT/opt"`)
	for _, tc := range []struct{ name, probe, answer, want, diagnostic string }{
		{"resolved keg probes opt link", `test "$0" = "$ROOT/opt/bin/al" && echo 4.5.6`, "yes", "v4.5.6", ""},
		{"retry resolved path", `test "$0" = "$ROOT/Cellar/agent-layer/4.5.6/bin/al" && echo 4.5.6`, "yes", "v4.5.6", ""},
		{"invalid version", "echo 'Agent Layer version source: 0.21.1 (pin)'", "yes", "unknown", "invalid version"},
		{"failed version", "echo stdout; echo stderr >&2; exit 2", "yes", "unknown", "stdout\n\nstderr"},
		{"upgrade failed", "", "no", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeExecutable(t, next+"/bin/al", tc.probe)
			if err := os.Symlink(old, opt); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.Remove(opt) }()
			u := SelfUpdater{Executable: func() (string, error) { return old + "/bin/al", nil }}
			var out, diag bytes.Buffer
			err := u.Run(t.Context(), "1.2.3", strings.NewReader(tc.answer+"\n"), &out, &diag)
			if !strings.Contains(out.String(), "Homebrew installation") || !strings.Contains(out.String(), tc.answer+"\n") || !strings.Contains(diag.String(), "progress") {
				t.Fatalf("brew streams: %q %q (%v)", out.String(), diag.String(), err)
			}
			if tc.want == "" {
				exit, ok := errors.AsType[*exec.ExitError](err)
				if !ok || exit.ExitCode() != 7 || !strings.Contains(err.Error(), "update Agent Layer with Homebrew") {
					t.Fatalf("upgrade failure: %v", err)
				}
				return
			}
			if err != nil || !strings.Contains(out.String(), "v1.2.3 -> "+tc.want+". Repository pins are unchanged; run `al upgrade plan`") {
				t.Fatalf("update: %q %q (%v)", out.String(), diag.String(), err)
			}
			if strings.Contains(diag.String(), "could not determine installed CLI version") != (tc.diagnostic != "") || !strings.Contains(diag.String(), tc.diagnostic) {
				t.Fatalf("version diagnostics: %q", diag.String())
			}
		})
	}
}

func TestDetectHomebrewInstallation(t *testing.T) {
	root := testutil.PhysicalPath(t, t.TempDir())
	cellar := root + "/Cellar/agent-layer/1.2.3/bin/al"
	t.Setenv("HOMEBREW_CELLAR", "/packages/kegs")
	t.Setenv("HOMEBREW_PREFIX", "")
	t.Setenv("PATH", root+"/bin")
	for _, tc := range []struct{ executable, script, want string }{
		{cellar, "echo Downloading; echo unavailable >&2; exit 1", "unavailable"},
		{"/packages/kegs/agent-layer/1/bin/al", "exit 1", "appears Homebrew-managed"},
		{cellar, "echo 'Downloading API data'", "Downloading API data"},
		{cellar, "", "absolute formula prefix path"},
		{cellar, "echo /bin", "refusing to overwrite"},
		{"/home/user/bin/al", "", ""},
		{"/home/user/bin/al", "echo /tmp", ""},
	} {
		writeExecutable(t, root+"/bin/brew", tc.script)
		hb, err := detectHomebrewInstallation(t.Context(), tc.executable)
		if hb != nil || (err != nil) != (tc.want != "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s %q: got %v, %v, want %q", tc.executable, tc.script, hb, err, tc.want)
		}
		if tc.want == "unavailable" && strings.Contains(fmt.Sprint(err), "Downloading") {
			t.Errorf("brew stdout leaked: %v", err)
		}
	}
}

func bashOnly(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	if err := os.Symlink("/bin/bash", filepath.Join(bin, "bash")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin) // No ps or other external observation command.
}

func TestSelfUpdateScript(t *testing.T) {
	root := testutil.PhysicalPath(t, t.TempDir())
	t.Setenv(alenv.EnvShimActive, "")
	bashOnly(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	exe := root + "/bin/al"
	writeExecutable(t, exe, "echo v4.5.6")
	script := `test -n "$BASH_VERSION" && ! read -r && test -f "$0" && echo "$@"`
	for _, tc := range []struct {
		code       int
		body, want string
	}{
		{502, "", "502 Bad Gateway"},
		{200, strings.Repeat("x", updateInstallerMaxBytes+1), "size limit"},
		{200, script, ""},
	} {
		u := SelfUpdater{
			Executable: func() (string, error) { return exe, nil },
			HTTPClient: &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("User-Agent") != "agent-layer" {
					t.Fatal("missing Agent Layer user agent")
				}
				return &http.Response{StatusCode: tc.code, Status: fmt.Sprintf("%d %s", tc.code, http.StatusText(tc.code)), Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})},
		}
		var out bytes.Buffer
		err := u.Run(t.Context(), "1.2.3", strings.NewReader("unexpected\n"), &out, &out)
		if files, readErr := os.ReadDir(tmp); readErr != nil || len(files) != 0 {
			t.Fatalf("temporary installer cleanup: %v, %v", files, readErr)
		}
		if tc.want != "" {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			continue
		}
		for _, want := range []string{"script installation at " + root, "--prefix " + root + " --no-completions", "v1.2.3 -> v4.5.6."} {
			if err != nil || !strings.Contains(out.String(), want) {
				t.Fatalf("update: %q %v, want %q", out.String(), err, want)
			}
		}
	}
}

func TestDetachedInstallerCancellationStopsDownloadChild(t *testing.T) {
	bashOnly(t)
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = devNull.Close() }()
	sentinel := exec.Command("/bin/sleep", "30")
	sentinel.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sentinel.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sentinel.Process.Kill(); _ = sentinel.Wait() }()

	for _, mode := range []string{"grace", "exited", "blocked"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			pidFile, cleaned := filepath.Join(dir, "child"), filepath.Join(dir, "cleaned")
			script := `trap 'printf done > "$2"' EXIT; /bin/sleep 30 & echo "$! $$" > "$1"; printf retained; wait`
			var destination io.Writer = devNull
			switch mode {
			case "blocked":
				script = `trap '' TERM; ` + script
				reader, writer := io.Pipe() // No reader: the destination Write blocks.
				defer func() { _ = reader.Close(); _ = writer.Close() }()
				destination = writer
			case "exited":
				script = strings.TrimSuffix(script, "wait") + "exit 0"
				destination = &bytes.Buffer{} // The child retains exec's output pipes.
			default:
				script = `trap 'exit 143' TERM; ` + script
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- runDetachedInstaller(ctx, destination, destination, "-c", script, "fixture", pidFile, cleaned)
			}()
			var child, leader int
			for {
				data, _ := os.ReadFile(pidFile) // #nosec G304 -- owned fixture identity.
				if n, _ := fmt.Sscan(string(data), &child, &leader); strings.HasSuffix(string(data), "\n") && n == 2 && child > 0 && leader > 0 && (mode != "exited" || stopped(leader)) {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("installer exited before readiness: %v", err)
				case <-ctx.Done():
					t.Fatal("fixture startup timed out")
				case <-time.After(10 * time.Millisecond):
				}
			}
			if mode == "blocked" {
				cancel()
			} else {
				sig := syscall.SIGQUIT
				if mode == "grace" && !signal.Ignored(syscall.SIGHUP) {
					sig = syscall.SIGHUP
				}
				if err := syscall.Kill(os.Getpid(), sig); err != nil {
					t.Fatal(err)
				}
			}
			var cancelErr error
			select {
			case cancelErr = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("installer cancellation timed out")
			}
			if !stopped(child) {
				t.Fatalf("download child survived: pid=%d", child)
			}
			if !errors.Is(cancelErr, context.Canceled) {
				t.Fatalf("cancellation = %v", cancelErr)
			}
			if exit, ok := errors.AsType[*exec.ExitError](cancelErr); ok {
				t.Fatalf("cancellation error must not unwrap ExitError (exit %d): %v", exit.ExitCode(), cancelErr)
			}
			if _, err := os.Stat(cleaned); mode == "grace" && err != nil {
				t.Fatalf("EXIT cleanup did not run: %v", err)
			}
			if pid, err := syscall.Wait4(sentinel.Process.Pid, nil, syscall.WNOHANG, nil); err != nil || pid != 0 {
				t.Fatalf("unrelated sentinel stopped: %v", err)
			}
		})
	}
}

func stopped(pid int) bool {
	state, err := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode() == 1
	}
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(state)), "Z")
}

func TestDetachedInstallerOutput(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if err := runDetachedInstaller(t.Context(), nil, nil, "-c", "exit 0"); err == nil {
		t.Fatal("missing executable succeeded")
	}
	bashOnly(t)
	var output bytes.Buffer
	var exit *exec.ExitError
	err := runDetachedInstaller(t.Context(), &output, &output, "-c", `echo installer; echo error >&2; exit 7`)
	if !errors.As(err, &exit) || exit.ExitCode() != 7 || !strings.Contains(output.String(), "installer") || !strings.Contains(output.String(), "error") {
		t.Fatalf("installer output=%q err=%v", output.String(), err)
	}
	if err := runDetachedInstaller(t.Context(), nil, nil, "-c", "exit 0"); err != nil {
		t.Fatalf("installer success without ps: %v", err)
	}
	lateFile := filepath.Join(t.TempDir(), "late")
	if err := runDetachedInstaller(t.Context(), nil, nil, "-c", `(/bin/sleep 0.2; printf done > "$1") & exit 0`, "fixture", lateFile); err != nil {
		t.Fatalf("late descendant normal completion: %v", err)
	}
	if data, err := os.ReadFile(lateFile); err != nil || string(data) != "done" { // #nosec G304 -- test-owned TempDir path.
		t.Fatalf("late descendant did not finish naturally: data=%q err=%v", data, err)
	}

	reader, writer := io.Pipe()
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	drained := make(chan string, 1)
	go func() {
		time.Sleep(2200 * time.Millisecond) // Beyond shutdown wait deadlines.
		buf := make([]byte, len("installed"))
		_, _ = io.ReadFull(reader, buf)
		drained <- string(buf)
	}()
	if err := runDetachedInstaller(t.Context(), writer, nil, "-c", "printf installed"); err != nil {
		t.Fatalf("slow successful output: %v", err)
	}
	if data := <-drained; data != "installed" {
		t.Fatalf("slow output = %q", data)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := runDetachedInstaller(ctx, writer, nil, "-c", "printf blocked"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("cancel normal output drain: %v after %v", err, time.Since(start))
	}
}
