package quota

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/antigravity"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
)

type nativeCredential struct {
	lockDir string
	dir     string
	env     []string
}

const nativeRenewalGrace = time.Second

// nativeRenewalMaxBudget bounds a single native renewal attempt; overridden in tests.
var nativeRenewalMaxBudget = 30 * time.Second

func (s credentialSource) nativeWorkDir() string {
	return textFrom(s.workDir, s.workspaceRoot, s.root)
}

func (s credentialSource) native(lockDir, envKey, envValue string) *nativeCredential {
	if s.file != "" || lockDir == "" {
		return nil
	}
	env := s.env
	if envKey != "" {
		env = clients.SetUniqueEnv(env, envKey, envValue)
	}
	return &nativeCredential{lockDir: lockDir, dir: s.nativeWorkDir(), env: env}
}

// Use an advisory lock on the directory inode, which stays stable across
// atomic credential-file replacements. Separate quota processes can share
// the same login and lock without creating anything in its store.
func (n *nativeCredential) lock(ctx context.Context) (func(), error) {
	dir, err := os.Open(n.lockDir) // #nosec G304 -- selected native credential directory.
	if err != nil {
		return nil, err
	}
	closeDir := func() { _ = dir.Close() }
	fd := int(dir.Fd()) // #nosec G115 -- Unix file descriptor.
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return closeDir, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			closeDir()
			return nil, err
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
		}
	}
	closeDir()
	return nil, ctx.Err()
}

// updatedCredential only accepts a replacement from the same selected store.
func updatedCredential(ctx context.Context, req Request, source Source, prior credential, now func() time.Time, afterRenewal bool) (credential, failure) {
	next, fail := loadCredential(ctx, req, source)
	if ctx.Err() != nil {
		return credential{}, contextFailure(ctx)
	}
	if fail.reason == reasonMissingCredential && afterRenewal {
		return credential{}, failure{status: statusLoginExpired, reason: reasonExpiredCredentials, reauth: ptr(true)}
	}
	if fail.status == statusUnsupported || fail.status == statusNonSubscription || fail.status == statusMismatch {
		return credential{}, fail
	}
	if fail.status != "" {
		return credential{}, failure{}
	}
	if prior.identity != nil && next.identity != nil && prior.identity.ID != "" &&
		next.identity.ID != "" && prior.identity.ID != next.identity.ID {
		return credential{}, failure{status: statusMismatch, reason: reasonScopeMismatch, reauth: ptr(false)}
	}
	if prior.account != "" && next.account != "" && prior.account != next.account {
		return credential{}, failure{status: statusMismatch, reason: reasonScopeMismatch, reauth: ptr(false)}
	}
	if next.token == prior.token || next.expired(now()) {
		return credential{}, failure{}
	}
	return next, failure{}
}

func renewCredential(ctx context.Context, req Request, source Source, auth credential, now func() time.Time) (credential, failure) {
	expired := auth.authenticationFailure(reasonExpiredCredentials, now())
	if auth.native == nil || !auth.canRenew(now()) {
		if next, fail := updatedCredential(ctx, req, source, auth, now, false); next.token != "" || fail.status != "" {
			return next, fail
		}
		return auth, expired
	}
	// Once native renewal is attempted, inconclusive paths must report
	// reauth_required as unknown (null) even if the local credential records a
	// future refresh-token expiration timestamp.
	expired.reauth = nil
	release, err := auth.native.lock(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return auth, contextFailure(ctx)
		}
		return auth, expired
	}
	defer release()
	if next, fail := updatedCredential(ctx, req, source, auth, now, false); next.token != "" || fail.status != "" {
		return next, fail
	}
	// Leave part of the caller's deadline for the actual quota request.
	budget := nativeRenewalMaxBudget
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		// Avoid starting a token exchange when there is little time for the
		// provider to commit its replacement. Leave time for cleanup and HTTP.
		if remaining < 10*time.Second {
			expired.retryable = true
			return auth, expired
		}
		budget = min(budget, remaining-3*nativeRenewalGrace)
	}
	renewalCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	err = auth.native.refresh(renewalCtx, source.Agent, req.Project.Root)
	completed := renewalCompleted(source.Agent, renewalCtx, err)
	if next, fail := updatedCredential(ctx, req, source, auth, now, completed); next.token != "" || fail.status != "" {
		return next, fail
	}
	if completed {
		if errors.Is(err, errRefreshRevoked) {
			return auth, failure{status: statusLoginExpired, reason: credentialRevoked, reauth: ptr(true)}
		}
		if errors.Is(err, errRefreshExpired) {
			return auth, failure{status: statusLoginExpired, reason: reasonExpiredCredentials, reauth: ptr(true)}
		}
	}
	if source.Agent == agentAntigravity && completed {
		verifyErr := auth.native.verifyAntigravityLogin(renewalCtx, req.Project.Root)
		if ctx.Err() != nil {
			return auth, contextFailure(ctx)
		}
		if renewalCtx.Err() != nil {
			expired.retryable = true
			return auth, expired
		}
		if verifyErr == nil {
			if next, fail := updatedCredential(ctx, req, source, auth, now, true); next.token != "" || fail.status != "" {
				return next, fail
			}
			return auth, expired
		}
		if errors.Is(verifyErr, errRefreshExpired) {
			return auth, failure{status: statusLoginExpired, reason: reasonExpiredCredentials, reauth: ptr(true)}
		}
		if errors.Is(verifyErr, errRefreshTransient) {
			expired.retryable = true
			return auth, expired
		}
	}
	expired.retryable = renewalCtx.Err() != nil || errors.Is(err, errRefreshTransient)
	return auth, expired
}

