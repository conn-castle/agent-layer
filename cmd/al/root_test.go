package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/projectlock"
)

func TestRootHelp(t *testing.T) {
	cmd := newRootCmd(defaultCLIDeps())
	cmd.SetArgs([]string{})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute error: %v", err)
	}
	if !strings.Contains(out.String(), "Agent Layer") {
		t.Fatalf("expected help output, got %q", out.String())
	}
}

func TestInspect(t *testing.T) {
	root := t.TempDir()
	writeTestRepo(t, root)
	t.Chdir(root)
	t.Setenv(config.EnvNoUserConfig, "")
	t.Setenv("AL_VERSION", "")
	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "")
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	user := config.UserPaths(filepath.Join(xdg, "agent-layer"))
	project := config.DefaultPaths(root)
	deps := defaultCLIDeps()
	run := func(flags ...string) string {
		t.Helper()
		var out bytes.Buffer
		require.NoError(t, execute(t.Context(), deps, append([]string{"al", "inspect"}, flags...), &out, &out))
		return out.String()
	}
	require.ErrorContains(t, execute(t.Context(), deps, []string{"al", "inspect", "brave-blue-fox"}, io.Discard, io.Discard), "al dispatch inspect <handle>")
	require.Contains(t, run(), "User Config: missing")
	require.NoDirExists(t, user.BaseDir)
	write := func(path, body string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600)) // #nosec G703 -- paths are confined to test-owned temporary directories.
	}
	empty := filepath.Join(project.SkillsDir, "abandoned")
	require.NoError(t, os.Mkdir(empty, 0o700))
	write(filepath.Join(root, "AGENTS.md"), "stale")
	write(user.InstructionsLockPath, `{"version":2,"instructions":[{
 "name":"00_rules.md","repository":"local-repo","selector":"00_rules.md","selected_path":"00_rules.md",
 "resolved_ref":"main","ref_kind":"branch","tracking":"tracked",
 "commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
 "tree_hash":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
}]}`)
	write(user.ConfigPath, `[[instructions.imports]]
repository="local-repo"
selectors=["00_rules.md"]
order=1
[[instructions.local]]
selectors=["first.md"]
order=10
`)
	write(filepath.Join(user.ImportedInstructionsDir, "00_rules.md"), "shadowed")
	write(filepath.Join(user.InstructionsDir, "first.md"), "user text")
	write(filepath.Join(user.SkillsDir, "alpha", "SKILL.md"), "---\nname: alpha\ndescription: test\n---\nDo it.")
	write(filepath.Join(project.ImportedSkillsDir, "gamma", "SKILL.md"), "---\nname: gamma\ndescription: test\n---\nDo it.")
	write(project.SkillsLockPath, `{"version":1,"skills":[{
 "name":"gamma","repository":"local-repo","selector":"gamma","selected_path":"gamma",
 "resolved_ref":"main","ref_kind":"branch","tracking":"tracked",
 "commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
 "tree_hash":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
}]}`)
	write(filepath.Join(user.SkillsDir, "beta", "SKILL.md"), "---\nname: beta\ndescription: test\n---\nDo it.")
	cfg, err := os.ReadFile(project.ConfigPath)
	require.NoError(t, err)
	write(project.ConfigPath, string(cfg)+"\n[user_config]\nexclude_skills=['beta']\n")
	require.JSONEq(t, fmt.Sprintf(`{
 "schema_version":1,"user_config":{"path":%q,"status":"active"},
 "instructions":[
 {"name":"first.md","scope":"user","source":"local","status":"active"},
 {"name":"00_rules.md","scope":"project","source":"local","status":"active"},
 {"name":"00_rules.md","scope":"user","source":"imported","status":"shadowed"}],
 "skills":[
 {"name":"alpha","scope":"project","source":"local","status":"active"},
 {"name":"gamma","scope":"project","source":"imported","status":"active"},
 {"name":"alpha","scope":"user","source":"local","status":"shadowed"},
 {"name":"beta","scope":"user","source":"local","status":"excluded"}]}`, user.ConfigPath), run("--json"))
	require.Contains(t, run(), "beta (user, local, excluded)")
	require.Equal(t, `<!--
  GENERATED FILE
  Source: configured local and imported instructions (numeric order)
  Regenerate: al sync
-->

<!-- BEGIN: first.md -->
user text
<!-- END: first.md -->

<!-- BEGIN: 00_rules.md -->
base
<!-- END: 00_rules.md -->
`, run("--rendered"))
	for _, dir := range []string{project.BaseDir, user.BaseDir} {
		require.NoFileExists(t, projectlock.DirPath(dir))
	}
	require.DirExists(t, empty)
	for _, dir := range []string{project.BaseDir, user.BaseDir} {
		require.NoError(t, projectlock.WithDirContext(t.Context(), projectlock.RealSystem{}, dir, func() error {
			var out bytes.Buffer
			ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
			defer cancel()
			require.ErrorIs(t, execute(ctx, deps, []string{"al", "inspect", "--rendered"}, &out, io.Discard), context.DeadlineExceeded)
			require.Empty(t, out.String())
			return nil
		}))
	}
	expected := run("--rendered")
	write(filepath.Join(project.BaseDir, "al.version"), "1.8.0")
	var out, diag bytes.Buffer
	require.NoError(t, execute(t.Context(), deps, []string{"al", "inspect", "--rendered"}, &out, &diag))
	require.Equal(t, expected, out.String())
	require.Contains(t, diag.String(), "1.8.0")
	data, err := os.ReadFile("AGENTS.md")
	require.NoError(t, err)
	require.Equal(t, "stale", string(data))
	write(project.ConfigPath, string(cfg)+"\n[user_config]\nenabled=false\n")
	require.Contains(t, run("--json"), "disabled_by_project")
	write(project.ConfigPath, string(cfg))
	t.Setenv(config.EnvNoUserConfig, "1")
	var disabled inspectReport
	require.NoError(t, json.Unmarshal([]byte(run("--json")), &disabled))
	require.Equal(t, "disabled_by_env", disabled.UserConfig.Status)
	require.Len(t, disabled.Skills, 2)
	for _, skill := range disabled.Skills {
		require.Equal(t, config.ScopeProject, skill.Scope)
	}
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	require.NotContains(t, run(), "()")
	write(filepath.Join(empty, "notes.txt"), "not empty")
	require.ErrorContains(t, execute(t.Context(), deps, []string{"al", "inspect"}, io.Discard, io.Discard), "has no SKILL.md")
	require.Error(t, execute(t.Context(), deps, []string{"al", "inspect", "--json", "--rendered"}, io.Discard, io.Discard))
}
