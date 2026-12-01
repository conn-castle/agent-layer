package versiondispatch

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func runGitVD(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- fixed test helper.
	cmd.Env = append(gitenv.WithoutDiscovery(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
}

func setupLinkedWorktreeForVersionDispatch(t *testing.T, mainPin, wtPin string) (mainDir, wtDir string) {
	t.Helper()
	base := t.TempDir()
	mainDir = filepath.Join(base, "main")
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	runGitVD(t, mainDir, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(mainDir, "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitVD(t, mainDir, "add", "README.md")
	runGitVD(t, mainDir, "commit", "--quiet", "-m", "init")
	if mainPin != "" {
		if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "al.version"), []byte(mainPin+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	wtDir = filepath.Join(base, "wt")
	runGitVD(t, mainDir, "worktree", "add", "--quiet", "-b", "feat", wtDir)
	if wtPin != "" {
		if err := os.MkdirAll(filepath.Join(wtDir, ".agent-layer"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtDir, ".agent-layer", "al.version"), []byte(wtPin+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return mainDir, wtDir
}

func TestMaybeExec_LinkedWorktreePinGateAndHandoff(t *testing.T) {
	t.Run("old_pin_fails_closed_without_download_or_exec", func(t *testing.T) {
		mainDir, wtDir := setupLinkedWorktreeForVersionDispatch(t, "1.5.0", "1.6.0")
		cacheDir := t.TempDir()
		execCalled := false
		var stderr bytes.Buffer
		sys := &testSystem{
			RealSystem:       RealSystem{StderrWriter: &stderr},
			UserCacheDirFunc: func() (string, error) { return cacheDir, nil },
			GetenvFunc: func(key string) string {
				if key == EnvNoNetwork {
					return "1"
				}
				return ""
			},
			EnvironFunc: func() []string { return []string{EnvNoNetwork + "=1"} },
			ExecBinaryFunc: func(string, []string, []string) error {
				execCalled = true
				return errors.New("should not exec")
			},
		}
		err := maybeExec(context.Background(), sys, []string{"al", "sync"}, "1.6.0", wtDir)
		if err == nil {
			t.Fatal("expected error for linked worktree when main pin < 1.6.0")
		}
		if execCalled {
			t.Fatal("ExecBinary must not be called when main pin is below minimum linked-worktree version")
		}
		wantMain := testutil.PhysicalPath(t, mainDir)
		if !strings.Contains(err.Error(), "1.6.0") || !strings.Contains(err.Error(), "1.5.0") || !strings.Contains(err.Error(), wantMain) || !strings.Contains(err.Error(), "al upgrade") {
			t.Fatalf("unexpected old-pin error: %v", err)
		}
	})

	t.Run("reads_main_pin_ignores_worktree_pin_and_hands_off", func(t *testing.T) {
		_, wtDir := setupLinkedWorktreeForVersionDispatch(t, "1.6.0", "1.5.0")
		cacheDir := t.TempDir()
		cachedBin := filepath.Join(cacheDir, "agent-layer", "versions", "1.6.0", runtime.GOOS+"-"+runtime.GOARCH, assetName(runtime.GOOS, runtime.GOARCH))
		if err := os.MkdirAll(filepath.Dir(cachedBin), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cachedBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { // #nosec G306 -- test executable fixture.
			t.Fatal(err)
		}
		var execPath string
		var stderr bytes.Buffer
		sys := &testSystem{
			RealSystem:       RealSystem{StderrWriter: &stderr},
			UserCacheDirFunc: func() (string, error) { return cacheDir, nil },
			GetenvFunc: func(key string) string {
				if key == EnvNoNetwork {
					return "1"
				}
				return ""
			},
			EnvironFunc: func() []string { return []string{EnvNoNetwork + "=1"} },
			ExecBinaryFunc: func(path string, _ []string, _ []string) error {
				execPath = path
				return ErrDispatched
			},
		}
		err := maybeExec(context.Background(), sys, []string{"al", "sync"}, "1.7.0", wtDir)
		if !errors.Is(err, ErrDispatched) {
			t.Fatalf("expected ErrDispatched, got %v", err)
		}
		if execPath != cachedBin {
			t.Fatalf("execPath = %q, want %q", execPath, cachedBin)
		}
	})

	t.Run("malformed_linked_gitfile_fails_closed_before_handoff", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /nonexistent/.git/worktrees/broken\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		sys := &testSystem{
			RealSystem:  RealSystem{StderrWriter: &stderr},
			GetenvFunc:  func(string) string { return "" },
			EnvironFunc: func() []string { return nil },
			ExecBinaryFunc: func(string, []string, []string) error {
				t.Fatal("ExecBinary must not run on malformed gitfile")
				return nil
			},
		}
		if err := maybeExec(context.Background(), sys, []string{"al", "sync"}, "1.6.0", dir); err == nil {
			t.Fatal("expected fail-closed error for malformed linked-worktree gitfile")
		}
	})
}

func TestDevelopmentBuildInLinkedWorktree(t *testing.T) {
	mainDir, wtDir := setupLinkedWorktreeForVersionDispatch(t, "1.5.0", "")
	wantMain := testutil.PhysicalPath(t, mainDir)
	wantWT := testutil.PhysicalPath(t, wtDir)

	devBinDir := t.TempDir()
	devBin := filepath.Join(devBinDir, "al")
	if err := os.WriteFile(devBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { // #nosec G306 -- test executable fixture.
		t.Fatal(err)
	}
	wantDevBin := testutil.PhysicalPath(t, devBin)

	for _, sourceRoot := range []string{wtDir, mainDir} {
		label := "main_rooted"
		if sourceRoot == wtDir {
			label = "worktree_rooted"
		}
		t.Run(label, func(t *testing.T) {
			t.Setenv(EnvDevelopmentBypassVersionDispatch, "1")
			t.Setenv(EnvDevelopmentExecutable, devBin)
			t.Setenv(EnvDevelopmentSourceRoot, sourceRoot)

			if got := DevelopmentExecutableForRoots(wantMain, wantWT); got != wantDevBin {
				t.Fatalf("DevelopmentExecutableForRoots = %q, want %q", got, wantDevBin)
			}
			if err := ValidateDevelopmentExecutableForRoots(wantMain, wantWT); err != nil {
				t.Fatalf("ValidateDevelopmentExecutableForRoots error: %v", err)
			}
			ver, src, matches, err := ReleaseSelectionForRoots(wantMain, wantWT, "dev")
			if err != nil || !matches || src != SourceCurrent || ver != "dev" {
				t.Fatalf("ReleaseSelectionForRoots = (%q, %q, %t, %v), want dev match", ver, src, matches, err)
			}

			// MaybeExec bypasses version dispatch even when main's pin is 1.5.0.
			var stderr bytes.Buffer
			sys := &testSystem{
				RealSystem: RealSystem{StderrWriter: &stderr},
				ExecBinaryFunc: func(string, []string, []string) error {
					t.Fatal("dev build should bypass ExecBinary")
					return nil
				},
			}
			if err := maybeExec(context.Background(), sys, []string{"al", "sync"}, "dev", wtDir); err != nil {
				t.Fatalf("maybeExec dev bypass failed: %v", err)
			}

			// ConfigureDevelopmentEnvironment configures PATH from within wtDir.
			origWD, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(wtDir); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chdir(origWD) })

			t.Setenv("PATH", "/usr/bin:/bin")
			if err := ConfigureDevelopmentEnvironment(); err != nil {
				t.Fatalf("ConfigureDevelopmentEnvironment error: %v", err)
			}
			firstEntry := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
			if firstEntry != filepath.Dir(wantDevBin) {
				t.Fatalf("PATH first entry = %q, want %q", firstEntry, filepath.Dir(wantDevBin))
			}
		})
	}
}
