package main

import (
	"context"
	"path/filepath"

	alsync "github.com/conn-castle/agent-layer/internal/sync"
)

func canonicalPath(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// noopSyncRun replaces post-upgrade sync when a test also stubs installRun and
// therefore has no real `.agent-layer/config.toml` for sync to load.
func noopSyncRun(context.Context, string) (*alsync.Result, error) { return &alsync.Result{}, nil }
