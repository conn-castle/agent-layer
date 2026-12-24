package agentoptions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/antigravity"
	"github.com/conn-castle/agent-layer/internal/clients/claude"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/clients/muse"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

const discoveryTimeout = 10 * time.Second
const maxDiscoveryBytes = 2 * 1024 * 1024
const agentAntigravity = "antigravity"
const antigravityBinary = "agy"
const modelsCommand = "models"
const initializeMethod = "initialize"
const methodKey = "method"
const paramsKey = "params"
const jsonRPCKey = "jsonrpc"
const initializedMethod = "initialized"
const clientNameKey = "name"

var startOwnedProcess = ownedprocess.Start

var errGrokUnauthenticated = errors.New("harness is not authenticated; sign in using al grok")

// HasModelDiscovery reports whether the installed harness can supply a catalog.
func HasModelDiscovery(agent string) bool {
	return slices.Contains([]string{agentAntigravity, agentClaude, agentCodex, agentCopilotCLI, agentGrok, agentMuse}, agent)
}

// RefreshClaudeCredentials initializes Claude's print protocol and waits for
// its credential-safe shutdown. Env is the already resolved launch environment.
func RefreshClaudeCredentials(ctx context.Context, dir string, env []string, grace time.Duration) error {
	request := DiscoveryRequest{Context: ctx, Env: env, LookPath: exec.LookPath, workDir: dir, shutdownGrace: grace}
	_, err := discoverCommandModels(agentClaude, request, nil, nil)
	return err
}

// DiscoverModels queries the harness without sync or inference. It uses the same
// project environment and provider configuration helpers as launch and dispatch.
// A returned catalog describes selectable models, not guaranteed account access.
func DiscoverModels(agent string, req DiscoveryRequest) ([]string, error) {
	if !HasModelDiscovery(agent) {
		return nil, fmt.Errorf("model discovery is not supported for %s", agent)
	}
	if req.Env == nil {
		req.Env = os.Environ()
	}
	req.Env = slices.Clone(req.Env)
	effectiveEnv := req.Env
	if req.Project != nil {
		effectiveEnv = clients.BuildEnv(effectiveEnv, req.Project.Env, nil)
	}
	if offline, _ := clients.GetEnv(effectiveEnv, versiondispatch.EnvNoNetwork); strings.TrimSpace(offline) != "" {
		return nil, fmt.Errorf("model discovery disabled by %s", versiondispatch.EnvNoNetwork)
	}
	var projectEnv map[string]string
	if req.Project != nil {
		projectEnv = req.Project.Env
	}
	useAPIKey := req.Project != nil && config.UsesAPIKeyAuth(req.Project.Config, agent)
	var apiKey string
	if useAPIKey {
		var keyErr error
		apiKey, keyErr = config.ResolveAgentAPIKey(agent, req.Env, req.Project.Env)
		if keyErr != nil {
			return nil, fmt.Errorf("%s model discovery: %w", agent, keyErr)
		}
	}
	secrets := config.CollectAPIKeySecrets(req.Env, projectEnv, apiKey)
	if req.LookPath == nil {
		req.LookPath = exec.LookPath
	}
	if req.Context == nil {
		req.Context = context.Background()
	}
	if req.Timeout <= 0 {
		req.Timeout = discoveryTimeout
	}
	ctx, cancel := context.WithTimeout(req.Context, req.Timeout)
	defer cancel()
	req.Context = ctx
	var models []string
	var err error
	var grokLogin grokLoginState
	if agent == agentClaude && req.Cleanup != nil {
		models, err = discoverClaudeModelsInBackground(req)
	} else {
		models, err = discoverCommandModels(agent, req, nil, &grokLogin)
	}
	if errors.Is(err, errGrokUnauthenticated) && ownedCleanupError(err) == nil {
		if useAPIKey {
			envVar, _ := config.AgentAPIKeyEnvVar(agentGrok)
			err = fmt.Errorf("harness rejected API key authentication; verify %s for agents.grok.auth_method = %q", envVar, config.AuthMethodAPIKey)
		} else {
			// Grok prints its authentication status before it silently refreshes an
			// expired session, so a second run reports the refresh the first persisted.
			models, err = discoverCommandModels(agent, req, nil, nil)
			if errors.Is(err, errGrokUnauthenticated) && ownedCleanupError(err) == nil && grokLogin.known {
				after := inspectGrokLoginFile(grokLogin.path)
				if after.known {
					err = &grokLoginError{grokLoginState: grokLogin, removed: !after.stored, cause: err}
				}
			}
		}
	}
	if err != nil {
		err = redactDiscoveryError(err, secrets...)
	}
	// Claude captures the lookup deadline at its reply, then preserves native
	// shutdown errors even if graceful cleanup outlasts that deadline.
	if ctx.Err() != nil && agent != agentClaude {
		ctxErr := ctx.Err()
		if cleanupErr := ownedCleanupError(err); cleanupErr != nil {
			ctxErr = errors.Join(ctxErr, cleanupErr)
		}
		return nil, fmt.Errorf("%s model discovery: %w", agent, redactDiscoveryError(ctxErr, secrets...))
	}
	if err != nil {
		return nil, fmt.Errorf("%s model discovery: %w", agent, err)
	}
	if agent != agentClaude {
		models, err = normalizeModels(agent, models)
		if err != nil {
			return nil, redactDiscoveryError(err, secrets...)
		}
	}
	for _, model := range models {
		if config.ContainsAnySecret(model, secrets) {
			return nil, fmt.Errorf("%s model discovery returned a model name containing a configured API key", agent)
		}
	}
	return models, nil
}

