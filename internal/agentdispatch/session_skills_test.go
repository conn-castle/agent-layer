package agentdispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	mustNoErr(t, os.MkdirAll(filepath.Dir(path), 0o700))
	mustNoErr(t, os.WriteFile(path, []byte(content), mode))
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test fixture path.
	mustNoErr(t, err)
	return string(data)
}

func writeSkillFixture(t *testing.T, baseDir, name string) {
	t.Helper()
	writeTestFile(t, filepath.Join(baseDir, name, "SKILL.md"), "---\nname: "+name+"\ndescription: test "+name+"\n---\n# "+name+"\n", 0o600)
}

func skillListPtr(names ...string) *[]string { out := append([]string{}, names...); return &out }

func newSkillTestRun(t *testing.T, root, agent, mode string) *dispatchRun {
	t.Helper()
	r, err := newDispatchRun(root, agent, supportedProviderVersions[agent], mode)
	mustNoErr(t, err)
	t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(r.Dir) })
	return r
}

func buildSkillCmd(t *testing.T, agent string, project *config.ProjectConfig, workDir string, env []string, mode, sessionID string, overrides sessionOverrides, run *dispatchRun) providerCommand {
	t.Helper()
	target, _ := lookupTarget(agent)
	cmd, err := buildProviderCommandForSession(target, project, workDir, env, []byte("hi"), "", "", false, mode, sessionID, overrides, run, io.Discard)
	mustNoErr(t, err)
	return cmd
}

func requireAll(t *testing.T, label string, check func(string) bool, detail any, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !check(want) {
			t.Errorf("%s missing %q in %v", label, want, detail)
		}
	}
}

func argAfterPrefix(args []string, prefix string) string {
	for _, arg := range args {
		if after, ok := strings.CutPrefix(arg, prefix); ok {
			return after
		}
	}
	return ""
}

func decodeResultJSON(t *testing.T, data []byte) Result {
	t.Helper()
	var res Result
	mustNoErr(t, json.Unmarshal(data, &res))
	return res
}

func waitCompleted(t *testing.T, root, invocationID string) {
	t.Helper()
	var buf bytes.Buffer
	mustNoErr(t, Wait(WaitRequest{Root: root, InvocationID: invocationID, Condition: waitConditionTerminationConfirmed, Stdout: &buf, Timeout: 10 * time.Second}))
	if res := decodeResultJSON(t, buf.Bytes()); res.State != dispatchStateCompleted || !res.TerminationConfirmed {
		t.Fatalf("invocation %s wait = %+v, want completed+confirmed", invocationID, res)
	}
}

func TestSessionSkillsOptionsAndValidation(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	writeSkillFixture(t, filepath.Join(root, ".agent-layer", "skills"), "alpha")
	writeSkillFixture(t, filepath.Join(root, ".agent-layer", config.ImportedSkillsDirName), "imp-skill")
	writeTestFile(t, filepath.Join(root, ".agent-layer", "skills.lock.json"),
		`{"version":1,"skills":[{"name":"imp-skill","repository":"https://example.test/s.git","selector":"s/imp-skill","selected_path":"s/imp-skill","configured_ref":"","resolved_ref":"main","ref_kind":"branch","tracking":"tracked","commit":"`+strings.Repeat("a", 40)+`","tree_hash":"sha256:`+strings.Repeat("b", 64)+`"}]}`, 0o600)

	for _, env := range [][]string{
		{"AL_NO_NETWORK=1"},
		{config.EnvBenchmarkDispatchTargets + `=[{"agent":"codex","model":"m","reasoning_effort":"low"},{"agent":"grok","model":"g","reasoning_effort":"high"}]`},
	} {
		opts, err := BuildOptions(OptionsRequest{Root: root, Env: env, LookPath: alwaysFound, VersionLookup: supportedVersionsLookup})
		mustNoErr(t, err)
		for _, a := range opts.Agents {
			if !a.SessionSkills.Supported || a.SessionSkills.Reason != "" {
				t.Fatalf("agent %s session_skills = %+v", a.Agent, a.SessionSkills)
			}
		}
	}

	project, err := loadWorkerProject(root)
	mustNoErr(t, err)
	codexTarget, _ := lookupTarget(AgentCodex)
	unsupported := codexTarget
	unsupported.SessionSkillsSupported = false

	for _, tc := range []struct {
		allowed      *[]string
		skill        string
		requireKnown bool
	}{
		{nil, "alpha", true},
		{skillListPtr(), "", true},
		{skillListPtr("alpha", "imp-skill"), "imp-skill", true},
		{skillListPtr("alpha"), " alpha ", true},
		{skillListPtr("removed-since-start"), "", false},
	} {
		_, err := validateSessionSkills(project, codexTarget, tc.allowed, tc.skill, tc.requireKnown)
		mustNoErr(t, err)
	}
	for _, tc := range []struct {
		target  targetMeta
		allowed *[]string
		skill   string
	}{
		{codexTarget, skillListPtr(""), ""}, {codexTarget, skillListPtr("  "), ""},
		{codexTarget, skillListPtr(" alpha "), ""}, {codexTarget, skillListPtr("alpha", "alpha"), ""},
		{codexTarget, skillListPtr("missing"), ""}, {codexTarget, skillListPtr(), "alpha"},
		{codexTarget, skillListPtr("alpha"), "imp-skill"}, {unsupported, skillListPtr("alpha"), ""},
	} {
		_, err := validateSessionSkills(project, tc.target, tc.allowed, tc.skill, true)
		requireDispatchExitCode(t, err, ExitUsage)
	}

	// Reject unknown allowlisted skills and conflicting --skill BEFORE reading a FIFO or acquiring beforeProvider.
	fifoPath := filepath.Join(t.TempDir(), "prompt.fifo")
	mustNoErr(t, syscall.Mkfifo(fifoPath, 0o600))
	for _, tc := range []struct {
		allowed *[]string
		skill   string
	}{{skillListPtr("unknown"), ""}, {skillListPtr(), "alpha"}, {skillListPtr("alpha"), "imp-skill"}} {
		calledProvider := false
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := Start(StartOptions{
			Context: ctx, Root: root, WorkDir: root, Agent: AgentCodex, PromptFile: fifoPath,
			AllowedSkills: tc.allowed, Skill: tc.skill, Env: []string{}, LookPath: alwaysFound, VersionLookup: supportedVersionsLookup,
			beforeProvider: func(context.Context, string) (func(), error) { calledProvider = true; return func() {}, nil },
		})
		cancel()
		requireDispatchExitCode(t, err, ExitUsage)
		if calledProvider {
			t.Fatalf("beforeProvider acquired before validating allowed=%v skill=%q", tc.allowed, tc.skill)
		}
	}

	// Stale/missing linked worktree with allowlist must preserve ExitUnavailable.
	missingWT := filepath.Join(t.TempDir(), "stale-worktree")
	err = Start(StartOptions{
		Root: root, WorkspaceRoot: missingWT, WorkDir: missingWT, Agent: AgentCodex,
		Prompt: "hi", AllowedSkills: skillListPtr("alpha"), Env: []string{}, LookPath: alwaysFound, VersionLookup: supportedVersionsLookup,
	})
	requireDispatchExitCode(t, err, ExitUnavailable)
}

