package main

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

	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

type updateRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn updateRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func preserveUpdateGlobals(t *testing.T) {
	t.Helper()
	t.Setenv(versiondispatch.EnvShimActive, "")
	originalVersion := Version
	originalExecutable := updateExecutable
	originalEvalSymlinks := updateEvalSymlinks
	originalLookPath := updateLookPath
	originalCommandOutput := updateCommandOutput
	originalRunCommand := updateRunCommand
	originalHTTPClient := updateHTTPClient
	originalInstalledVersion := updateInstalledVersion
	t.Cleanup(func() {
		Version = originalVersion
		updateExecutable = originalExecutable
		updateEvalSymlinks = originalEvalSymlinks
		updateLookPath = originalLookPath
		updateCommandOutput = originalCommandOutput
		updateRunCommand = originalRunCommand
		updateHTTPClient = originalHTTPClient
		updateInstalledVersion = originalInstalledVersion
	})
}

const homebrewAPIBanner = "==> Downloading Homebrew API data\n\u2714\ufe0e JSON API packages.arm64_golden_gate.jws.json\n"

func TestUpdateUsesHomebrewForFormulaOwnedExecutable(t *testing.T) {
	preserveUpdateGlobals(t)
	Version = "1.2.3"
	updateExecutable = func() (string, error) { return "/opt/homebrew/bin/al", nil }
	updateEvalSymlinks = func(path string) (string, error) {
		if path == "/opt/homebrew/bin/al" {
			return "/opt/homebrew/Cellar/agent-layer/1.2.3/bin/al", nil
		}
		if path == "/opt/homebrew/opt/agent-layer" {
			return "/opt/homebrew/Cellar/agent-layer/1.2.3", nil
		}
		return path, nil
	}
	updateLookPath = func(string) (string, error) { return "/opt/homebrew/bin/brew", nil }
	updateCommandOutput = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "/opt/homebrew/bin/brew" || strings.Join(args, " ") != "--prefix conn-castle/tap/agent-layer" {
			t.Fatalf("unexpected detection command: %s %v", name, args)
		}
		return []byte(homebrewAPIBanner + "/opt/homebrew/opt/agent-layer\n"), nil
	}
	var ranName string
	var ranArgs []string
	updateRunCommand = func(_ context.Context, _ io.Reader, _, _ io.Writer, name string, args ...string) error {
		ranName = name
		ranArgs = append([]string(nil), args...)
		return nil
	}
	updateInstalledVersion = func(_ context.Context, executable string) (string, error) {
		if executable != "/opt/homebrew/opt/agent-layer/bin/al" {
			t.Fatalf("installed version executable = %q, want /opt/homebrew/opt/agent-layer/bin/al", executable)
		}
		return "4.5.6", nil
	}

	command := newUpdateCmd()
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	if err := command.Execute(); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	if ranName != "/opt/homebrew/bin/brew" || strings.Join(ranArgs, " ") != "upgrade conn-castle/tap/agent-layer" {
		t.Fatalf("ran %s %v, want Homebrew formula upgrade", ranName, ranArgs)
	}
	if !strings.Contains(output.String(), "Homebrew installation") {
		t.Fatalf("expected Homebrew-specific output, got %q", output.String())
	}
	if !strings.Contains(output.String(), "Agent Layer CLI update complete: v1.2.3 -> v4.5.6.") {
		t.Fatalf("expected before/after versions in completion message, got %q", output.String())
	}
	if !strings.Contains(output.String(), "Repository pins are unchanged; run `al upgrade plan`") {
		t.Fatalf("expected repository upgrade guidance, got %q", output.String())
	}
}

