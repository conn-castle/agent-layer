package update

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const homebrewAPIBanner = "==> Downloading Homebrew API data\n\u2714\ufe0e JSON API packages.arm64_golden_gate.jws.json\n"

// stubHomebrewUpdater wires a Homebrew-managed SelfUpdater rooted at prefix
// whose active keg tracks *activeKeg. When resolvedBinOnly is true, Executable
// returns the pre-upgrade keg binary directly (matching Linux os.Executable).
func stubHomebrewUpdater(prefix string, activeKeg *string, resolvedBinOnly bool) SelfUpdater {
	optPrefix := prefix + "/opt/agent-layer"
	initialExe := prefix + "/bin/al"
	if resolvedBinOnly {
		initialExe = *activeKeg + "/bin/al"
	}
	return SelfUpdater{
		Executable: func() (string, error) { return initialExe, nil },
		EvalSymlinks: func(p string) (string, error) {
			switch p {
			case prefix + "/bin/al", optPrefix + "/bin/al":
				return *activeKeg + "/bin/al", nil
			case optPrefix:
				return *activeKeg, nil
			default:
				return p, nil
			}
		},
		CommandOutput: func(context.Context, string, ...string) ([]byte, error) {
			return []byte(optPrefix + "\n"), nil
		},
		RunCommand: func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
			return nil
		},
	}
}

