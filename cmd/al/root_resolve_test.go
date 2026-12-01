package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/conn-castle/agent-layer/internal/root"
)

func TestResolveProjectRoots_FindError(t *testing.T) {
	original := findProjectRoots
	findProjectRoots = func(string) (root.ProjectRoots, bool, error) {
		return root.ProjectRoots{}, false, errors.New("find failed")
	}
	t.Cleanup(func() { findProjectRoots = original })

	_, err := resolveProjectRoots()
	if err == nil {
		t.Fatal("expected resolveProjectRoots to propagate find error")
	}
	if err.Error() != "find failed" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResolveProjectRootsAndWorkingDirPreservesCallerDirectory(t *testing.T) {
	workingDir := filepath.Join(t.TempDir(), "linked-worktree")
	originalGetwd := getwd
	originalFind := findProjectRoots
	getwd = func() (string, error) { return workingDir, nil }
	findProjectRoots = func(got string) (root.ProjectRoots, bool, error) {
		if got != workingDir {
			t.Fatalf("find root input = %q, want %q", got, workingDir)
		}
		return root.ProjectRoots{ConfigRoot: "/config-root", WorkspaceRoot: workingDir, LinkedWorktree: true}, true, nil
	}
	t.Cleanup(func() {
		getwd = originalGetwd
		findProjectRoots = originalFind
	})

	roots, gotWorkingDir, err := resolveProjectRootsAndWorkingDir()
	if err != nil {
		t.Fatalf("resolve project roots and working directory: %v", err)
	}
	if roots.ConfigRoot != "/config-root" || roots.WorkspaceRoot != workingDir || gotWorkingDir != workingDir {
		t.Fatalf("resolved roots/workdir = %+v / %q", roots, gotWorkingDir)
	}
}

func TestResolveProjectRootsAndWorkingDirResolvesRootWithoutRewritingCallerDirectory(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".agent-layer"), 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	descendant := filepath.Join(repo, "packages", "service")
	if err := os.MkdirAll(descendant, 0o700); err != nil {
		t.Fatalf("mkdir descendant: %v", err)
	}

	logicalParent := t.TempDir()
	linkedRepo := filepath.Join(logicalParent, "linked-repo")
	if err := os.Symlink(repo, linkedRepo); err != nil {
		t.Skipf("symlink not supported in this environment: %v", err)
	}
	logicalWorkingDir := filepath.Join(linkedRepo, "packages", "service")

	originalGetwd := getwd
	getwd = func() (string, error) { return logicalWorkingDir, nil }
	t.Cleanup(func() { getwd = originalGetwd })

	gotRoots, gotWorkingDir, err := resolveProjectRootsAndWorkingDir()
	if err != nil {
		t.Fatalf("resolve project roots and working directory: %v", err)
	}
	wantRoot, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatalf("resolve expected repository root: %v", err)
	}
	if gotRoots.ConfigRoot != wantRoot || gotRoots.WorkspaceRoot != wantRoot {
		t.Fatalf("resolved roots = %+v, want real root %q", gotRoots, wantRoot)
	}
	if gotWorkingDir != logicalWorkingDir {
		t.Fatalf("working directory = %q, want original caller value %q", gotWorkingDir, logicalWorkingDir)
	}
}
