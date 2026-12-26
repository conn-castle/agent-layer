package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestCompletionInstallPathBash(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)

	path, note, err := completionInstallPath("bash")
	if err != nil {
		t.Fatalf("completionInstallPath error: %v", err)
	}
	expected := filepath.Join(xdg, "bash-completion", "completions", "al")
	if path != expected {
		t.Fatalf("expected %s, got %s", expected, path)
	}
	if !strings.Contains(note, "bash-completion") {
		t.Fatalf("expected bash note, got %q", note)
	}
}

func TestCompletionInstallPathFish(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)

	path, note, err := completionInstallPath("fish")
	if err != nil {
		t.Fatalf("completionInstallPath error: %v", err)
	}
	expected := filepath.Join(xdg, "fish", "completions", "al.fish")
	if path != expected {
		t.Fatalf("expected %s, got %s", expected, path)
	}
	if !strings.Contains(note, "fish") {
		t.Fatalf("expected fish note, got %q", note)
	}
}

func TestCompletionInstallPathZshUsesFpath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FPATH", dir)

	path, note, err := completionInstallPath("zsh")
	if err != nil {
		t.Fatalf("completionInstallPath error: %v", err)
	}
	expected := filepath.Join(dir, "_al")
	if path != expected {
		t.Fatalf("expected %s, got %s", expected, path)
	}
	if note != "" {
		t.Fatalf("expected no note, got %q", note)
	}
}

func TestCompletionInstallPathZshFallback(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv("FPATH", filepath.Join(xdg, "missing"))

	path, note, err := completionInstallPath("zsh")
	if err != nil {
		t.Fatalf("completionInstallPath error: %v", err)
	}
	expectedDir := filepath.Join(xdg, "zsh", "site-functions")
	expected := filepath.Join(expectedDir, "_al")
	if path != expected {
		t.Fatalf("expected %s, got %s", expected, path)
	}
	if !strings.Contains(note, "fpath=(") {
		t.Fatalf("expected fpath note, got %q", note)
	}
}

func TestNewCompletionCmd(t *testing.T) {
	cmd := newCompletionCmd()
	if cmd.Use != "completion [bash|zsh|fish]" {
		t.Errorf("unexpected usage: %s", cmd.Use)
	}

	// Test execution
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetArgs([]string{"bash"})

	// We need a root command for it to work
	root := &cobra.Command{Use: "al"}
	root.AddCommand(cmd)

	// Execute via root
	root.SetOut(buf)
	root.SetArgs([]string{"completion", "bash"})

	if err := root.Execute(); err != nil {
		t.Fatalf("execute failed: %v", err)
	}

	output := buf.String()
	if !strings.Contains(output, "bash completion") {
		t.Errorf("expected bash completion output, got %q", output)
	}
}

func TestNewCompletionCmd_Install(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)

	cmd := newCompletionCmd()
	buf := new(bytes.Buffer)

	root := &cobra.Command{Use: "al"}
	root.AddCommand(cmd)

	root.SetOut(buf)
	root.SetArgs([]string{"completion", "bash", "--install"})

	if err := root.Execute(); err != nil {
		t.Fatalf("execute failed: %v", err)
	}

	expected := filepath.Join(xdg, "bash-completion", "completions", "al")
	if !strings.Contains(buf.String(), "Installed bash completion to") {
		t.Errorf("expected installation message, got %q", buf.String())
	}
	if _, err := os.Stat(expected); err != nil {
		t.Errorf("expected completion file to be created at %s", expected)
	}
}

