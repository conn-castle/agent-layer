package skillmigration

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/skilllock"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestCheckVersionCancellationStopsProjectLockWait(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))
	run := func(ctx context.Context) error { return CheckVersion(ctx, root, "0.23.1") }
	testutil.AssertCanceledLockWaitPreservesProject(t, root, run)
}

func TestCheckVersion(t *testing.T) {
	t.Parallel()
	writeOrderedConfig := func(t *testing.T, root string) {
		t.Helper()
		paths := config.DefaultPaths(root)
		require.NoError(t, os.MkdirAll(paths.BaseDir, 0o700))
		require.NoError(t, os.WriteFile(paths.ConfigPath, []byte("[[instructions.local]]\nselectors = [\"rules.md\"]\norder = 0\n"), 0o600))
	}
	writeMovedImport := func(t *testing.T, root string, instructions bool) {
		t.Helper()
		paths := config.DefaultPaths(root)
		require.NoError(t, os.MkdirAll(paths.BaseDir, 0o700))
		entry := skilllock.Entry{
			Repository:  templates.GeneralSkillsRepository,
			ResolvedRef: "main",
			RefKind:     skilllock.RefKindBranch,
			Tracking:    skilllock.TrackingTracked,
			Commit:      strings.Repeat("a", 40),
			TreeHash:    "sha256:" + strings.Repeat("b", 64),
		}
		if instructions {
			entry.Name, entry.Selector, entry.SelectedPath = "rules.md", "instructions/rules.md", "instructions/rules.md"
			lock := skilllock.NewInstructions()
			lock.Upsert(entry)
			require.NoError(t, lock.Save(paths.InstructionsLockPath))
			require.NoError(t, os.MkdirAll(paths.ImportedInstructionsDir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(paths.ImportedInstructionsDir, entry.Name), []byte("rules\n"), 0o600))
			return
		}
		entry.Name, entry.Selector, entry.SelectedPath = "ship-pr", "skills/development/ship-pr", "skills/development/ship-pr"
		lock := skilllock.New()
		lock.Upsert(entry)
		require.NoError(t, lock.Save(paths.SkillsLockPath))
		require.NoError(t, os.MkdirAll(filepath.Join(paths.ImportedSkillsDir, entry.Name), 0o700))
	}

	tests := []struct {
		name      string
		target    string
		setup     func(t *testing.T, root string)
		wantErr   string
		noLockOut bool
	}{
		{name: "dev target bypasses check and lock", target: "dev", setup: writeOrderedConfig, noLockOut: true},
		{name: "padded dev target bypasses check and lock", target: " dev ", setup: writeOrderedConfig, noLockOut: true},
		{name: "minimum capable version bypasses lock", target: MinimumCLI, setup: writeOrderedConfig, noLockOut: true},
		{name: "newer capable version with v prefix", target: "v1.14.0", setup: writeOrderedConfig, noLockOut: true},
		{name: "empty target rejected", target: "", wantErr: "version is required"},
		{name: "invalid target rejected", target: "not-a-version", wantErr: "must be in the form"},
		{name: "pre-migration blocked by ordered instructions", target: "0.23.1", setup: writeOrderedConfig, wantErr: "explicitly ordered instructions"},
		{name: "pre-migration blocked by active moved skill", target: "0.23.1", setup: func(t *testing.T, root string) { writeMovedImport(t, root, false) }, wantErr: "active moved imports"},
		{name: "pre-migration blocked by active moved instruction", target: "0.23.1", setup: func(t *testing.T, root string) { writeMovedImport(t, root, true) }, wantErr: "active moved imports"},
		{name: "pre-migration allowed for plain legacy project", target: "0.23.1", setup: func(t *testing.T, root string) {
			require.NoError(t, os.MkdirAll(config.DefaultPaths(root).BaseDir, 0o700))
		}},
		{name: "pre-migration allowed without agent-layer dir", target: "0.23.1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if tt.setup != nil {
				tt.setup(t, root)
			}
			err := CheckVersion(context.Background(), root, tt.target)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.noLockOut {
				_, statErr := os.Stat(filepath.Join(root, ".agent-layer", "sync.lock"))
				require.True(t, os.IsNotExist(statErr), "capable target must not create sync.lock")
			}
		})
	}
}