func TestUpdateUsesInstallerAndPreservesScriptPrefix(t *testing.T) {
	preserveUpdateGlobals(t)
	Version = "1.2.3"
	installRoot := filepath.Join(t.TempDir(), "custom-prefix")
	executable := filepath.Join(installRoot, "bin", "al")
	updateExecutable = func() (string, error) { return executable, nil }
	updateEvalSymlinks = func(path string) (string, error) { return path, nil }
	updateLookPath = func(string) (string, error) { return "", errors.New("brew not found") }
	updateHTTPClient = &http.Client{Transport: updateRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("User-Agent") != "agent-layer" {
			t.Fatalf("missing Agent Layer user agent")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader("#!/usr/bin/env bash\n")),
		}, nil
	})}
	var installerPath string
	var ranArgs []string
	updateRunCommand = func(_ context.Context, stdin io.Reader, _, _ io.Writer, name string, args ...string) error {
		if stdin != nil {
			t.Fatal("script installer must receive noninteractive stdin")
		}
		if name != "bash" {
			t.Fatalf("command = %q, want bash", name)
		}
		installerPath = args[0]
		ranArgs = append([]string(nil), args...)
		if _, err := os.Stat(installerPath); err != nil {
			t.Fatalf("installer unavailable during command: %v", err)
		}
		return nil
	}
	updateInstalledVersion = func(_ context.Context, got string) (string, error) {
		if got != executable {
			t.Fatalf("installed version executable = %q, want %q", got, executable)
		}
		return "v4.5.6", nil
	}

	command := newUpdateCmd()
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	if err := command.Execute(); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	if strings.Join(ranArgs[1:], " ") != "--prefix "+installRoot+" --no-completions" {
		t.Fatalf("installer args = %v, want preserved prefix %s", ranArgs, installRoot)
	}
	if _, err := os.Stat(installerPath); !os.IsNotExist(err) {
		t.Fatalf("temporary installer was not removed: %v", err)
	}
	if !strings.Contains(output.String(), "script installation at "+installRoot) {
		t.Fatalf("expected script-specific output, got %q", output.String())
	}
	if !strings.Contains(output.String(), "Agent Layer CLI update complete: v1.2.3 -> v4.5.6.") {
		t.Fatalf("expected before/after versions in completion message, got %q", output.String())
	}
}

func TestUpdateRejectsVersionDispatchedInvocation(t *testing.T) {
	preserveUpdateGlobals(t)
	Version = "1.2.3"
	t.Setenv(versiondispatch.EnvShimActive, "1")
	updateExecutable = func() (string, error) { return "/tmp/cache/versions/1.2.3/linux-amd64/al-linux-amd64", nil }
	updateEvalSymlinks = func(path string) (string, error) { return path, nil }
	updateLookPath = func(string) (string, error) { return "", errors.New("brew not found") }
	err := newUpdateCmd().Execute()
	if err == nil || !strings.Contains(err.Error(), "older global CLI") || !strings.Contains(err.Error(), "brew upgrade") {
		t.Fatalf("error = %v, want manual-update guidance", err)
	}
}

func TestUpdateRejectsDevelopmentBuild(t *testing.T) {
	preserveUpdateGlobals(t)
	Version = "dev"
	updateExecutable = func() (string, error) {
		t.Fatal("development update should stop before resolving the executable")
		return "", nil
	}
	if err := newUpdateCmd().Execute(); err == nil || !strings.Contains(err.Error(), "development builds") {
		t.Fatalf("error = %v, want development-build guidance", err)
	}
}

func TestUpdateSurfacesHomebrewCommandFailure(t *testing.T) {
	preserveUpdateGlobals(t)
	Version = "1.2.3"
	updateExecutable = func() (string, error) { return "/linuxbrew/bin/al", nil }
	updateEvalSymlinks = func(path string) (string, error) {
		switch path {
		case "/linuxbrew/bin/al":
			return "/linuxbrew/Cellar/agent-layer/1.2.3/bin/al", nil
		case "/linuxbrew/opt/agent-layer":
			return "/linuxbrew/Cellar/agent-layer/1.2.3", nil
		default:
			return path, nil
		}
	}
	updateLookPath = func(string) (string, error) { return "/linuxbrew/bin/brew", nil }
	updateCommandOutput = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("/linuxbrew/opt/agent-layer\n"), nil
	}
	updateRunCommand = func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
		return errors.New("brew failed")
	}
	if err := newUpdateCmd().Execute(); err == nil || !strings.Contains(err.Error(), "update Agent Layer with Homebrew: brew failed") {
		t.Fatalf("error = %v, want contextual Homebrew failure", err)
	}
}

