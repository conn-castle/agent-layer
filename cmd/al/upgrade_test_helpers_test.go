package main

import (
	"context"
	"os"
	"path/filepath"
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