func discoverClaudeModelsInBackground(req DiscoveryRequest) ([]string, error) {
	finish, err := req.Cleanup.begin()
	if err != nil {
		return nil, err
	}
	type reply struct {
		models []string
		err    error
	}
	ready := make(chan reply)
	go func() {
		delivered := false
		var shutdownErr error
		models, err := discoverCommandModels(agentClaude, req, &claudeProbeObserver{
			ready: func(models []string) {
				select {
				case ready <- reply{models: models}:
					delivered = true
				case <-req.Context.Done():
				}
			},
			shutdown: func(err error) { shutdownErr = err },
		}, nil)
		if !delivered {
			// A failed lookup is reported once. If the caller already timed
			// out, retain native shutdown failures for the cleanup owner.
			select {
			case ready <- reply{models, err}:
				finish(nil)
				return
			case <-req.Context.Done():
			}
		}
		if shutdownErr != nil {
			shutdownErr = fmt.Errorf("claude model discovery shutdown: %w", shutdownErr)
		}
		finish(shutdownErr)
	}()
	select {
	case response := <-ready:
		return response.models, response.err
	case <-req.Context.Done():
		return nil, req.Context.Err()
	}
}

type claudeProbeObserver struct {
	ready    func([]string)
	shutdown func(error)
}

// ParseModelCommandOutput validates native non-protocol model output. Remote
// executors can transport the bytes without maintaining a second model parser.
func ParseModelCommandOutput(agent string, output []byte) ([]string, error) {
	if len(output) > maxDiscoveryBytes {
		return nil, errors.New("model discovery output exceeded size limit")
	}
	var models []string
	var err error
	switch agent {
	case agentAntigravity:
		models, err = readAntigravityModels(output, false)
	case agentGrok:
		models, err = readGrokModels(bytes.NewReader(output))
	default:
		return nil, fmt.Errorf("%s requires protocol model discovery", agent)
	}
	if err != nil {
		return nil, fmt.Errorf("%s model discovery: %w", agent, err)
	}
	return normalizeModels(agent, models)
}

func normalizeModels(agent string, models []string) ([]string, error) {
	result := make([]string, 0, len(models))
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" || strings.ContainsAny(model, "\r\n\t") {
			return nil, fmt.Errorf("%s model discovery returned an invalid model", agent)
		}
		if !slices.Contains(result, model) {
			result = append(result, model)
		}
	}
	if len(result) == 0 {
		if agent == agentMuse {
			return nil, errors.New("muse model/list returned an empty catalog; this Muse build does not expose model suggestions through MSP")
		}
		return nil, fmt.Errorf("%s model discovery returned no models", agent)
	}
	return result, nil
}

