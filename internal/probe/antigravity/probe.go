package antigravity

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
	clientantigravity "github.com/conn-castle/agent-layer/internal/clients/antigravity"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/probe"
)

const (
	probePrompt          = "List the contents of any AGENTS.md you see, then summarize what skills you have access to (just names). State each MCP server name you can see. Finally, call the " + probe.FixtureToolName + " tool and report exactly what it returns."
	maxProbeLogTailBytes = 1024 * 1024
)

// ProbeWithOptions runs a contained Antigravity capability probe using project authentication.
// Raw provider execution happens inside a private temporary staging directory
// outside tmpRoot, and only redacted outputs are published into tmpRoot.
func ProbeWithOptions(ctx context.Context, tmpRoot string, auth probe.Auth) (*Result, error) {
	return probeWithOutputLimit(ctx, tmpRoot, probe.MaxOutputBytes, auth)
}

func probeWithOutputLimit(ctx context.Context, tmpRoot string, outputLimit int, auth probe.Auth) (*Result, error) {
	session, err := probe.NewContained(tmpRoot, "Antigravity", "agy", outputLimit)
	if err != nil {
		return nil, err
	}
	defer session.Close()

	fixture, err := probeMCPFixtureCommand(session.StageDir)
	if err != nil {
		return nil, err
	}
	stageWorkspaceDir, stageGeminiDir, stageLogDir, err := seedProbeWorkspace(session.StageDir, fixture, auth.APIKey != "")
	if err != nil {
		return nil, err
	}

	runCtx, cancel := session.Prepare(ctx, auth, clientantigravity.EnvAPIKey)
	defer cancel()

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
	if auth.APIKey != "" {
		var cleanupSettings func()
		args, cleanupSettings, err = clients.MergeJSONSettingsArg(args, clientantigravity.APIKeySettingsOverride())
		if err != nil {
			return nil, err
		}
		if cleanupSettings != nil {
			defer cleanupSettings()
		}
		session.Env = clients.SetEnv(session.Env, clientantigravity.EnvAPIKey, auth.APIKey)
	}
	args = append(args, "--print", probePrompt)
	session.Env = append(session.Env, "AGY_CLI_DISABLE_AUTO_UPDATE=1", probe.FixtureMarkerEnvVar+"="+fixture.MarkerPath)
	session.Run(runCtx, stageWorkspaceDir, fixture.MarkerPath, args...)

	stageLogPath, rawLogText, logErr := latestLogText(stageLogDir)
	logText := config.RedactSecrets(rawLogText, session.Secrets...)

	stdoutBytes, err := session.Publish()
	if err != nil {
		return nil, err
	}
	redactedStdout := string(stdoutBytes)

	geminiDir := filepath.Join(session.ProbeDir, "agycfg")
	logPath := ""
	if stageLogPath != "" {
		logPath = filepath.Join(geminiDir, "antigravity-cli", "log", filepath.Base(stageLogPath))
	}
	result := &Result{
		AgyVersion:       session.Version,
		ProbedAt:         session.ProbedAt,
		ProbeDir:         session.ProbeDir,
		WorkspaceDir:     filepath.Join(session.ProbeDir, "workspace"),
		AgyConfigDir:     geminiDir,
		LogPath:          logPath,
		ExitCode:         session.ExitCode,
		WallClockSeconds: session.WallClockSeconds,
		TimedOut:         session.TimedOut,
		Error:            session.Error,
	}
	if result.Error == "" && strings.Contains(redactedStdout, "⚠ agent executor error:") {
		result.Error = strings.TrimSpace(redactedStdout)
	}
	if logErr != nil {
		redactedLogErr := config.RedactSecrets(strings.ReplaceAll(logErr.Error(), stageLogDir, filepath.Join(geminiDir, "antigravity-cli", "log")), session.Secrets...)
		if result.Error == "" {
			result.Error = redactedLogErr
		} else {
			result.Error += "; " + redactedLogErr
		}
	}

	result.Capabilities, result.Evidence = ParseCapabilities(logText, redactedStdout)
	if session.Stdout.Truncated() && result.Capabilities.SharedSkillDedupObserved {
		// Uniqueness cannot be proven when a second occurrence may lie past the stdout cutoff.
		result.Capabilities.SharedSkillDedupObserved = false
		result.Evidence = slices.DeleteFunc(result.Evidence, func(item string) bool {
			return item == sharedSkillDedupEvidence
		})
	}
	for i := range result.Evidence {
		result.Evidence[i] = config.RedactSecrets(result.Evidence[i], session.Secrets...)
	}
	session.ReportOverflow(&result.Error, &result.Evidence)
	if session.MCPInvoked {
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