func TestSelfUpdaterRun(t *testing.T) {
	t.Run("homebrew installation", func(t *testing.T) {
		t.Setenv(envShimActive, "")
		keg := "/opt/homebrew/Cellar/agent-layer/1.2.3"
		var ranName string
		var ranArgs []string
		var gotStdin io.Reader
		u := stubHomebrewUpdater("/opt/homebrew", &keg, false)
		u.LookPath = func(string) (string, error) { t.Fatal("PATH brew should not be used"); return "", nil }
		u.CommandOutput = func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name != "/opt/homebrew/bin/brew" || strings.Join(args, " ") != "--prefix conn-castle/tap/agent-layer" {
				t.Fatalf("unexpected detection command: %s %v", name, args)
			}
			return []byte(homebrewAPIBanner + "/opt/homebrew/opt/agent-layer\n"), nil
		}
		u.RunCommand = func(_ context.Context, stdin io.Reader, _, _ io.Writer, name string, args ...string) error {
			gotStdin, ranName, ranArgs = stdin, name, append([]string(nil), args...)
			return nil
		}
		u.InstalledVersion = func(_ context.Context, exe string) (string, error) {
			if exe != "/opt/homebrew/opt/agent-layer/bin/al" {
				t.Fatalf("installed version executable = %q", exe)
			}
			return "4.5.6", nil
		}
		var stdout, stderr bytes.Buffer
		stdin := strings.NewReader("y\n")
		if err := u.Run(context.Background(), SelfUpdateOptions{CurrentVersion: "1.2.3", Stdin: stdin, Stdout: &stdout, Stderr: &stderr}); err != nil {
			t.Fatalf("update failed: %v", err)
		}
		if gotStdin != stdin || ranName != "/opt/homebrew/bin/brew" || strings.Join(ranArgs, " ") != "upgrade conn-castle/tap/agent-layer" {
			t.Fatalf("ran %s %v stdinMatch=%t", ranName, ranArgs, gotStdin == stdin)
		}
		for _, want := range []string{"Homebrew installation", "Agent Layer CLI update complete: v1.2.3 -> v4.5.6.", "Repository pins are unchanged; run `al upgrade plan`"} {
			if !strings.Contains(stdout.String(), want) {
				t.Fatalf("stdout %q missing %q", stdout.String(), want)
			}
		}
	})

	t.Run("script installation preserves prefix", func(t *testing.T) {
		t.Setenv(envShimActive, "")
		installRoot := filepath.Join(t.TempDir(), "custom-prefix")
		executable := filepath.Join(installRoot, "bin", "al")
		var installerPath string
		var ranArgs []string
		u := SelfUpdater{
			Executable:   func() (string, error) { return executable, nil },
			EvalSymlinks: func(p string) (string, error) { return p, nil },
			LookPath:     func(string) (string, error) { return "", errors.New("brew not found") },
			HTTPClient: &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("User-Agent") != "agent-layer" {
					t.Fatal("missing Agent Layer user agent")
				}
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader("#!/usr/bin/env bash\n"))}, nil
			})},
			RunCommand: func(_ context.Context, stdin io.Reader, _, _ io.Writer, name string, args ...string) error {
				if stdin != nil || name != "bash" {
					t.Fatalf("stdin=%v name=%q", stdin, name)
				}
				installerPath, ranArgs = args[0], append([]string(nil), args...)
				if _, err := os.Stat(installerPath); err != nil {
					t.Fatalf("installer unavailable: %v", err)
				}
				return nil
			},
			InstalledVersion: func(_ context.Context, got string) (string, error) {
				if got != executable {
					t.Fatalf("installed version executable = %q, want %q", got, executable)
				}
				return "v4.5.6", nil
			},
		}
		var stdout, stderr bytes.Buffer
		if err := u.Run(context.Background(), SelfUpdateOptions{CurrentVersion: "1.2.3", Stdout: &stdout, Stderr: &stderr}); err != nil {
			t.Fatalf("update failed: %v", err)
		}
		if strings.Join(ranArgs[1:], " ") != "--prefix "+installRoot+" --no-completions" {
			t.Fatalf("installer args = %v", ranArgs)
		}
		if _, err := os.Stat(installerPath); !os.IsNotExist(err) {
			t.Fatalf("temporary installer not removed: %v", err)
		}
		if !strings.Contains(stdout.String(), "script installation at "+installRoot) || !strings.Contains(stdout.String(), "v1.2.3 -> v4.5.6.") {
			t.Fatalf("unexpected stdout: %q", stdout.String())
		}
	})

	for _, tc := range []struct {
		name, shim, version, wantErr, wantStdout, wantStderr string
		build                                                func() SelfUpdater
	}{
		{
			name: "dev build rejected", version: "dev", wantErr: "development builds",
			build: func() SelfUpdater {
				return SelfUpdater{Executable: func() (string, error) { t.Fatal("should not resolve executable"); return "", nil }}
			},
		},
		{
			name: "version-dispatched shim rejected", shim: "1", version: "1.2.3", wantErr: "older global CLI",
			build: func() SelfUpdater {
				return SelfUpdater{
					Executable:   func() (string, error) { return "/tmp/cache/versions/1.2.3/linux-amd64/al-linux-amd64", nil },
					EvalSymlinks: func(p string) (string, error) { return p, nil },
					LookPath:     func(string) (string, error) { return "", errors.New("no brew") },
				}
			},
		},
		{
			name: "unexpected script layout", version: "1.2.3", wantErr: "expected <prefix>/bin/al",
			build: func() SelfUpdater {
				return SelfUpdater{
					Executable:   func() (string, error) { return "/usr/local/agent-layer", nil },
					EvalSymlinks: func(p string) (string, error) { return p, nil },
					LookPath:     func(string) (string, error) { return "", errors.New("no brew") },
				}
			},
		},
		{
			name: "homebrew upgrade failure", version: "1.2.3", wantErr: "update Agent Layer with Homebrew: brew failed",
			build: func() SelfUpdater {
				keg := "/linuxbrew/Cellar/agent-layer/1.2.3"
				u := stubHomebrewUpdater("/linuxbrew", &keg, false)
				u.RunCommand = func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
					return errors.New("brew failed")
				}
				return u
			},
		},
		{
			name: "fallback to post-update resolved symlink", version: "1.2.3",
			wantStdout: "Agent Layer CLI update complete: v1.2.3 -> v4.5.6.",
			build: func() SelfUpdater {
				keg := "/opt/homebrew/Cellar/agent-layer/1.2.3"
				u := stubHomebrewUpdater("/opt/homebrew", &keg, false)
				u.RunCommand = func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
					keg = "/opt/homebrew/Cellar/agent-layer/4.5.6"
					return nil
				}
				u.InstalledVersion = func(_ context.Context, exe string) (string, error) {
					if exe == "/opt/homebrew/Cellar/agent-layer/4.5.6/bin/al" {
						return "4.5.6", nil
					}
					return "", errors.New("gone")
				}
				return u
			},
		},
		{
			name: "linuxbrew resolved keg probes opt link", version: "1.2.3",
			wantStdout: "Agent Layer CLI update complete: v1.2.3 -> v4.5.6.",
			build: func() SelfUpdater {
				keg := "/home/linuxbrew/.linuxbrew/Cellar/agent-layer/1.2.3"
				u := stubHomebrewUpdater("/home/linuxbrew/.linuxbrew", &keg, true)
				u.RunCommand = func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
					keg = "/home/linuxbrew/.linuxbrew/Cellar/agent-layer/4.5.6"
					return nil
				}
				u.InstalledVersion = func(_ context.Context, exe string) (string, error) {
					if exe == "/home/linuxbrew/.linuxbrew/opt/agent-layer/bin/al" {
						return "4.5.6", nil
					}
					return "1.2.3", nil
				}
				return u
			},
		},
		{
			name: "warns when installed version unavailable", version: "1.2.3",
			wantStdout: "Agent Layer CLI update complete: v1.2.3 -> unknown.",
			wantStderr: "could not determine installed CLI version: binary missing",
			build: func() SelfUpdater {
				keg := "/opt/homebrew/Cellar/agent-layer/1.2.3"
				u := stubHomebrewUpdater("/opt/homebrew", &keg, false)
				u.InstalledVersion = func(context.Context, string) (string, error) { return "", errors.New("binary missing") }
				return u
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envShimActive, tc.shim)
			var stdout, stderr bytes.Buffer
			err := tc.build().Run(context.Background(), SelfUpdateOptions{CurrentVersion: tc.version, Stdout: &stdout, Stderr: &stderr})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Fatalf("stdout = %q, want %q", stdout.String(), tc.wantStdout)
			}
			if tc.wantStderr == "" && stderr.Len() != 0 {
				t.Fatalf("unexpected stderr: %q", stderr.String())
			}
			if tc.wantStderr != "" && !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tc.wantStderr)
			}
		})
	}
}

