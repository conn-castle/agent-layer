package grok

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
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
	clientgrok "github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/probe"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

const (
	probePrompt              = "Call the " + probe.FixtureToolName + " tool and report exactly what it returns."
	probeRunTimeout          = 45 * time.Second
	maxStreamingJSONLineSize = 16 * 1024 * 1024
	maxProbeOutputBytes      = 32 * 1024 * 1024
	maxProbeVersionBytes     = 64 * 1024
	probeOutputTruncatedMark = "\n[Agent Layer truncated Grok probe output.]\n"
)

type boundedProbeOutput struct {
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

func (w *boundedProbeOutput) Write(data []byte) (int, error) {
	written := len(data)
	if w.truncated {
		return written, nil
	}
	if w.buffer.Len()+len(data) <= w.limit {
		_, _ = w.buffer.Write(data)
		return written, nil
	}

	prefixLimit := w.limit - len(probeOutputTruncatedMark)
	if w.buffer.Len() > prefixLimit {
		w.buffer.Truncate(prefixLimit)
	}
	remaining := prefixLimit - w.buffer.Len()
	if remaining > len(data) {
		remaining = len(data)
	}
	if remaining > 0 {
		_, _ = w.buffer.Write(data[:remaining])
	}
	_, _ = w.buffer.WriteString(probeOutputTruncatedMark)
	w.truncated = true
	return written, nil
}

func (w *boundedProbeOutput) Bytes() []byte {
	return w.buffer.Bytes()
}

// Options configures authentication and secret redaction for a Grok probe run.
type Options struct {
	APIKey        string
	RedactSecrets []string
}

// Probe runs a contained Grok capability probe under tmpRoot. When authHome
// contains Grok credentials, only auth.json is copied into the disposable
// home for the duration of the provider process.
func Probe(ctx context.Context, tmpRoot string, authHome string) (*Result, error) {
	return ProbeWithOptions(ctx, tmpRoot, authHome, Options{})
}

// ProbeWithOptions runs a contained Grok capability probe using opts. When
// opts.APIKey is non-empty, stored subscription credentials in authHome are
// never read or copied.
func ProbeWithOptions(ctx context.Context, tmpRoot string, authHome string, opts Options) (*Result, error) {
	return probeWithOutputLimit(ctx, tmpRoot, authHome, maxProbeOutputBytes, opts)
}

func probeWithOutputLimit(ctx context.Context, tmpRoot string, authHome string, outputLimit int, opts Options) (*Result, error) {
	if tmpRoot == "" {
		return nil, errors.New("grok probe requires a temporary root")
	}
	if outputLimit < len(probeOutputTruncatedMark) {
		return nil, errors.New("grok probe output limit is too small for the truncation marker")
	}
	grokPath, err := exec.LookPath("grok")
	if err != nil {
		return nil, fmt.Errorf("grok probe requires grok on PATH: %w", err)
	}
	probedAt := time.Now().UTC()
	probeDir, err := probe.CreateDir(tmpRoot, "grok", probedAt)
	if err != nil {
		return nil, err
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(probeDir)
		}
	}()

	stageDir, err := probe.CreateStagingDir("grok", tmpRoot)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(stageDir) }()

	stageWorkspaceDir, stageGrokHome, stagePromptPath, stageMarkerPath, err := seedGrokProbeWorkspace(stageDir)
	if err != nil {
		return nil, err
	}
	var authPath string
	if opts.APIKey == "" {
		authPath, err = seedProbeAuthentication(authHome, stageGrokHome)
		if err != nil {
			return nil, err
		}
		if authPath != "" {
			defer func() { _ = os.Remove(authPath) }()
		}
	}

	extraSecrets := append(slices.Clone(opts.RedactSecrets), opts.APIKey)
	if opts.APIKey == "" {
		extraSecrets = append(extraSecrets, os.Getenv(clientgrok.EnvAPIKey), os.Getenv(clientgrok.EnvCodeAPIKey))
	}
	secrets := config.CollectAPIKeySecrets(os.Environ(), nil, extraSecrets...)
	version := config.RedactSecrets(detectGrokVersion(ctx, grokPath), secrets...)
	runCtx, cancel := context.WithTimeout(ctx, probeRunTimeout)
	defer cancel()

	stdout := &boundedProbeOutput{limit: outputLimit}
	stderr := &boundedProbeOutput{limit: outputLimit}
	// #nosec G204 -- grokPath is resolved from exec.LookPath("grok") and is the explicit probe target.
	//nolint:noctx // ownedprocess.Run owns cancellation while retaining the leader until cleanup.
	cmd := exec.Command(grokPath,
		"--no-auto-update",
		"--trust",
		"--sandbox", "workspace",
		"--always-approve",
		"--no-memory",
		"--no-subagents",
		"--output-format", "streaming-json",
		"--prompt-file", stagePromptPath,
	)
	cmd.Dir = stageWorkspaceDir
	var env []string
	if opts.APIKey != "" {
		env = clients.SetEnv(config.WithoutAPIKeyEnvVars(os.Environ()), clientgrok.EnvHome, stageGrokHome)
		env = clientgrok.ApplyAPIKeyEnv(env, stageGrokHome, opts.APIKey)
	} else {
		env = clients.SetEnv(
			config.WithoutAPIKeyEnvVarsExcept(os.Environ(), clientgrok.EnvAPIKey, clientgrok.EnvCodeAPIKey),
			clientgrok.EnvHome,
			stageGrokHome,
		)
	}
	cmd.Env = env
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	start := time.Now()
	runErr := ownedprocess.Run(runCtx, cmd)
	elapsed := time.Since(start)
	exitCode := probe.ExitCode(runErr)
	mcpInvoked := probe.FixtureInvoked(stageMarkerPath)
	if authPath != "" {
		if err := os.Remove(authPath); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("remove disposable grok probe credentials: %w", err)
		}
		authPath = ""
	}

	redactedStdout := []byte(config.RedactSecrets(string(stdout.Bytes()), secrets...))
	redactedStderr := []byte(config.RedactSecrets(string(stderr.Bytes()), secrets...))

	if err := probe.PublishSanitizedDir(stageDir, probeDir, secrets); err != nil {
		return nil, fmt.Errorf("publish sanitized grok probe outputs: %w", err)
	}
	if err := probe.WriteOutputs(probeDir, "grok", redactedStdout, redactedStderr); err != nil {
		return nil, err
	}
	published = true

	result := &Result{
		GrokVersion:      version,
		ProbedAt:         probedAt,
		ProbeDir:         probeDir,
		WorkspaceDir:     filepath.Join(probeDir, "workspace"),
		GrokHomeDir:      filepath.Join(probeDir, "grok-home"),
		ExitCode:         exitCode,
		WallClockSeconds: int(elapsed.Round(time.Second).Seconds()),
		TimedOut:         errors.Is(runErr, context.DeadlineExceeded),
	}
	if runErr != nil {
		result.Error = config.RedactSecrets(runErr.Error(), secrets...)
	}
	overflowed := make([]string, 0, 2)
	if stdout.truncated {
		overflowed = append(overflowed, "stdout")
	}
	if stderr.truncated {
		overflowed = append(overflowed, "stderr")
	}
	if len(overflowed) > 0 {
		overflowErr := fmt.Sprintf("grok probe output exceeded the %d-byte retention limit: %s", outputLimit, strings.Join(overflowed, ", "))
		result.Evidence = append(result.Evidence, overflowErr)
		if result.Error == "" {
			result.Error = overflowErr
		} else {
			result.Error += "; " + overflowErr
		}
	}

	if streamErr := validateStreamingJSON(bytes.NewReader(redactedStdout)); streamErr == nil {
		result.Capabilities.StreamingJSONUsed = true
		result.Evidence = append(result.Evidence, "grok stdout contained a valid streaming-json sequence ending with a completed turn")
	} else {
		redactedStreamErr := config.RedactSecrets(streamErr.Error(), secrets...)
		result.Evidence = append(result.Evidence, "invalid grok streaming-json output: "+redactedStreamErr)
		if result.Error == "" {
			result.Error = redactedStreamErr
		}
	}
	if mcpInvoked {
		result.Capabilities.MCPToolInvoked = true
		result.Evidence = append(result.Evidence, probe.FixtureInvokedEvidence)
	}
	return result, nil
}