func TestSessionSkillsProviderCommandsAndCanonicalHomes(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	for _, name := range []string{"alpha", "beta"} {
		writeSkillFixture(t, filepath.Join(root, ".agent-layer", "skills"), name)
	}
	parentDir := filepath.Join(root, "parent")
	midDir := filepath.Join(parentDir, "empty-mid")
	leafDir := filepath.Join(midDir, "leaf")
	mustNoErr(t, os.MkdirAll(leafDir, 0o700))

	// Project current skills at root/leaf and a stale "retired" projection at parentDir.
	for _, dir := range []string{root, leafDir} {
		for _, clientDir := range []string{".agents", ".claude"} {
			for _, name := range []string{"alpha", "beta"} {
				writeSkillFixture(t, filepath.Join(dir, clientDir, "skills"), name)
			}
		}
	}
	writeSkillFixture(t, filepath.Join(parentDir, ".agents", "skills"), "alpha")
	writeSkillFixture(t, filepath.Join(parentDir, ".agents", "skills"), "retired")
	writeSkillFixture(t, filepath.Join(parentDir, ".claude", "skills"), "retired")

	agyAppData, agyCfgDir := filepath.Join(root, ".agy", "antigravity-cli"), filepath.Join(root, ".agy", "config")
	origAgySkills := `{"exclude":["alpha","custom-keep"],"entries":[{"path":"/extra"}]}`
	writeTestFile(t, filepath.Join(agyAppData, "mcp_config.json"), `{"mcpServers":{}}`, 0o600)
	writeTestFile(t, filepath.Join(agyCfgDir, "skills.json"), origAgySkills, 0o600)

	grokHome := filepath.Join(root, ".grok-config")
	origGrokCfg := "[compat.claude]\nagents = false\n[skills]\nignore = [" + encodeTOMLBasicString(filepath.Join(root, ".agents", "skills", "alpha")) + ", \"/custom/keep\"]\n"
	writeTestFile(t, filepath.Join(grokHome, "auth.json"), `{"token":"t"}`, 0o600)
	writeTestFile(t, filepath.Join(grokHome, "trusted_folders.toml"), "[folders]\n", 0o600)
	writeTestFile(t, filepath.Join(grokHome, "hooks-paths"), "/opt/external/hook.sh\n", 0o600)
	writeTestFile(t, filepath.Join(grokHome, "hooks", "pre.sh"), "#!/bin/sh\n", 0o700)
	writeTestFile(t, filepath.Join(grokHome, "config.toml"), origGrokCfg, 0o600)

	project, err := loadWorkerProject(root)
	mustNoErr(t, err)

	// Omitted (nil) emits zero extra skill flags or overlays on any provider.
	for _, agent := range []string{AgentCodex, AgentClaude, AgentMuse, AgentAntigravity, AgentGrok} {
		cmd := buildSkillCmd(t, agent, project, root, []string{}, dispatchModeFresh, runtimeSessionID, sessionOverrides{}, newSkillTestRun(t, root, agent, dispatchModeFresh))
		joined := strings.Join(cmd.Args, " ")
		if strings.Contains(joined, "skills.config") || strings.Contains(joined, "--settings") || strings.Contains(joined, "skills.activation") || slices.Contains(cmd.Args, "-p") {
			t.Fatalf("%s omitted emitted skill flags: %v", agent, cmd.Args)
		}
		if agent == AgentAntigravity && !slices.Contains(cmd.Args, "--gemini_dir="+filepath.Join(root, ".agy")) {
			t.Fatalf("antigravity omitted changed --gemini_dir: %v", cmd.Args)
		}
		if agent == AgentGrok {
			if got, _ := clients.GetEnv(cmd.Env, grok.EnvHome); got != grokHome {
				t.Fatalf("grok omitted GROK_HOME = %q, want %q", got, grokHome)
			}
		}
	}

	allowAlpha := sessionOverrides{Skills: skillListPtr("alpha")}

	// Codex: existing projections only (no empty-mid), covers stale ancestor "retired", preserves it on disk.
	codexJoined := strings.Join(buildSkillCmd(t, AgentCodex, project, leafDir, []string{}, dispatchModeResume, runtimeSessionID, allowAlpha, newSkillTestRun(t, root, AgentCodex, dispatchModeResume)).Args, "\n")
	requireAll(t, "codex selective", func(w string) bool { return strings.Contains(codexJoined, w) }, codexJoined,
		`{path="../../../.agents/skills/alpha/SKILL.md",enabled=true}`, `{path="../../../.agents/skills/beta/SKILL.md",enabled=false}`,
		`{path="../../.agents/skills/alpha/SKILL.md",enabled=true}`, `{path="../../.agents/skills/retired/SKILL.md",enabled=false}`,
		`{path=".agents/skills/beta/SKILL.md",enabled=false}`,
	)
	if strings.Contains(codexJoined, "empty-mid") || strings.Contains(codexJoined, `path="../.agents/skills/`) {
		t.Errorf("codex emitted nonexistent empty-mid projection:\n%s", codexJoined)
	}
	_, err = os.Stat(filepath.Join(parentDir, ".agents", "skills", "retired", "SKILL.md"))
	mustNoErr(t, err)

	// Removed skill in persisted allowlist must NOT be re-enabled via stale projection,
	// and a non-allowed symlink alias sorting before an allowed skill must not disable it.
	aliasLink := filepath.Join(leafDir, ".agents", "skills", "aaa-alias")
	mustNoErr(t, os.Symlink(filepath.Join(leafDir, ".agents", "skills", "alpha"), aliasLink))
	codexEdge := strings.Join(buildSkillCmd(t, AgentCodex, project, leafDir, []string{}, dispatchModeResume, runtimeSessionID, sessionOverrides{Skills: skillListPtr("alpha", "retired")}, newSkillTestRun(t, root, AgentCodex, dispatchModeResume)).Args, "\n")
	requireAll(t, "codex removed+alias", func(w string) bool { return strings.Contains(codexEdge, w) }, codexEdge,
		`{path="../../.agents/skills/retired/SKILL.md",enabled=false}`,
		`{path=".agents/skills/alpha/SKILL.md",enabled=true}`,
	)
	mustNoErr(t, os.Remove(aliasLink))

	// Empty project.Skills with a stale ancestor projection still activates --no-skills.
	emptyProject := *project
	emptyProject.Skills = nil
	codexStaleOnly := buildSkillCmd(t, AgentCodex, &emptyProject, leafDir, []string{}, dispatchModeFresh, "", sessionOverrides{Skills: skillListPtr()}, newSkillTestRun(t, root, AgentCodex, dispatchModeFresh))
	if !strings.Contains(strings.Join(codexStaleOnly.Args, "\n"), `{path="../../.agents/skills/retired/SKILL.md",enabled=false}`) {
		t.Fatalf("codex empty project.Skills missed stale retired projection: %v", codexStaleOnly.Args)
	}

	// Claude: private --settings JSON excludes configured beta and stale ancestor retired.
	claudeCmd := buildSkillCmd(t, AgentClaude, project, leafDir, []string{}, dispatchModeFresh, runtimeSessionID, allowAlpha, newSkillTestRun(t, root, AgentClaude, dispatchModeFresh))
	idx := slices.Index(claudeCmd.Args, "--settings")
	if idx < 0 || idx+1 >= len(claudeCmd.Args) {
		t.Fatalf("claude missing --settings: %v", claudeCmd.Args)
	}
	var parsedClaude claudeSessionSkillsSettingsDoc
	mustNoErr(t, json.Unmarshal([]byte(readTestFile(t, claudeCmd.Args[idx+1])), &parsedClaude))
	if parsedClaude.SkillOverrides["alpha"] != "on" || parsedClaude.SkillOverrides["beta"] != "off" || parsedClaude.SkillOverrides["retired"] != "off" {
		t.Fatalf("claude skillOverrides = %v", parsedClaude.SkillOverrides)
	}

	// Muse: -c skills.activation.projects emits only roots with projected skills (excluding empty-mid) and covers stale retired.
	museCmd := buildSkillCmd(t, AgentMuse, project, leafDir, []string{}, dispatchModeFresh, runtimeSessionID, allowAlpha, newSkillTestRun(t, root, AgentMuse, dispatchModeFresh))
	var museProjects map[string]map[string]string
	mustNoErr(t, json.Unmarshal([]byte(argAfterPrefix(museCmd.Args, "skills.activation.projects=")), &museProjects))
	if _, hasMid := museProjects[clients.ResolvePath(midDir)]; hasMid {
		t.Fatalf("muse emitted empty intermediate ancestor %s: %#v", midDir, museProjects)
	}
	for _, wantRoot := range []string{clients.ResolvePath(root), clients.ResolvePath(leafDir)} {
		if museProjects[wantRoot][".agents/skills/alpha/SKILL.md"] != "on" || museProjects[wantRoot][".agents/skills/beta/SKILL.md"] != "off" {
			t.Fatalf("muse skills map[%s] = %#v", wantRoot, museProjects[wantRoot])
		}
	}
	if parentMap := museProjects[clients.ResolvePath(parentDir)]; parentMap[".agents/skills/alpha/SKILL.md"] != "on" || parentMap[".agents/skills/retired/SKILL.md"] != "off" {
		t.Fatalf("muse parentDir skills map = %#v", parentMap)
	}

	// Antigravity: overlay symlinks canonical stores, excludes stale retired, preserves writes, rejects null/FIFO.
	agyRun := newSkillTestRun(t, root, AgentAntigravity, dispatchModeFresh)
	agyOverlay := argAfterPrefix(buildSkillCmd(t, AgentAntigravity, project, leafDir, []string{}, dispatchModeFresh, "", allowAlpha, agyRun).Args, "--gemini_dir=")
	if target, err := os.Readlink(filepath.Join(agyOverlay, "antigravity-cli")); err != nil || target != agyAppData {
		t.Fatalf("antigravity-cli symlink = (%q, %v)", target, err)
	}
	_, err = os.Lstat(filepath.Join(agyOverlay, "config", ".migrated"))
	mustNoErr(t, err)
	var mergedAgy map[string]any
	mustNoErr(t, json.Unmarshal([]byte(readTestFile(t, filepath.Join(agyOverlay, "config", "skills.json"))), &mergedAgy))
	excludes := stringSliceFromAny(mergedAgy["exclude"])
	requireAll(t, "merged agy exclude", func(w string) bool { return slices.Contains(excludes, w) }, excludes, "beta", "retired", "custom-keep")
	if slices.Contains(excludes, "alpha") {
		t.Fatalf("merged agy exclude kept allowlisted alpha: %v", excludes)
	}
	writeTestFile(t, filepath.Join(agyOverlay, "antigravity-cli", "conv.db"), "persisted", 0o600)
	mustNoErr(t, removeSessionMCPArtifacts(agyRun.Dir))
	if _, err := os.Lstat(agyOverlay); err != nil {
		t.Fatalf("removeSessionMCPArtifacts must preserve live agy overlay: %v", err)
	}
	mustNoErr(t, removeSessionMCPRuntimeDir(agyRun.Dir))
	if _, err := os.Lstat(agyOverlay); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("agy overlay not removed after confirmed cleanup: %v", err)
	}
	if readTestFile(t, filepath.Join(agyAppData, "conv.db")) != "persisted" || readTestFile(t, filepath.Join(agyCfgDir, "skills.json")) != origAgySkills {
		t.Fatal("canonical agy state lost or skills.json mutated")
	}
	nullJSON, fifoSkills := filepath.Join(t.TempDir(), "null-skills.json"), filepath.Join(t.TempDir(), "fifo-skills.json")
	writeTestFile(t, nullJSON, "null\n", 0o600)
	mustNoErr(t, syscall.Mkfifo(fifoSkills, 0o600))
	for _, badPath := range []string{nullJSON, fifoSkills} {
		_, err = buildAntigravityMergedSkillsDoc(badPath, []string{"alpha"}, map[string]bool{})
		requireDispatchExitCode(t, err, ExitConfig)
	}

	// Grok: symlinks canonical stores, protects canonical hook/policy paths in hooks-paths, excludes existing + stale paths.
	grokRun := newSkillTestRun(t, root, AgentGrok, dispatchModeFresh)
	grokCmd := buildSkillCmd(t, AgentGrok, project, leafDir, []string{}, dispatchModeFresh, "", allowAlpha, grokRun)
	grokOverlay, _ := clients.GetEnv(grokCmd.Env, grok.EnvHome)
	if gotAuth, _ := clients.GetEnv(grokCmd.Env, grok.EnvAuthPath); gotAuth != filepath.Join(grokHome, "auth.json") {
		t.Fatalf("GROK_AUTH_PATH = %q", gotAuth)
	}
	nestedEnv := dispatchEnvironment(grokCmd.Env, project, grokRun, 1, 0)
	if _, leaked := clients.GetEnv(nestedEnv, grok.EnvAuthPath); leaked {
		t.Fatal("injected GROK_AUTH_PATH leaked into nested dispatchEnvironment")
	}
	if _, leaked := clients.GetEnv(nestedEnv, grok.EnvHome); leaked {
		t.Fatal("injected GROK_HOME leaked into nested dispatchEnvironment")
	}
	if gotAuth, _ := clients.GetEnv(buildSkillCmd(t, AgentGrok, project, root, []string{grok.EnvAuthPath + "=/custom/auth.json"}, dispatchModeFresh, "", allowAlpha, newSkillTestRun(t, root, AgentGrok, dispatchModeFresh)).Env, grok.EnvAuthPath); gotAuth != "/custom/auth.json" {
		t.Fatalf("explicit GROK_AUTH_PATH overwritten: %q", gotAuth)
	}
	for _, dir := range []string{"sessions", "logs", "memory", "installed-plugins"} {
		if target, err := os.Readlink(filepath.Join(grokOverlay, dir)); err != nil || target != filepath.Join(grokHome, dir) {
			t.Fatalf("grok %s symlink = (%q, %v)", dir, target, err)
		}
	}
	for _, rel := range []string{"trusted_folders.toml", "hooks-paths", "sandbox.toml", "managed_config.toml", "requirements.toml", filepath.Join("hooks", "pre.sh")} {
		if info, err := os.Lstat(filepath.Join(grokOverlay, rel)); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("grok %s must be a regular copy", rel)
		}
	}
	hpLines := strings.Split(strings.TrimSpace(readTestFile(t, filepath.Join(grokOverlay, "hooks-paths"))), "\n")
	resolvedGrokHome := clients.ResolvePath(grokHome)
	requireAll(t, "overlay hooks-paths", func(w string) bool { return slices.Contains(hpLines, w) }, hpLines,
		"/opt/external/hook.sh", filepath.Join(resolvedGrokHome, "hooks"), filepath.Join(resolvedGrokHome, "hooks-paths"),
		filepath.Join(resolvedGrokHome, "config.toml"), filepath.Join(resolvedGrokHome, "trusted_folders.toml"),
		filepath.Join(resolvedGrokHome, "managed_config.toml"), filepath.Join(resolvedGrokHome, "requirements.toml"), filepath.Join(resolvedGrokHome, "sandbox.toml"),
	)
	var mergedGrok map[string]any
	mustNoErr(t, toml.Unmarshal([]byte(readTestFile(t, filepath.Join(grokOverlay, "config.toml"))), &mergedGrok))
	grokIgnores := stringSliceFromAny(mergedGrok["skills"].(map[string]any)["ignore"])
	requireAll(t, "grok skills.ignore", func(w string) bool { return slices.Contains(grokIgnores, w) }, grokIgnores,
		filepath.Join(root, ".agents", "skills", "beta"), filepath.Join(root, ".claude", "skills", "beta"),
		filepath.Join(parentDir, ".agents", "skills", "retired"), filepath.Join(parentDir, ".claude", "skills", "retired"),
		filepath.Join(leafDir, ".agents", "skills", "beta"), "/custom/keep",
	)
	if slices.Contains(grokIgnores, filepath.Join(root, ".agents", "skills", "alpha")) || slices.Contains(grokIgnores, filepath.Join(midDir, ".agents", "skills", "beta")) {
		t.Fatalf("grok skills.ignore kept allowlisted or nonexistent path: %v", grokIgnores)
	}
	writeTestFile(t, filepath.Join(grokOverlay, "sessions", "chat_history.jsonl"), "{\"ok\":true}\n", 0o600)
	mustNoErr(t, os.WriteFile(filepath.Join(grokOverlay, "sandbox-blocked.999"), nil, 0o000)) // #nosec G306 -- Grok 0000 sentinel fixture.
	lockedDir := filepath.Join(grokOverlay, "locked-dir")
	writeTestFile(t, filepath.Join(lockedDir, "child"), "x", 0o600)
	mustNoErr(t, os.Chmod(lockedDir, 0o500)) // #nosec G302 -- read-only dir with child exercises removeOverlayDir EACCES retry.
	mustNoErr(t, removeSessionMCPArtifacts(grokRun.Dir))
	if _, err := os.Lstat(grokOverlay); err != nil {
		t.Fatalf("removeSessionMCPArtifacts must preserve live grok overlay: %v", err)
	}
	mustNoErr(t, removeSessionMCPRuntimeDir(grokRun.Dir))
	if _, err := os.Lstat(grokOverlay); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("grok overlay not removed after confirmed cleanup: %v", err)
	}
	if !strings.Contains(readTestFile(t, filepath.Join(grokHome, "sessions", "chat_history.jsonl")), `"ok":true`) || readTestFile(t, filepath.Join(grokHome, "config.toml")) != origGrokCfg {
		t.Fatal("canonical grok session lost or config.toml mutated")
	}
	// Symlinked canonical hooks directory must still copy its hook scripts as regular files
	// and register the resolved hooks target in overlay hooks-paths for bwrap RO protection.
	realHooksDir := filepath.Join(t.TempDir(), "real-hooks")
	writeTestFile(t, filepath.Join(realHooksDir, "linked.sh"), "#!/bin/sh\n", 0o700)
	mustNoErr(t, os.RemoveAll(filepath.Join(grokHome, "hooks")))
	mustNoErr(t, os.Symlink(realHooksDir, filepath.Join(grokHome, "hooks")))
	symOverlay, _ := clients.GetEnv(buildSkillCmd(t, AgentGrok, project, root, []string{}, dispatchModeFresh, "", allowAlpha, newSkillTestRun(t, root, AgentGrok, dispatchModeFresh)).Env, grok.EnvHome)
	if info, err := os.Lstat(filepath.Join(symOverlay, "hooks", "linked.sh")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("symlinked hooks/linked.sh must be copied as a regular file: %v", err)
	}
	symHPLines := strings.Split(strings.TrimSpace(readTestFile(t, filepath.Join(symOverlay, "hooks-paths"))), "\n")
	if !slices.Contains(symHPLines, clients.ResolvePath(realHooksDir)) {
		t.Fatalf("overlay hooks-paths missing resolved symlinked hooks target %q: %v", clients.ResolvePath(realHooksDir), symHPLines)
	}
	// Symlinked canonical hooks-paths must fail closed.
	mustNoErr(t, os.Remove(filepath.Join(grokHome, "hooks-paths")))
	mustNoErr(t, os.Symlink(filepath.Join(grokHome, "trusted_folders.toml"), filepath.Join(grokHome, "hooks-paths")))
	grokTarget, _ := lookupTarget(AgentGrok)
	_, err = buildProviderCommandForSession(grokTarget, project, root, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, "", allowAlpha, newSkillTestRun(t, root, AgentGrok, dispatchModeFresh), io.Discard)
	requireDispatchExitCode(t, err, ExitConfig)
}