func TestDetectHomebrewInstallationFailsForUnqueryableCellarBinary(t *testing.T) {
	preserveUpdateGlobals(t)
	updateLookPath = func(string) (string, error) { return "/opt/homebrew/bin/brew", nil }
	updateCommandOutput = func(context.Context, string, ...string) ([]byte, error) {
		// Production errors carry Homebrew's stderr; stdout may hold progress.
		return []byte(homebrewAPIBanner), errors.New("exit status 1: Error: tap is unavailable")
	}
	_, err := detectHomebrewInstallation(context.Background(), "/opt/homebrew/Cellar/agent-layer/1.2.3/bin/al")
	if err == nil || !strings.Contains(err.Error(), "appears Homebrew-managed") || !strings.Contains(err.Error(), "tap is unavailable") || strings.Contains(err.Error(), "Downloading") {
		t.Fatalf("error = %v, want actionable Homebrew detection failure", err)
	}
}

func TestDetectHomebrewInstallationUsesBrewAssociatedWithExecutableCellar(t *testing.T) {
	preserveUpdateGlobals(t)
	updateLookPath = func(string) (string, error) {
		t.Fatal("PATH brew should not be used for a Cellar-owned executable")
		return "/usr/local/bin/brew", nil
	}
	updateCommandOutput = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "/opt/homebrew/bin/brew" || strings.Join(args, " ") != "--prefix conn-castle/tap/agent-layer" {
			t.Fatalf("unexpected detection command: %s %v", name, args)
		}
		return []byte("/opt/homebrew/opt/agent-layer\n"), nil
	}
	updateEvalSymlinks = func(path string) (string, error) {
		if path == "/opt/homebrew/opt/agent-layer" {
			return "/opt/homebrew/Cellar/agent-layer/1.2.3", nil
		}
		return path, nil
	}

	homebrew, err := detectHomebrewInstallation(context.Background(), "/opt/homebrew/Cellar/agent-layer/1.2.3/bin/al")
	if err != nil || homebrew == nil || homebrew.brew != "/opt/homebrew/bin/brew" || homebrew.formulaPrefix != "/opt/homebrew/opt/agent-layer" {
		t.Fatalf("homebrew = %+v, err = %v; want associated Apple Silicon Homebrew", homebrew, err)
	}
}

func TestDetectHomebrewInstallationParsesFormulaPrefixOutput(t *testing.T) {
	const cellarExecutable = "/opt/homebrew/Cellar/agent-layer/1.2.3/bin/al"
	tests := []struct {
		name       string
		executable string
		output     string
		wantPrefix string
		wantErr    string
	}{
		{name: "carriage-return progress before prefix", executable: cellarExecutable, output: "######## 100.0%\r/opt/homebrew/opt/agent-layer\n", wantPrefix: "/opt/homebrew/opt/agent-layer"},
		{name: "notice after prefix", executable: cellarExecutable, output: homebrewAPIBanner + "/opt/homebrew/opt/agent-layer\n==> Auto-updated Homebrew!\n", wantPrefix: "/opt/homebrew/opt/agent-layer"},
		{name: "banner without prefix", executable: cellarExecutable, output: homebrewAPIBanner, wantErr: "Downloading Homebrew API data"},
		{name: "empty output for Cellar binary", executable: cellarExecutable, output: "", wantErr: "absolute formula prefix path"},
		{name: "empty output for script install", executable: "/home/user/.local/bin/al", output: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			preserveUpdateGlobals(t)
			updateLookPath = func(string) (string, error) { return "/opt/homebrew/bin/brew", nil }
			updateCommandOutput = func(context.Context, string, ...string) ([]byte, error) {
				return []byte(tt.output), nil
			}
			updateEvalSymlinks = func(string) (string, error) { return "/opt/homebrew/Cellar/agent-layer/1.2.3", nil }
			homebrew, err := detectHomebrewInstallation(context.Background(), tt.executable)
			switch {
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), "appears Homebrew-managed") || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("homebrew = %+v, err = %v; want malformed prefix error containing %q", homebrew, err, tt.wantErr)
				}
			case tt.wantPrefix != "":
				if err != nil || homebrew == nil || homebrew.formulaPrefix != tt.wantPrefix {
					t.Fatalf("homebrew = %+v, err = %v; want prefix %q", homebrew, err, tt.wantPrefix)
				}
			default:
				if err != nil || homebrew != nil {
					t.Fatalf("homebrew = %+v, err = %v; want script installation", homebrew, err)
				}
			}
		})
	}
}

