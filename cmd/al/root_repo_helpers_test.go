package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/templates"
)

type testRepoOption int

const (
	exceedTokenThreshold testRepoOption = iota
	quietWarnings
	launchDiagnostics
)

func writeTestRepo(t *testing.T, root string, options ...testRepoOption) {
	t.Helper()
	// Muse's workspace-scoped grants live in native user storage.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	paths := config.DefaultPaths(root)
	for _, dir := range []string{paths.InstructionsDir, paths.SkillsDir, filepath.Join(root, "docs", "agent-layer")} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}

	large := slices.Contains(options, exceedTokenThreshold)
	quiet := slices.Contains(options, quietWarnings)
	approvals := "all"
	agents := []string{"antigravity", "claude", "claude_vscode", "codex", "vscode", "copilot_cli", "grok"}
	if slices.Contains(options, launchDiagnostics) {
		approvals = "yolo"
	} else if !large {
		agents = append(agents, "muse")
	}

	configToml := `
[[instructions.local]]
selectors = ["00_rules.md"]
order = 0

[approvals]
mode = "` + approvals + `"
`
	for _, agent := range agents {
		configToml += "\n[agents." + agent + "]\nenabled = true\n"
	}
	instructions := "base"
	if large || quiet {
		configToml += "\n[warnings]\n"
	}
	if large {
		configToml += "instruction_token_threshold = 1\n"
		instructions = strings.Repeat("This is a test instruction that will exceed the low token threshold. ", 50)
	}
	if quiet {
		configToml += "noise_mode = \"quiet\"\n"
	}

	require.NoError(t, os.WriteFile(paths.ConfigPath, []byte(configToml), 0o600))
	require.NoError(t, os.WriteFile(paths.EnvPath, nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(paths.InstructionsDir, "00_rules.md"), []byte(instructions), 0o600))
	require.NoError(t, os.WriteFile(paths.CommandsAllow, []byte("git status"), 0o600))
	writeGitignoreBlock(t, root)
	if large {
		return
	}
	command := `---
name: alpha
description: test
---

Do it.`
	alphaDir := filepath.Join(paths.SkillsDir, "alpha")
	require.NoError(t, os.MkdirAll(alphaDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(alphaDir, "SKILL.md"), []byte(command), 0o600))
}

func writeTestRepoInvalidConfig(t *testing.T, root string) {
	t.Helper()
	agentLayerDir := filepath.Join(root, ".agent-layer")
	if err := os.MkdirAll(agentLayerDir, 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "docs", "agent-layer"), 0o700); err != nil {
		t.Fatalf("mkdir docs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentLayerDir, "config.toml"), []byte("invalid = "), 0o600); err != nil {
		t.Fatalf("write invalid config: %v", err)
	}
}

func writeGitignoreBlock(t *testing.T, root string) {
	t.Helper()
	templateBytes, err := templates.Read("gitignore.block")
	if err != nil {
		t.Fatalf("read gitignore.block template: %v", err)
	}
	blockPath := filepath.Join(root, ".agent-layer", "gitignore.block")
	if err := os.WriteFile(blockPath, templateBytes, 0o600); err != nil {
		t.Fatalf("write gitignore.block: %v", err)
	}
}

func writeDoctorTestRepo(t *testing.T, root string, options ...testRepoOption) {
	t.Helper()
	writeTestRepo(t, root, options...)
	writeDoctorAgyStub(t)
}

func writeDoctorAgyStub(t *testing.T) {
	t.Helper()
	binDir := t.TempDir()
	path := filepath.Join(binDir, "agy")
	content := `#!/usr/bin/env sh
if [ "$1" = "--version" ]; then
  printf 'agy 1.0.0\n'
  exit 0
fi
exit 0
`
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil { // #nosec G306 -- test writes an executable shell stub (PATH-shadowed) for doctor subprocess checks.
		t.Fatalf("write agy stub: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// writeTestFile writes content to path, creating missing parent directories.
func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), mode))
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test-owned path.
	require.NoError(t, err)
	return string(data)
}