func TestSessionSkillsCodexLargeCatalogAndInlineLimit(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{CodexLocalConfigDir: true})
	deep := filepath.Join(root, "d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8", "d9")
	mustNoErr(t, os.MkdirAll(deep, 0o700))
	for i := range 96 {
		name := fmt.Sprintf("repo-skill-%02d", i)
		for _, base := range []string{filepath.Join(root, ".agent-layer", "skills"), filepath.Join(root, ".agents", "skills"), filepath.Join(deep, ".agents", "skills")} {
			writeSkillFixture(t, base, name)
		}
	}
	project, err := loadWorkerProject(root)
	mustNoErr(t, err)

	// 96 skills projected at root+deep (9 levels down, empty intermediates) stays well under 64 KiB inline.
	inlineCfg := argAfterPrefix(buildSkillCmd(t, AgentCodex, project, deep, []string{}, dispatchModeFresh, "", sessionOverrides{Skills: skillListPtr()}, newSkillTestRun(t, root, AgentCodex, dispatchModeFresh)).Args, "skills.config=")
	if inlineCfg == "" || len("skills.config="+inlineCfg) >= 64*1024 || strings.Contains(inlineCfg, "d5") {
		t.Fatalf("unexpected inline skills.config (len=%d, contains d5=%t)", len(inlineCfg), strings.Contains(inlineCfg, "d5"))
	}

	// Exceeding the inline safety limit fails loudly with ExitConfig and never writes to $CODEX_HOME.
	codexHome := filepath.Join(root, ".codex")
	mustNoErr(t, os.MkdirAll(codexHome, 0o700))
	prevLimit := codexMaxInlineSkillsConfigBytes
	codexMaxInlineSkillsConfigBytes = 1024
	t.Cleanup(func() { codexMaxInlineSkillsConfigBytes = prevLimit })

	codexTarget, _ := lookupTarget(AgentCodex)
	for _, mode := range []string{dispatchModeFresh, dispatchModeResume} {
		_, err = buildProviderCommandForSession(codexTarget, project, deep, []string{}, []byte("hi"), "", "", false, mode, runtimeSessionID, sessionOverrides{Skills: skillListPtr("repo-skill-00")}, newSkillTestRun(t, root, AgentCodex, mode), io.Discard)
		requireDispatchExitCode(t, err, ExitConfig)
		if !strings.Contains(err.Error(), "inline argument safety limit") {
			t.Fatalf("mode=%s oversized error = %q", mode, err)
		}
	}
	museTarget, _ := lookupTarget(AgentMuse)
	_, err = buildProviderCommandForSession(museTarget, project, deep, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, sessionOverrides{Skills: skillListPtr("repo-skill-00")}, newSkillTestRun(t, root, AgentMuse, dispatchModeFresh), io.Discard)
	requireDispatchExitCode(t, err, ExitConfig)
	if !strings.Contains(err.Error(), "inline argument safety limit") {
		t.Fatalf("muse oversized error = %q", err)
	}
	if entries, err := os.ReadDir(codexHome); err != nil || len(entries) != 0 {
		t.Fatalf("oversized Codex scope wrote unexpected files into %s: %v, %v", codexHome, entries, err)
	}
}