func TestDetectHomebrewInstallation(t *testing.T) {
	const cellarExe = "/opt/homebrew/Cellar/agent-layer/1.2.3/bin/al"
	for _, tc := range []struct {
		name, cellarEnv, executable, cmdOut, resolvedOpt, wantPrefix, forbidErr string
		cmdErr                                                                  error
		wantErr                                                                 []string
	}{
		{name: "cr progress before prefix", executable: cellarExe, cmdOut: "######## 100.0%\r/opt/homebrew/opt/agent-layer\n", resolvedOpt: "/opt/homebrew/Cellar/agent-layer/1.2.3", wantPrefix: "/opt/homebrew/opt/agent-layer"},
		{name: "notice after prefix", executable: cellarExe, cmdOut: homebrewAPIBanner + "/opt/homebrew/opt/agent-layer\n==> Auto-updated Homebrew!\n", resolvedOpt: "/opt/homebrew/Cellar/agent-layer/1.2.3", wantPrefix: "/opt/homebrew/opt/agent-layer"},
		{name: "unqueryable cellar binary", executable: cellarExe, cmdOut: homebrewAPIBanner, cmdErr: errors.New("exit status 1: Error: tap is unavailable"), wantErr: []string{"appears Homebrew-managed", "tap is unavailable"}, forbidErr: "Downloading"},
		{name: "custom cellar env protected", cellarEnv: "/packages/kegs", executable: "/packages/kegs/agent-layer/1.2.3/bin/al", cmdErr: errors.New("exit status 1: Error: formula unavailable"), wantErr: []string{"appears Homebrew-managed"}},
		{name: "banner without prefix", executable: cellarExe, cmdOut: homebrewAPIBanner, wantErr: []string{"appears Homebrew-managed", "Downloading Homebrew API data"}},
		{name: "empty output for cellar binary", executable: cellarExe, cmdOut: "", wantErr: []string{"appears Homebrew-managed", "absolute formula prefix path"}},
		{name: "inactive cellar keg rejected", executable: cellarExe, cmdOut: "/opt/homebrew/opt/agent-layer\n", resolvedOpt: "/opt/homebrew/Cellar/agent-layer/2.0.0", wantErr: []string{"refusing to overwrite"}},
		{name: "empty output for script install", executable: "/home/user/.local/bin/al", cmdOut: ""},
		{name: "non-formula executable is script install", executable: "/home/user/.local/bin/al", cmdOut: "/home/linuxbrew/.linuxbrew/opt/agent-layer\n", resolvedOpt: "/home/linuxbrew/.linuxbrew/Cellar/agent-layer/2.0.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOMEBREW_CELLAR", tc.cellarEnv)
			u := SelfUpdater{
				LookPath:      func(string) (string, error) { return "/opt/homebrew/bin/brew", nil },
				CommandOutput: func(context.Context, string, ...string) ([]byte, error) { return []byte(tc.cmdOut), tc.cmdErr },
				EvalSymlinks:  func(string) (string, error) { return tc.resolvedOpt, nil },
			}
			hb, err := u.detectHomebrewInstallation(context.Background(), tc.executable)
			if len(tc.wantErr) > 0 {
				if err == nil {
					t.Fatalf("hb=%+v, err=nil; want error", hb)
				}
				for _, substr := range tc.wantErr {
					if !strings.Contains(err.Error(), substr) {
						t.Fatalf("err=%v, want containing %q", err, substr)
					}
				}
				if tc.forbidErr != "" && strings.Contains(err.Error(), tc.forbidErr) {
					t.Fatalf("err=%v must not contain %q", err, tc.forbidErr)
				}
				return
			}
			if err != nil || (tc.wantPrefix == "" && hb != nil) || (tc.wantPrefix != "" && (hb == nil || hb.formulaPrefix != tc.wantPrefix)) {
				t.Fatalf("hb=%+v err=%v, want prefix %q", hb, err, tc.wantPrefix)
			}
		})
	}
}