// PreferredAuthHome finds an existing login without importing any other Grok
// home state. Explicit GROK_HOME wins, followed by this repo's managed home and
// the default user home.
func PreferredAuthHome(repoRoot string) string {
	candidates := make([]string, 0, 3)
	if value := os.Getenv(clientgrok.EnvHome); value != "" {
		candidates = append(candidates, value)
	}
	if repoRoot != "" {
		candidates = append(candidates, clientgrok.HomeDir(repoRoot))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".grok"))
	}
	seen := map[string]struct{}{}
	for _, candidate := range candidates {
		clean := filepath.Clean(candidate)
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		if info, err := os.Stat(filepath.Join(clean, "auth.json")); err == nil && info.Mode().IsRegular() { // #nosec G703 -- fixed auth.json child of the selected Grok home, not an arbitrary path.
			return clean
		}
	}
	return ""
}

func seedProbeAuthentication(sourceHome string, disposableHome string) (string, error) {
	if sourceHome == "" {
		return "", nil
	}
	source := filepath.Join(sourceHome, "auth.json")
	info, err := os.Stat(source)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect grok probe authentication: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("grok probe authentication must be a regular file: %s", source)
	}
	data, err := os.ReadFile(source) // #nosec G304 -- sourceHome is an explicitly selected Grok home.
	if err != nil {
		return "", fmt.Errorf("read grok probe authentication: %w", err)
	}
	destination := filepath.Join(disposableHome, "auth.json")
	if err := os.WriteFile(destination, data, 0o600); err != nil { // #nosec G703 -- destination is inside the probe-owned disposable home.
		return "", fmt.Errorf("write disposable grok probe authentication: %w", err)
	}
	return destination, nil
}

