// Package gitrepo runs the installed `git` executable on behalf of skill
// imports.
//
// Every invocation uses an argument array (never a shell command string),
// disables interactive prompting, and works inside a caller-owned temporary
// directory so an import can never mutate the consuming project's repository.
// The user's existing Git authentication and identity remain authoritative:
// Agent Layer neither reads nor stores credentials. Protocol, hook, template,
// and publication-signing settings are narrowed at the execution boundary.
package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/skilllock"
)

// commitIDPattern matches a full object id in either width Git uses: 40
// characters for SHA-1 and 64 for SHA-256. Abbreviated ids are not accepted as
// configured refs because they are ambiguous. The widths match the ones
// skilllock accepts, so a configured id and a locked id are never classified
// differently.
var commitIDPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// ErrGitUnavailable reports that no usable `git` executable is on PATH.
var ErrGitUnavailable = errors.New("git executable not found on PATH")

// Runner invokes git with a fixed non-interactive environment.
type Runner struct {
	path string
	env  []string
	// secrets resolves `${AL_*}` placeholders in repository references and
	// redacts the resolved values back out of anything reported to the user.
	// Repository URLs are ordinary command arguments, so every diagnostic this
	// runner produces passes through it.
	secrets *Secrets
}

// NewRunner locates git and returns a runner whose repository references
// resolve from env, an AL_-filtered `.agent-layer/.env` map.
func NewRunner(env map[string]string) (*Runner, error) {
	path, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGitUnavailable, err)
	}
	return &Runner{path: path, env: nonInteractiveEnv(os.Environ()), secrets: NewSecrets(env)}, nil
}

// Secrets returns the runner's resolution and redaction boundary. Every
// repository reference a caller hands to this runner must be resolved through
// it, so the resolved value is known to the redactor.
func (r *Runner) Secrets() *Secrets { return r.secrets }

// repositorySelectionVars are the environment variables Git uses to choose a
// repository, work tree, index, or object store instead of discovering them
// from the working directory. Inheriting any of them would let an ambient value
// redirect an isolated import at the consuming project's repository, which is
// exactly the isolation this package promises, so they are dropped rather than
// overridden. Credential and identity configuration stays authoritative;
// GIT_CONFIG_NOSYSTEM and the credential environment are untouched here.
var repositorySelectionVars = []string{
	"GIT_DIR=",
	"GIT_WORK_TREE=",
	"GIT_INDEX_FILE=",
	"GIT_COMMON_DIR=",
	"GIT_OBJECT_DIRECTORY=",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES=",
	"GIT_NAMESPACE=",
}

// gitPolicyVars are replaced rather than inherited. GIT_ALLOW_PROTOCOL sets
// Git's default protocol policy to never and enables only the listed
// transports; GIT_PROTOCOL_FROM_USER prevents nested Git operations from
// re-enabling a user-only transport through configuration such as insteadOf.
var gitPolicyVars = []string{
	"GIT_ALLOW_PROTOCOL=",
	"GIT_PROTOCOL_FROM_USER=",
}

// gitPathspecVars can globally disable or change pathspec magic. Agent Layer
// supplies explicit literal pathspecs, so inheriting any of these would change
// the meaning of its validated repository paths.
var gitPathspecVars = []string{
	"GIT_LITERAL_PATHSPECS=",
	"GIT_GLOB_PATHSPECS=",
	"GIT_NOGLOB_PATHSPECS=",
	"GIT_ICASE_PATHSPECS=",
}