func TestUpdateCommandOutputExcludesStderrFromOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	output, err := updateCommandOutput(context.Background(), "sh", "-c", "echo '==> Downloading Homebrew API data' >&2; echo /opt/homebrew/opt/agent-layer")
	if err != nil || string(output) != "/opt/homebrew/opt/agent-layer\n" {
		t.Fatalf("output = %q, err = %v; want stdout path only", output, err)
	}
	_, err = updateCommandOutput(context.Background(), "sh", "-c", "echo 'Error: tap is unavailable' >&2; exit 1")
	if err == nil || !strings.Contains(err.Error(), "tap is unavailable") {
		t.Fatalf("err = %v, want stderr detail on failure", err)
	}
}

func TestDetectHomebrewInstallationFailsForCustomUnqueryableCellarBinary(t *testing.T) {
	preserveUpdateGlobals(t)
	t.Setenv("HOMEBREW_CELLAR", "/packages/kegs")
	updateLookPath = func(string) (string, error) { return "/packages/bin/brew", nil }
	updateCommandOutput = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("exit status 1: Error: formula unavailable")
	}
	_, err := detectHomebrewInstallation(context.Background(), "/packages/kegs/agent-layer/1.2.3/bin/al")
	if err == nil || !strings.Contains(err.Error(), "appears Homebrew-managed") {
		t.Fatalf("error = %v, want custom-Cellar protection", err)
	}
}

func TestDetectHomebrewInstallationRejectsInactiveCellarKeg(t *testing.T) {
	preserveUpdateGlobals(t)
	updateLookPath = func(string) (string, error) { return "/opt/homebrew/bin/brew", nil }
	updateCommandOutput = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("/opt/homebrew/opt/agent-layer\n"), nil
	}
	updateEvalSymlinks = func(path string) (string, error) {
		if path == "/opt/homebrew/opt/agent-layer" {
			return "/opt/homebrew/Cellar/agent-layer/2.0.0", nil
		}
		return path, nil
	}
	_, err := detectHomebrewInstallation(context.Background(), "/opt/homebrew/Cellar/agent-layer/1.2.3/bin/al")
	if err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("error = %v, want inactive-keg protection", err)
	}
}

func TestDetectHomebrewInstallationTreatsNonFormulaExecutableAsScriptInstall(t *testing.T) {
	preserveUpdateGlobals(t)
	updateLookPath = func(string) (string, error) { return "/home/linuxbrew/.linuxbrew/bin/brew", nil }
	updateCommandOutput = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("/home/linuxbrew/.linuxbrew/opt/agent-layer\n"), nil
	}
	updateEvalSymlinks = func(path string) (string, error) {
		if path == "/home/linuxbrew/.linuxbrew/opt/agent-layer" {
			return "/home/linuxbrew/.linuxbrew/Cellar/agent-layer/2.0.0", nil
		}
		return path, nil
	}
	homebrew, err := detectHomebrewInstallation(context.Background(), "/home/user/.local/bin/al")
	if err != nil || homebrew != nil {
		t.Fatalf("homebrew = %+v, err = %v; want script installation", homebrew, err)
	}
}

func TestScriptInstallPrefixRejectsUnexpectedLayout(t *testing.T) {
	if _, err := scriptInstallPrefix("/usr/local/agent-layer"); err == nil || !strings.Contains(err.Error(), "expected <prefix>/bin/al") {
		t.Fatalf("error = %v, want executable-layout guidance", err)
	}
}

func TestDownloadUpdateInstallerRejectsHTTPFailure(t *testing.T) {
	preserveUpdateGlobals(t)
	updateHTTPClient = &http.Client{Transport: updateRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadGateway,
			Status:     "502 Bad Gateway",
			Body:       io.NopCloser(strings.NewReader("failure")),
		}, nil
	})}
	_, _, err := downloadUpdateInstaller(context.Background())
	if err == nil || !strings.Contains(err.Error(), "502 Bad Gateway") {
		t.Fatalf("error = %v, want HTTP status", err)
	}
}

