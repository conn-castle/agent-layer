package skillimport

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
	"github.com/conn-castle/agent-layer/internal/skillmigration"
)

func TestInstructionsExactFileLifecycleAndNumericProjection(t *testing.T) {
	t.Parallel()
	repo := newGitRepo(t, "main")
	repo.WriteFile("instructions/rules.md", "first\nsecond\nthird\n", 0o644)
	repo.WriteFile("instructions/memory.md", "memory\n", 0o644)
	repo.Commit("instructions")
	proj := newProject(t)
	require.NoError(t, os.Rename(filepath.Join(proj.paths.InstructionsDir, "00_rules.md"), filepath.Join(proj.paths.InstructionsDir, "conventions.md")))
	proj.ReplaceInConfig("00_rules.md", "conventions.md")
	require.NoError(t, os.WriteFile(filepath.Join(proj.paths.InstructionsDir, "notes.txt"), []byte("ignored"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(proj.paths.InstructionsDir, "archive.md"), 0o750))
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(proj.paths.InstructionsDir, "assets")))
	service := NewInstructions(proj.root)
	require.ErrorContains(t, skillmigration.CheckVersion(context.Background(), proj.root, "0.23.1"), "explicitly ordered instructions")
	order := 40
	report, err := service.Add(t.Context(), AddOptions{Repository: repo.dir, Selectors: []string{"instructions/rules.md"}, Order: &order, WritePolicy: config.SkillWritePolicyDirect})
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("add"))
	order = 10
	report, err = service.Add(t.Context(), AddOptions{Repository: repo.dir, Selectors: []string{"instructions/memory.md"}, Order: &order})
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("add"))
	beforeConfig, err := os.ReadFile(proj.paths.ConfigPath)
	require.NoError(t, err)
	_, err = service.Add(t.Context(), AddOptions{Repository: repo.dir, Selectors: []string{"instructions/extra.md"}, Order: &order})
	require.ErrorContains(t, err, "duplicate instruction order")
	afterConfig, err := os.ReadFile(proj.paths.ConfigPath)
	require.NoError(t, err)
	require.Equal(t, beforeConfig, afterConfig)
	project, err := config.LoadProjectConfig(proj.root)
	require.NoError(t, err)
	require.Equal(t, []string{"conventions.md", "memory.md", "rules.md"}, []string{project.Instructions[0].Name, project.Instructions[1].Name, project.Instructions[2].Name})
	local := filepath.Join(proj.paths.ImportedInstructionsDir, "rules.md")
	require.NoError(t, os.WriteFile(local, []byte("local\nsecond\nthird\n"), 0o600))
	repo.WriteFile("instructions/rules.md", "first\nsecond\nremote\n", 0o644)
	repo.Commit("advance")
	report, err = service.Pull(t.Context())
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("pull"))
	bytes, err := os.ReadFile(local) // #nosec G304 -- test-owned instruction paths.
	require.NoError(t, err)
	require.Equal(t, "local\nsecond\nremote\n", string(bytes))
	report, err = service.Push(t.Context())
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("push"))
	bytes, err = os.ReadFile(filepath.Join(repo.dir, "instructions", "rules.md"))
	require.NoError(t, err)
	require.Contains(t, string(bytes), "local")
	bytes, err = os.ReadFile(filepath.Join(repo.dir, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "seed\n", string(bytes))
	bytes, err = os.ReadFile(filepath.Join(repo.dir, "instructions", "memory.md"))
	require.NoError(t, err)
	require.Equal(t, "memory\n", string(bytes))
	_, err = os.Stat(filepath.Join(repo.dir, "instructions", "conventions.md"))
	require.True(t, os.IsNotExist(err))
	// One real content conflict uses the existing Git workspace/index resolution.
	require.NoError(t, os.WriteFile(local, []byte("conflicting local\nsecond\nremote\n"), 0o600))
	repo.WriteFile("instructions/rules.md", "conflicting remote\nsecond\nremote\n", 0o644)
	repo.Commit("conflict")
	report, err = service.Pull(t.Context())
	require.NoError(t, err)
	require.True(t, report.Failed())
	status, err := service.Status()
	require.NoError(t, err)
	var workspace string
	for _, entry := range status.Entries {
		if entry.Name == "rules.md" {
			require.Equal(t, ConditionConflicted, entry.Condition)
			workspace = filepath.Join(proj.root, entry.Workspace)
		}
	}
	require.NotEmpty(t, workspace)
	git := &gitRepo{t: t, dir: workspace}
	git.WriteFile("rules.md", "resolved\n", 0o644)
	git.run("add", "rules.md")
	report, err = service.Resolve(t.Context(), "rules.md")
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("resolve"))
	linkedRoot, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(linkedRoot, ".agent-layer")))
	_, err = NewInstructions(linkedRoot).Status()
	require.ErrorContains(t, err, "unlinked")
	_, err = os.Stat(filepath.Join(outside, "sync.lock"))
	require.True(t, os.IsNotExist(err), "unsafe root must fail before even creating a lock")
}

