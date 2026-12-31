package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/install"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
)

func canonicalPath(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// upgradeTestDeps stubs install and sync for a temporary project with no config.
func upgradeTestDeps(t *testing.T, interactive bool) (cliDeps, string) {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".agent-layer"), 0o700))
	deps := defaultCLIDeps()
	deps.isTerminal = func() bool { return interactive }
	deps.installRun = func(string, install.Options) error { return nil }
	deps.syncRun = func(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }
	return deps, root
}

// newTestUpgradePrompter builds the upgrade prompter with input as stdin and
// returns the buffer that receives its prompts.
func newTestUpgradePrompter(deps cliDeps, input string) (*install.PromptFuncs, *bytes.Buffer) {
	var out bytes.Buffer
	cmd := newUpgradeCmd(deps)
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetIn(bytes.NewBufferString(input))
	return buildUpgradePrompter(deps, cmd), &out
}

func requireOutput(t *testing.T, output string, want, notWant []string) {
	t.Helper()
	for _, text := range want {
		require.Contains(t, output, text)
	}
	for _, text := range notWant {
		require.NotContains(t, output, text)
	}
}

// requirePromptsOnce asserts that each prompt appears exactly once, in order.
func requirePromptsOnce(t *testing.T, output string, prompts ...string) {
	t.Helper()
	last := -1
	for _, prompt := range prompts {
		require.Equal(t, 1, strings.Count(output, prompt), "prompt %q in:\n%s", prompt, output)
		index := strings.Index(output, prompt)
		require.Greater(t, index, last, "prompt %q out of order in:\n%s", prompt, output)
		last = index
	}
}
