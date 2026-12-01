package testutil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/gitenv"
)

// RunGit runs git in dir with Git discovery env vars stripped and fails t on error.
func RunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- test git fixture helper.
	cmd.Env = gitenv.WithoutDiscovery()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git -C %s %s: %v\n%s", dir, strings.Join(args, " "), err, string(out))
	}
	return strings.TrimSpace(string(out))
}

// InitGitRepo initializes a Git repo at dir with a local user identity and initial commit.
func InitGitRepo(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	RunGit(t, dir, "init", "--quiet")
	RunGit(t, dir, "config", "user.email", "test@example.com")
	RunGit(t, dir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("repo\n"), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	RunGit(t, dir, "add", "README.md")
	RunGit(t, dir, "commit", "--quiet", "-m", "init")
	return PhysicalPath(t, dir)
}

// AddWorktree adds a linked Git worktree at wtDir on a new branch and returns its physical path.
func AddWorktree(t *testing.T, mainDir, wtDir, branch string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o750); err != nil {
		t.Fatalf("mkdir worktree parent: %v", err)
	}
	RunGit(t, mainDir, "worktree", "add", "--quiet", "-b", branch, wtDir)
	return PhysicalPath(t, wtDir)
}