func TestDownloadUpdateInstallerErrors(t *testing.T) {
	for _, tc := range []struct {
		name, status, body, wantErr string
		code                        int
	}{
		{"http failure", "502 Bad Gateway", "failure", "502 Bad Gateway", http.StatusBadGateway},
		{"oversized response", "200 OK", strings.Repeat("x", updateInstallerMaxBytes+1), "size limit", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := SelfUpdater{HTTPClient: &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.code, Status: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}}
			if _, _, err := u.downloadUpdateInstaller(context.Background()); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err=%v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestDefaultCommandOutputAndVersionProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	output, err := defaultCommandOutput(context.Background(), "sh", "-c", "echo '==> Downloading Homebrew API data' >&2; echo /opt/homebrew/opt/agent-layer")
	if err != nil || string(output) != "/opt/homebrew/opt/agent-layer\n" {
		t.Fatalf("output=%q err=%v, want stdout only", output, err)
	}
	if _, err := defaultCommandOutput(context.Background(), "sh", "-c", "echo 'Error: tap is unavailable' >&2; exit 1"); err == nil || !strings.Contains(err.Error(), "tap is unavailable") {
		t.Fatalf("err=%v, want stderr detail", err)
	}

	for _, tc := range []struct {
		name, script string
		wantErr      []string
	}{
		{"non-version output", "#!/bin/sh\nprintf 'Agent Layer version source: 0.21.1 (pin)\\n'\n", []string{"invalid version"}},
		{"failed probe preserves stdout and stderr", "#!/bin/sh\nprintf 'probe stdout\\n'\nprintf 'probe stderr\\n' >&2\nexit 2\n", []string{"probe stdout", "probe stderr"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exe := filepath.Join(t.TempDir(), "al")
			if err := os.WriteFile(exe, []byte(tc.script), 0o700); err != nil { // #nosec G306 -- test-owned executable fixture.
				t.Fatal(err)
			}
			_, err := readInstalledCLIVersion(context.Background(), exe)
			if err == nil {
				t.Fatal("expected error")
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("err=%v, want containing %q", err, want)
				}
			}
		})
	}
}