func validateStreamingJSON(reader io.Reader) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxStreamingJSONLineSize)
	seenEvent := false
	seenEnd := false
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if seenEnd {
			return fmt.Errorf("streaming-json event found after terminal end event on line %d", lineNumber)
		}
		var event map[string]any
		if err := json.Unmarshal(line, &event); err != nil {
			return fmt.Errorf("decode streaming-json line %d: %w", lineNumber, err)
		}
		eventType, ok := event["type"].(string)
		if !ok || eventType == "" {
			return fmt.Errorf("streaming-json line %d has no string type", lineNumber)
		}
		seenEvent = true
		switch eventType {
		case "error":
			return fmt.Errorf("grok streaming-json reported an error event")
		case "end":
			stopReason, _ := event["stopReason"].(string)
			if !clientgrok.IsSuccessfulStopReason(stopReason) {
				return fmt.Errorf("grok streaming-json ended with incompatible stop reason %q", stopReason)
			}
			sessionID, _ := event["sessionId"].(string)
			if sessionID == "" {
				return errors.New("grok streaming-json end event omitted sessionId")
			}
			seenEnd = true
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read grok streaming-json: %w", err)
	}
	if !seenEvent {
		return errors.New("grok streaming-json output was empty")
	}
	if !seenEnd {
		return errors.New("grok streaming-json output omitted a terminal end event")
	}
	return nil
}

func seedGrokProbeWorkspace(probeDir string) (workspaceDir, grokHome, promptPath, markerPath string, err error) {
	workspaceDir = filepath.Join(probeDir, "workspace")
	grokHome = filepath.Join(probeDir, "grok-home")
	markerPath = filepath.Join(workspaceDir, "mcp-tool-invoked.txt")
	promptPath = filepath.Join(probeDir, "prompt.txt")
	for _, dir := range []string{workspaceDir, grokHome, filepath.Join(workspaceDir, ".grok")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", "", "", "", fmt.Errorf("create grok probe workspace: %w", err)
		}
	}

	executable, err := os.Executable()
	if err != nil {
		return "", "", "", "", fmt.Errorf("resolve grok probe MCP fixture command: %w", err)
	}
	config := fmt.Sprintf("[mcp_servers.probe]\ncommand = %q\nargs = [%q]\nenv = { %q = %q }\n",
		executable, probe.FixtureSubcommand, probe.FixtureMarkerEnvVar, markerPath)
	if err := os.WriteFile(filepath.Join(workspaceDir, ".grok", "config.toml"), []byte(config), 0o600); err != nil {
		return "", "", "", "", fmt.Errorf("write grok probe project config: %w", err)
	}
	if err := os.WriteFile(filepath.Join(workspaceDir, "AGENTS.md"), []byte("Probe workspace.\n"), 0o600); err != nil {
		return "", "", "", "", fmt.Errorf("write grok probe AGENTS.md: %w", err)
	}
	if err := os.WriteFile(promptPath, []byte(probePrompt+"\n"), 0o600); err != nil {
		return "", "", "", "", fmt.Errorf("write grok probe prompt: %w", err)
	}

	absWorkspace, err := filepath.Abs(workspaceDir)
	if err != nil {
		return "", "", "", "", fmt.Errorf("resolve grok probe workspace: %w", err)
	}
	canonicalWorkspace, err := filepath.EvalSymlinks(absWorkspace)
	if err != nil {
		return "", "", "", "", fmt.Errorf("resolve grok probe workspace symlinks: %w", err)
	}
	trust := fmt.Sprintf("[folders.%s]\ntrusted = true\ndecided_at = %d\n", tomlpatch.FormatKey(canonicalWorkspace), time.Now().Unix())
	if err := os.WriteFile(filepath.Join(grokHome, "trusted_folders.toml"), []byte(trust), 0o600); err != nil {
		return "", "", "", "", fmt.Errorf("write grok probe trust file: %w", err)
	}
	return workspaceDir, grokHome, promptPath, markerPath, nil
}

func detectGrokVersion(ctx context.Context, grokPath string) string {
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	output := &boundedProbeOutput{limit: maxProbeVersionBytes}
	// #nosec G204 -- grokPath is resolved from exec.LookPath("grok") and is the explicit probe target.
	//nolint:noctx // ownedprocess.Run owns cancellation while retaining the leader until cleanup.
	cmd := exec.Command(grokPath, "--version")
	cmd.Env = config.WithoutAPIKeyEnvVars(os.Environ())
	cmd.Stdout = output
	cmd.Stderr = output
	if err := ownedprocess.Run(runCtx, cmd); err != nil || output.truncated {
		return ""
	}
	return string(bytes.TrimSpace(output.Bytes()))
}
