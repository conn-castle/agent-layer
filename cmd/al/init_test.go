package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/update"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

type slowReader struct {
	r io.Reader
}

func (sr *slowReader) Read(p []byte) (int, error) {
	if len(p) > 1 {
		p = p[:1]
	}
	return sr.r.Read(p)
}

func TestInitCmd(t *testing.T) {
	// Capture original globals and restore them after the test.
	// Using a single defer avoids LIFO ordering issues with multiple defers.

	deps := defaultCLIDeps()
	deps.checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		return update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil
	}

	tests := []struct {
		name                   string
		args                   []string
		isTerminal             bool
		mockInstallErr         error
		mockWizardErr          error
		userInput              string // for stdin
		wantErr                bool
		wantInstall            bool
		wantWizard             bool
		precreateAgentLayerDir bool
		checkErr               func(error) bool
	}{
		{
			name:        "Happy path non-interactive",
			args:        []string{},
			isTerminal:  false,
			wantInstall: true,
			wantWizard:  false,
		},
		{
			name:        "Happy path interactive no wizard",
			args:        []string{},
			isTerminal:  true,
			userInput:   "n\n", // Don't run wizard
			wantInstall: true,
			wantWizard:  false,
		},
		{
			name:        "Happy path interactive yes wizard",
			args:        []string{},
			isTerminal:  true,
			userInput:   "y\n", // Run wizard
			wantInstall: true,
			wantWizard:  true,
		},
		{
			name:           "Install fails",
			args:           []string{},
			isTerminal:     false,
			mockInstallErr: fmt.Errorf("install failed"),
			wantErr:        true,
			wantInstall:    true,
		},
		{
			name:                   "Already initialized errors",
			args:                   []string{},
			isTerminal:             false,
			precreateAgentLayerDir: true,
			wantErr:                true,
			wantInstall:            false,
			checkErr: func(err error) bool {
				return err != nil && strings.Contains(err.Error(), "already initialized")
			},
		},
		{
			name:        "No Wizard Flag",
			args:        []string{"--no-wizard"},
			isTerminal:  true, // even if terminal, should skip
			wantInstall: true,
			wantWizard:  false,
		},
		{
			name:    "Resolve Pin Version Error",
			args:    []string{"--version", "invalid"},
			wantErr: true,
			checkErr: func(err error) bool {
				return err != nil && strings.Contains(err.Error(), "must be in the form")
			},
		},
		{
			name:    "Resolve Root Error",
			args:    []string{},
			wantErr: true,
			checkErr: func(err error) bool {
				return err != nil && err.Error() == "getwd failed"
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup temp dir as root
			tmpDir := t.TempDir()
			if resolved, err := filepath.EvalSymlinks(tmpDir); err == nil {
				tmpDir = resolved
			}
			// Create .git to make it a valid root
			if err := os.Mkdir(filepath.Join(tmpDir, ".git"), 0700); err != nil {
				t.Fatal(err)
			}
			if tt.precreateAgentLayerDir {
				if err := os.MkdirAll(filepath.Join(tmpDir, ".agent-layer"), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			// Mock getwd
			deps.getwd = func() (string, error) {
				return tmpDir, nil
			}

			// Custom mock for root error
			if tt.name == "Resolve Root Error" {
				deps.getwd = func() (string, error) {
					return "", fmt.Errorf("getwd failed")
				}
			}

			// Mock isTerminal
			deps.isTerminal = func() bool {
				return tt.isTerminal
			}

			// Mock installRun
			installCalled := false
			deps.installRun = func(root string, opts install.Options) error {
				installCalled = true
				if root != tmpDir {
					t.Errorf("installRun root = %v, want %v", root, tmpDir)
				}
				if opts.Overwrite {
					t.Errorf("installRun opts.Overwrite = true, want false")
				}
				if opts.Prompter != nil {
					t.Errorf("installRun opts.Prompter = %T, want nil", opts.Prompter)
				}

				return tt.mockInstallErr
			}

			// Mock post-init wizard
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wizardCalled := false
			deps.runWizardAfterInit = func(gotCtx context.Context, root string, pinVersion string) error {
				if gotCtx != ctx {
					t.Fatal("post-init wizard did not receive the command context")
				}
				wizardCalled = true
				return tt.mockWizardErr
			}

			cmd := newInitCmd(deps)
			cmd.SetContext(ctx)
			cmd.SetArgs(tt.args)

			// Setup stdin/stdout
			var stdin bytes.Buffer
			if tt.userInput != "" {
				stdin.WriteString(tt.userInput)
			}
			cmd.SetIn(&slowReader{r: &stdin})
			var stdout bytes.Buffer
			cmd.SetOut(&stdout)
			var stderr bytes.Buffer
			cmd.SetErr(&stderr)

			err := cmd.Execute()
			if (err != nil) != tt.wantErr {
				t.Errorf("Execute() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.checkErr != nil && err != nil {
				if !tt.checkErr(err) {
					t.Errorf("Execute() error = %v, failed checkErr", err)
				}
			}

			// If we expect resolve/init-gating error, installRun should not run.
			if tt.name == "Resolve Root Error" || tt.name == "Resolve Pin Version Error" || tt.name == "Already initialized errors" {
				if installCalled {
					t.Error("installRun called unexpectedly")
				}
			} else {
				if installCalled != tt.wantInstall {
					t.Errorf("installCalled = %v, want %v", installCalled, tt.wantInstall)
				}
			}

			if wizardCalled != tt.wantWizard {
				t.Errorf("wizardCalled = %v, want %v", wizardCalled, tt.wantWizard)
			}
		})
	}
}

func TestResolvePinVersion(t *testing.T) {
	tests := []struct {
		name         string
		flagValue    string
		buildVersion string
		want         string
		wantErr      bool
	}{
		{
			name:         "Explicit valid version",
			flagValue:    "v1.2.3",
			buildVersion: "dev",
			want:         "1.2.3",
			wantErr:      false,
		},
		{
			name:         "Explicit valid version no v",
			flagValue:    "1.2.3",
			buildVersion: "dev",
			want:         "1.2.3",
			wantErr:      false,
		},
		{
			name:         "Explicit invalid version",
			flagValue:    "invalid",
			buildVersion: "dev",
			want:         "",
			wantErr:      true,
		},
		{
			name:         "No flag, dev build",
			flagValue:    "",
			buildVersion: "dev",
			want:         "",
			wantErr:      false,
		},
		{
			name:         "No flag, explicit build version",
			flagValue:    "",
			buildVersion: "v2.0.0",
			want:         "2.0.0",
			wantErr:      false,
		},
		{
			name:         "No flag, invalid build version",
			flagValue:    "",
			buildVersion: "invalid-build",
			want:         "",
			wantErr:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolvePinVersion(tt.flagValue, tt.buildVersion)
			if (err != nil) != tt.wantErr {
				t.Errorf("resolvePinVersion() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("resolvePinVersion() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestResolvePinVersionForInit(t *testing.T) {
	deps := defaultCLIDeps()
	deps.version = "1.0.0"
	deps.checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		return update.CheckResult{Latest: "3.4.5"}, nil
	}
	got, err := resolvePinVersionForInit(context.Background(), deps, "latest")
	if err != nil {
		t.Fatalf("resolvePinVersionForInit(latest) error: %v", err)
	}
	if got != "3.4.5" {
		t.Fatalf("resolvePinVersionForInit(latest) = %q, want 3.4.5", got)
	}

	deps.checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		return update.CheckResult{}, errors.New("network failed")
	}
	_, err = resolvePinVersionForInit(context.Background(), deps, "LATEST")
	if err == nil {
		t.Fatal("expected error resolving latest pin")
	}
	if !strings.Contains(err.Error(), "resolve latest version") {
		t.Fatalf("expected latest-resolution error, got %v", err)
	}

	got, err = resolvePinVersionForInit(context.Background(), deps, "v2.0.1")
	if err != nil {
		t.Fatalf("resolvePinVersionForInit(explicit) error: %v", err)
	}
	if got != "2.0.1" {
		t.Fatalf("resolvePinVersionForInit(explicit) = %q, want 2.0.1", got)
	}
}

func TestValidatePinnedReleaseVersion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tag/v1.2.3":
			w.WriteHeader(http.StatusOK)
		case "/tag/v9.9.9":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(server.Close)

	if err := validatePinnedReleaseVersion(context.Background(), server.Client(), server.URL, "1.2.3"); err != nil {
		t.Fatalf("validatePinnedReleaseVersion success error: %v", err)
	}

	err := validatePinnedReleaseVersion(context.Background(), server.Client(), server.URL, "9.9.9")
	if err == nil {
		t.Fatal("expected not-found error for missing release")
	}
	if !strings.Contains(err.Error(), "requested release v9.9.9 not found") {
		t.Fatalf("expected not-found message, got %v", err)
	}
}

func TestInitCmd_VersionLatestPinsResolvedRelease(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmpDir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tag/v2.1.0" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return tmpDir, nil }
	deps.isTerminal = func() bool { return false }
	deps.checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		return update.CheckResult{Latest: "2.1.0"}, nil
	}
	deps.validatePinnedRelease = func(ctx context.Context, pin string) error {
		return validatePinnedReleaseVersion(ctx, server.Client(), server.URL, pin)
	}

	var pinned string
	deps.installRun = func(root string, opts install.Options) error {
		pinned = opts.PinVersion
		return nil
	}

	cmd := newInitCmd(deps)
	cmd.SetArgs([]string{"--version", "latest"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("init --version latest failed: %v", err)
	}
	if pinned != "2.1.0" {
		t.Fatalf("expected pinned version 2.1.0, got %q", pinned)
	}
}

func TestInitCmd_VersionValidationFailureBlocksInstall(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmpDir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return tmpDir, nil }
	deps.isTerminal = func() bool { return false }
	deps.validatePinnedRelease = func(ctx context.Context, pin string) error {
		return validatePinnedReleaseVersion(ctx, server.Client(), server.URL, pin)
	}

	installCalled := false
	deps.installRun = func(string, install.Options) error {
		installCalled = true
		return nil
	}

	cmd := newInitCmd(deps)
	cmd.SetArgs([]string{"--version", "9.9.9"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected init to fail when requested release does not exist")
	}
	if !strings.Contains(err.Error(), "requested release v9.9.9 not found") {
		t.Fatalf("unexpected error: %v", err)
	}
	if installCalled {
		t.Fatal("install should not run when release validation fails")
	}
}

// initReleaseTargetDeps runs init in a fresh repository as release CLI v0.23.1,
// recording the pin passed to install or failing when install is not expected.
func initReleaseTargetDeps(t *testing.T, expectInstall bool) (cliDeps, *string) {
	t.Helper()

	tmpDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmpDir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return tmpDir, nil }
	deps.isTerminal = func() bool { return false }
	deps.version = "v0.23.1"

	var pinned string
	deps.validatePinnedRelease = func(context.Context, string) error {
		if !expectInstall {
			t.Fatal("rejected target reached remote release validation")
		}
		return nil
	}
	deps.installRun = func(_ string, opts install.Options) error {
		if !expectInstall {
			t.Fatal("rejected target reached install")
		}
		pinned = opts.PinVersion
		return nil
	}
	return deps, &pinned
}

func TestInitCmdRejectsTargetOlderThanInvokingCLI(t *testing.T) {
	deps, _ := initReleaseTargetDeps(t, false)

	cmd := newInitCmd(deps)
	cmd.SetArgs([]string{"--no-wizard", "--version", "0.16.0"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "CLI v0.23.1 cannot initialize a repository pinned to older v0.16.0") ||
		!strings.Contains(err.Error(), "with the v0.16.0 CLI") {
		t.Fatalf("older target error = %v", err)
	}
}

func TestInitCmdRejectsLatestNewerThanInvokingCLI(t *testing.T) {
	deps, _ := initReleaseTargetDeps(t, false)
	deps.checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		return update.CheckResult{Latest: "0.24.0"}, nil
	}

	cmd := newInitCmd(deps)
	cmd.SetArgs([]string{"--no-wizard", "--version", "latest"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "CLI v0.23.1 cannot initialize a repository pinned to v0.24.0") ||
		!strings.Contains(err.Error(), "al update") {
		t.Fatalf("newer target error = %v", err)
	}
}

func TestInitCmdAcceptsInvokingCLIVersion(t *testing.T) {
	deps, pinned := initReleaseTargetDeps(t, true)

	cmd := newInitCmd(deps)
	cmd.SetArgs([]string{"--no-wizard", "--version", "v0.23.1"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("init --version matching the CLI failed: %v", err)
	}
	if *pinned != "0.23.1" {
		t.Fatalf("expected pinned version 0.23.1, got %q", *pinned)
	}
}

func TestInitCmd_UpdateWarning(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmpDir, ".git"), 0700); err != nil {
		t.Fatal(err)
	}

	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return tmpDir, nil }
	deps.isTerminal = func() bool { return false }
	deps.installRun = func(string, install.Options) error { return nil }
	deps.checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		return update.CheckResult{Current: "1.0.0", Latest: "2.0.0", Outdated: true}, nil
	}

	cmd := newInitCmd(deps)
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	output := stderr.String()
	if !strings.Contains(output, "Warning: agent-layer update available") {
		t.Fatalf("expected update warning, got %q", output)
	}
	if !strings.Contains(output, "al update") {
		t.Fatalf("expected global CLI update command, got %q", output)
	}
	if !strings.Contains(output, "al upgrade plan") {
		t.Fatalf("expected upgrade plan guidance, got %q", output)
	}
	if !strings.Contains(output, "al upgrade --yes --apply-managed-updates") {
		t.Fatalf("expected non-interactive apply safety note, got %q", output)
	}
}

func TestInitCmd_UpdateWarningRateLimitSuppressed(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmpDir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}

	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return tmpDir, nil }
	deps.isTerminal = func() bool { return false }
	installCalled := false
	deps.installRun = func(string, install.Options) error {
		installCalled = true
		return nil
	}
	deps.checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		return update.CheckResult{}, &update.RateLimitError{StatusCode: 403, Status: "403 Forbidden"}
	}

	cmd := newInitCmd(deps)
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	cmd.SetOut(&bytes.Buffer{})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if !installCalled {
		t.Fatal("expected install to run")
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected no update-warning output, got %q", stderr.String())
	}
}