// nonInteractiveEnv disables every interactive credential and SSH prompt so a
// missing credential fails fast with an actionable error instead of blocking on
// a terminal that an automated run does not have. The execution boundary also
// runs Git without a controlling terminal. It removes every inherited
// repository-selection variable and replaces inherited protocol policy so each
// command operates only on its caller-owned directory and approved transports.
func nonInteractiveEnv(base []string) []string {
	filtered := make([]string, 0, len(base)+6)
	for _, entry := range base {
		switch {
		case strings.HasPrefix(entry, "GIT_TERMINAL_PROMPT="),
			strings.HasPrefix(entry, "GIT_ASKPASS="),
			strings.HasPrefix(entry, "SSH_ASKPASS="),
			strings.HasPrefix(entry, "GIT_OPTIONAL_LOCKS="):
			continue
		}
		if hasAnyPrefix(entry, repositorySelectionVars) {
			continue
		}
		if hasAnyPrefix(entry, gitPolicyVars) {
			continue
		}
		if hasAnyPrefix(entry, gitPathspecVars) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return append(filtered,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_ALLOW_PROTOCOL=https:ssh:git:file",
		"GIT_PROTOCOL_FROM_USER=0",
	)
}

// hasAnyPrefix reports whether value starts with any of the given prefixes.
func hasAnyPrefix(value string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	return false
}

// literalPathspec prevents repository paths containing Git metacharacters from
// selecting sibling content. Callers still pass `--`; this magic prefix makes
// literal interpretation explicit rather than depending on ambient config.
func literalPathspec(repoPath string) string { return ":(literal)" + repoPath }

// commitExists distinguishes an absent commit from a failure to inspect the
// object database. Batch-check reports a missing object in machine-readable
// stdout while reserving a non-zero exit for repository and object failures.
func commitExists(ctx context.Context, runner *Runner, dir string, commit string) (bool, error) {
	query := commit + "^{commit}\n"
	output, err := runner.runInput(ctx, dir, []byte(query), "cat-file", "--batch-check=%(objecttype)")
	if err != nil {
		return false, err
	}
	result := strings.TrimSpace(string(output))
	switch {
	case result == "commit":
		return true, nil
	case result == strings.TrimSpace(query)+" missing":
		return false, nil
	default:
		return false, fmt.Errorf("git cat-file returned an unexpected commit inspection result %q", result)
	}
}

// CommandError carries the captured stderr of a failed git invocation so the
// caller can report an actionable message.
//
// Its Args and Stderr are already redacted: a repository URL is an ordinary
// command argument, and git echoes it back in most of its own diagnostics, so
// both are passed through the runner's Secrets before being stored.
type CommandError struct {
	Args   []string
	Stderr string
	Err    error
}

// Error renders the failing git command with its captured diagnostics.
func (e *CommandError) Error() string {
	message := strings.TrimSpace(e.Stderr)
	if message == "" {
		message = e.Err.Error()
	}
	return fmt.Sprintf("git %s failed: %s", strings.Join(e.Args, " "), message)
}

// Unwrap exposes the underlying execution error.
func (e *CommandError) Unwrap() error { return e.Err }

// run executes git in dir and returns its standard output.
func (r *Runner) run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	stdout, _, err := r.runAllowExitInput(ctx, dir, nil, nil, nil, args...)
	return stdout, err
}

// runInput executes git with input connected to standard input. Object
// publication uses it to hash exact blob bytes without materializing a remote
// tree or passing content through checkout filters.
func (r *Runner) runInput(ctx context.Context, dir string, input []byte, args ...string) ([]byte, error) {
	stdout, _, err := r.runAllowExitInput(ctx, dir, input, nil, nil, args...)
	return stdout, err
}

// runEnv executes git with extra environment variables overlaid on the runner's
// fixed non-interactive environment. Workspace commits use it to apply an
// isolated synthetic identity without changing publication identity.
func (r *Runner) runEnv(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
	stdout, _, err := r.runAllowExitInput(ctx, dir, nil, nil, extraEnv, args...)
	return stdout, err
}

// runAllowExit executes git and returns stdout, the process exit code, and an
// error only for failures that are not an ordinary non-zero exit. Callers that
// treat a specific exit code as meaningful (for example `git merge-file`
// reporting conflict counts) use this form.
func (r *Runner) runAllowExit(ctx context.Context, dir string, allowedExitCodes []int, args ...string) ([]byte, int, error) {
	return r.runAllowExitInput(ctx, dir, nil, allowedExitCodes, nil, args...)
}

// overlayEnv returns base with extra entries taking precedence by variable name.
func overlayEnv(base []string, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	replace := make(map[string]struct{}, len(extra))
	for _, entry := range extra {
		name, _, _ := strings.Cut(entry, "=")
		replace[name] = struct{}{}
	}
	out := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		if _, skip := replace[name]; skip {
			continue
		}
		out = append(out, entry)
	}
	return append(out, extra...)
}

// runAllowExitInput is the single process boundary for Git invocation. It
// applies fixed hook/template protections, optional standard input, redaction,
// and caller-declared non-zero result handling.
func (r *Runner) runAllowExitInput(ctx context.Context, dir string, input []byte, allowedExitCodes []int, extraEnv []string, args ...string) ([]byte, int, error) {
	// These protections apply to every invocation, including `git init`, so a
	// global template cannot seed hooks into a disposable repository and no Git
	// command can discover or run repository hooks.
	effectiveArgs := make([]string, 0, len(args)+4)
	effectiveArgs = append(effectiveArgs, "-c", "core.hooksPath="+os.DevNull, "-c", "init.templateDir=")
	effectiveArgs = append(effectiveArgs, args...)
	//nolint:noctx // ownedprocess.Run owns cancellation while retaining the leader until cleanup.
	cmd := exec.Command(r.path, effectiveArgs...) // #nosec G204 -- args are built from validated configuration and resolved object ids, never a shell string.
	// A new session prevents SSH prompts from blocking on a controlling terminal.
	// Helpers left in Git's group, such as a credential-cache daemon, stop with it.
	// Only signals this process can catch reach the session; a SIGKILL of this
	// process leaves Git to finish on its own.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Dir = dir
	cmd.Env = overlayEnv(r.env, extraEnv)
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := runOwnedHandlingHangup(ctx, cmd)
	if err == nil {
		return stdout.Bytes(), 0, nil
	}
	// Only a plain exit is eligible: cancellation or failed stop proof is a failure.
	if exitErr, ok := err.(*exec.ExitError); ok {
		code := exitErr.ExitCode()
		if slices.Contains(allowedExitCodes, code) {
			return stdout.Bytes(), code, nil
		}
		return stdout.Bytes(), code, r.commandError(args, stderr.String(), err)
	}
	// A descendant that escaped the group with the pipes open turns an exit 0
	// into ErrWaitDelay, which fails here. A nonzero exit stays a plain
	// ExitError, so allowed-exit callers must not trust stdout for those codes.
	return nil, -1, r.commandError(args, stderr.String(), err)
}

