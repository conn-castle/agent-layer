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
	project, err := config.LoadProjectConfigForWorkspace(proj.root, proj.root)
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

func TestUserConfigLifecycleAndProjectIsolation(t *testing.T) {
	repo := newGitRepo(t, "main")
	repo.WriteFile("skills/alpha/SKILL.md", "---\nname: alpha\ndescription: User alpha.\n---\nalpha v1\n", 0o644)
	repo.WriteFile("skills/proj-skill/SKILL.md", "---\nname: proj-skill\ndescription: Proj skill.\n---\nproj v1\n", 0o644)
	repo.WriteFile("instructions/rules.md", "line1\nline2\nline3\n", 0o644)
	repo.WriteFile("instructions/proj-rule.md", "PROJ_V1\n", 0o644)
	repo.Commit("seed")

	xdgRoot := t.TempDir()
	userDir := filepath.Join(xdgRoot, "agent-layer")
	require.NoError(t, config.InitUserConfig(userDir))
	mustOK := func(report *Report, err error, label string) {
		t.Helper()
		require.NoError(t, err, label)
		require.False(t, report.Failed(), report.Render(label))
	}

	// User-scoped skills lifecycle: add -> status -> diff -> push -> reset -> remove.
	skillSvc := NewUserConfig(userDir, false)
	report, err := skillSvc.Add(t.Context(), AddOptions{Repository: repo.dir, Selectors: []string{"skills/alpha"}, WritePolicy: config.SkillWritePolicyDirect})
	mustOK(report, err, "user skill add")
	status, err := skillSvc.Status()
	require.NoError(t, err)
	require.Len(t, status.Entries, 1)
	require.Equal(t, ConditionClean, status.Entries[0].Condition)

	alphaManifest := filepath.Join(config.UserPaths(userDir).ImportedSkillsDir, "alpha", "SKILL.md")
	require.NoError(t, os.WriteFile(alphaManifest, []byte("---\nname: alpha\ndescription: User alpha.\n---\nalpha local\n"), 0o600))
	diffOut, err := skillSvc.Diff(t.Context(), "alpha", "local", "upstream")
	require.NoError(t, err)
	require.Contains(t, string(diffOut), "alpha local")
	report, err = skillSvc.Push(t.Context())
	mustOK(report, err, "user skill push")
	require.NoError(t, os.WriteFile(alphaManifest, []byte("---\nname: alpha\ndescription: User alpha.\n---\ndiscard\n"), 0o600))
	report, err = skillSvc.Reset(t.Context(), "alpha")
	mustOK(report, err, "user skill reset")
	resetBytes, err := os.ReadFile(alphaManifest) // #nosec G304 -- test path.
	require.NoError(t, err)
	require.Contains(t, string(resetBytes), "alpha local")

	// User-scoped instructions lifecycle including conflict + resolve.
	instSvc := NewUserConfig(userDir, true)
	order := 0
	report, err = instSvc.Add(t.Context(), AddOptions{Repository: repo.dir, Selectors: []string{"instructions/rules.md"}, Order: &order, WritePolicy: config.SkillWritePolicyDirect})
	mustOK(report, err, "user inst add")
	require.NoError(t, os.WriteFile(filepath.Join(config.UserPaths(userDir).ImportedInstructionsDir, "rules.md"), []byte("local conflict\nline2\nline3\n"), 0o600))
	repo.WriteFile("instructions/rules.md", "remote conflict\nline2\nline3\n", 0o644)
	repo.Commit("conflict")
	report, err = instSvc.Pull(t.Context())
	require.NoError(t, err)
	require.True(t, report.Failed())
	instStatus, err := instSvc.Status()
	require.NoError(t, err)
	require.Equal(t, ConditionConflicted, instStatus.Entries[0].Condition)
	require.True(t, filepath.IsAbs(instStatus.Entries[0].Workspace), "user-config conflict path must be full path, got %q", instStatus.Entries[0].Workspace)
	ws := &gitRepo{t: t, dir: instStatus.Entries[0].Workspace}
	ws.WriteFile("rules.md", "USER_RESOLVED_RULE\n", 0o644)
	ws.run("add", "rules.md")
	report, err = instSvc.Resolve(t.Context(), "rules.md")
	mustOK(report, err, "user inst resolve")

	// With active User Config, project-scoped status/reset/remove never inspect or
	// mutate User Config items, and project mutations preserve User Config outputs.
	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")
	proj := newProject(t)
	projSkillSvc, projInstSvc := New(proj.root), NewInstructions(proj.root)

	ps, err := projSkillSvc.Status()
	require.NoError(t, err)
	require.Empty(t, ps.Entries)
	_, err = projSkillSvc.Reset(t.Context(), "alpha")
	require.ErrorContains(t, err, "no lock entry")
	_, err = projSkillSvc.Remove(t.Context(), repo.dir, "skills/alpha")
	require.ErrorContains(t, err, "no configured")

	report, err = projSkillSvc.Add(t.Context(), AddOptions{Repository: repo.dir, Selectors: []string{"skills/proj-skill"}})
	mustOK(report, err, "proj skill add")
	report, err = projSkillSvc.Reset(t.Context(), "proj-skill")
	mustOK(report, err, "proj skill reset")
	report, err = projSkillSvc.Remove(t.Context(), repo.dir, "skills/proj-skill")
	mustOK(report, err, "proj skill remove")
	require.FileExists(t, filepath.Join(proj.root, ".claude", "skills", "alpha", "SKILL.md"))

	pOrder := 5
	report, err = projInstSvc.Add(t.Context(), AddOptions{Repository: repo.dir, Selectors: []string{"instructions/proj-rule.md"}, Order: &pOrder})
	mustOK(report, err, "proj inst add")
	report, err = projInstSvc.Remove(t.Context(), repo.dir, "instructions/proj-rule.md")
	mustOK(report, err, "proj inst remove")
	agentsBytes, err := os.ReadFile(filepath.Join(proj.root, "AGENTS.md")) // #nosec G304 -- test path.
	require.NoError(t, err)
	require.Contains(t, string(agentsBytes), "USER_RESOLVED_RULE")

	// Project operations must never mutate User Config staging journals or empty user dirs.
	emptyUserDir := filepath.Join(userDir, "skills", "empty-user-dir")
	require.NoError(t, os.MkdirAll(emptyUserDir, 0o700))
	userStaging := skilljournal.StagingRoot(config.UserPaths(userDir).ImportedSkillsDir)
	require.NoError(t, os.MkdirAll(userStaging, 0o700))
	marker := filepath.Join(userStaging, "sentinel")
	require.NoError(t, os.WriteFile(marker, []byte("keep"), 0o600))
	report, err = projSkillSvc.Add(t.Context(), AddOptions{Repository: repo.dir, Selectors: []string{"skills/proj-skill"}})
	require.NoError(t, err)
	require.ErrorContains(t, report.ProjectionErr, "unfinished User Config import transaction")
	require.DirExists(t, emptyUserDir)
	require.FileExists(t, marker)

	require.NoError(t, os.RemoveAll(userStaging))
	report, err = skillSvc.Remove(t.Context(), repo.dir, "skills/alpha")
	mustOK(report, err, "user skill remove")

	// Symlinked User Config config.toml refuses add/remove before touching files while pull preserves the link.
	linkedUserDir := filepath.Join(t.TempDir(), "linked-user")
	require.NoError(t, os.MkdirAll(filepath.Join(linkedUserDir, "skills"), 0o700))
	dotfileCfg := filepath.Join(t.TempDir(), "dotfiles-config.toml")
	require.NoError(t, os.WriteFile(dotfileCfg, []byte("# dotfiles user config\n"), 0o600))
	cfgLink := filepath.Join(linkedUserDir, "config.toml")
	require.NoError(t, os.Symlink(dotfileCfg, cfgLink))
	linkedSvc := NewUserConfig(linkedUserDir, false)
	_, err = linkedSvc.Add(t.Context(), AddOptions{Repository: repo.dir, Selectors: []string{"skills/alpha"}})
	require.ErrorContains(t, err, "symbolic link")
	info, statErr := os.Lstat(cfgLink)
	require.NoError(t, statErr)
	require.NotZero(t, info.Mode()&os.ModeSymlink)
	require.NoFileExists(t, config.UserPaths(linkedUserDir).SkillsLockPath)

	require.NoError(t, os.WriteFile(dotfileCfg, []byte("[[skills.imports]]\nrepository = \""+repo.dir+"\"\nselectors = [\"skills/alpha\"]\n"), 0o600))
	report, err = linkedSvc.Pull(t.Context())
	mustOK(report, err, "linked config pull")
	info, statErr = os.Lstat(cfgLink)
	require.NoError(t, statErr)
	require.NotZero(t, info.Mode()&os.ModeSymlink)
	_, err = linkedSvc.Remove(t.Context(), repo.dir, "skills/alpha")
	require.ErrorContains(t, err, "symbolic link")
	require.FileExists(t, filepath.Join(config.UserPaths(linkedUserDir).ImportedSkillsDir, "alpha", "SKILL.md"))
}