func TestInitCmd_UpdateWarningDevBuild(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmpDir, ".git"), 0700); err != nil {
		t.Fatal(err)
	}

	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return tmpDir, nil }
	deps.isTerminal = func() bool { return false }
	deps.installRun = func(string, install.Options) error { return nil }
	deps.checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		return update.CheckResult{Current: "dev", Latest: "2.0.0", CurrentIsDev: true}, nil
	}

	cmd := newInitCmd(deps)
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	output := stderr.String()
	if !strings.Contains(output, "dev build") {
		t.Fatalf("expected dev build warning, got %q", output)
	}
}

func TestInitCmd_TerminalEOFDeclinesWizard(t *testing.T) {
	// On a terminal with EOF stdin, promptYesNo returns "no" (decline-on-EOF),
	// so init must complete WITHOUT invoking the wizard. The prior version of
	// this test was misnamed ("WizardPromptError") and asserted nothing about
	// the wizard; assert the decline outcome the path actually produces.

	tmpDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmpDir, ".git"), 0700); err != nil {
		t.Fatal(err)
	}

	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return tmpDir, nil }
	deps.isTerminal = func() bool { return true }
	deps.installRun = func(string, install.Options) error { return nil }
	deps.checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		return update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil
	}
	wizardCalled := false
	deps.runWizardAfterInit = func(context.Context, string, string) error {
		wizardCalled = true
		return nil
	}

	cmd := newInitCmd(deps)
	cmd.SetArgs([]string{})
	cmd.SetIn(strings.NewReader("")) // EOF -> decline-on-EOF
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if wizardCalled {
		t.Fatalf("expected wizard to be skipped on EOF decline")
	}
}

