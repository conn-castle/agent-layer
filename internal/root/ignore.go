package root

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/gitenv"
)

// IgnoredWorktreePath reports whether path is untracked and ignored in dir's
// worktree. Git failures are returned so callers protecting secrets fail closed.
func IgnoredWorktreePath(ctx context.Context, dir, path string) (bool, error) {
	_, code, err := runGitCheckIgnore(ctx, dir, nil, "check-ignore", "--quiet", "--", path)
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
	out, _, err := runGitCheckIgnore(ctx, dir, input.Bytes(), "check-ignore", "--stdin", "-z")
	return err == nil && bytes.Equal(out, input.Bytes()), err
}

// WorktreeIgnorePattern returns the effective positive pattern for path using
// ignore rules alone. The caller must separately check index membership.
func WorktreeIgnorePattern(ctx context.Context, dir, path string) (string, error) {
	input := []byte("./" + filepath.ToSlash(path) + "\x00")
	out, _, err := runGitCheckIgnore(ctx, dir, input, "check-ignore", "--no-index", "--verbose", "--stdin", "-z")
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

func runGitCheckIgnore(ctx context.Context, dir string, input []byte, args ...string) ([]byte, int, error) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return nil, -1, fmt.Errorf("git executable not found on PATH: %w", err)
	}
	effectiveArgs := make([]string, 0, len(args)+4)
	effectiveArgs = append(effectiveArgs, "-c", "core.hooksPath="+os.DevNull, "-c", "init.templateDir=")
	effectiveArgs = append(effectiveArgs, args...)
	cmd := exec.CommandContext(ctx, gitPath, effectiveArgs...) // #nosec G204 -- fixed git check-ignore subcommand with validated arguments.
	cmd.Dir = dir
	cmd.Env = gitenv.NonInteractive()
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	if err == nil {
		return stdout.Bytes(), 0, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, -1, fmt.Errorf("git %s failed: %w", strings.Join(args, " "), ctxErr)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return stdout.Bytes(), 1, nil
	}
	message := strings.TrimSpace(stderr.String())
	if message == "" {
		message = err.Error()
	}
	return nil, -1, fmt.Errorf("git %s failed: %s", strings.Join(args, " "), message)
}