func TestUserConfigLifecycleAndProjectScopeIsolation(t *testing.T) {
	t.Parallel()
	repo := newGitRepo(t, "main")
	repo.WriteFile("skills/alpha/SKILL.md", "---\nname: alpha\ndescription: User alpha skill.\n---\nalpha v1\n", 0o644)
	repo.WriteFile("instructions/rules.md", "line1\nline2\nline3\n", 0o644)
	repo.Commit("seed user sources")

	userDir := filepath.Join(t.TempDir(), "agent-layer")
	require.NoError(t, config.InitUserConfig(userDir))

	// Skills full lifecycle on User Config: add -> status -> diff -> pull -> reset -> push -> conflict/resolve -> remove.
	skillSvc := NewUserConfig(userDir, false)
	report, err := skillSvc.Add(t.Context(), AddOptions{
		Repository:  repo.dir,
		Selectors:   []string{"skills/alpha"},
		WritePolicy: config.SkillWritePolicyDirect,
	})
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("add"))

	status, err := skillSvc.Status()
	require.NoError(t, err)
	require.Len(t, status.Entries, 1)
	require.Equal(t, "alpha", status.Entries[0].Name)
	require.Equal(t, ConditionClean, status.Entries[0].Condition)

	// Local edit -> diff -> reset -> pull -> push -> remove.
	alphaManifest := filepath.Join(config.UserPaths(userDir).ImportedSkillsDir, "alpha", "SKILL.md")
	require.NoError(t, os.WriteFile(alphaManifest, []byte("---\nname: alpha\ndescription: User alpha skill.\n---\nalpha local\n"), 0o600))
	diffOut, err := skillSvc.Diff(t.Context(), "alpha", "local", "upstream")
	require.NoError(t, err)
	require.Contains(t, string(diffOut), "alpha local")

	report, err = skillSvc.Push(t.Context())
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("push"))
	pushedBytes, err := os.ReadFile(filepath.Join(repo.dir, "skills", "alpha", "SKILL.md"))
	require.NoError(t, err)
	require.Contains(t, string(pushedBytes), "alpha local")

	require.NoError(t, os.WriteFile(alphaManifest, []byte("---\nname: alpha\ndescription: User alpha skill.\n---\ndiscard me\n"), 0o600))
	report, err = skillSvc.Reset(t.Context(), "alpha")
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("reset"))
	resetBytes, err := os.ReadFile(alphaManifest) // #nosec G304 -- test temp path.
	require.NoError(t, err)
	require.Contains(t, string(resetBytes), "alpha local")

	// Instructions lifecycle on User Config including conflict + resolve.
	instSvc := NewUserConfig(userDir, true)
	order := 0
	report, err = instSvc.Add(t.Context(), AddOptions{
		Repository:  repo.dir,
		Selectors:   []string{"instructions/rules.md"},
		Order:       &order,
		WritePolicy: config.SkillWritePolicyDirect,
	})
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("add"))

	instFile := filepath.Join(config.UserPaths(userDir).ImportedInstructionsDir, "rules.md")
	require.NoError(t, os.WriteFile(instFile, []byte("local conflict\nline2\nline3\n"), 0o600))
	repo.WriteFile("instructions/rules.md", "remote conflict\nline2\nline3\n", 0o644)
	repo.Commit("conflicting upstream")

	report, err = instSvc.Pull(t.Context())
	require.NoError(t, err)
	require.True(t, report.Failed())
	instStatus, err := instSvc.Status()
	require.NoError(t, err)
	require.Len(t, instStatus.Entries, 1)
	require.Equal(t, ConditionConflicted, instStatus.Entries[0].Condition)
	ws := filepath.Join(userDir, instStatus.Entries[0].Workspace)
	git := &gitRepo{t: t, dir: ws}
	git.WriteFile("rules.md", "resolved user rules\n", 0o644)
	git.run("add", "rules.md")
	report, err = instSvc.Resolve(t.Context(), "rules.md")
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("resolve"))

	// Project-scoped status/remove/reset never inspect or mutate User Config items.
	proj := newProject(t)
	projSkillStatus, err := New(proj.root).Status()
	require.NoError(t, err)
	require.Empty(t, projSkillStatus.Entries)
	_, err = New(proj.root).Reset(t.Context(), "alpha")
	require.ErrorContains(t, err, "no lock entry")
	_, err = New(proj.root).Remove(t.Context(), repo.dir, "skills/alpha")
	require.ErrorContains(t, err, "no configured")
	projInstStatus, err := NewInstructions(proj.root).Status()
	require.NoError(t, err)
	require.Empty(t, projInstStatus.Entries)

	// User Config remove succeeds cleanly on clean skill.
	report, err = skillSvc.Remove(t.Context(), repo.dir, "skills/alpha")
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("remove"))
}