func discoveryCommand(agent string, req DiscoveryRequest) (*exec.Cmd, string, error) {
	binary := agent
	switch agent {
	case agentAntigravity:
		binary = antigravityBinary
	case agentCopilotCLI:
		binary = "copilot"
	}
	// Resolve the binary before provider setup so a missing harness creates no
	// project state such as the Antigravity home.
	path, err := req.LookPath(binary)
	if err != nil {
		return nil, "", err
	}
	var apiKey string
	if req.Project != nil && config.UsesAPIKeyAuth(req.Project.Config, agent) {
		apiKey, err = config.ResolveAgentAPIKey(agent, req.Env, req.Project.Env)
		if err != nil {
			return nil, "", err
		}
	}
	env := slices.Clone(req.Env)
	args := []string{modelsCommand}
	if project := req.Project; project != nil {
		env = clients.BuildEnv(env, project.Env, nil)
		switch agent {
		case agentAntigravity:
			if args, err = antigravity.BaseArgs(project.Root, project.Config); err != nil {
				return nil, "", err
			}
			args = append(args, modelsCommand)
		case agentClaude:
			env = claude.ConfigureEnvironmentForWorkspace(project.Root, project.EffectiveWorkspaceRoot(), env, project.Config.Agents.Claude, nil)
		case agentCodex:
			env = codex.ConfigureEnvironmentForWorkspace(project.Root, project.EffectiveWorkspaceRoot(), env, project.Config.Agents.Codex, nil)
			if err := codex.EnsureSelectedHome(project.Root, env, project.Config.Agents.Codex); err != nil {
				return nil, "", err
			}
		case agentGrok:
			if err := grok.EnsureHome(project.Root); err != nil {
				return nil, "", err
			}
			env = grok.ConfigureEnvironmentForWorkspace(project.Root, project.EffectiveWorkspaceRoot(), env, project.Config.Agents.Grok, nil)
		}
	}
	switch agent {
	case agentAntigravity:
		env = antigravity.ConfigureEnvironment(env)
		if apiKey != "" {
			if args, err = clients.MergeJSONSettingsArg(args, antigravity.APIKeySettingsOverride()); err != nil {
				return nil, "", err
			}
			env = antigravity.ApplyAPIKeyEnv(env, apiKey)
		}
	case agentClaude:
		args = []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
			"--no-session-persistence", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
			"--settings", `{"disableAllHooks":true}`, "--tools", ""}
		if apiKey != "" {
			env = claude.ApplyAPIKeyEnv(env, apiKey)
		}
	case agentCodex:
		args = []string{"app-server"}
		if apiKey != "" {
			args = append(codex.AppServerAPIKeyArgs(), args...)
			env = codex.ApplyAppServerAPIKeyEnv(env)
		}
	case agentCopilotCLI:
		args = []string{"--headless", "--stdio", "--no-auto-update"}
	case agentGrok:
		args = []string{"--no-auto-update", modelsCommand}
		if apiKey != "" {
			grokHome, _ := clients.GetEnv(env, grok.EnvHome)
			env = grok.ApplyAPIKeyEnv(env, grokHome, apiKey)
		}
	case agentMuse:
		args = []string{"serve", "--no-session-log"}
		if apiKey != "" {
			env = muse.ApplyAPIKeyEnv(env, apiKey)
		}
	}
	var cmd *exec.Cmd
	if agent == agentClaude {
		cmd = exec.CommandContext(req.Context, path, args...) // #nosec G204 -- PATH-resolved harness; fixed discovery arguments, no prompt.
		cmd.WaitDelay = req.shutdownGrace
	} else {
		//nolint:noctx // ownedprocess.Start owns cancellation while retaining the leader until cleanup.
		cmd = exec.Command(path, args...) // #nosec G204 -- PATH-resolved harness; fixed discovery arguments, no prompt.
	}
	cmd.Env = env
	cmd.Dir = req.workDir
	if req.Project != nil {
		cmd.Dir = req.Project.EffectiveWorkspaceRoot()
	}
	return cmd, apiKey, nil
}

// grokLoginState records only the selected login file's metadata.
type grokLoginState struct {
	path   string
	stored bool
	known  bool
}