func TestDownloadUpdateInstallerRejectsOversizedResponse(t *testing.T) {
	preserveUpdateGlobals(t)
	updateHTTPClient = &http.Client{Transport: updateRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", updateInstallerMaxBytes+1))),
		}, nil
	})}
	_, _, err := downloadUpdateInstaller(context.Background())
	if err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("error = %v, want size-limit failure", err)
	}
}

func TestUpdateCompleteFallsBackToPostUpdateResolvedExecutable(t *testing.T) {
	preserveUpdateGlobals(t)
	Version = "1.2.3"
	updateExecutable = func() (string, error) { return "/opt/homebrew/bin/al", nil }
	resolvedPrefix := "/opt/homebrew/Cellar/agent-layer/1.2.3"
	updateEvalSymlinks = func(path string) (string, error) {
		if path == "/opt/homebrew/bin/al" || path == "/opt/homebrew/opt/agent-layer/bin/al" {
			return resolvedPrefix + "/bin/al", nil
		}
		if path == "/opt/homebrew/opt/agent-layer" {
			return resolvedPrefix, nil
		}
		return path, nil
	}
	updateLookPath = func(string) (string, error) { return "/opt/homebrew/bin/brew", nil }
	updateCommandOutput = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "/opt/homebrew/bin/brew" && strings.Join(args, " ") == "--prefix conn-castle/tap/agent-layer" {
			return []byte("/opt/homebrew/opt/agent-layer\n"), nil
		}
		t.Fatalf("unexpected detection command: %s %v", name, args)
		return nil, nil
	}
	updateRunCommand = func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
		resolvedPrefix = "/opt/homebrew/Cellar/agent-layer/4.5.6"
		return nil
	}
	var queried []string
	updateInstalledVersion = func(_ context.Context, executable string) (string, error) {
		queried = append(queried, executable)
		if executable == "/opt/homebrew/opt/agent-layer/bin/al" {
			return "", errors.New("gone")
		}
		if executable == "/opt/homebrew/Cellar/agent-layer/4.5.6/bin/al" {
			return "4.5.6", nil
		}
		t.Fatalf("unexpected executable %s", executable)
		return "", errors.New("unexpected executable")
	}

	command := newUpdateCmd()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	if err := command.Execute(); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	if strings.Join(queried, ",") != "/opt/homebrew/opt/agent-layer/bin/al,/opt/homebrew/Cellar/agent-layer/4.5.6/bin/al" {
		t.Fatalf("queried = %v, want original then post-update resolved executable", queried)
	}
	if !strings.Contains(stdout.String(), "Agent Layer CLI update complete: v1.2.3 -> v4.5.6.") {
		t.Fatalf("expected resolved after version, got %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr: %q", stderr.String())
	}
}

func TestUpdateReportsUpgradedLinuxbrewVersionWhenExecutableIsResolvedKeg(t *testing.T) {
	preserveUpdateGlobals(t)
	Version = "1.2.3"
	// On Linux, os.Executable returns the resolved keg path, not the bin/al symlink.
	oldKegExecutable := "/home/linuxbrew/.linuxbrew/Cellar/agent-layer/1.2.3/bin/al"
	updateExecutable = func() (string, error) { return oldKegExecutable, nil }
	activeKeg := "/home/linuxbrew/.linuxbrew/Cellar/agent-layer/1.2.3"
	updateEvalSymlinks = func(path string) (string, error) {
		if path == "/home/linuxbrew/.linuxbrew/opt/agent-layer" {
			return activeKeg, nil
		}
		return path, nil
	}
	updateLookPath = func(string) (string, error) {
		t.Fatal("PATH brew should not be used for a Cellar-owned executable")
		return "", nil
	}
	updateCommandOutput = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "/home/linuxbrew/.linuxbrew/bin/brew" || strings.Join(args, " ") != "--prefix conn-castle/tap/agent-layer" {
			t.Fatalf("unexpected detection command: %s %v", name, args)
		}
		return []byte("/home/linuxbrew/.linuxbrew/opt/agent-layer\n"), nil
	}
	updateRunCommand = func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
		activeKeg = "/home/linuxbrew/.linuxbrew/Cellar/agent-layer/4.5.6"
		return nil
	}
	updateInstalledVersion = func(_ context.Context, executable string) (string, error) {
		switch executable {
		case oldKegExecutable:
			// Homebrew without cleanup leaves the old keg in place.
			return "1.2.3", nil
		case "/home/linuxbrew/.linuxbrew/opt/agent-layer/bin/al":
			return "4.5.6", nil
		default:
			t.Fatalf("unexpected executable %s", executable)
			return "", errors.New("unexpected executable")
		}
	}

	command := newUpdateCmd()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	if err := command.Execute(); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "Agent Layer CLI update complete: v1.2.3 -> v4.5.6.") {
		t.Fatalf("expected upgraded after version, got %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr: %q", stderr.String())
	}
}