func TestNewCompletionCmd_UnknownShell(t *testing.T) {
	cmd := newCompletionCmd()
	buf := new(bytes.Buffer)

	root := &cobra.Command{Use: "al"}
	root.AddCommand(cmd)

	root.SetOut(buf)
	root.SetArgs([]string{"completion", "unknown"})

	err := root.Execute()
	if err == nil {
		t.Fatal("expected error for unknown shell")
	}
}
func TestGenerateCompletion(t *testing.T) {
	cmd := newCompletionCmd()

	tests := []struct {
		shell   string
		wantErr bool
	}{
		{"bash", false},
		{"zsh", false},
		{"fish", false},
		{"unknown", true},
	}

	for _, tt := range tests {
		t.Run(tt.shell, func(t *testing.T) {
			got, err := generateCompletion(cmd.Root(), tt.shell)
			if (err != nil) != tt.wantErr {
				t.Errorf("generateCompletion() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && got == "" {
				t.Error("generateCompletion() returned empty string")
			}
		})
	}
}

func TestXdgDataHomeFallback(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "")
	// We can't easily unset HOME/USERPROFILE in a cross-platform way safely for other tests,
	// but we can check if it returns a path containing ".local/share"
	got, err := xdgDataHome()
	if err != nil {
		t.Fatalf("xdgDataHome error: %v", err)
	}
	if !strings.Contains(got, ".local") { // Simple check
		t.Errorf("expected fallback path to contain .local, got %s", got)
	}
}

func TestXdgConfigHomeFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, xdg := range []string{"", "relative"} {
		t.Setenv("XDG_CONFIG_HOME", xdg)
		got, err := xdgConfigHome()
		if err != nil || got != filepath.Join(home, ".config") {
			t.Errorf("XDG_CONFIG_HOME=%q: got %q, %v", xdg, got, err)
		}
	}
}

func TestFirstWritableFpath(t *testing.T) {
	// Setup a mix of invalid and valid paths in FPATH
	tempDir := t.TempDir()
	validDir := filepath.Join(tempDir, "valid")
	if err := os.Mkdir(validDir, 0o700); err != nil {
		t.Fatal(err)
	}
	invalidDir := filepath.Join(tempDir, "invalid")
	// missing dir

	pathList := []string{invalidDir, validDir}
	t.Setenv("FPATH", strings.Join(pathList, string(filepath.ListSeparator)))

	got, ok := firstWritableFpath()
	if !ok {
		t.Fatal("expected to find a writable directory")
	}
	if got != validDir {
		t.Errorf("expected %s, got %s", validDir, got)
	}
}

// Test helper process for mocking exec.Command
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	// Print a fake fpath from FAKE_FPATH_OUTPUT env var (set by the test).
	if p := os.Getenv("FAKE_FPATH_OUTPUT"); p != "" {
		fmt.Println(p)
	}
	os.Exit(0)
}

func TestFirstWritableFpath_ExecFail(t *testing.T) {
	t.Setenv("FPATH", "")

	origLookPath := lookPath
	origExecCommand := execCommand
	defer func() {
		lookPath = origLookPath
		execCommand = origExecCommand
	}()

	// Case 1: LookPath fails
	lookPath = func(file string) (string, error) {
		return "", fmt.Errorf("not found")
	}
	_, ok := firstWritableFpath()
	if ok {
		t.Error("expected failure when LookPath fails")
	}

	// Case 2: Exec fails
	lookPath = func(file string) (string, error) {
		return "zsh", nil
	}
	execCommand = func(name string, arg ...string) *exec.Cmd {
		// Run a command that fails
		cmd := exec.Command("false")
		return cmd
	}
	_, ok = firstWritableFpath()
	if ok {
		t.Error("expected failure when exec fails")
	}
}

func TestFirstWritableFpath_ExecZshSkipsEmpty(t *testing.T) {
	t.Setenv("FPATH", "")

	origLookPath := lookPath
	origExecCommand := execCommand
	t.Cleanup(func() {
		lookPath = origLookPath
		execCommand = origExecCommand
	})

	lookPath = func(string) (string, error) {
		return "zsh", nil
	}

	tempDir := t.TempDir()
	output := fmt.Sprintf("\n\n%s\n", tempDir)
	execCommand = func(name string, arg ...string) *exec.Cmd {
		cs := []string{"-test.run=TestHelperProcess", "--", name}
		cs = append(cs, arg...)
		cmd := exec.Command(os.Args[0], cs...) //nolint:gosec // standard test re-exec pattern
		cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", fmt.Sprintf("FAKE_FPATH_OUTPUT=%s", output))
		return cmd
	}

	got, ok := firstWritableFpath()
	if !ok {
		t.Fatal("expected success via zsh exec")
	}
	if got != tempDir {
		t.Fatalf("got %s, want %s", got, tempDir)
	}
}