func TestSessionSkillsRealWorkersConcurrencyContinueAndMCP(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	writeSkillFixture(t, filepath.Join(root, ".agent-layer", "skills"), "alpha")
	writeSkillFixture(t, filepath.Join(root, ".agent-layer", "skills"), "beta")

	binDir, gateFile := t.TempDir(), filepath.Join(t.TempDir(), "release.gate")
	codexStub := "printf '%s\\n' \"$*\" > \"$AL_RUN_DIR/observed-args.txt\"\nwhile [ ! -f \"" + gateFile + "\" ]; do sleep 0.05; done\nprintf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"ok\"}}\\n{\"type\":\"turn.completed\"}\\n'"
	writeDispatchStub(t, binDir, "codex", codexStub)
	t.Setenv("PATH", testPath(binDir))
	t.Setenv("AL_TEST_LOG", filepath.Join(t.TempDir(), "codex.log"))
	baseEnv := os.Environ()
	reapRun := func(id string) {
		if rec, err := loadRunRecord(root, id); err == nil && rec.SupervisorPID > 0 {
			waitForDetachedWorker(t, rec.SupervisorPID)
		}
	}
	assertObserved := func(label, runID string, wants ...string) {
		t.Helper()
		got := readTestFile(t, filepath.Join(filepathForRun(root, runID), "observed-args.txt"))
		requireAll(t, label, func(w string) bool { return strings.Contains(got, w) }, got, wants...)
	}

	// 1. Two concurrent real workers (reservation alpha-only + parallel empty scope) active simultaneously.
	var resBuf, s1Buf, s2Buf, contBuf bytes.Buffer
	mustNoErr(t, Reserve(ReserveOptions{Root: root, Stdout: &resBuf, Env: baseEnv}))
	reserved := decodeResultJSON(t, resBuf.Bytes())
	mustNoErr(t, Start(StartOptions{Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "first", AllowedSkills: skillListPtr("alpha"), Reservation: &reserved.Handle, Stdout: &s1Buf, Env: baseEnv}))
	r1 := decodeResultJSON(t, s1Buf.Bytes())
	t.Cleanup(func() {
		_ = os.WriteFile(gateFile, []byte("go"), 0o600)
		reapRun(r1.InvocationID)
	})
	// Retrying an already-claimed reservation must still report ExitReservationAlreadyStarted even if a skill was removed.
	err := Start(StartOptions{Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "retry", AllowedSkills: skillListPtr("removed-skill"), Reservation: &reserved.Handle, Env: baseEnv})
	requireDispatchExitCode(t, err, ExitReservationAlreadyStarted)

	mustNoErr(t, Start(StartOptions{Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "parallel", AllowedSkills: skillListPtr(), Stdout: &s2Buf, Env: baseEnv}))
	r2 := decodeResultJSON(t, s2Buf.Bytes())
	t.Cleanup(func() {
		_ = os.WriteFile(gateFile, []byte("go"), 0o600)
		reapRun(r2.InvocationID)
	})

	const workerStartupTimeout = 8 * time.Second
	obs1, obs2 := filepath.Join(filepathForRun(root, r1.InvocationID), "observed-args.txt"), filepath.Join(filepathForRun(root, r2.InvocationID), "observed-args.txt")
	bothActive := false
	for deadline := time.Now().Add(workerStartupTimeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, e1 := os.Stat(obs1); e1 == nil {
			if _, e2 := os.Stat(obs2); e2 == nil {
				bothActive = true
				break
			}
		}
	}
	if !bothActive {
		writeTestFile(t, gateFile, "go", 0o600)
		t.Fatal("concurrent workers did not both reach provider gate within deadline")
	}
	// The provider can write observed-args.txt before the worker persists running.
	for _, id := range []string{r1.InvocationID, r2.InvocationID} {
		waitForRunState(t, root, id, dispatchStateRunning, workerStartupTimeout)
	}
	writeTestFile(t, gateFile, "go", 0o600)
	waitCompleted(t, root, r1.InvocationID)
	waitCompleted(t, root, r2.InvocationID)
	assertObserved("concurrent alpha-only", r1.InvocationID, `{path=".agents/skills/alpha/SKILL.md",enabled=true}`, `{path=".agents/skills/beta/SKILL.md",enabled=false}`)
	assertObserved("concurrent empty-scope", r2.InvocationID, `{path=".agents/skills/alpha/SKILL.md",enabled=false}`, `{path=".agents/skills/beta/SKILL.md",enabled=false}`)

	// 2. Add gamma, Continue conversation 1 without flags, verify resumed worker inherits ["alpha"] and excludes gamma.
	writeSkillFixture(t, filepath.Join(root, ".agent-layer", "skills"), "gamma")
	mustNoErr(t, Continue(ContinueOptions{Root: root, WorkDir: root, Handle: r1.Handle, Prompt: "second", Stdout: &contBuf, Env: baseEnv}))
	rc := decodeResultJSON(t, contBuf.Bytes())
	t.Cleanup(func() { reapRun(rc.InvocationID) })
	waitCompleted(t, root, rc.InvocationID)
	assertObserved("resumed worker", rc.InvocationID, "exec resume --json "+runtimeSessionID,
		`{path=".agents/skills/alpha/SKILL.md",enabled=true}`, `{path=".agents/skills/beta/SKILL.md",enabled=false}`, `{path=".agents/skills/gamma/SKILL.md",enabled=false}`,
	)

	// 3. MCP dispatch_options + dispatch_start tri-state JSON observing real provider argv.
	mcpSession := newMCPTestSession(t, newMCPTestTools(root, baseEnv...))
	optData, _ := json.Marshal(callMCPTool(t, mcpSession, ToolOptions, map[string]any{}).StructuredContent)
	var mcpOpts OptionsResponse
	mustNoErr(t, json.Unmarshal(optData, &mcpOpts))
	for _, a := range mcpOpts.Agents {
		if !a.SessionSkills.Supported {
			t.Fatalf("MCP dispatch_options[%s].session_skills.supported = false", a.Agent)
		}
	}
	for _, bad := range []map[string]any{
		{"agent": AgentCodex, "allowed_skills": []string{"unknown"}, "prompt": "hi"},
		{"agent": AgentCodex, "allowed_skills": []string{}, "skill": "alpha", "prompt": "hi"},
	} {
		if !callMCPTool(t, mcpSession, ToolStart, bad).IsError {
			t.Fatalf("MCP dispatch_start(%v) should fail", bad)
		}
	}
	for _, tc := range []struct {
		args         map[string]any
		want         *[]string
		wantSubstr   []string
		forbidSubstr string
	}{
		{map[string]any{"agent": AgentCodex, "prompt": "all"}, nil, nil, "skills.config="},
		{map[string]any{"agent": AgentCodex, "allowed_skills": []string{}, "prompt": "none"}, skillListPtr(), []string{`{path=".agents/skills/alpha/SKILL.md",enabled=false}`, `{path=".agents/skills/gamma/SKILL.md",enabled=false}`}, ""},
		{map[string]any{"agent": AgentCodex, "allowed_skills": []string{"alpha"}, "prompt": "one"}, skillListPtr("alpha"), []string{`{path=".agents/skills/alpha/SKILL.md",enabled=true}`, `{path=".agents/skills/beta/SKILL.md",enabled=false}`, `{path=".agents/skills/gamma/SKILL.md",enabled=false}`}, ""},
	} {
		started := decodeToolResult(t, callMCPTool(t, mcpSession, ToolStart, tc.args))
		t.Cleanup(func() { reapRun(started.InvocationID) })
		waitCompleted(t, root, started.InvocationID)
		loaded, err := loadSession(root, started.Handle)
		mustNoErr(t, err)
		if (tc.want == nil) != (loaded.SessionSkills == nil) || (tc.want != nil && !slices.Equal(*loaded.SessionSkills, *tc.want)) {
			t.Fatalf("MCP dispatch_start(%v) persisted = %#v, want %#v", tc.args, loaded.SessionSkills, tc.want)
		}
		if tc.forbidSubstr != "" && strings.Contains(readTestFile(t, filepath.Join(filepathForRun(root, started.InvocationID), "observed-args.txt")), tc.forbidSubstr) {
			t.Fatalf("MCP dispatch_start(%v) unexpectedly passed %q", tc.args, tc.forbidSubstr)
		}
		assertObserved(fmt.Sprintf("MCP dispatch_start(%v)", tc.args), started.InvocationID, tc.wantSubstr...)
	}
}

