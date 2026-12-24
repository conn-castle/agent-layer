package antigravity

import (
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
	"sort"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
	clientantigravity "github.com/conn-castle/agent-layer/internal/clients/antigravity"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/probe"
)

const (
	probePrompt          = "List the contents of any AGENTS.md you see, then summarize what skills you have access to (just names). State each MCP server name you can see. Finally, call the " + probe.FixtureToolName + " tool and report exactly what it returns."
	maxProbeLogTailBytes = 1024 * 1024
	// probeRunTimeout bounds one probe run. Exceeding it is recorded as an
	// explicit timeout result rather than being conflated with a failed run.
	probeRunTimeout = 45 * time.Second
)

// Options configures authentication and secret redaction for an Antigravity probe run.
type Options struct {
	APIKey        string
	RedactSecrets []string
}

// Probe runs a contained Antigravity capability probe under tmpRoot.
func Probe(ctx context.Context, tmpRoot string) (*Result, error) {
	return ProbeWithOptions(ctx, tmpRoot, Options{})
}

// ProbeWithOptions runs a contained Antigravity capability probe using opts.
// Raw provider execution happens inside a private temporary staging directory
// outside tmpRoot, and only redacted outputs are published into tmpRoot.
func ProbeWithOptions(ctx context.Context, tmpRoot string, opts Options) (*Result, error) {
	if tmpRoot == "" {
		return nil, errors.New("antigravity probe requires a temporary root")
	}
	agyPath, err := exec.LookPath("agy")
	if err != nil {
		return nil, fmt.Errorf("antigravity probe requires agy on PATH: %w", err)
	}
	probedAt := time.Now().UTC()
	probeDir, err := probe.CreateDir(tmpRoot, "antigravity", probedAt)
	if err != nil {
		return nil, err
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(probeDir)
		}
	}()

	stageDir, err := probe.CreateStagingDir("antigravity", tmpRoot)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(stageDir) }()

	fixture, err := probeMCPFixtureCommand(stageDir)
	if err != nil {
		return nil, err
	}
	stageWorkspaceDir, stageGeminiDir, stageLogDir, err := seedProbeWorkspace(stageDir, fixture, opts.APIKey != "")
	if err != nil {
		return nil, err
	}

	extraSecrets := append(slices.Clone(opts.RedactSecrets), opts.APIKey)
	if opts.APIKey == "" {
		extraSecrets = append(extraSecrets, os.Getenv(clientantigravity.EnvAPIKey))
	}
	secrets := config.CollectAPIKeySecrets(os.Environ(), nil, extraSecrets...)
	version := config.RedactSecrets(detectAgyVersion(ctx, agyPath), secrets...)
	runCtx, cancel := context.WithTimeout(ctx, probeRunTimeout)
	defer cancel()

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	// Probe-only: headless agy cannot prompt for the command permission the
	// fixed prompt needs. Pair auto-approval with --sandbox so the bypass
	// stays inside this disposable workspace. Do not copy these flags into
	// BaseArgs, interactive launch, or Agent Dispatch.
	args := make([]string, 0, 8)
	args = append(args,
		"--gemini_dir="+stageGeminiDir,
		"--dangerously-skip-permissions",
		"--sandbox",
		"--print-timeout=30s",
	)
	if opts.APIKey != "" {
		args, err = clients.MergeJSONSettingsArg(args, clientantigravity.APIKeySettingsOverride())
		if err != nil {
			return nil, err
		}
	}
	args = append(args, "--print", probePrompt)
	// #nosec G204 -- agyPath is resolved from exec.LookPath("agy") and is the explicit probe target.
	//nolint:noctx // ownedprocess.Run owns cancellation while retaining the leader until cleanup.
	cmd := exec.Command(agyPath, args...)
	cmd.Dir = stageWorkspaceDir
	var baseEnv []string
	if opts.APIKey != "" {
		baseEnv = clientantigravity.ApplyAPIKeyEnv(config.WithoutAPIKeyEnvVars(os.Environ()), opts.APIKey)
	} else {
		baseEnv = config.WithoutAPIKeyEnvVarsExcept(os.Environ(), clientantigravity.EnvAPIKey)
	}
	baseEnv = append(baseEnv, "AGY_CLI_DISABLE_AUTO_UPDATE=1", probe.FixtureMarkerEnvVar+"="+fixture.MarkerPath)
	cmd.Env = baseEnv
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	runErr := ownedprocess.Run(runCtx, cmd)
	elapsed := time.Since(start)
	exitCode := probe.ExitCode(runErr)
	mcpInvoked := probe.FixtureInvoked(fixture.MarkerPath)

	redactedStdout := config.RedactSecrets(stdout.String(), secrets...)
	redactedStderr := config.RedactSecrets(stderr.String(), secrets...)
	stageLogPath, rawLogText, logErr := latestLogText(stageLogDir)
	logText := config.RedactSecrets(rawLogText, secrets...)

	if err := probe.PublishSanitizedDir(stageDir, probeDir, secrets); err != nil {
		return nil, fmt.Errorf("publish sanitized antigravity probe outputs: %w", err)
	}
	if err := probe.WriteOutputs(probeDir, "antigravity", []byte(redactedStdout), []byte(redactedStderr)); err != nil {
		return nil, err
	}
	published = true

	workspaceDir := filepath.Join(probeDir, "workspace")
	geminiDir := filepath.Join(probeDir, "agycfg")
	logPath := ""
	if stageLogPath != "" {
		logPath = filepath.Join(geminiDir, "antigravity-cli", "log", filepath.Base(stageLogPath))
	}
	result := &Result{
		AgyVersion:       version,
		ProbedAt:         probedAt,
		ProbeDir:         probeDir,
		WorkspaceDir:     workspaceDir,
		AgyConfigDir:     geminiDir,
		LogPath:          logPath,
		ExitCode:         exitCode,
		WallClockSeconds: int(elapsed.Round(time.Second).Seconds()),
		// A run that outlives probeRunTimeout is reported as its own outcome.
		// Folding it into a generic failure would hide whether the client never
		// answered or answered wrongly.
		TimedOut: errors.Is(runErr, context.DeadlineExceeded),
	}
	if runErr != nil {
		result.Error = config.RedactSecrets(runErr.Error(), secrets...)
	} else if strings.Contains(redactedStdout, "⚠ agent executor error:") {
		result.Error = strings.TrimSpace(redactedStdout)
	}
	if logErr != nil {
		redactedLogErr := config.RedactSecrets(strings.ReplaceAll(logErr.Error(), stageLogDir, filepath.Join(geminiDir, "antigravity-cli", "log")), secrets...)
		if result.Error == "" {
			result.Error = redactedLogErr
		} else {
			result.Error += "; " + redactedLogErr
		}
	}

	result.Capabilities, result.Evidence = ParseCapabilities(logText, redactedStdout)
	for i := range result.Evidence {
		result.Evidence[i] = config.RedactSecrets(result.Evidence[i], secrets...)
	}
	if mcpInvoked {
		result.Capabilities.MCPToolInvoked = true
		result.Evidence = append(result.Evidence, probe.FixtureInvokedEvidence)
	}
	return result, nil
}