func (n *nativeCredential) cleanNetworkEnv() {
	// Keep the native call on the selected store and first-party network path.
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy",
		"CODEX_REFRESH_TOKEN_URL_OVERRIDE", "CODEX_LOGIN_BASE_URL"} {
		n.env = clients.UnsetEnv(n.env, key)
	}
}

func (n nativeCredential) refresh(ctx context.Context, agent, root string) error {
	n.cleanNetworkEnv()
	if agent == agentClaude {
		return agentoptions.RefreshClaudeCredentials(ctx, n.dir, n.env, nativeRenewalGrace)
	}
	switch agent {
	case agentCodex:
		return refreshCodex(ctx, &n)
	case agentGrok:
		if err := grok.EnsureHome(root); err != nil {
			return err
		}
		// Grok's model catalog command completes native sign-in renewal
		// before it exits, even when its catalog reports the old auth state.
		return n.run(ctx, agentGrok, []string{"--no-auto-update", "models"}, nil)
	case agentAntigravity:
		return refreshAntigravity(ctx, &n, root)
	case agentMuse:
		return n.museUsage(ctx, nil)
	default:
		return nil
	}
}

func (n *nativeCredential) command(binary string, args []string) (*exec.Cmd, error) {
	path, err := exec.LookPath(binary)
	if err != nil {
		return nil, err
	}
	//nolint:noctx // ownedprocess owns cancellation and joins the process group.
	cmd := exec.Command(path, args...) // #nosec G204 -- native command with fixed non-turn arguments.
	cmd.Dir, cmd.Env = n.dir, n.env
	return cmd, nil
}

func (n nativeCredential) museUsage(ctx context.Context, stdout io.Writer) error {
	n.env = clients.SetUniqueEnv(n.env, "MUSE_NO_AUTO_UPDATE", "1")
	n.env = clients.SetUniqueEnv(n.env, "MUSE_LOGIN", "0")
	return n.run(ctx, agentMuse, []string{"usage", "--json"}, stdout)
}

func (n *nativeCredential) run(ctx context.Context, binary string, args []string, stdout io.Writer) error {
	return n.runWithStderr(ctx, binary, args, stdout, nil)
}

func (n *nativeCredential) runWithStderr(ctx context.Context, binary string, args []string, stdout, stderr io.Writer) error {
	cmd, err := n.command(binary, args)
	if err != nil {
		return err
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	wait, err := startNativeRenewal(ctx, cmd, nil)
	if err != nil {
		return err
	}
	return wait()
}

func isCompletedProcess(err error) bool {
	if err == nil {
		return true
	}
	// A joined error can include a cleanup failure; require a plain normal exit.
	exit, ok := err.(*exec.ExitError)
	return ok && exit.Exited()
}

func renewalCompleted(agent string, ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if errors.Is(err, errRefreshExpired) || errors.Is(err, errRefreshRevoked) {
		return true
	}
	switch agent {
	case agentGrok, agentAntigravity, agentMuse:
		return isCompletedProcess(err)
	default:
		if err == nil {
			return true
		}
		var execErr *exec.Error
		var pathErr *os.PathError
		var cleanupErr *ownedprocess.CleanupError
		if errors.As(err, &execErr) || errors.As(err, &pathErr) || errors.As(err, &cleanupErr) ||
			errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && !exitErr.Exited() {
			return false
		}
		return true
	}
}

// Let a provider finish writing a rotated credential before the owned process
// group is forcibly stopped. The operation itself stops at ctx's deadline.
func startNativeRenewal(ctx context.Context, cmd *exec.Cmd, stop func()) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	child, cancel := context.WithCancel(context.WithoutCancel(ctx))
	wait, err := ownedprocess.Start(child, cmd)
	if err != nil {
		cancel()
		return nil, err
	}
	stopOnCancel := context.AfterFunc(ctx, func() {
		if stop != nil {
			stop()
		}
		time.AfterFunc(nativeRenewalGrace, cancel)
	})
	return func() error {
		defer cancel()
		defer stopOnCancel()
		return wait()
	}, nil
}