func TestUpdateCompleteWarnsWhenInstalledVersionUnavailable(t *testing.T) {
	preserveUpdateGlobals(t)
	Version = "1.2.3"
	updateExecutable = func() (string, error) { return "/opt/homebrew/bin/al", nil }
	updateEvalSymlinks = func(path string) (string, error) {
		if path == "/opt/homebrew/bin/al" {
			return "/opt/homebrew/Cellar/agent-layer/1.2.3/bin/al", nil
		}
		if path == "/opt/homebrew/opt/agent-layer" {
			return "/opt/homebrew/Cellar/agent-layer/1.2.3", nil
		}
		return path, nil
	}
	updateLookPath = func(string) (string, error) { return "/opt/homebrew/bin/brew", nil }
	updateCommandOutput = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "/opt/homebrew/bin/brew" && strings.Join(args, " ") == "--prefix conn-castle/tap/agent-layer" {
			return []byte("/opt/homebrew/opt/agent-layer\n"), nil
		}
		t.Fatalf("unexpected detection command: %s %v", name, args)
		return nil, nil
	}
	updateRunCommand = func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
		return nil
	}
	updateInstalledVersion = func(context.Context, string) (string, error) {
		return "", errors.New("binary missing")
	}

	command := newUpdateCmd()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	if err := command.Execute(); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "Agent Layer CLI update complete: v1.2.3 -> unknown.") {
		t.Fatalf("expected unknown after version, got %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "could not determine installed CLI version: binary missing") {
		t.Fatalf("expected version warning, got %q", stderr.String())
	}
}

func TestUpdateReportsInstalledVersionInsidePinnedRepository(t *testing.T) {
	preserveUpdateGlobals(t)
	Version = "0.22.0"
	t.Setenv(versiondispatch.EnvDevelopmentBypassVersionDispatch, "")
	t.Setenv(versiondispatch.EnvNoNetwork, "1")
	t.Setenv(versiondispatch.EnvDevelopmentSourceRoot, t.TempDir())

	installRoot := t.TempDir()
	binDir := filepath.Join(installRoot, "bin")
	if err := os.MkdirAll(binDir, 0o750); err != nil {
		t.Fatalf("create install bin directory: %v", err)
	}
	executable := filepath.Join(binDir, "al")
	build := exec.Command("go", "build", "-ldflags=-X main.Version=0.22.0", "-o", executable, ".") //nolint:gosec // Test builds this package into a temporary installation.
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build installed CLI: %v\n%s", err, output)
	}
	updateExecutable = func() (string, error) { return executable, nil }
	updateLookPath = func(string) (string, error) { return "", errors.New("brew not found") }
	updateHTTPClient = &http.Client{Transport: updateRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("#!/usr/bin/env bash\n")),
		}, nil
	})}
	updateRunCommand = func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
		return nil
	}

	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".agent-layer"), 0o750); err != nil {
		t.Fatalf("create pinned repository: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent-layer", "al.version"), []byte("0.21.1\n"), 0o600); err != nil {
		t.Fatalf("write repository pin: %v", err)
	}
	testutil.WithWorkingDir(t, repo, func() {
		command := newUpdateCmd()
		var stdout, stderr bytes.Buffer
		command.SetOut(&stdout)
		command.SetErr(&stderr)
		if err := command.Execute(); err != nil {
			t.Fatalf("update failed: %v", err)
		}
		if !strings.Contains(stdout.String(), "Agent Layer CLI update complete: v0.22.0 -> v0.22.0.") {
			t.Fatalf("completion used repository pin instead of installed CLI: %q", stdout.String())
		}
		if !strings.Contains(stdout.String(), "Repository pins are unchanged") {
			t.Fatalf("missing pin guidance: %q", stdout.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected version probe diagnostic: %q", stderr.String())
		}
	})
}

