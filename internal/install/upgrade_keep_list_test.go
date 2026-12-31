package install

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUpgradePathIsKept_ExactAndSubtreeNotAncestors(t *testing.T) {
	kept := upgradeKeepList{".agent-layer/local/keep.txt": {}}
	require.True(t, upgradePathIsKept(".agent-layer/local/keep.txt", kept), "exact keep path should be kept")
	require.False(t, upgradePathIsKept(".agent-layer/local", kept), "ancestor of a kept file must not be treated as kept")
	require.False(t, upgradePathIsKept(".agent-layer/local/delete.txt", kept), "sibling of a kept file must not be treated as kept")
	require.True(t, upgradePathHasKeptDescendant(".agent-layer/local", kept), "parent of a kept file should be treated as a keep ancestor")
	require.False(t, upgradePathHasKeptDescendant(".agent-layer/other", kept), "unrelated directory should not be a keep ancestor")
	dirKept := upgradeKeepList{".agent-layer/local": {}}
	require.True(t, upgradePathIsKept(".agent-layer/local/delete.txt", dirKept), "path under a kept directory should be kept")
}

func TestLoadUpgradeKeepList_RejectsInvalidPaths(t *testing.T) {
	for _, content := range []string{"../outside\n", "README.md\n", ".agent-layer/tmp/run.log\n", ".agent-layer/upgrade-keep-list\n"} {
		t.Run(strings.TrimSpace(content), func(t *testing.T) {
			_, err := setupUnknowns(t, content).loadUpgradeKeepList()
			require.ErrorContains(t, err, "line 1")
		})
	}
}

func TestLoadUpgradeKeepList_AcceptsTmpDirectory(t *testing.T) {
	kept, err := setupUnknowns(t, ".agent-layer/tmp/\n").loadUpgradeKeepList()
	require.NoError(t, err)
	require.True(t, upgradePathIsKept(".agent-layer/tmp/run.log", kept), "kept .agent-layer/tmp should retain files under tmp")
}

func TestFilterKeptUpgradeChanges_DoesNotDropSiblingsOfKeptFiles(t *testing.T) {
	kept := upgradeKeepList{".agent-layer/skills/local-skill/SKILL.md": {}}
	sibling := upgradeChangeWithTemplate{path: ".agent-layer/skills/other-skill/SKILL.md"}
	got := filterKeptUpgradeChanges([]upgradeChangeWithTemplate{{path: ".agent-layer/skills/local-skill/SKILL.md"}, sibling}, kept)
	require.Equal(t, []upgradeChangeWithTemplate{sibling}, got)
}

func TestBuildUpgradePlan_SuppressesKeptOrphans(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, Run(root, Options{System: RealSystem{}}))
	seedWorkflowBundleForTest(t, root)
	writeTestFile(t, filepath.Join(root, ".agent-layer", "skills", "local-skill", "SKILL.md"), "local\n")
	writeTestFile(t, filepath.Join(root, "docs", "agent-layer", "NOTES.md"), "local\n")
	writeTestFile(t, filepath.Join(root, ".agent-layer", upgradeKeepListFileName), ".agent-layer/skills/local-skill\ndocs/agent-layer/NOTES.md\n")

	plan, err := BuildUpgradePlan(root, UpgradePlanOptions{System: RealSystem{}})
	require.NoError(t, err)
	for _, kept := range []string{".agent-layer/skills/local-skill", ".agent-layer/skills/local-skill/SKILL.md", "docs/agent-layer/NOTES.md"} {
		require.Nil(t, findUpgradeChange(plan.TemplateRemovalsOrOrphans, kept), kept)
	}
}