// runOwnedHandlingHangup runs cmd as an owned process. Git's session no longer
// receives the terminal's HUP or QUIT, so either one first stops and joins Git,
// then is raised again so this process takes its default action as before.
func runOwnedHandlingHangup(ctx context.Context, cmd *exec.Cmd) error {
	signals := []os.Signal{syscall.SIGQUIT}
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, signals...)
	runCtx, cancel := context.WithCancel(ctx)
	received := make(chan os.Signal, 1)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case sig := <-caught:
			received <- sig
			cancel()
		case <-runCtx.Done():
		}
	}()
	err := ownedprocess.Run(runCtx, cmd)
	cancel()
	<-watched
	signal.Stop(caught)
	for _, pending := range []chan os.Signal{received, caught} {
		select {
		case sig := <-pending:
			if raiseErr := syscall.Kill(os.Getpid(), sig.(syscall.Signal)); raiseErr != nil {
				return errors.Join(err, raiseErr)
			}
			return err
		default:
		}
	}
	return err
}

// commandError builds a failure whose rendered form carries no resolved secret.
func (r *Runner) commandError(args []string, stderr string, err error) *CommandError {
	return &CommandError{
		Args:   r.secrets.redactAll(args),
		Stderr: r.secrets.Redact(stderr),
		Err:    err,
	}
}

// IsCommitID reports whether value is a full object id rather than a symbolic
// ref name.
func IsCommitID(value string) bool {
	return commitIDPattern.MatchString(strings.ToLower(skilllock.TrimRefPadding(value)))
}

// IgnoredWorktreePath reports whether path is untracked and ignored in dir's
// worktree. Git failures are returned so callers protecting secrets fail closed.
func (r *Runner) IgnoredWorktreePath(ctx context.Context, dir, path string) (bool, error) {
	_, code, err := r.runAllowExitInput(ctx, dir, nil, []int{1}, nil, "check-ignore", "--quiet", "--", path)
	return code == 0, err
}

// IgnoredWorktreePaths reports whether every relative path is untracked and
// ignored in dir's worktree. check-ignore echoes matching paths in input order.
func (r *Runner) IgnoredWorktreePaths(ctx context.Context, dir string, paths []string) (bool, error) {
	var input bytes.Buffer
	for _, path := range paths {
		input.WriteString("./" + filepath.ToSlash(path))
		input.WriteByte(0)
	}
	out, _, err := r.runAllowExitInput(ctx, dir, input.Bytes(), []int{1}, nil, "check-ignore", "--stdin", "-z")
	return err == nil && bytes.Equal(out, input.Bytes()), err
}

// HasTrackedWorktreePaths reports whether any relative path in paths is tracked
// in dir's Git index. Unlike git check-ignore, git ls-files inspects the index
// without failing when a path descends through an existing symlink on disk.
func (r *Runner) HasTrackedWorktreePaths(ctx context.Context, dir string, paths []string) (bool, error) {
	if len(paths) == 0 {
		return false, nil
	}
	const batchSize = 256
	for start := 0; start < len(paths); start += batchSize {
		end := min(start+batchSize, len(paths))
		args := make([]string, 0, 3+end-start)
		args = append(args, "ls-files", "-z", "--")
		for _, path := range paths[start:end] {
			args = append(args, literalPathspec(filepath.ToSlash(path)))
		}
		out, err := r.run(ctx, dir, args...)
		if err != nil {
			return false, err
		}
		if len(out) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// WorktreeIgnorePattern returns the effective positive pattern for path using
// ignore rules alone. The caller must separately check index membership.
func (r *Runner) WorktreeIgnorePattern(ctx context.Context, dir, path string) (string, error) {
	input := []byte("./" + filepath.ToSlash(path) + "\x00")
	out, _, err := r.runAllowExitInput(ctx, dir, input, []int{1}, nil, "check-ignore", "--no-index", "--verbose", "--stdin", "-z")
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