func inspectGrokLogin(cmd *exec.Cmd) grokLoginState {
	// Environ applies exec's duplicate-key rules, matching the child process.
	env := cmd.Environ()
	// API-key presence (even empty) or a non-empty inline session may mean
	// the login file was not Grok's auth source. Keep the generic diagnostic.
	for _, key := range []string{grok.EnvAPIKey, grok.EnvCodeAPIKey} {
		if _, present := clients.GetEnv(env, key); present {
			return grokLoginState{}
		}
	}
	if auth, _ := clients.GetEnv(env, grok.EnvAuth); auth != "" {
		return grokLoginState{}
	}
	path, _ := clients.GetEnv(env, grok.EnvAuthPath)
	if path == "" {
		home, _ := clients.GetEnv(env, grok.EnvHome)
		if home == "" {
			userHome, _ := clients.GetEnv(env, "HOME")
			if userHome == "" {
				return grokLoginState{}
			}
			home = userHome + string(os.PathSeparator) + ".grok"
		}
		path = home + string(os.PathSeparator) + "auth.json"
	}
	if !filepath.IsAbs(path) {
		if cmd.Dir != "" {
			path = cmd.Dir + string(os.PathSeparator) + path
		}
		parent, leaf := filepath.Split(path)
		if parent == "" {
			parent = "."
		}
		// Resolve the parent only: retain the login entry for both snapshots,
		// including when it is a symlink. Never clean away symlink/.. pairs.
		parent = clients.ResolveHome(parent)
		path = strings.TrimRight(parent, string(os.PathSeparator)) + string(os.PathSeparator) + leaf
		if !filepath.IsAbs(parent) {
			return grokLoginState{}
		}
	}
	return inspectGrokLoginFile(path)
}

func inspectGrokLoginFile(path string) grokLoginState {
	info, err := os.Stat(path) // Metadata only; follow symlinks without opening credentials.
	if err == nil && info.Mode().IsRegular() {
		return grokLoginState{path: path, stored: true, known: true}
	}
	if os.IsNotExist(err) {
		// Stat also reports not-exist for dangling symlinks. Those do not prove
		// the login entry was absent, so retain the generic diagnostic.
		if _, linkErr := os.Lstat(path); os.IsNotExist(linkErr) {
			return grokLoginState{path: path, known: true}
		}
	}
	return grokLoginState{}
}

type grokLoginError struct {
	grokLoginState
	removed bool
	cause   error
}

func (e *grokLoginError) Error() string {
	// Bound the escaped diagnostic, including control bytes and invalid UTF-8.
	path := strconv.QuoteToASCII(e.path)
	if len(path) > 512 {
		// Shorten at raw rune boundaries so quoted escapes remain complete.
		end := 0
		for next := range e.path {
			if len(strconv.QuoteToASCII(e.path[:next]))+len("...") > 512 {
				break
			}
			end = next
		}
		path = strconv.QuoteToASCII(e.path[:end]) + "..."
	}
	if !e.stored {
		return fmt.Sprintf("harness is not authenticated; no Grok login file was present at %s before discovery; sign in using al grok", path)
	}
	if e.removed {
		return fmt.Sprintf("harness is not authenticated; the Grok login file present at %s before discovery was removed during lookup; sign in again using al grok", path)
	}
	return fmt.Sprintf("harness is not authenticated although a Grok login file was present at %s before discovery; run al grok to let Grok refresh it or sign in again", path)
}

func (e *grokLoginError) Unwrap() error { return e.cause }