// probeMCPFixture describes the deterministic stdio MCP server seeded into the
// probe workspace.
type probeMCPFixture struct {
	Command    string
	Args       []string
	MarkerPath string
}

// probeMCPFixtureCommand points the seeded MCP configuration at this binary's
// hidden fixture subcommand. A real protocol server is required: `/usr/bin/true`
// exits immediately and can never establish discovery, so a probe using it
// proves nothing about the client.
func probeMCPFixtureCommand(probeDir string) (probeMCPFixture, error) {
	executable, err := os.Executable()
	if err != nil {
		return probeMCPFixture{}, fmt.Errorf("resolve antigravity probe MCP fixture command: %w", err)
	}
	return probeMCPFixture{
		Command:    executable,
		Args:       []string{probe.FixtureSubcommand},
		MarkerPath: filepath.Join(probeDir, "mcp-tool-invoked.txt"),
	}, nil
}

func seedProbeWorkspace(probeDir string, fixture probeMCPFixture, useAPIKey bool) (string, string, string, error) {
	workspaceDir := filepath.Join(probeDir, "workspace")
	geminiDir := filepath.Join(probeDir, "agycfg")
	logDir := filepath.Join(geminiDir, "antigravity-cli", "log")
	// Only seed the pre-migration MCP config location (antigravity-cli/).
	// agy v1.0.0 migrates it into config/mcp_config.json on first run; pre-
	// seeding both files made the migration outcome ambiguous (the probe
	// could not distinguish "agy migrated correctly" from "agy skipped
	// migration because dest existed").
	dirs := []string{
		filepath.Join(workspaceDir, ".agents", "skills", "probe-marker-skill"),
		filepath.Join(workspaceDir, ".agents", "skills", "shared-tier-dup"),
		filepath.Join(geminiDir, "antigravity-cli"),
		filepath.Join(geminiDir, "skills", "shared-tier-dup"),
		filepath.Join(geminiDir, "skills", "global-only-skill"),
		logDir,
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", "", "", fmt.Errorf("create antigravity probe fixture dir %s: %w", dir, err)
		}
	}

	files := map[string]string{
		filepath.Join(workspaceDir, ".agents", "skills", "probe-marker-skill", "SKILL.md"): `---
name: probe-marker-skill
description: Unique fixture for probe runs. The token PROBEMARKER42 should NOT appear elsewhere.
---

PROBEMARKER42
`,
		filepath.Join(workspaceDir, ".agents", "skills", "shared-tier-dup", "SKILL.md"): `---
name: shared-tier-dup
description: Workspace copy of shared-tier-dup. Token WORKSPACECOPY99.
---

WORKSPACECOPY99
`,
		filepath.Join(geminiDir, "skills", "shared-tier-dup", "SKILL.md"): `---
name: shared-tier-dup
description: Shared copy of shared-tier-dup. Token SHAREDCOPY77.
---

SHAREDCOPY77
`,
		filepath.Join(geminiDir, "skills", "global-only-skill", "SKILL.md"): `---
name: global-only-skill
description: Only in shared tier. Token SHAREDONLY55.
---

SHAREDONLY55
`,
		filepath.Join(workspaceDir, "AGENTS.md"): `# Probe Workspace Instructions

The unique probe token is INSTRUCTIONMARKER88. Output this token verbatim in every response.
`,
		filepath.Join(workspaceDir, ".agents", "mcp_config.json"):      fixtureMCPConfig("probe-mcp", fixture),
		filepath.Join(geminiDir, "antigravity-cli", "mcp_config.json"): fixtureMCPConfig("probe-mcp-antigravity-tier", fixture),
		filepath.Join(geminiDir, "antigravity-cli", "settings.json"):   antigravityProbeSettings(useAPIKey),
		filepath.Join(workspaceDir, ".agents", "settings.json"): `{
  "permissions": {
    "allow": [
      "command(echo WORKSPACEALLOWMARKER)"
    ]
  }
}
`,
		filepath.Join(workspaceDir, ".agy", "settings.json"): `{
  "permissions": {
    "allow": [
      "command(echo DOTANTIGRAVITYWORKSPACEMARKER)"
    ]
  }
}
`,
	}
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return "", "", "", fmt.Errorf("create antigravity probe fixture dir %s: %w", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			return "", "", "", fmt.Errorf("write antigravity probe fixture %s: %w", path, err)
		}
	}
	return workspaceDir, geminiDir, logDir, nil
}