func TestInitCmd_CanceledWizardPromptNeedsNoInput(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmpDir, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return tmpDir, nil }
	deps.isTerminal = func() bool { return true }
	deps.installRun = func(string, install.Options) error { return nil }
	deps.checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		return update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil
	}
	deps.runWizardAfterInit = func(context.Context, string, string) error {
		t.Error("canceled init must not run the wizard")
		return nil
	}

	// The open pipe writer means only cancellation can end the prompt.
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	defer func() { _ = writer.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := newInitCmd(deps)
	cmd.SetArgs([]string{})
	cmd.SetContext(ctx)
	cmd.SetIn(input)
	prompted := make(chan struct{}, 1)
	cmd.SetOut(promptCancelWriter{prompt: messages.InitRunWizardPrompt, prompted: prompted})
	cmd.SetErr(io.Discard)

	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()
	select {
	case <-prompted:
		// Let the prompt block on stdin before interrupting it.
		time.Sleep(100 * time.Millisecond)
		cancel()
	case <-time.After(3 * time.Second):
		t.Fatal("init never reached the wizard prompt")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled init prompt error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled init wizard prompt kept waiting for stdin")
	}
}

func TestInitCmd_UpdateWarningSkipped(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		envKey     string
		envValue   string
		shouldCall bool
	}{
		{
			name:       "Skip when --version is set",
			args:       []string{"--version", "1.2.3"},
			shouldCall: false,
		},
		{
			name:       "Skip when AL_VERSION is set",
			envKey:     versiondispatch.EnvVersionOverride,
			envValue:   "1.2.3",
			shouldCall: false,
		},
		{
			name:       "Skip when AL_NO_NETWORK is set",
			envKey:     versiondispatch.EnvNoNetwork,
			envValue:   "1",
			shouldCall: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			if err := os.Mkdir(filepath.Join(tmpDir, ".git"), 0700); err != nil {
				t.Fatal(err)
			}
			deps := defaultCLIDeps()
			deps.getwd = func() (string, error) { return tmpDir, nil }
			deps.isTerminal = func() bool { return false }
			deps.installRun = func(string, install.Options) error { return nil }
			deps.validatePinnedRelease = func(context.Context, string) error { return nil }

			calls := 0
			deps.checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
				calls++
				return update.CheckResult{Current: "1.0.0", Latest: "2.0.0", Outdated: true}, nil
			}

			if tt.envKey != "" {
				t.Setenv(tt.envKey, tt.envValue)
			}

			cmd := newInitCmd(deps)
			cmd.SetArgs(tt.args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("init failed: %v", err)
			}

			if tt.shouldCall && calls == 0 {
				t.Fatal("expected update check to run")
			}
			if !tt.shouldCall && calls != 0 {
				t.Fatalf("expected update check to be skipped, got %d calls", calls)
			}
		})
	}
}

