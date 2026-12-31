package skillmigration

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitref"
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
	root := t.TempDir()
	paths := config.DefaultPaths(root)
	require.NoError(t, os.Mkdir(paths.BaseDir, 0o700))
	require.NoError(t, os.WriteFile(paths.ConfigPath, []byte("[[instructions.local]]\nselectors = [\"rules.md\"]\norder = 0\n"), 0o600))

	for _, target := range []string{"", "dev", " dev ", MinimumCLI, "v1.14.0"} {
		require.NoError(t, CheckVersion(t.Context(), root, target), target)
		_, err := os.Stat(filepath.Join(paths.BaseDir, "sync.lock"))
		require.ErrorIs(t, err, os.ErrNotExist, target)
	}
	require.ErrorContains(t, CheckVersion(t.Context(), root, "   "), "version is required")
	require.ErrorContains(t, CheckVersion(t.Context(), root, "not-a-version"), "must be in the form")
	require.ErrorContains(t, CheckVersion(t.Context(), root, "0.23.1"), "explicitly ordered instructions")
}

func TestCheckVersionLegacyProject(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"ship-pr", "rules.md"} {
		root := t.TempDir()
		paths := config.DefaultPaths(root)
		check := func() error { return CheckVersion(t.Context(), root, "0.23.1") }
		require.NoError(t, check())
		require.NoError(t, os.Mkdir(paths.BaseDir, 0o700))
		require.NoError(t, check())

		lock, path, selector := skilllock.New(), paths.SkillsLockPath, "skills/development/ship-pr"
		if name == "rules.md" {
			lock, path, selector = skilllock.NewInstructions(), paths.InstructionsLockPath, "instructions/rules.md"
			require.NoError(t, os.Mkdir(paths.ImportedInstructionsDir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(paths.ImportedInstructionsDir, name), []byte("rules\n"), 0o600))
		} else {
			require.NoError(t, os.MkdirAll(filepath.Join(paths.ImportedSkillsDir, name), 0o700))
		}
		lock.Upsert(skilllock.Entry{
			Name: name, Repository: templates.GeneralSkillsRepository, Selector: selector, SelectedPath: selector,
			ResolvedRef: "main", RefKind: gitref.RefKindBranch, Tracking: skilllock.TrackingTracked,
			Commit: strings.Repeat("a", 40), TreeHash: "sha256:" + strings.Repeat("b", 64),
		})
		require.NoError(t, lock.Save(path))
		require.ErrorContains(t, check(), "active moved imports", name)
	}
}