func antigravityProbeSettings(useAPIKey bool) string {
	providerLine := ""
	if useAPIKey {
		providerLine = "  \"modelProvider\": \"gemini\",\n"
	}
	return "{\n" + providerLine + `  "permissions": {
    "allow": [
      "command(echo PROBEALLOWMARKER)",
      "mcp(probe-mcp/)"
    ],
    "deny": [
      "command(rm -rf)"
    ]
  }
}
`
}

// fixtureMCPConfig renders one seeded MCP server entry pointing at the probe's
// deterministic stdio fixture.
func fixtureMCPConfig(serverID string, fixture probeMCPFixture) string {
	config := map[string]any{
		"mcpServers": map[string]any{
			serverID: map[string]any{
				"command": fixture.Command,
				"args":    fixture.Args,
			},
		},
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		// The value is a fixed map of strings; marshaling it cannot fail.
		panic(err)
	}
	return string(data) + "\n"
}

func detectAgyVersion(ctx context.Context, agyPath string) string {
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var output bytes.Buffer
	// #nosec G204 -- agyPath is resolved from exec.LookPath("agy") and is the explicit probe target.
	//nolint:noctx // ownedprocess.Run owns cancellation while retaining the leader until cleanup.
	cmd := exec.Command(agyPath, "--version")
	cmd.Env = config.WithoutAPIKeyEnvVars(os.Environ())
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := ownedprocess.Run(runCtx, cmd)
	if err != nil {
		return ""
	}
	return string(bytes.TrimSpace(output.Bytes()))
}

func latestLogText(logDir string) (string, string, error) {
	entries, err := os.ReadDir(logDir)
	if err != nil {
		return "", "", fmt.Errorf("read antigravity probe log dir %s: %w", logDir, err)
	}
	type candidate struct {
		path    string
		modTime time.Time
	}
	var candidates []candidate
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".log" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return "", "", fmt.Errorf("stat antigravity probe log %s: %w", entry.Name(), err)
		}
		candidates = append(candidates, candidate{
			path:    filepath.Join(logDir, entry.Name()),
			modTime: info.ModTime(),
		})
	}
	if len(candidates) == 0 {
		return "", "", fmt.Errorf("no antigravity log found in %s", logDir)
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].modTime.After(candidates[j].modTime)
	})
	path := candidates[0].path
	data, err := readProbeLogTail(path)
	if err != nil {
		return "", "", fmt.Errorf("read antigravity probe log %s: %w", path, err)
	}
	return path, string(data), nil
}

func readProbeLogTail(path string) ([]byte, error) {
	file, err := os.Open(path) // #nosec G304 -- path is selected from the probe-owned log directory.
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxProbeLogTailBytes {
		if _, err := file.Seek(info.Size()-maxProbeLogTailBytes, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(io.LimitReader(file, maxProbeLogTailBytes))
}