func discoverCommandModels(agent string, req DiscoveryRequest, observer *claudeProbeObserver, grokLogin *grokLoginState) (models []string, resultErr error) {
	// Long-lived protocol servers have their owned group stopped and joined after
	// their reply. Claude uses EOF and waits for its credential-safe shutdown.
	ctx, cancel := context.WithCancel(req.Context)
	defer cancel()
	req.Context = ctx
	cmd, apiKey, err := discoveryCommand(agent, req)
	if err != nil {
		return nil, err
	}
	if agent == agentGrok && grokLogin != nil {
		*grokLogin = inspectGrokLogin(cmd)
	}
	// Own this pipe: Claude's Wait must observe native exit independently of any
	// descendant that inherited stdout, and an owned reap must not discard
	// buffered replies by closing the reader.
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer func() { _ = stdout.Close(); _ = stdoutWriter.Close() }()
	cmd.Stdout = stdoutWriter
	// agy models takes no input, so it keeps the null-device stdin of a nil cmd.Stdin.
	var stdin io.WriteCloser
	var stdinReader *os.File
	if agent == agentClaude {
		if stdin, err = cmd.StdinPipe(); err != nil {
			return nil, err
		}
		// EOF enters Claude's graceful shutdown, which waits for a held OAuth
		// refresh before exiting. SIGKILL can spend the refresh token before its
		// replacement is saved. Use EOF on cancellation too. Model discovery
		// waits for native exit, while the quota probe supplies a bounded grace.
		cmd.Cancel = func() error {
			if err := stdin.Close(); errors.Is(err, os.ErrClosed) {
				return os.ErrProcessDone
			} else {
				return err
			}
		}
	} else if agent != agentAntigravity {
		var writer *os.File
		stdinReader, writer, err = os.Pipe()
		if err != nil {
			return nil, err
		}
		defer func() { _ = stdinReader.Close(); _ = writer.Close() }()
		cmd.Stdin, stdin = stdinReader, writer
	}
	closeStdin := func() {
		if stdin != nil {
			_ = stdin.Close()
		}
	}
	var waitProcess func() error
	if agent == agentClaude {
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		_ = stdoutWriter.Close()
		waitProcess = claudeProcessWait(ctx, cmd, stdout)
	} else {
		waitProcess, err = startOwnedProcess(ctx, cmd)
		_ = stdoutWriter.Close()
		if stdinReader != nil {
			_ = stdinReader.Close()
		}
		if err != nil {
			return nil, err
		}
	}
	stopClose := context.AfterFunc(ctx, func() {
		closeStdin()
		if agent != agentClaude {
			_ = stdout.Close()
		}
	})
	defer stopClose()
	waited := false
	defer func() {
		closeStdin()
		cancel()
		if !waited {
			// Discovery cancelled the server itself, so only a failed stop is reported.
			if cleanupErr := ownedCleanupError(waitProcess()); cleanupErr != nil {
				models, resultErr = nil, errors.Join(resultErr, cleanupErr)
			}
		}
	}()
	reader := &io.LimitedReader{R: stdout, N: maxDiscoveryBytes + 1}
	if agent == agentAntigravity {
		output, err := io.ReadAll(reader)
		if err != nil {
			return nil, err
		}
		if reader.N == 0 {
			return nil, errors.New("agy models output exceeded size limit")
		}
		err = waitProcess()
		waited = true
		if err != nil {
			return nil, err
		}
		models, err := readAntigravityModels(output, req.ConfigValues)
		if err != nil {
			return nil, err
		}
		if len(models) == 0 {
			return nil, errors.New("agy models returned no model options")
		}
		return models, nil
	}
	if agent == agentGrok {
		// An unauthenticated status still waits for exit: killing Grok early would
		// abort the session refresh that the retry depends on. That status also
		// outranks the exit status, which a failed refresh may make nonzero.
		models, err := readGrokModels(reader)
		if err != nil && !errors.Is(err, errGrokUnauthenticated) {
			return nil, err
		}
		if reader.N == 0 {
			return nil, errors.New("model discovery output exceeded size limit")
		}
		waited = true
		if waitErr := waitProcess(); waitErr != nil && (err == nil || ownedCleanupError(waitErr) != nil) {
			return nil, errors.Join(err, waitErr)
		}
		return models, err
	}
	if agent == agentCopilotCLI {
		return readCopilotModels(reader, stdin)
	}
	decoder, encoder := json.NewDecoder(reader), json.NewEncoder(stdin)
	if agent == agentMuse {
		return readMuseModels(decoder, encoder)
	}
	if agent == agentClaude {
		models, err := readClaudeModels(decoder, encoder)
		if err == nil {
			models, err = normalizeModels(agentClaude, models)
		}
		// The lookup deadline ends at the reply, not at native shutdown.
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		closeStdin()
		if observer != nil && err == nil {
			observer.ready(models)
		}
		// Drain after success or a protocol error so shutdown cannot block on
		// a full stdout pipe while credential persistence is still running.
		drainErr, waitErr := waitForClaudeExit(waitProcess, stdout)
		waited = true
		if ctx.Err() != nil && errors.Is(waitErr, ctx.Err()) {
			waitErr = nil
		}
		if observer != nil {
			observer.shutdown(errors.Join(drainErr, waitErr))
		}
		if err != nil {
			return nil, errors.Join(err, drainErr, waitErr)
		}
		if shutdownErr := errors.Join(drainErr, waitErr); shutdownErr != nil {
			return nil, shutdownErr
		}
		return models, nil
	}
	return readCodexModels(decoder, encoder, apiKey)
}