func TestInitCmd_StatAgentLayerErrorFailsFast(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmpDir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}

	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return tmpDir, nil }
	deps.isTerminal = func() bool { return false }

	installCalled := false
	deps.installRun = func(string, install.Options) error {
		installCalled = true
		return nil
	}

	deps.statAgentLayerPath = func(string) (os.FileInfo, error) {
		return nil, &os.PathError{Op: "stat", Path: ".agent-layer", Err: os.ErrPermission}
	}

	cmd := newInitCmd(deps)
	cmd.SetArgs([]string{"--no-wizard"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetIn(bytes.NewBufferString(""))

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "failed to stat") {
		t.Fatalf("expected stat error, got %v", err)
	}
	if installCalled {
		t.Fatal("expected installRun not to be called when stat fails")
	}
}

func TestInitCmd_HereInstallsInSubfolderOfExistingAgentLayer(t *testing.T) {
	parent := t.TempDir()
	if err := os.MkdirAll(filepath.Join(parent, ".agent-layer"), 0o700); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(parent, "child")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}

	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return sub, nil }
	deps.isTerminal = func() bool { return false }
	deps.checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		return update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil
	}

	var gotRoot string
	deps.installRun = func(root string, _ install.Options) error {
		gotRoot = root
		return nil
	}

	cmd := newInitCmd(deps)
	cmd.SetArgs([]string{"--no-wizard", "--here"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("init --here failed: %v", err)
	}
	wantAbs, err := filepath.Abs(sub)
	if err != nil {
		t.Fatal(err)
	}
	if gotRoot != wantAbs {
		t.Fatalf("installRun root = %q, want %q (--here should target cwd, not ancestor)", gotRoot, wantAbs)
	}
}

