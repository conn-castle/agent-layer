package install

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
)

func TestNewestSharedSkillErrors(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".agents", "skills")
	path := filepath.Join(dir, "alpha", "SKILL.md")
	sys := newFaultSystem(RealSystem{})
	inst := &installer{root: root, sys: sys}
	latest, err := newestSharedSkill(inst, dir)
	require.NoError(t, err)
	require.True(t, latest.IsZero())
	writeTransitionFile(t, dir, "alpha/SKILL.md", []byte("skill"))
	for _, tc := range []struct {
		faults map[string]error
		path   string
	}{{sys.statErrs, dir}, {sys.walkErrs, dir}, {sys.statErrs, path}} {
		failure := errors.New("access failed")
		tc.faults[tc.path] = failure
		_, err := newestSharedSkill(inst, dir)
		require.ErrorIs(t, err, failure)
		delete(tc.faults, tc.path)
	}
}

func TestLegacyReadinessUsesOpenParent(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	parent := filepath.Join(root, ".vscode")
	writeTransitionFile(t, parent, "prompts/manual.prompt.md", []byte("manual"))
	writeTransitionFile(t, parent, "prompts/local.prompt.md", []byte("GENERATED FILE"))
	writeTransitionFile(t, outside, "prompts/old.prompt.md", []byte("GENERATED FILE"))
	dir, err := os.Open(parent) // #nosec G304 -- test-owned temporary directory.
	require.NoError(t, err)
	defer func() { _ = dir.Close() }()
	require.NoError(t, os.Rename(parent, parent+".moved"))
	require.NoError(t, os.Symlink(outside, parent))
	inst := &installer{root: root, sys: RealSystem{}}
	var details []string
	require.NoError(t, inst.scanLegacySkills(dir, "prompts", ".prompt.md", nil, &details))
	require.Equal(t, []string{"legacy-skills: .vscode/prompts/local.prompt.md"}, details)
	check, err := detectDisabledAgentArtifacts(inst, &config.Config{})
	require.NoError(t, err)
	require.Nil(t, check)
}