func TestDispatchOptionsAndSessionSkillsWithUserConfig(t *testing.T) {
	xdgRoot := t.TempDir()
	userDir := filepath.Join(xdgRoot, "agent-layer")
	mustNoErr(t, config.InitUserConfig(userDir))
	for _, name := range []string{"playwright", "shared-skill", "excluded-skill"} {
		writeSkillFixture(t, filepath.Join(userDir, "skills"), name)
	}

	root := writeDispatchRepo(t, dispatchRepoConfig{})
	cfgPath := config.DefaultPaths(root).ConfigPath
	writeTestFile(t, cfgPath, readTestFile(t, cfgPath)+"\n[user_config]\nexclude_skills = [\"excluded-skill\"]\n", 0o600)
	for _, name := range []string{"shared-skill", "repo-skill"} {
		writeSkillFixture(t, filepath.Join(root, ".agent-layer", "skills"), name)
	}
	seedImportedSkill(t, root, "imported-skill")

	env := []string{config.EnvXDGConfigHome + "=" + xdgRoot, config.EnvNoUserConfig + "="}
	alwaysFound := func(string) (string, error) { return "/bin/mock", nil }
	wantSkills := []SkillOption{
		{Name: "imported-skill", Scope: "project", Source: "imported"},
		{Name: "playwright", Scope: "user", Source: "local"},
		{Name: "repo-skill", Scope: "project", Source: "local"},
		{Name: "review-plan", Scope: "project", Source: "local"},
		{Name: "shared-skill", Scope: "project", Source: "local"},
	}

	opts, err := BuildOptions(OptionsRequest{Root: root, Env: env, LookPath: alwaysFound, VersionLookup: supportedVersionsLookup})
	mustNoErr(t, err)
	if !slices.Equal(opts.Skills, wantSkills) {
		t.Fatalf("BuildOptions.Skills = %+v, want %+v", opts.Skills, wantSkills)
	}
	if _, statErr := os.Stat(filepath.Join(root, ".agent-layer", "sync.lock")); !os.IsNotExist(statErr) {
		t.Fatalf("read-only BuildOptions created project lock: %v", statErr)
	}
	projStaging := filepath.Join(root, ".agent-layer", "skills-imported", ".staging")
	writeTestFile(t, filepath.Join(projStaging, "keep"), "keep", 0o600)
	if _, err := BuildOptions(OptionsRequest{Root: root, Env: env, LookPath: alwaysFound, VersionLookup: supportedVersionsLookup}); err == nil || !strings.Contains(err.Error(), "unfinished project import transaction") {
		t.Fatalf("BuildOptions with pending staging err = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(projStaging, "keep")); statErr != nil {
		t.Fatalf("BuildOptions mutated pending project staging: %v", statErr)
	}
	mustNoErr(t, os.RemoveAll(projStaging))
	mcpSession := newMCPTestSession(t, newMCPTestTools(root, env...))
	optData, _ := json.Marshal(callMCPTool(t, mcpSession, ToolOptions, map[string]any{}).StructuredContent)
	var mcpOpts OptionsResponse
	mustNoErr(t, json.Unmarshal(optData, &mcpOpts))
	if !slices.Equal(mcpOpts.Skills, wantSkills) {
		t.Fatalf("MCP dispatch_options.Skills = %+v, want %+v", mcpOpts.Skills, wantSkills)
	}
	disabledEnv := []string{config.EnvXDGConfigHome + "=" + xdgRoot, config.EnvNoUserConfig + "=1"}
	disabledOpts, err := BuildOptions(OptionsRequest{Root: root, Env: disabledEnv, LookPath: alwaysFound, VersionLookup: supportedVersionsLookup})
	mustNoErr(t, err)
	if slices.ContainsFunc(disabledOpts.Skills, func(s SkillOption) bool { return s.Scope == "user" }) {
		t.Fatalf("AL_NO_USER_CONFIG=1 leaked user skill: %+v", disabledOpts.Skills)
	}
	// Worker env propagation and Reserve both honor caller Env even when host env differs.
	t.Setenv(config.EnvXDGConfigHome, xdgRoot)
	t.Setenv(config.EnvNoUserConfig, "")
	if wProj, err := loadWorkerProjectForWorkspace(t.Context(), root, root, workerUserConfigEnv(disabledEnv)); err != nil || projectHasSkill(wProj, "playwright") {
		t.Fatalf("worker project with disabled caller env = (%v, hasPlaywright=%v)", err, projectHasSkill(wProj, "playwright"))
	}
	t.Setenv(config.EnvNoUserConfig, "1")
	if wProj, err := loadWorkerProjectForWorkspace(t.Context(), root, root, workerUserConfigEnv(env)); err != nil || !projectHasSkill(wProj, "playwright") {
		t.Fatalf("worker project with enabled caller env = (%v, hasPlaywright=%v)", err, projectHasSkill(wProj, "playwright"))
	}
	badXDG := t.TempDir()
	mustNoErr(t, config.InitUserConfig(filepath.Join(badXDG, "agent-layer")))
	writeTestFile(t, filepath.Join(badXDG, "agent-layer", "config.toml"), "[mcp]\n", 0o600)
	t.Setenv(config.EnvXDGConfigHome, badXDG)
	t.Setenv(config.EnvNoUserConfig, "")
	mustNoErr(t, Reserve(ReserveOptions{Root: root, Env: disabledEnv, Stdout: io.Discard}))

	project, err := sync.LoadLockedSourcesForWorkspace(t.Context(), sync.RealSystem{}, root, root, env)
	mustNoErr(t, err)
	_, err = sync.RunLockedProjectForWorkspace(sync.RealSystem{}, root, root, project)
	mustNoErr(t, err)
	for _, agentName := range []string{AgentCodex, AgentClaude, AgentAntigravity, AgentGrok, AgentMuse} {
		target, ok := lookupTarget(agentName)
		if !ok {
			t.Fatalf("missing target %s", agentName)
		}
		if _, err := validateSessionSkills(project, target, skillListPtr("playwright"), "", true); err != nil {
			t.Fatalf("%s rejected user --allow-skill: %v", agentName, err)
		}
		if _, err := validateSessionSkills(project, target, skillListPtr("excluded-skill"), "", true); err == nil {
			t.Fatalf("%s accepted excluded user skill", agentName)
		}
	}
	for _, tc := range []struct {
		name   string
		skills *[]string
		want   []string
	}{
		{"allow user", skillListPtr("playwright"), []string{`{path=".agents/skills/playwright/SKILL.md",enabled=true}`, `{path=".agents/skills/repo-skill/SKILL.md",enabled=false}`}},
		{"no-skills", skillListPtr(), []string{`{path=".agents/skills/playwright/SKILL.md",enabled=false}`, `{path=".agents/skills/repo-skill/SKILL.md",enabled=false}`}},
	} {
		args := strings.Join(buildSkillCmd(t, AgentCodex, project, root, env, dispatchModeFresh, "", sessionOverrides{Skills: tc.skills}, newSkillTestRun(t, root, AgentCodex, dispatchModeFresh)).Args, "\n")
		requireAll(t, tc.name, func(w string) bool { return strings.Contains(args, w) }, args, tc.want...)
	}

	// Subdirectory dispatch keeps derived projections at the gitignored workspace root.
	testutil.InitGitRepo(t, root)
	writeTestFile(t, filepath.Join(root, ".gitignore"), "/.agent-layer/\n/.agents/\n/.claude/\n/.codex/\n/.copilot/\n/.github/copilot-instructions.md\n/.grok/\n/.grok-config/\n/.agy/\n/.mcp.json\n/.vscode/\n/AGENTS.md\n", 0o600)
	subDir := filepath.Join(root, "internal")
	writeTestFile(t, filepath.Join(subDir, "pkg.go"), "package internal\n", 0o600)
	testutil.RunGit(t, root, "add", ".gitignore", "internal/pkg.go")
	testutil.RunGit(t, root, "commit", "-m", "initial")
	for _, agentName := range []string{AgentCodex, AgentClaude} {
		target, _ := lookupTarget(agentName)
		projRoot, err := prepareTargetProjection(project, root, subDir, target)
		mustNoErr(t, err)
		if filepath.Clean(projRoot) != filepath.Clean(root) {
			t.Fatalf("%s projectionRoot = %q, want %q", agentName, projRoot, root)
		}
		mustNoErr(t, validateSkillProjection(projRoot, target, "playwright"))
	}
	if status := strings.TrimSpace(testutil.RunGit(t, root, "status", "--porcelain")); status != "" {
		t.Fatalf("nested dispatch dirtied git status:\n%s", status)
	}
}