func TestReadInstalledCLIVersionRejectsNonVersionOutput(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "al")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\nprintf 'Agent Layer version source: 0.21.1 (pin)\\n'\n"), 0o700); err != nil { // #nosec G306 -- test-owned executable fixture.
		t.Fatalf("write test executable: %v", err)
	}
	_, err := readInstalledCLIVersion(context.Background(), executable)
	if err == nil || !strings.Contains(err.Error(), "invalid version") {
		t.Fatalf("error = %v, want invalid-version diagnostic", err)
	}
}

func TestReadInstalledCLIVersionPreservesFailedProbeStdoutAndStderr(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "al")
	script := "#!/bin/sh\nprintf 'probe stdout from failed version\\n'\nprintf 'probe stderr from failed version\\n' >&2\nexit 2\n"
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil { // #nosec G306 -- test-owned executable fixture.
		t.Fatalf("write test executable: %v", err)
	}
	_, err := readInstalledCLIVersion(context.Background(), executable)
	if err == nil {
		t.Fatal("expected failed version probe")
	}
	message := err.Error()
	if !strings.Contains(message, "probe stdout from failed version") || !strings.Contains(message, "probe stderr from failed version") {
		t.Fatalf("error = %v, want stdout and stderr from the failed probe", err)
	}
}