var (
	errRefreshRevoked   = errors.New("native renewal rejected a revoked grant")
	errRefreshExpired   = errors.New("native renewal rejected an expired grant")
	errRefreshTransient = errors.New("native renewal hit a transient verification error")
)

func refreshAntigravity(ctx context.Context, n *nativeCredential, root string) error {
	n.env = antigravity.ConfigureEnvironment(n.env)
	var stderr cappedWriter
	err := n.runWithStderr(ctx, "agy", []string{"--gemini_dir=" + filepath.Join(root, ".agy"), "models"}, nil, &stderr)
	if ctx.Err() != nil || err == nil || !isCompletedProcess(err) {
		return err
	}
	if rejection := antigravityRefreshRejection(string(stderr.Bytes())); rejection != nil {
		return rejection
	}
	return err
}

func (n nativeCredential) verifyAntigravityLogin(ctx context.Context, root string) error {
	n.cleanNetworkEnv()
	n.env = antigravity.ConfigureEnvironment(n.env)
	var stderr cappedWriter
	err := n.runWithStderr(ctx, "agy", []string{"--gemini_dir=" + filepath.Join(root, ".agy"), "login", "--status"}, nil, &stderr)
	if ctx.Err() != nil || err == nil || !isCompletedProcess(err) {
		return err
	}
	if rejection := antigravityRefreshRejection(string(stderr.Bytes())); rejection != nil {
		return rejection
	}
	return err
}

func antigravityRefreshRejection(stderr string) error {
	lower := strings.ToLower(stderr)
	switch {
	case strings.Contains(lower, "saved credentials are expired or revoked"),
		strings.Contains(lower, `oauth2: "invalid_grant"`):
		return errRefreshExpired
	case strings.Contains(lower, "could not verify saved credentials"):
		return errRefreshTransient
	default:
		return nil
	}
}

func refreshCodex(ctx context.Context, n *nativeCredential) error {
	cmd, err := n.command(agentCodex, []string{"app-server"})
	if err != nil {
		return err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer func() { _ = stdin.Close() }()
	stdout, childOutput, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() { _ = stdout.Close(); _ = childOutput.Close() }()
	cmd.Stdout = childOutput
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	wait, err := startNativeRenewal(callCtx, cmd, func() { _ = stdin.Close() })
	if err != nil {
		return err
	}
	_ = childOutput.Close()
	defer func() {
		_ = stdin.Close()
		cancel()
		_ = wait()
	}()
	stopClose := context.AfterFunc(ctx, func() { _ = stdout.Close(); _ = stdin.Close() })
	defer stopClose()
	const initialize = `{"id":1,"method":"initialize","params":{"clientInfo":{"name":"agent_layer_quota","version":"1"}}}`
	const accountRead = `{"method":"initialized"}` + "\n" + `{"id":2,"method":"account/read","params":{"refreshToken":true}}`
	decoder := json.NewDecoder(io.LimitReader(stdout, maxPayloadSize))
	for i, frame := range []string{initialize, accountRead} {
		if _, err := io.WriteString(stdin, frame+"\n"); err != nil {
			return err
		}
		for {
			var reply struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Result *struct {
					Account            json.RawMessage `json:"account"`
					RequiresOpenAIAuth bool            `json:"requiresOpenaiAuth"`
				} `json:"result"`
				Error *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := decoder.Decode(&reply); err != nil {
				return err
			}
			if reply.Method != "" || len(reply.ID) != 1 || reply.ID[0] != byte('1'+i) {
				continue
			}
			if reply.Error != nil {
				if i == 1 {
					if rejection := codexRefreshRejection(reply.Error.Message); rejection != nil {
						return rejection
					}
				}
				return errors.New("native Codex rejected the renewal request")
			}
			if i == 1 && reply.Result != nil && reply.Result.RequiresOpenAIAuth && rawJSONAbsent(reply.Result.Account) {
				return errRefreshExpired
			}
			break
		}
	}
	return nil
}

func codexRefreshRejection(message string) error {
	message = strings.ToLower(message)
	switch {
	case strings.Contains(message, "refresh token was revoked"), strings.Contains(message, "refresh token has been invalidated"):
		return errRefreshRevoked
	case strings.Contains(message, "refresh token has expired"), strings.Contains(message, "refresh token was already used"),
		strings.Contains(message, "you have since logged out or signed in to another account"):
		return errRefreshExpired
	default:
		return nil
	}
}
