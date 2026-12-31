// Package gitignorecheck verifies the shipped .agent-layer/.gitignore template
// for repository tooling and tests. Runtime packages must not import it.
package gitignorecheck

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

// Check reports whether the hand-maintained .agent-layer/.gitignore
// template agrees with the storage layout. Working and Cache must be listed
// without a trailing slash, and Worktrees as a directory pattern. Git must
// ignore the linked-worktree symlinks and files inside the real directories,
// including Runs; negations and rule order follow Git rather than line text.
// Generator markers must be absent. An exact Runs entry is rejected only when
// Runs sits under a parent directory, where that entry is redundant.
func Check(content string) error {
	return check(content, projectpaths.Working, projectpaths.Cache, projectpaths.Worktrees, projectpaths.Runs)
}

func check(content, working, cache, worktrees, runs string) error {
	workingRel, err := agentLayerRel(working)
	if err != nil {
		return err
	}
	cacheRel, err := agentLayerRel(cache)
	if err != nil {
		return err
	}
	worktreesRel, err := agentLayerRel(worktrees)
	if err != nil {
		return err
	}
	runsRel, err := agentLayerRel(runs)
	if err != nil {
		return err
	}

	lines := make(map[string]struct{})
	for _, line := range strings.Split(content, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines[line] = struct{}{}
		}
	}
	forbidden := []string{"# BEGIN GENERATED PATHS", "# END GENERATED PATHS"}
	// A one-segment Runs path has no parent that can cover it, so /runs and
	// /runs/ are the covering patterns rather than a redundant entry.
	if path.Dir(runsRel) != "." {
		forbidden = append(forbidden, runsRel, runsRel+"/", "/"+runsRel, "/"+runsRel+"/")
	}
	for _, line := range forbidden {
		if _, ok := lines[line]; ok {
			return fmt.Errorf("unexpected %q", line)
		}
	}
	for _, required := range []string{"/" + workingRel, "/" + cacheRel, "/" + worktreesRel + "/"} {
		if _, ok := lines[required]; !ok {
			return fmt.Errorf("missing %q", required)
		}
	}
	return gitIgnoresStoragePaths(content, workingRel, cacheRel, worktreesRel, runsRel)
}

func agentLayerRel(full string) (string, error) {
	rel, ok := strings.CutPrefix(full, ".agent-layer/")
	if !ok || !fs.ValidPath(rel) {
		return "", fmt.Errorf("project directory %q must be a portable path under .agent-layer", full)
	}
	return rel, nil
}

// gitIgnoresStoragePaths applies content as a repository-root gitignore, which
// is how patterns in .agent-layer/.gitignore are evaluated. Symlinks and real
// directories are checked separately: a trailing-slash negation such as
// !/working/ leaves the linked-worktree symlink ignored while exposing files
// under the real directory.
func gitIgnoresStoragePaths(content, workingRel, cacheRel, worktreesRel, runsRel string) error {
	dir, err := os.MkdirTemp("", "al-gitignore-check-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(content), 0o600); err != nil {
		return err
	}
	initCmd := exec.CommandContext(context.Background(), "git", "-C", dir, "init", "--quiet") // #nosec G204 -- fixed git init of a checker-owned temp repository.
	initCmd.Env = gitenv.WithoutDiscovery()
	if output, err := initCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git init: %w: %s", err, output)
	}
	for _, name := range []string{workingRel, cacheRel} {
		if err := requireSymlinkIgnored(dir, name); err != nil {
			return err
		}
	}
	for _, rel := range []string{
		workingRel + "/probe",
		cacheRel + "/probe",
		worktreesRel + "/probe",
		runsRel + "/probe",
	} {
		if err := requireProbeIgnored(dir, rel); err != nil {
			return err
		}
	}
	return nil
}

func requireSymlinkIgnored(dir, name string) error {
	link := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.Symlink(dir, link); err != nil {
		return err
	}
	defer func() { _ = os.Remove(link) }()
	return requireIgnored(dir, name, name+" symlink")
}

func requireProbeIgnored(dir, rel string) error {
	parent := path.Dir(rel)
	if parent != "." {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(parent)), 0o700); err != nil {
			return err
		}
	}
	probe := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.WriteFile(probe, []byte("x\n"), 0o600); err != nil {
		return err
	}
	return requireIgnored(dir, rel, rel)
}

func requireIgnored(dir, rel, what string) error {
	ignored, err := gitIgnored(dir, rel)
	if err != nil {
		return fmt.Errorf("check whether %s is ignored: %w", what, err)
	}
	if !ignored {
		return fmt.Errorf("%s is not ignored", what)
	}
	return nil
}

func gitIgnored(dir, rel string) (bool, error) {
	// An empty core.excludesFile keeps a developer global gitignore from
	// covering a path the template itself does not ignore.
	cmd := exec.CommandContext(context.Background(), "git", "-c", "core.excludesFile=", "-C", dir, "check-ignore", "--no-index", "--quiet", "--", rel) // #nosec G204 -- fixed git command and checker-built relative path.
	cmd.Env = gitenv.WithoutDiscovery()
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}
