// Package projectpaths defines the local storage layout for Agent Layer projects.
package projectpaths

//go:generate go run -tags tools ../tools/projectlayout -root ../..

import "github.com/conn-castle/agent-layer/internal/alenv"

// Project-relative storage directories.
const (
	Working    = ".agent-layer/working"
	Cache      = ".agent-layer/cache"
	Worktrees  = ".agent-layer/worktrees"
	Runs       = ".agent-layer/state/runs"
	LegacyTmp  = ".agent-layer/tmp"
	LegacyRuns = LegacyTmp + "/runs"
)

// Contains reports whether a path equals or descends from the specified directory.
func Contains(dir, path string) bool {
	return alenv.PathWithin(dir, path)
}