func TestDetachedInstallerCancellationStopsDownloadChild(t *testing.T) {
	bin := t.TempDir()
	if err := os.Symlink("/bin/bash", filepath.Join(bin, "bash")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin) // No ps or other external observation command.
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
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ready := make(chan time.Time, 1)
			go func() {
				for ctx.Err() == nil {
					if data, err := os.ReadFile(pidFile); err == nil && len(data) > 0 { // #nosec G304 -- owned fixture identity.
						if mode == "exited" {
							fields := strings.Fields(string(data))
							if len(fields) != 2 {
								continue
							}
							state, err := exec.Command("/bin/ps", "-o", "stat=", "-p", fields[1]).Output()
							if err == nil && !strings.HasPrefix(strings.TrimSpace(string(state)), "Z") {
								time.Sleep(10 * time.Millisecond)
								continue
							}
						}
						ready <- time.Now()
						switch mode {
						case "grace":
							terminal := syscall.SIGHUP
							if signal.Ignored(syscall.SIGHUP) {
								terminal = syscall.SIGQUIT
							}
							_ = syscall.Kill(os.Getpid(), terminal)
						case "exited":
							_ = syscall.Kill(os.Getpid(), syscall.SIGQUIT)
						default:
							cancel()
						}
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
			cancelErr := defaultRunCommand(ctx, nil, destination, destination, "bash", "-c", script, "fixture", pidFile, cleaned)
			var start time.Time
			select {
			case start = <-ready:
			default:
				t.Fatal("fixture child was not ready within startup allowance")
			}
			data, err := os.ReadFile(pidFile) // #nosec G304 -- owned child identity.
			if err != nil {
				t.Fatal(err)
			}
			fields := strings.Fields(string(data))
			pid, err := strconv.Atoi(fields[0])
			if len(fields) != 2 || err != nil || pid <= 0 {
				t.Fatalf("invalid process identities: %q", data)
			}
			state, psErr := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
			var exit *exec.ExitError
			if (psErr == nil && !strings.HasPrefix(strings.TrimSpace(string(state)), "Z")) || (psErr != nil && (!errors.As(psErr, &exit) || exit.ExitCode() != 1)) {
				t.Fatalf("download child survived: pid=%d state=%q err=%v", pid, state, psErr)
			}
			if !errors.Is(cancelErr, context.Canceled) || time.Since(start) > 5*time.Second {
				t.Fatalf("cancellation = %v after %v", cancelErr, time.Since(start))
			}
			if errors.As(cancelErr, &exit) {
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

func TestDefaultRunCommandForegroundAndDraining(t *testing.T) {
	var output bytes.Buffer
	// A resolved executable (Homebrew's path) must retain the caller's foreground group.
	script := `test "$(/bin/ps -o pgid= -p $$)" -eq "$1" || exit 8; /bin/cat; echo error >&2; exit 7`
	err := defaultRunCommand(context.Background(), strings.NewReader("streamed"), &output, &output, "/bin/bash", "-c", script, "fixture", strconv.Itoa(syscall.Getpgrp()))
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 || !strings.Contains(output.String(), "streamed") || !strings.Contains(output.String(), "error") {
		t.Fatalf("output=%q err=%v", output.String(), err)
	}
	if err := defaultRunCommand(context.Background(), nil, nil, nil, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing executable succeeded")
	}

	bin := t.TempDir()
	if err := os.Symlink("/bin/bash", filepath.Join(bin, "bash")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	output.Reset()
	err = defaultRunCommand(context.Background(), strings.NewReader("installer"), &output, &output, "bash", "-c", `/bin/cat; echo error >&2; exit 7`)
	if !errors.As(err, &exit) || exit.ExitCode() != 7 || !strings.Contains(output.String(), "installer") || !strings.Contains(output.String(), "error") {
		t.Fatalf("installer output=%q err=%v", output.String(), err)
	}
	if err := defaultRunCommand(context.Background(), nil, nil, nil, "bash", "-c", "exit 0"); err != nil {
		t.Fatalf("installer success without ps: %v", err)
	}
	lateFile := filepath.Join(t.TempDir(), "late")
	if err := defaultRunCommand(context.Background(), nil, nil, nil, "bash", "-c", `(/bin/sleep 0.2; printf done > "$1") & exit 0`, "fixture", lateFile); err != nil {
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
	if err := defaultRunCommand(context.Background(), nil, writer, nil, "bash", "-c", "printf installed"); err != nil {
		t.Fatalf("slow successful output: %v", err)
	}
	if data := <-drained; data != "installed" {
		t.Fatalf("slow output = %q", data)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := defaultRunCommand(ctx, nil, writer, nil, "bash", "-c", "printf blocked"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("cancel normal output drain: %v after %v", err, time.Since(start))
	}
}
