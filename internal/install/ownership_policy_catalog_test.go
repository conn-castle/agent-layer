package install

import (
	"errors"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/templates"
)

func TestOwnershipPolicyForPath_CatalogSkills(t *testing.T) {
	cases := []struct {
		name string
		path string
		want string
	}{
		{
			name: "tavily-web SKILL.md classified as catalog_skills_v1",
			path: ".agent-layer/skills/tavily-web/SKILL.md",
			want: ownershipPolicyCatalogSkills,
		},
		{
			name: "playwright nested file classified",
			path: ".agent-layer/skills/playwright/templates/something.md",
			want: ownershipPolicyCatalogSkills,
		},
		{
			name: "legacy playwright-cli file remains classified during migration",
			path: ".agent-layer/skills/playwright-cli/SKILL.md",
			want: ownershipPolicyCatalogSkills,
		},
		{
			name: "find-docs classified",
			path: ".agent-layer/skills/find-docs/SKILL.md",
			want: ownershipPolicyCatalogSkills,
		},
		{
			name: "dispatch-agent classified",
			path: ".agent-layer/skills/dispatch-agent/SKILL.md",
			want: ownershipPolicyCatalogSkills,
		},
		{
			name: "legacy agent-dispatch file remains classified during migration",
			path: ".agent-layer/skills/agent-dispatch/SKILL.md",
			want: ownershipPolicyCatalogSkills,
		},
		{
			name: "skill-sync classified",
			path: ".agent-layer/skills/skill-sync/SKILL.md",
			want: ownershipPolicyCatalogSkills,
		},
		{
			name: "non-catalog workflow skill not classified",
			path: ".agent-layer/skills/implement/SKILL.md",
			want: "",
		},
		{
			name: "ROADMAP still memory_roadmap_v1",
			path: "docs/agent-layer/ROADMAP.md",
			want: ownershipPolicyMemoryRoadmap,
		},
		{
			name: "ISSUES still memory_entries_v1",
			path: "docs/agent-layer/ISSUES.md",
			want: ownershipPolicyMemoryEntries,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ownershipPolicyForPath(c.path)
			require.NoError(t, err)
			assert.Equal(t, c.want, got)
		})
	}
}

func TestCatalogSkillRelPathPrefixesMatchEmbeddedCatalog(t *testing.T) {
	catalog, err := templates.LoadCLISkillCatalog()
	require.NoError(t, err)
	want := make([]string, 0, len(catalog))
	for _, entry := range catalog {
		want = append(want, ".agent-layer/skills/"+entry.ID+"/")
	}
	// Renamed catalog ids keep their old prefix so a repo that has not yet run
	// the renaming upgrade still classifies the directory as wizard-owned
	// instead of reporting it as an unknown file.
	legacy := map[string]struct{}{
		".agent-layer/skills/playwright/":     {},
		".agent-layer/skills/tavily-web/":     {},
		".agent-layer/skills/find-docs/":      {},
		".agent-layer/skills/playwright-cli/": {},
		".agent-layer/skills/agent-dispatch/": {},
	}
	prefixes, err := catalogSkillRelPathPrefixes()
	require.NoError(t, err)
	got := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		if _, ok := legacy[prefix]; !ok {
			got = append(got, prefix)
		}
	}
	sort.Strings(want)
	sort.Strings(got)

	assert.Equal(t, want, got)
	for _, prefix := range prefixes {
		policy, err := ownershipPolicyForPath(prefix + "SKILL.md")
		require.NoError(t, err)
		assert.Equal(t, ownershipPolicyCatalogSkills, policy)
	}
	for prefix := range legacy {
		assert.Contains(t, prefixes, prefix)
	}

	origRead := templates.ReadFunc
	t.Cleanup(func() { templates.ReadFunc = origRead })
	templates.ReadFunc = func(string) ([]byte, error) { return nil, errors.New("boom") }
	_, err = ownershipPolicyForPath(".agent-layer/skills/dispatch-agent/SKILL.md")
	require.ErrorContains(t, err, "boom")
}