func TestProjectMutationsKeepActiveUserConfigUntouched(t *testing.T) {
	xdgRoot := t.TempDir()
	userDir := filepath.Join(xdgRoot, "agent-layer")
	require.NoError(t, config.InitUserConfig(userDir))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "config.toml"), []byte(`
[[instructions.local]]
selectors = ["user-rules.md"]
order = 0
`), 0o600))
	userRulePath := filepath.Join(userDir, "instructions", "user-rules.md")
	require.NoError(t, os.WriteFile(userRulePath, []byte("USER_ACTIVE_RULE\n"), 0o600))
	userSkillPath := filepath.Join(userDir, "skills", "user-tool", "SKILL.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(userSkillPath), 0o700))
	require.NoError(t, os.WriteFile(userSkillPath, []byte("---\nname: user-tool\ndescription: User tool.\n---\nuser body\n"), 0o600))

	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")

	repo := newGitRepo(t, "main")
	repo.WriteFile("skills/proj-skill/SKILL.md", "---\nname: proj-skill\ndescription: Project skill.\n---\nproj v1\n", 0o644)
	repo.WriteFile("instructions/proj-rule.md", "PROJ_RULE_V1\n", 0o644)
	repo.Commit("seed project sources")

	proj := newProject(t)
	skillSvc := New(proj.root)
	report, err := skillSvc.Add(t.Context(), AddOptions{Repository: repo.dir, Selectors: []string{"skills/proj-skill"}})
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("add"))

	// Project skill reset and remove succeed with active User Config, preserve
	// User Config projections, and leave User Config files untouched.
	projManifest := filepath.Join(proj.paths.ImportedSkillsDir, "proj-skill", "SKILL.md")
	require.NoError(t, os.WriteFile(projManifest, []byte("---\nname: proj-skill\ndescription: Project skill.\n---\nlocal edit\n"), 0o600))
	report, err = skillSvc.Reset(t.Context(), "proj-skill")
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("reset"))
	require.FileExists(t, filepath.Join(proj.root, ".claude", "skills", "user-tool", "SKILL.md"))

	report, err = skillSvc.Remove(t.Context(), repo.dir, "skills/proj-skill")
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("remove"))
	require.NoFileExists(t, filepath.Join(proj.root, ".claude", "skills", "proj-skill", "SKILL.md"))
	require.FileExists(t, filepath.Join(proj.root, ".claude", "skills", "user-tool", "SKILL.md"))

	// Project instruction add, reset, and remove also leave User Config intact.
	instSvc := NewInstructions(proj.root)
	order := 5
	report, err = instSvc.Add(t.Context(), AddOptions{Repository: repo.dir, Selectors: []string{"instructions/proj-rule.md"}, Order: &order})
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("instructions add"))
	projRule := filepath.Join(proj.paths.ImportedInstructionsDir, "proj-rule.md")
	require.NoError(t, os.WriteFile(projRule, []byte("LOCAL_EDIT\n"), 0o600))
	report, err = instSvc.Reset(t.Context(), "proj-rule.md")
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("instructions reset"))
	report, err = instSvc.Remove(t.Context(), repo.dir, "instructions/proj-rule.md")
	require.NoError(t, err)
	require.False(t, report.Failed(), report.Render("instructions remove"))

	agentsBytes, err := os.ReadFile(filepath.Join(proj.root, "AGENTS.md")) // #nosec G304 -- test path.
	require.NoError(t, err)
	require.Contains(t, string(agentsBytes), "USER_ACTIVE_RULE")
	require.NotContains(t, string(agentsBytes), "PROJ_RULE_V1")

	// Project operations must never mutate User Config staging journals or delete empty user skill dirs.
	emptyUserSkillDir := filepath.Join(userDir, "skills", "empty-user-dir")
	require.NoError(t, os.MkdirAll(emptyUserSkillDir, 0o700))
	userStagingDir := skilljournal.StagingRoot(config.UserPaths(userDir).ImportedSkillsDir)
	require.NoError(t, os.MkdirAll(userStagingDir, 0o700))
	markerPath := filepath.Join(userStagingDir, "sentinel")
	require.NoError(t, os.WriteFile(markerPath, []byte("keep"), 0o600))

	report, err = skillSvc.Add(t.Context(), AddOptions{Repository: repo.dir, Selectors: []string{"skills/proj-skill"}})
	require.NoError(t, err)
	require.ErrorContains(t, report.ProjectionErr, "unfinished User Config import transaction")
	require.DirExists(t, emptyUserSkillDir)
	require.FileExists(t, markerPath)
}