// ownedCleanupError returns a failed stop proof from an owned wait result, if any.
func ownedCleanupError(err error) error {
	var cleanupErr *ownedprocess.CleanupError
	if errors.As(err, &cleanupErr) {
		return cleanupErr
	}
	return nil
}

func redactDiscoveryError(err error, secrets ...string) error {
	if err == nil || len(secrets) == 0 {
		return err
	}
	orig := err.Error()
	redacted := config.RedactSecrets(orig, secrets...)
	if redacted == orig {
		return err
	}
	return errors.New(redacted)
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

func readMuseModels(decoder *json.Decoder, encoder *json.Encoder) ([]string, error) {
	if err := encoder.Encode(map[string]any{jsonRPCKey: copilotJSONRPCVersion, "id": 1, methodKey: initializeMethod, paramsKey: map[string]any{"clientInfo": map[string]string{clientNameKey: "agent_layer", "version": "0.0.0"}}}); err != nil {
		return nil, err
	}
	// JSON-RPC permits notifications and unrelated messages before the
	// matching response, so read until the expected id arrives instead of
	// assuming the next message answers this request.
	var init map[string]any
	for {
		init = nil
		if err := decoder.Decode(&init); err != nil {
			return nil, err
		}
		if id, ok := init["id"]; !ok || id == nil || fmt.Sprint(id) != "1" {
			continue
		}
		break
	}
	if init["error"] != nil {
		return nil, fmt.Errorf("muse initialize failed: %v", init["error"])
	}
	if err := encoder.Encode(map[string]any{jsonRPCKey: copilotJSONRPCVersion, methodKey: initializedMethod}); err != nil {
		return nil, err
	}
	if err := encoder.Encode(map[string]any{jsonRPCKey: copilotJSONRPCVersion, "id": 2, methodKey: "model/list", paramsKey: map[string]any{}}); err != nil {
		return nil, err
	}
	var reply struct {
		ID     any `json:"id"`
		Result struct {
			Models *[]struct {
				ModelID string `json:"modelId"`
			} `json:"models"`
		} `json:"result"`
		Error any `json:"error"`
	}
	for {
		reply = struct {
			ID     any `json:"id"`
			Result struct {
				Models *[]struct {
					ModelID string `json:"modelId"`
				} `json:"models"`
			} `json:"result"`
			Error any `json:"error"`
		}{}
		if err := decoder.Decode(&reply); err != nil {
			return nil, err
		}
		if reply.ID == nil || fmt.Sprint(reply.ID) != "2" {
			continue
		}
		break
	}
	if reply.Error != nil {
		return nil, fmt.Errorf("muse model/list failed: %v", reply.Error)
	}
	if reply.Result.Models == nil {
		return nil, errors.New("muse model/list response omitted result.models")
	}
	models := make([]string, 0, len(*reply.Result.Models))
	for _, row := range *reply.Result.Models {
		models = append(models, row.ModelID)
	}
	return models, nil
}

func readGrokModels(reader io.Reader) ([]string, error) {
	scanner := bufio.NewScanner(reader)
	var models []string
	inModels := false
	unauthenticated := false
	var parseErr error
	// Read to EOF so Grok can finish a silent refresh after its status line.
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.Contains(strings.ToLower(line), "not authenticated") {
			unauthenticated = true
			continue
		}
		if line == "Available models:" {
			inModels = true
			continue
		}
		if !inModels || line == "" {
			continue
		}
		if !strings.HasPrefix(line, "* ") && !strings.HasPrefix(line, "- ") {
			parseErr = errors.New("unrecognized grok models output")
			continue
		}
		value := strings.TrimSpace(strings.TrimSuffix(line[2:], " (default)"))
		models = append(models, value)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if unauthenticated {
		return nil, errGrokUnauthenticated
	}
	if parseErr != nil {
		return nil, parseErr
	}
	return models, nil
}

// readAntigravityModels requires the native slug<TAB>display format so arbitrary
// stdout, such as an authentication message, never becomes a model suggestion.
func readAntigravityModels(output []byte, configValues bool) ([]string, error) {
	scanner := bufio.NewScanner(bytes.NewReader(output))
	models := make([]string, 0)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		slug, label, ok := strings.Cut(line, "\t")
		if !ok || strings.TrimSpace(slug) == "" || strings.TrimSpace(label) == "" || strings.Contains(label, "\t") {
			return nil, errors.New("agy models returned an invalid model row; expected slug<TAB>display name")
		}
		value := slug
		if configValues {
			value = label
		}
		models = append(models, strings.TrimSpace(value))
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return models, nil
}

func readClaudeModels(decoder *json.Decoder, encoder *json.Encoder) ([]string, error) {
	if err := encoder.Encode(map[string]any{"type": "control_request", "request_id": modelsCommand, "request": map[string]any{"subtype": initializeMethod}}); err != nil {
		return nil, err
	}
	for {
		var msg struct {
			Type     string `json:"type"`
			Response struct {
				ID       string `json:"request_id"`
				Subtype  string `json:"subtype"`
				Response struct {
					Models []struct {
						Value string `json:"value"`
					} `json:"models"`
				} `json:"response"`
			} `json:"response"`
		}
		if err := decoder.Decode(&msg); err != nil {
			return nil, fmt.Errorf("read initialization response: %w", err)
		}
		if msg.Type != "control_response" || msg.Response.ID != modelsCommand {
			continue
		}
		if msg.Response.Subtype != "success" {
			return nil, errors.New("harness rejected initialization; check Claude authentication and configuration")
		}
		models := make([]string, 0, len(msg.Response.Response.Models))
		for _, model := range msg.Response.Response.Models {
			models = append(models, model.Value)
		}
		return models, nil
	}
}

func codexRequest(decoder *json.Decoder, encoder *json.Encoder, id int, method string, params any, result any) error {
	if err := encoder.Encode(map[string]any{"id": id, methodKey: method, paramsKey: params}); err != nil {
		return err
	}
	for {
		var msg struct {
			ID     *int            `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := decoder.Decode(&msg); err != nil {
			return fmt.Errorf("read %s response: %w", method, err)
		}
		if msg.ID == nil || *msg.ID != id {
			continue
		}
		if len(msg.Error) > 0 && string(msg.Error) != "null" {
			return fmt.Errorf("harness rejected %s; check Codex authentication and configuration", method)
		}
		return json.Unmarshal(msg.Result, result)
	}
}

func readCodexModels(decoder *json.Decoder, encoder *json.Encoder, apiKey string) ([]string, error) {
	var initialized map[string]any
	if err := codexRequest(decoder, encoder, 1, initializeMethod, map[string]any{"clientInfo": map[string]string{clientNameKey: "agent_layer", "version": "1"}}, &initialized); err != nil {
		return nil, err
	}
	if err := encoder.Encode(map[string]any{methodKey: initializedMethod, paramsKey: map[string]any{}}); err != nil {
		return nil, err
	}
	nextID := 2
	if apiKey != "" {
		var loginResult map[string]any
		if err := codexRequest(decoder, encoder, nextID, "account/login/start", map[string]any{"type": "apiKey", "apiKey": apiKey}, &loginResult); err != nil {
			return nil, err
		}
		nextID++
	}
	var models []string
	cursor := ""
	seen := map[string]bool{}
	for id := nextID; ; id++ {
		params := map[string]any{"includeHidden": false}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Data []struct {
				Model string `json:"model"`
			} `json:"data"`
			NextCursor *string `json:"nextCursor"`
		}
		if err := codexRequest(decoder, encoder, id, "model/list", params, &page); err != nil {
			return nil, err
		}
		for _, model := range page.Data {
			models = append(models, model.Model)
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			return models, nil
		}
		cursor = *page.NextCursor
		if seen[cursor] {
			return nil, errors.New("model/list repeated a pagination cursor")
		}
		seen[cursor] = true
	}
}
