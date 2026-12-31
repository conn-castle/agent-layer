package root

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

// IgnoredWorktreePath reports whether path is untracked and ignored in dir's
// worktree. Git failures are returned so callers protecting secrets fail closed.
func IgnoredWorktreePath(ctx context.Context, dir, path string) (bool, error) {
	_, code, err := checkIgnore(ctx, dir, nil, "--quiet", "--", path)
	return code == 0, err
}

// IgnoredWorktreePaths reports whether every relative path is untracked and
// ignored in dir's worktree. check-ignore echoes matching paths in input order.
func IgnoredWorktreePaths(ctx context.Context, dir string, paths []string) (bool, error) {
	var input bytes.Buffer
	for _, path := range paths {
		input.WriteString("./" + filepath.ToSlash(path))
		input.WriteByte(0)
	}
	out, _, err := checkIgnore(ctx, dir, input.Bytes(), "--stdin", "-z")
	return err == nil && bytes.Equal(out, input.Bytes()), err
}

// WorktreeIgnorePattern returns the effective positive pattern for path using
// ignore rules alone. The caller must separately check index membership.
func WorktreeIgnorePattern(ctx context.Context, dir, path string) (string, error) {
	input := []byte("./" + filepath.ToSlash(path) + "\x00")
	out, _, err := checkIgnore(ctx, dir, input, "--no-index", "--verbose", "--stdin", "-z")
	if err != nil || len(out) == 0 {
		return "", err
	}
	// Verbose NUL output contains source, line, pattern, and path.
	fields := bytes.Split(out, []byte{0})
	if len(fields) != 5 || !bytes.Equal(fields[3], input[:len(input)-1]) {
		return "", fmt.Errorf("git check-ignore returned an unexpected match for %q", path)
	}
	pattern := string(fields[2])
	if strings.HasPrefix(pattern, "!") {
		return "", nil
	}
	return pattern, nil
}

// checkIgnore runs `git check-ignore` in dir and returns its output and exit
// status. Status 1 means no path matched and is not an error.
func checkIgnore(ctx context.Context, dir string, input []byte, args ...string) ([]byte, int, error) {
	//nolint:noctx // ownedprocess.Run owns context cancellation and stops the process group.
	cmd := exec.Command("git", append([]string{"check-ignore"}, args...)...) // #nosec G204 -- fixed git subcommand; paths are literal arguments or stdin records.
	cmd.Dir = dir
	cmd.Env = checkIgnoreEnv(os.Environ())
	cmd.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := ownedprocess.Run(ctx, cmd)
	if err == nil {
		return stdout.Bytes(), 0, nil
	}
	if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
		return stdout.Bytes(), 1, nil
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return nil, -1, fmt.Errorf("git check-ignore failed: %w: %s", err, msg)
	}
	return nil, -1, fmt.Errorf("git check-ignore failed: %w", err)
}

// checkIgnoreEnv strips discovery and pathspec overrides like FilterNonInteractive
// while preserving GIT_DISCOVERY_ACROSS_FILESYSTEM so cross-mount subprojects
// match FindGitRoot when the user explicitly opted into crossing mounts.
func checkIgnoreEnv(environ []string) []string {
	env := gitenv.FilterNonInteractive(environ)
	for _, entry := range environ {
		if strings.HasPrefix(entry, "GIT_DISCOVERY_ACROSS_FILESYSTEM=") {
			env = append(env, entry)
		}
	}
	return env
}
