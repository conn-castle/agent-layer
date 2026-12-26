package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/update"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

type updateRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn updateRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestUpdateCmdRejectsDevBuildAndDispatchedInvocation(t *testing.T) {
	originalVersion := Version
	t.Cleanup(func() { Version = originalVersion })

	Version = "dev"
	if err := newUpdateCmd().Execute(); err == nil || !strings.Contains(err.Error(), "development builds") {
		t.Fatalf("error = %v, want development-build guidance", err)
	}

	extraArgsCmd := newUpdateCmd()
	extraArgsCmd.SetArgs([]string{"extra"})
	if err := extraArgsCmd.Execute(); err == nil {
		t.Fatal("expected extra argument rejection")
	}

	Version = "1.2.3"
	t.Setenv(versiondispatch.EnvShimActive, "1")
	cmd := newUpdateCmdWithUpdater(update.SelfUpdater{
		Executable:   func() (string, error) { return "/tmp/cache/versions/1.2.3/linux-amd64/al-linux-amd64", nil },
		EvalSymlinks: func(path string) (string, error) { return path, nil },
		LookPath:     func(string) (string, error) { return "", errors.New("brew not found") },
	})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "older global CLI") || !strings.Contains(err.Error(), "brew upgrade") {
		t.Fatalf("error = %v, want manual-update guidance", err)
	}
}

func TestUpdateReportsInstalledVersionInsidePinnedRepository(t *testing.T) {
	originalVersion := Version
	t.Cleanup(func() { Version = originalVersion })
	Version = "0.22.0"
	t.Setenv(versiondispatch.EnvShimActive, "")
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

	updater := update.SelfUpdater{
		Executable: func() (string, error) { return executable, nil },
		LookPath:   func(string) (string, error) { return "", errors.New("brew not found") },
		HTTPClient: &http.Client{Transport: updateRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("#!/usr/bin/env bash\n")),
			}, nil
		})},
		RunCommand: func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) error {
			return nil
		},
	}

	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".agent-layer"), 0o750); err != nil {
		t.Fatalf("create pinned repository: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent-layer", "al.version"), []byte("0.21.1\n"), 0o600); err != nil {
		t.Fatalf("write repository pin: %v", err)
	}
	testutil.WithWorkingDir(t, repo, func() {
		command := newUpdateCmdWithUpdater(updater)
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
