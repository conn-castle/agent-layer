package providerauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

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
// atomic credential-file replacements. Separate processes can share the same
// login and lock without creating anything in its store.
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

// Reload checks whether an external rotation replaced prior with a fresh token
// for the same account. Without one, it returns prior with the latest login
// expiration so account checks and renewal still use the login that was sent.
func Reload(ctx context.Context, req Request, prior Credential, now func() time.Time) (Credential, bool, Failure) {
	return reloadCredential(ctx, req, prior, now, false)
}

// reloadCredential returns a replacement login and whether its new access token
// is ready to retry the request. Without one, it returns prior with the latest
// login deadline, so account checks and renewal still use the login that was sent.
func reloadCredential(ctx context.Context, req Request, prior Credential, now func() time.Time, afterRenewal bool) (Credential, bool, Failure) {
	next, fail := Load(ctx, req)
	if ctx.Err() != nil {
		return prior, false, contextFailure(ctx)
	}
	// A client can remove a refused login and leave only an API key in use.
	if afterRenewal && (fail.Reason == ReasonMissingCredentials || fail.Reason == ReasonAPIKey) {
		return Credential{}, false, Failure{Status: StatusLoginExpired, Reason: ReasonExpiredCredentials, Reauth: ptr(true)}
	}
	if fail.Status == StatusUnsupported || fail.Status == StatusNonSubscription || fail.Status == StatusAccountMismatch ||
		fail.Status == StatusLoginExpired {
		return next, false, fail
	}
	if fail.Status != "" {
		return prior, false, Failure{}
	}
	if prior.Identity != nil && next.Identity != nil && prior.Identity.ID != "" &&
		next.Identity.ID != "" && prior.Identity.ID != next.Identity.ID {
		return Credential{}, false, Failure{Status: StatusAccountMismatch, Reason: ReasonCredentialScopeMismatch, Reauth: ptr(false)}
	}
	if prior.Account != "" && next.Account != "" && prior.Account != next.Account {
		return Credential{}, false, Failure{Status: StatusAccountMismatch, Reason: ReasonCredentialScopeMismatch, Reauth: ptr(false)}
	}
	if next.token == "" || next.token == prior.token || next.Expired(now()) {
		prior.LoginExpiresAt = next.LoginExpiresAt
		return prior, false, Failure{}
	}
	return next, true, Failure{}
}

// Renew refreshes auth under a directory flock using the provider's native
// non-turn CLI workflow, returning the rotated credential or a sanitized failure.
func Renew(ctx context.Context, req Request, auth Credential, now func() time.Time) (Credential, Failure) {
	return renewCredential(ctx, req, auth, now)
}

func renewCredential(ctx context.Context, req Request, auth Credential, now func() time.Time) (Credential, Failure) {
	expired := auth.AuthenticationFailure(ReasonExpiredCredentials, now())
	if auth.native == nil || !auth.canRenew(now()) {
		next, rotated, fail := reloadCredential(ctx, req, auth, now, false)
		if !rotated && fail.Status == "" {
			fail = expired
		}
		return next, fail
	}
	// For native-renewable logins, any path where renewal cannot run or does not
	// conclude (lock failure, insufficient remaining deadline, missing binary,
	// timeout, or transient error) must report reauth_required as unknown (null),
	// even if the local credential records a future refresh-token expiration.
	expired.Reauth = nil
	release, err := auth.native.lock(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return auth, contextFailure(ctx)
		}
		return auth, expired
	}
	defer release()
	auth, rotated, fail := reloadCredential(ctx, req, auth, now, false)
	if rotated || fail.Status != "" {
		return auth, fail
	}
	// Leave part of the caller's deadline for the actual request.
	budget := nativeRenewalMaxBudget
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		// Avoid starting a token exchange when there is little time for the
		// provider to commit its replacement. Leave time for cleanup and HTTP.
		if remaining < 10*time.Second {
			expired.Retryable, expired.renewal = true, "too little time was left after waiting for the renewal lock"
			return auth, expired
		}
		budget = min(budget, remaining-3*nativeRenewalGrace)
	}
	renewalCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var projectRoot string
	if req.Project != nil {
		projectRoot = req.Project.Root
	}
	err = auth.native.refresh(renewalCtx, req.Agent, projectRoot)
	completed := renewalCompleted(req.Agent, renewalCtx, err)
	auth, rotated, fail = reloadCredential(ctx, req, auth, now, completed)
	if !rotated && fail.Status == "" && completed && req.Agent == agentAntigravity && !errors.Is(err, errRefreshExpired) {
		// `agy models` does not say why sign-in failed; the login status does.
		err = auth.native.antigravity(renewalCtx, projectRoot, "login", "--status")
		completed = renewalCompleted(req.Agent, renewalCtx, err)
		auth, rotated, fail = reloadCredential(ctx, req, auth, now, completed)
	}
	if rotated || fail.Status != "" {
		return auth, fail
	}
	if completed && errors.Is(err, errRefreshRevoked) {
		return auth, Failure{Status: StatusLoginExpired, Reason: ReasonRevokedCredentials, Reauth: ptr(true)}
	}
	if completed && errors.Is(err, errRefreshExpired) {
		return auth, Failure{Status: StatusLoginExpired, Reason: ReasonExpiredCredentials, Reauth: ptr(true)}
	}
	expired.Retryable = renewalCtx.Err() != nil || errors.Is(err, errRefreshTransient)
	// Other errors can quote provider output, so they are not reported.
	switch {
	case renewalCtx.Err() != nil:
		expired.renewal = "the client timed out"
	case errors.Is(err, exec.ErrNotFound):
		expired.renewal = "client executable not found on PATH"
	case errors.Is(err, errRefreshTransient):
		expired.renewal = "the client could not reach the provider"
	}
	return auth, expired
}