func TestUpdateCommandCancellationStopsDownloadChild(t *testing.T) {
	bin := t.TempDir()
	if err := os.Symlink("/bin/bash", filepath.Join(bin, "bash")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin) // No ps or other external observation command.
	output, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = output.Close() }()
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
			var destination io.Writer = output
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
					if info, err := os.Stat(pidFile); err == nil && info.Size() > 0 {
						if mode == "exited" {
							data, _ := os.ReadFile(pidFile) // #nosec G304 -- owned fixture identity.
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
						// Exercise terminal signals with the existing live/exited fixtures.
						switch mode {
						case "grace":
							// An inherited ignored hangup (nohup) deliberately stays
							// ignored, so grace then uses the always-handled quit.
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
			cancelErr := updateRunCommand(ctx, nil, destination, destination, "bash", "-c", script, "fixture", pidFile, cleaned)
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
			if len(fields) != 2 {
				t.Fatalf("invalid process identities: %q", data)
			}
			pid, err := strconv.Atoi(fields[0])
			if err != nil || pid <= 0 {
				t.Fatalf("invalid child identity: %q", data)
			}
			state, psErr := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
			var exit *exec.ExitError
			if (psErr == nil && !strings.HasPrefix(strings.TrimSpace(string(state)), "Z")) || (psErr != nil && (!errors.As(psErr, &exit) || exit.ExitCode() != 1)) {
				t.Fatalf("download child survived: pid=%d state=%q err=%v", pid, state, psErr)
			}
			if !errors.Is(cancelErr, context.Canceled) || time.Since(start) > 5*time.Second {
				t.Fatalf("cancellation = %v after %v", cancelErr, time.Since(start))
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

func TestUpdateCommandStartAndOutput(t *testing.T) {
	if runtime.GOOS == "linux" {
		release, err := updateOwnProcesses()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := release(); err != nil {
				t.Error(err)
			}
		}()
		readStat := updateReadProcessStat
		defer func() { updateReadProcessStat = readStat }()
		gate := filepath.Join(t.TempDir(), "fork")
		childFile, childGate := filepath.Join(filepath.Dir(gate), "child"), gate+"-child"
		forker := exec.Command("/bin/bash", "-c", `while [[ ! -e "$1" ]]; do :; done; ( echo "$BASHPID" > "$2"; while [[ ! -e "$3" ]]; do :; done; /bin/sleep 30 & exit 0 ) & exit 0`, "fixture", gate, childFile, childGate)
		forker.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := forker.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = updateSignalGroup(forker.Process.Pid, syscall.SIGKILL); _ = forker.Wait() }()
		leaderPath := filepath.Join("/proc", strconv.Itoa(forker.Process.Pid), "stat")
		released := false
		updateReadProcessStat = func(path string) ([]byte, error) {
			gatePath := ""
			if path == leaderPath && !released {
				released = true // ReadDir has finished; its list cannot contain the child.
				gatePath = gate
			} else if child, err := os.ReadFile(childFile); err == nil && path == filepath.Join("/proc", strings.TrimSpace(string(child)), "stat") { // #nosec G304 -- childFile is inside the test-owned TempDir.
				gatePath = childGate // Fork the grandchild after the confirmation listing.
			}
			if gatePath == "" {
				return readStat(path)
			}
			if err := os.WriteFile(gatePath, nil, 0o600); err != nil {
				return nil, err
			}
			for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
				data, err := readStat(path)
				if err != nil {
					return nil, err
				}
				if strings.HasPrefix(string(data)[strings.LastIndexByte(string(data), ')')+1:], " Z ") {
					if _, err := os.Stat(childFile); err == nil {
						return data, nil // Adopted children are retained; never reap during proof.
					}
				}
				time.Sleep(time.Millisecond)
			}
			return nil, context.DeadlineExceeded
		}
		if stopped, err := updateCommandStopped(forker.Process.Pid); err != nil || stopped {
			t.Fatalf("new orphan forked during confirmation: stopped=%v err=%v", stopped, err)
		}
		ownedPath := filepath.Join("/proc", strconv.Itoa(os.Getpid()), "stat")
		updateReadProcessStat = func(path string) ([]byte, error) {
			if path == ownedPath {
				return nil, os.ErrPermission
			}
			return readStat(path)
		}
		if _, err := updateCommandStopped(os.Getpid()); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("unreadable owned leader: %v", err)
		}
		// This same unreadable PID is unrelated to the installers below.
	}
	var output bytes.Buffer
	// A resolved executable (Homebrew's path) must retain the caller's group.
	script := `test "$(/bin/ps -o pgid= -p $$)" -eq "$1" || exit 8; /bin/cat; echo error >&2; exit 7`
	err := updateRunCommand(context.Background(), strings.NewReader("streamed"), &output, &output, "/bin/bash", "-c", script, "fixture", strconv.Itoa(syscall.Getpgrp()))
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 || !strings.Contains(output.String(), "streamed") || !strings.Contains(output.String(), "error") {
		t.Fatalf("output=%q err=%v", output.String(), err)
	}
	if err := updateRunCommand(context.Background(), nil, nil, nil, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing executable succeeded")
	}
	bin := t.TempDir()
	if err := os.Symlink("/bin/bash", filepath.Join(bin, "bash")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	output.Reset()
	err = updateRunCommand(context.Background(), strings.NewReader("installer"), &output, &output, "bash", "-c", `/bin/cat; echo error >&2; exit 7`)
	if !errors.As(err, &exit) || exit.ExitCode() != 7 || !strings.Contains(output.String(), "installer") || !strings.Contains(output.String(), "error") {
		t.Fatalf("installer output=%q err=%v", output.String(), err)
	}
	if err := updateRunCommand(context.Background(), nil, nil, nil, "bash", "-c", "exit 0"); err != nil {
		t.Fatalf("installer success without ps: %v", err)
	}
	reader, writer := io.Pipe()
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	drained := make(chan string, 1)
	go func() {
		time.Sleep(2200 * time.Millisecond) // Beyond both former normal-output deadlines.
		data := make([]byte, len("installed"))
		_, _ = io.ReadFull(reader, data)
		drained <- string(data)
	}()
	if err := updateRunCommand(context.Background(), nil, writer, nil, "bash", "-c", "printf installed"); err != nil {
		t.Fatalf("slow successful output: %v", err)
	}
	if data := <-drained; data != "installed" {
		t.Fatalf("slow output = %q", data)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := updateRunCommand(ctx, nil, writer, nil, "bash", "-c", "printf blocked"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("cancel normal output drain: %v after %v", err, time.Since(start))
	}
}
