package versiondispatch

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestMaybeExec_LinkedWorktreePinAndDevBypass(t *testing.T) {
	base := t.TempDir()
	mainDir := testutil.InitGitRepo(t, filepath.Join(base, "main"))
	if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	wtDir := testutil.AddWorktree(t, mainDir, filepath.Join(base, "wt"), "feat-vd")

	// Main pin < 1.6.0 fails closed even if worktree has 1.6.0.
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "al.version"), []byte("1.5.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wtDir, ".agent-layer"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".agent-layer", "al.version"), []byte("1.6.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cacheDir := t.TempDir()
	newSys := func(execFn func(string, []string, []string) error) *testSystem {
		return &testSystem{
			RealSystem:       RealSystem{StderrWriter: &bytes.Buffer{}},
			UserCacheDirFunc: func() (string, error) { return cacheDir, nil },
			GetenvFunc: func(k string) string {
				if k == alenv.EnvNoNetwork {
					return "1"
				}
				return ""
			},
			EnvironFunc:    func() []string { return []string{alenv.EnvNoNetwork + "=1"} },
			ExecBinaryFunc: execFn,
		}
	}

	err := MaybeExec(context.Background(), newSys(func(string, []string, []string) error {
		t.Fatal("ExecBinary must not run for old main pin")
		return nil
	}), []string{"al", "sync"}, "1.6.0", wtDir)
	if err == nil || !strings.Contains(err.Error(), mainDir) || !strings.Contains(err.Error(), "1.6.0") {
		t.Fatalf("expected old-pin error naming main, got %v", err)
	}

	// Main pin >= 1.6.0 hands off to cached main version (ignoring worktree pin 1.5.0).
	if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "al.version"), []byte("1.6.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".agent-layer", "al.version"), []byte("1.5.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cachedBin := filepath.Join(cacheDir, "agent-layer", "versions", "1.6.0", runtime.GOOS+"-"+runtime.GOARCH, assetName(runtime.GOOS, runtime.GOARCH))
	if err := os.MkdirAll(filepath.Dir(cachedBin), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachedBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { // #nosec G306 -- test executable fixture.
		t.Fatal(err)
	}
	var execPath string
	err = MaybeExec(context.Background(), newSys(func(path string, _ []string, _ []string) error {
		execPath = path
		return ErrDispatched
	}), []string{"al", "sync"}, "1.7.0", wtDir)
	if !errors.Is(err, ErrDispatched) || execPath != cachedBin {
		t.Fatalf("handoff = (%q, %v), want (%q, ErrDispatched)", execPath, err, cachedBin)
	}

	// Dev bypass works with worktree source root.
	devBin := filepath.Join(t.TempDir(), "al")
	if err := os.WriteFile(devBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { // #nosec G306 -- test executable fixture.
		t.Fatal(err)
	}
	t.Setenv(alenv.EnvDevelopmentBypassVersionDispatch, "1")
	t.Setenv(alenv.EnvDevelopmentExecutable, devBin)
	t.Setenv(alenv.EnvDevelopmentSourceRoot, wtDir)
	if got := DevelopmentExecutableForRoots(mainDir, wtDir); got != testutil.PhysicalPath(t, devBin) {
		t.Fatalf("DevelopmentExecutableForRoots = %q", got)
	}
	if err := MaybeExec(context.Background(), &testSystem{
		RealSystem: RealSystem{StderrWriter: &bytes.Buffer{}},
		ExecBinaryFunc: func(string, []string, []string) error {
			t.Fatal("dev build should bypass exec")
			return nil
		},
	}, []string{"al", "sync"}, "dev", wtDir); err != nil {
		t.Fatalf("dev bypass failed: %v", err)
	}
}