// RunMuseUsage runs `muse usage --json` under the credential's flock with
// clean network and non-interactive environment settings. It returns the
// bounded stdout bytes and whether the process exited normally with a
// non-zero status (in which case Muse may still emit structured JSON).
func (c Credential) RunMuseUsage(ctx context.Context) ([]byte, bool, Failure) {
	if c.native == nil {
		return nil, false, unavailable("muse_usage_failed")
	}
	n := *c.native
	release, err := n.lock(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, contextFailure(ctx)
		}
		return nil, false, unavailable("muse_usage_failed")
	}
	defer release()
	n.cleanNetworkEnv()
	var stdout cappedWriter
	err = n.museUsage(ctx, &stdout)
	if ctx.Err() != nil {
		return nil, false, contextFailure(ctx)
	}
	if errors.Is(err, exec.ErrNotFound) {
		return nil, false, unsupportedAuth("muse_cli_unavailable")
	}
	if err != nil {
		// A joined error can include both an exit status and a cleanup failure.
		exit, ok := err.(*exec.ExitError)
		if !ok || !exit.Exited() {
			return nil, false, unavailable("muse_usage_failed")
		}
		return stdout.Bytes(), true, Failure{}
	}
	return stdout.Bytes(), false, Failure{}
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
		return refreshClaude(ctx, n.dir, n.env, nativeRenewalGrace)
	}
	switch agent {
	case agentCodex:
		return refreshCodex(ctx, &n)
	case agentGrok:
		if current, ok := clients.GetEnv(n.env, grok.EnvHome); ok && clients.SamePath(current, grok.HomeDir(root)) {
			if err := grok.EnsureHome(root); err != nil {
				return err
			}
		}
		// Grok's model catalog command completes native sign-in renewal
		// before it exits, even when its catalog reports the old auth state.
		return n.run(ctx, agentGrok, []string{"--no-auto-update", "models"}, nil, nil)
	case agentAntigravity:
		return n.antigravity(ctx, root, "models")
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
	return n.run(ctx, agentMuse, []string{"usage", "--json"}, stdout, nil)
}