func TestInitCmd_AncestorAgentLayerErrorHintsHere(t *testing.T) {
	parent := t.TempDir()
	if err := os.MkdirAll(filepath.Join(parent, ".agent-layer"), 0o700); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(parent, "child")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}

	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return sub, nil }
	deps.isTerminal = func() bool { return false }
	deps.checkForUpdate = func(context.Context, string) (update.CheckResult, error) {
		return update.CheckResult{Current: "1.0.0", Latest: "1.0.0"}, nil
	}
	deps.installRun = func(string, install.Options) error {
		t.Fatal("installRun should not be called when ancestor already initialized")
		return nil
	}

	cmd := newInitCmd(deps)
	cmd.SetArgs([]string{"--no-wizard"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error when ancestor is already initialized")
	}
	msg := err.Error()
	if !strings.Contains(msg, "ancestor directory") {
		t.Fatalf("error should mention ancestor directory, got %q", msg)
	}
	if !strings.Contains(msg, "al init --here") {
		t.Fatalf("error should hint at --here, got %q", msg)
	}
}

func TestInitCmd_AgentLayerIsFileErrors(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmpDir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, ".agent-layer"), []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}

	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return tmpDir, nil }
	deps.isTerminal = func() bool { return false }
	deps.installRun = func(string, install.Options) error {
		t.Fatal("installRun should not be called when .agent-layer is not a directory")
		return nil
	}

	cmd := newInitCmd(deps)
	cmd.SetArgs([]string{"--no-wizard"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetIn(bytes.NewBufferString(""))

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "exists but is not a directory") {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(err.Error(), "move or remove") {
		t.Fatalf("expected remediation guidance, got %v", err)
	}
}

func TestInitCmd_UserConfigFlag(t *testing.T) {
	xdgRoot := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgRoot)

	// Runs outside any initialized repository or git checkout.
	nonRepo := t.TempDir()
	deps := defaultCLIDeps()
	deps.getwd = func() (string, error) { return nonRepo, nil }

	for _, badArgs := range [][]string{{"--user-config", "--here"}, {"--user-config", "--version", "1.0.0"}} {
		cmd := newInitCmd(deps)
		cmd.SetArgs(badArgs)
		if err := cmd.Execute(); err == nil {
			t.Fatalf("expected error for %v", badArgs)
		}
	}

	var out bytes.Buffer
	cmd := newInitCmd(deps)
	cmd.SetArgs([]string{"--user-config"})
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("init --user-config failed: %v", err)
	}
	wantDir := filepath.Join(xdgRoot, "agent-layer")
	if !strings.Contains(out.String(), wantDir) {
		t.Fatalf("output %q does not report %q", out.String(), wantDir)
	}
	for _, p := range []string{
		filepath.Join(wantDir, "config.toml"),
		filepath.Join(wantDir, "instructions"),
		filepath.Join(wantDir, "skills"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected initialized path %s: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(nonRepo, ".agent-layer")); !os.IsNotExist(err) {
		t.Fatalf("init --user-config must not touch cwd repo: %v", err)
	}

	// Second init --user-config fails loudly.
	cmd = newInitCmd(deps)
	cmd.SetArgs([]string{"--user-config"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "already initialized") {
		t.Fatalf("expected already-initialized error, got %v", err)
	}
}
