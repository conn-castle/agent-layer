package install

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/fsutil"
)

func TestSeedCatalogSkill_CompletesPartialSkill(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".agent-layer", "skills", "benchmark", "SKILL.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("custom"), 0o600))

	for _, wantMissing := range []bool{true, false} {
		missing, err := CatalogSkillHasMissingFiles(root, "benchmark", RealSystem{})
		require.NoError(t, err)
		require.Equal(t, wantMissing, missing)
		require.NoError(t, SeedCatalogSkill(root, "benchmark", RealSystem{}))
	}
	data, err := os.ReadFile(path) // #nosec G304 -- test-owned path.
	require.NoError(t, err)
	require.Equal(t, "custom", string(data))
}

func TestSeedCatalogSkill_Rejects(t *testing.T) {
	root := t.TempDir()
	require.ErrorContains(t, SeedCatalogSkill(root, "../bad", RealSystem{}), `invalid catalog skill id "../bad"`)
	require.ErrorIs(t, SeedCatalogSkill(root, "missing-skill", RealSystem{}), os.ErrNotExist)

	require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer", "skills", "benchmark", "SKILL.md"), 0o700))
	require.ErrorIs(t, SeedCatalogSkill(root, "benchmark", RealSystem{}), fsutil.ErrNotRegularFile)
}