func (n *nativeCredential) run(ctx context.Context, binary string, args []string, stdout, stderr io.Writer) error {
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

// renewalCompleted reports whether native renewal ran to a conclusive end, so
// a login that is still missing afterwards is a verdict rather than a gap.
func renewalCompleted(agent string, ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if errors.Is(err, errRefreshExpired) || errors.Is(err, errRefreshRevoked) {
		return true
	}
	if agent != agentClaude && agent != agentCodex {
		return isCompletedProcess(err)
	}
	// Claude and Codex answer in-band, so only a process that could not be
	// started, reached, decoded, or reaped normally leaves the outcome unknown.
	var execErr *exec.Error
	var pathErr *os.PathError
	var cleanupErr *ownedprocess.CleanupError
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &execErr) || errors.As(err, &pathErr) || errors.As(err, &cleanupErr) ||
		errors.As(err, &syntaxErr) || errors.As(err, &typeErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false
	}
	var exitErr *exec.ExitError
	return !errors.As(err, &exitErr) || exitErr.Exited()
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

// antigravity runs an agy subcommand that renews the stored login and maps the
// verdict agy prints when it exits normally without one.
func (n nativeCredential) antigravity(ctx context.Context, root string, args ...string) error {
	n.cleanNetworkEnv()
	n.env = antigravity.ConfigureEnvironment(n.env)
	var stderr cappedWriter
	err := n.run(ctx, "agy", append([]string{"--gemini_dir=" + filepath.Join(root, ".agy")}, args...), nil, &stderr)
	if ctx.Err() != nil || err == nil || !isCompletedProcess(err) {
		return err
	}
	lower := strings.ToLower(string(stderr.Bytes()))
	switch {
	case strings.Contains(lower, "saved credentials are expired or revoked"), strings.Contains(lower, `oauth2: "invalid_grant"`):
		return errRefreshExpired
	case strings.Contains(lower, "could not verify saved credentials"):
		return errRefreshTransient
	}
	return err
}

// refreshClaude initializes Claude's print protocol and shuts it down via stdin
// EOF so an in-flight OAuth refresh commits before exit.
func refreshClaude(ctx context.Context, dir string, env []string, grace time.Duration) error {
	path, err := exec.LookPath(agentClaude)
	if err != nil {
		return err
	}
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--no-session-persistence", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
		"--settings", `{"disableAllHooks":true}`, "--tools", ""}
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- PATH-resolved harness; fixed print-protocol initialization arguments, no prompt.
	cmd.WaitDelay = grace
	cmd.Env = slices.Clone(env)
	cmd.Dir = dir
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() { _ = stdout.Close(); _ = stdoutWriter.Close() }()
	cmd.Stdout = stdoutWriter
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	// EOF enters Claude's graceful shutdown, which waits for a held OAuth
	// refresh before exiting. SIGKILL can spend the refresh token before its
	// replacement is saved. Use EOF on cancellation too, bounded by grace.
	cmd.Cancel = func() error {
		if err := stdin.Close(); errors.Is(err, os.ErrClosed) {
			return os.ErrProcessDone
		} else {
			return err
		}
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = stdoutWriter.Close()
	waitProcess := claudeProcessWait(ctx, cmd, stdout)
	stopClose := context.AfterFunc(ctx, func() { _ = stdin.Close() })
	defer stopClose()

	reader := &io.LimitedReader{R: stdout, N: maxPayloadSize + 1}
	err = readClaudeInitialize(json.NewDecoder(reader), json.NewEncoder(stdin))
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	_ = stdin.Close()
	// Drain after success or a protocol error so shutdown cannot block on
	// a full stdout pipe while credential persistence is still running.
	drainErr, waitErr := waitForClaudeExit(waitProcess, stdout)
	if ctx.Err() != nil && errors.Is(waitErr, ctx.Err()) {
		waitErr = nil
	}
	return errors.Join(err, drainErr, waitErr)
}

func readClaudeInitialize(decoder *json.Decoder, encoder *json.Encoder) error {
	const requestID = "models"
	if err := encoder.Encode(map[string]any{"type": "control_request", "request_id": requestID, "request": map[string]any{"subtype": "initialize"}}); err != nil {
		return err
	}
	for {
		var msg struct {
			Type     string `json:"type"`
			Response struct {
				ID      string `json:"request_id"`
				Subtype string `json:"subtype"`
			} `json:"response"`
		}
		if err := decoder.Decode(&msg); err != nil {
			return fmt.Errorf("read initialization response: %w", err)
		}
		if msg.Type != "control_response" || msg.Response.ID != requestID {
			continue
		}
		if msg.Response.Subtype != "success" {
			return errors.New("harness rejected initialization; check Claude authentication and configuration")
		}
		return nil
	}
}

func claudeProcessWait(ctx context.Context, cmd *exec.Cmd, stdout io.ReadCloser) func() error {
	exited := make(chan struct{})
	var exitErr error
	go func() {
		exitErr = cmd.Wait()
		close(exited)
	}()
	readClosed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(readClosed)
		// Release a parser waiting on inherited stdout only after native exit.
		// Buffered replies remain readable until the lookup is cancelled.
		<-exited
		_ = stdout.Close()
	})
	return func() error {
		<-exited
		if !stop() {
			<-readClosed
		}
		return exitErr
	}
}

func waitForClaudeExit(wait func() error, stdout io.ReadCloser) (drainErr, waitErr error) {
	drained := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, stdout)
		drained <- err
	}()
	waitErr = wait()
	// Claude is now gone, so closing the reader cannot interrupt its
	// credential writes. Descendants need not keep cleanup blocked.
	_ = stdout.Close()
	drainErr = <-drained
	if errors.Is(drainErr, os.ErrClosed) {
		drainErr = nil
	}
	return drainErr, waitErr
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
