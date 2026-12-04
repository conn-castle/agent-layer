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

func writeTestSkill(t *testing.T, root, tier, name string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, ".agent-layer", tier, name, "SKILL.md"),
		"---\nname: "+name+"\ndescription: test skill "+name+"\n---\n# "+name+"\n", 0o600)
}

func writeProjectedSkill(t *testing.T, root, clientDir, name string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, clientDir, "skills", name, "SKILL.md"),
		"---\nname: "+name+"\ndescription: projected "+name+"\n---\n# "+name+"\n", 0o600)
}

func skillListPtr(names ...string) *[]string {
	out := make([]string, len(names))
	copy(out, names)
	return &out
}

func waitCompleted(t *testing.T, root, invocationID string) {
	t.Helper()
	var buf bytes.Buffer
	mustNoErr(t, Wait(WaitRequest{
		Root: root, InvocationID: invocationID,
		Condition: waitConditionTerminationConfirmed, Stdout: &buf, Timeout: 10 * time.Second,
	}))
	var res Result
	mustNoErr(t, json.Unmarshal(buf.Bytes(), &res))
	if res.State != dispatchStateCompleted || !res.TerminationConfirmed {
		t.Fatalf("invocation %s wait = %+v, want completed+confirmed", invocationID, res)
	}
}

func TestSessionSkillsOptionsAndValidation(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	writeTestSkill(t, root, "skills", "alpha")
	writeTestSkill(t, root, config.ImportedSkillsDirName, "imp-skill")
	writeTestFile(t, filepath.Join(root, ".agent-layer", "skills.lock.json"),
		`{"version":1,"skills":[{"name":"imp-skill","repository":"https://example.test/s.git","selector":"s/imp-skill","selected_path":"s/imp-skill","configured_ref":"","resolved_ref":"main","ref_kind":"branch","tracking":"tracked","commit":"`+strings.Repeat("a", 40)+`","tree_hash":"sha256:`+strings.Repeat("b", 64)+`"}]}`, 0o600)

	for _, env := range [][]string{
		{"AL_NO_NETWORK=1"},
		{benchmarkPolicyTargetsEnv + `=[{"agent":"codex","model":"m","reasoning_effort":"low"},{"agent":"grok","model":"g","reasoning_effort":"high"}]`},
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
		mustNoErr(t, validateSessionSkillsForProject(project, codexTarget, tc.allowed, tc.skill, tc.requireKnown))
	}

	unsupported := codexTarget
	unsupported.SessionSkillsSupported = false
	for _, tc := range []struct {
		target  targetMeta
		allowed *[]string
		skill   string
	}{
		{codexTarget, skillListPtr(""), ""},
		{codexTarget, skillListPtr("  "), ""},
		{codexTarget, skillListPtr(" alpha "), ""},
		{codexTarget, skillListPtr("alpha", "alpha"), ""},
		{codexTarget, skillListPtr("missing"), ""},
		{codexTarget, skillListPtr(), "alpha"},
		{codexTarget, skillListPtr("alpha"), "imp-skill"},
		{unsupported, skillListPtr("alpha"), ""},
	} {
		err := validateSessionSkillsForProject(project, tc.target, tc.allowed, tc.skill, true)
		if err == nil {
			t.Fatalf("expected ExitUsage for allowed=%v skill=%q", tc.allowed, tc.skill)
		}
		requireDispatchExitCode(t, err, ExitUsage)
	}

	// Start must reject unknown allowlisted skills and conflicting --skill BEFORE
	// reading an unwritten FIFO prompt file or acquiring the MCP provider slot.
	fifoPath := filepath.Join(t.TempDir(), "prompt.fifo")
	mustNoErr(t, syscall.Mkfifo(fifoPath, 0o600))
	for _, tc := range []struct {
		allowed *[]string
		skill   string
	}{
		{skillListPtr("unknown"), ""},
		{skillListPtr(), "alpha"},
		{skillListPtr("alpha"), "imp-skill"},
	} {
		calledProvider := false
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := Start(StartOptions{
			Context: ctx, Root: root, WorkDir: root, Agent: AgentCodex,
			PromptFile: fifoPath, AllowedSkills: tc.allowed, Skill: tc.skill,
			Env: []string{}, LookPath: alwaysFound, VersionLookup: supportedVersionsLookup,
			beforeProvider: func(context.Context, string) (func(), error) {
				calledProvider = true
				return func() {}, nil
			},
		})
		cancel()
		requireDispatchExitCode(t, err, ExitUsage)
		if calledProvider {
			t.Fatalf("beforeProvider acquired before validating allowed=%v skill=%q", tc.allowed, tc.skill)
		}
	}
}

func TestSessionSkillsProviderCommandsAndCanonicalHomes(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	writeTestSkill(t, root, "skills", "alpha")
	writeTestSkill(t, root, "skills", "beta")
	parentDir := filepath.Join(root, "parent")
	midDir := filepath.Join(parentDir, "empty-mid")
	leafDir := filepath.Join(midDir, "leaf")
	mustNoErr(t, os.MkdirAll(leafDir, 0o700))

	// Project current skills at root/leaf and a stale "retired" projection at parentDir
	// (removed from .agent-layer/skills/ so it exists only on disk in parentDir).
	for _, dir := range []string{root, leafDir} {
		for _, name := range []string{"alpha", "beta"} {
			writeProjectedSkill(t, dir, ".agents", name)
			writeProjectedSkill(t, dir, ".claude", name)
		}
	}
	writeProjectedSkill(t, parentDir, ".agents", "alpha")
	writeProjectedSkill(t, parentDir, ".agents", "retired")
	writeProjectedSkill(t, parentDir, ".claude", "retired")

	agyAppData := filepath.Join(root, ".agy", "antigravity-cli")
	agyCfgDir := filepath.Join(root, ".agy", "config")
	origAgySkills := `{"exclude":["alpha","custom-keep"],"entries":[{"path":"/extra"}]}`
	writeTestFile(t, filepath.Join(agyAppData, "mcp_config.json"), `{"mcpServers":{}}`, 0o600)
	writeTestFile(t, filepath.Join(agyCfgDir, "skills.json"), origAgySkills, 0o600)

	grokHome := filepath.Join(root, ".grok-config")
	origGrokCfg := "[compat.claude]\nagents = false\n[skills]\nignore = [" + encodeTOMLBasicString(filepath.Join(root, ".agents", "skills", "alpha")) + ", \"/custom/keep\"]\n"
	const hooksPathsBody = "/opt/external/hook.sh\n"
	writeTestFile(t, filepath.Join(grokHome, "auth.json"), `{"token":"t"}`, 0o600)
	writeTestFile(t, filepath.Join(grokHome, "trusted_folders.toml"), "[folders]\n", 0o600)
	writeTestFile(t, filepath.Join(grokHome, "hooks-paths"), hooksPathsBody, 0o600)
	writeTestFile(t, filepath.Join(grokHome, "hooks", "pre.sh"), "#!/bin/sh\n", 0o700)
	writeTestFile(t, filepath.Join(grokHome, "config.toml"), origGrokCfg, 0o600)

	project, err := loadWorkerProject(root)
	mustNoErr(t, err)
	newRun := func(agent string) *dispatchRun {
		r, err := newDispatchRun(root, agent, supportedProviderVersions[agent], dispatchModeFresh)
		mustNoErr(t, err)
		t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(r.Dir) })
		return r
	}

	// Omitted (nil) emits zero extra skill flags or overlays on any provider.
	for _, agent := range []string{AgentCodex, AgentClaude, AgentMuse, AgentAntigravity, AgentGrok} {
		target, _ := lookupTarget(agent)
		cmd, err := buildProviderCommandForSession(target, project, root, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, nil, nil, newRun(agent), io.Discard)
		mustNoErr(t, err)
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

	allowAlpha := skillListPtr("alpha")

	// Codex: emits only existing projections (excluding empty-mid), covers stale ancestor "retired", and preserves it on disk.
	codexTarget, _ := lookupTarget(AgentCodex)
	codexSel, err := buildProviderCommandForSession(codexTarget, project, leafDir, []string{}, []byte("hi"), "", "", false, dispatchModeResume, runtimeSessionID, nil, allowAlpha, newRun(AgentCodex), io.Discard)
	mustNoErr(t, err)
	codexJoined := strings.Join(codexSel.Args, "\n")
	for _, want := range []string{
		`{path="../../../.agents/skills/alpha/SKILL.md",enabled=true}`,
		`{path="../../../.agents/skills/beta/SKILL.md",enabled=false}`,
		`{path="../../.agents/skills/alpha/SKILL.md",enabled=true}`,
		`{path="../../.agents/skills/retired/SKILL.md",enabled=false}`,
		`{path=".agents/skills/beta/SKILL.md",enabled=false}`,
	} {
		if !strings.Contains(codexJoined, want) {
			t.Errorf("codex selective missing %q in:\n%s", want, codexJoined)
		}
	}
	if strings.Contains(codexJoined, "empty-mid") || strings.Contains(codexJoined, `path="../.agents/skills/`) {
		t.Errorf("codex emitted nonexistent empty-mid projection:\n%s", codexJoined)
	}
	if _, err := os.Stat(filepath.Join(parentDir, ".agents", "skills", "retired", "SKILL.md")); err != nil {
		t.Fatalf("stale ancestor projection mutated/removed: %v", err)
	}

	// Empty project.Skills with a stale ancestor projection still activates --no-skills.
	emptyProject := *project
	emptyProject.Skills = nil
	codexStaleOnly, err := buildProviderCommandForSession(codexTarget, &emptyProject, leafDir, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, "", nil, skillListPtr(), newRun(AgentCodex), io.Discard)
	mustNoErr(t, err)
	if !strings.Contains(strings.Join(codexStaleOnly.Args, "\n"), `{path="../../.agents/skills/retired/SKILL.md",enabled=false}`) {
		t.Fatalf("codex empty project.Skills missed stale retired projection: %v", codexStaleOnly.Args)
	}

	// Claude: private --settings JSON excludes both configured beta and stale ancestor retired.
	claudeTarget, _ := lookupTarget(AgentClaude)
	claudeCmd, err := buildProviderCommandForSession(claudeTarget, project, leafDir, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, nil, allowAlpha, newRun(AgentClaude), io.Discard)
	mustNoErr(t, err)
	idx := slices.Index(claudeCmd.Args, "--settings")
	if idx < 0 || idx+1 >= len(claudeCmd.Args) {
		t.Fatalf("claude missing --settings: %v", claudeCmd.Args)
	}
	rawSettings, err := os.ReadFile(claudeCmd.Args[idx+1]) // #nosec G304 -- test staged path.
	mustNoErr(t, err)
	var parsedClaude claudeSessionSkillsSettingsDoc
	mustNoErr(t, json.Unmarshal(rawSettings, &parsedClaude))
	if parsedClaude.SkillOverrides["alpha"] != "on" || parsedClaude.SkillOverrides["beta"] != "off" || parsedClaude.SkillOverrides["retired"] != "off" {
		t.Fatalf("claude skillOverrides = %v", parsedClaude.SkillOverrides)
	}

	// Muse: -c skills.activation.projects keyed by canonical resolved root including stale retired.
	museTarget, _ := lookupTarget(AgentMuse)
	museCmd, err := buildProviderCommandForSession(museTarget, project, leafDir, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, nil, allowAlpha, newRun(AgentMuse), io.Discard)
	mustNoErr(t, err)
	var museProjects map[string]map[string]string
	for _, arg := range museCmd.Args {
		if after, ok := strings.CutPrefix(arg, "skills.activation.projects="); ok {
			mustNoErr(t, json.Unmarshal([]byte(after), &museProjects))
		}
	}
	canonRoot := clients.ResolvePath(root)
	if museProjects[canonRoot][".agents/skills/alpha/SKILL.md"] != "on" ||
		museProjects[canonRoot][".agents/skills/beta/SKILL.md"] != "off" ||
		museProjects[canonRoot][".agents/skills/retired/SKILL.md"] != "off" {
		t.Fatalf("muse skills map = %#v", museProjects)
	}

	// Antigravity: overlay symlinks canonical stores, excludes stale retired, preserves canonical writes, rejects null/FIFO.
	agyTarget, _ := lookupTarget(AgentAntigravity)
	agyRun := newRun(AgentAntigravity)
	agyCmd, err := buildProviderCommandForSession(agyTarget, project, leafDir, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, "", nil, allowAlpha, agyRun, io.Discard)
	mustNoErr(t, err)
	var agyOverlay string
	for _, arg := range agyCmd.Args {
		if after, ok := strings.CutPrefix(arg, "--gemini_dir="); ok {
			agyOverlay = after
		}
	}
	if target, err := os.Readlink(filepath.Join(agyOverlay, "antigravity-cli")); err != nil || target != agyAppData {
		t.Fatalf("antigravity-cli symlink = (%q, %v)", target, err)
	}
	if _, err := os.Lstat(filepath.Join(agyOverlay, "config", ".migrated")); err != nil {
		t.Fatalf("overlay missing .migrated guard: %v", err)
	}
	var mergedAgy map[string]any
	rawAgy, err := os.ReadFile(filepath.Join(agyOverlay, "config", "skills.json")) // #nosec G304 -- test overlay file.
	mustNoErr(t, err)
	mustNoErr(t, json.Unmarshal(rawAgy, &mergedAgy))
	excludes := stringSliceFromAny(mergedAgy["exclude"])
	if slices.Contains(excludes, "alpha") || !slices.Contains(excludes, "beta") || !slices.Contains(excludes, "retired") || !slices.Contains(excludes, "custom-keep") {
		t.Fatalf("merged agy exclude = %v", excludes)
	}
	writeTestFile(t, filepath.Join(agyOverlay, "antigravity-cli", "conv.db"), "persisted", 0o600)
	mustNoErr(t, removeSessionMCPArtifacts(agyRun.Dir))
	if _, err := os.Lstat(agyOverlay); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("agy overlay not removed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(agyAppData, "conv.db")); err != nil || string(got) != "persisted" { // #nosec G304 -- canonical test file.
		t.Fatalf("canonical agy state lost: %q, %v", got, err)
	}
	if got, _ := os.ReadFile(filepath.Join(agyCfgDir, "skills.json")); string(got) != origAgySkills { // #nosec G304 -- canonical test file.
		t.Fatalf("canonical agy skills.json mutated: %s", got)
	}
	nullJSON := filepath.Join(t.TempDir(), "null-skills.json")
	writeTestFile(t, nullJSON, "null\n", 0o600)
	_, err = buildAntigravityMergedSkillsDoc(nullJSON, []string{"alpha"}, map[string]bool{})
	requireDispatchExitCode(t, err, ExitConfig)
	fifoSkills := filepath.Join(t.TempDir(), "fifo-skills.json")
	mustNoErr(t, syscall.Mkfifo(fifoSkills, 0o600))
	_, err = buildAntigravityMergedSkillsDoc(fifoSkills, []string{"alpha"}, map[string]bool{})
	requireDispatchExitCode(t, err, ExitConfig)

	// Grok: symlinks canonical stores, registers canonical hook/policy paths + external hooks-paths for bwrap RO protection, excludes only existing + stale paths.
	grokTarget, _ := lookupTarget(AgentGrok)
	grokRun := newRun(AgentGrok)
	grokCmd, err := buildProviderCommandForSession(grokTarget, project, leafDir, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, "", nil, allowAlpha, grokRun, io.Discard)
	mustNoErr(t, err)
	grokOverlay, _ := clients.GetEnv(grokCmd.Env, grok.EnvHome)
	if gotAuth, _ := clients.GetEnv(grokCmd.Env, grok.EnvAuthPath); gotAuth != filepath.Join(grokHome, "auth.json") {
		t.Fatalf("GROK_AUTH_PATH = %q", gotAuth)
	}
	if _, leaked := clients.GetEnv(dispatchEnvironment(grokCmd.Env, project, grokRun, 1, 0), grok.EnvAuthPath); leaked {
		t.Fatal("injected GROK_AUTH_PATH leaked into nested dispatchEnvironment")
	}
	userAuthCmd, err := buildProviderCommandForSession(grokTarget, project, root, []string{grok.EnvAuthPath + "=/custom/auth.json"}, []byte("hi"), "", "", false, dispatchModeFresh, "", nil, allowAlpha, newRun(AgentGrok), io.Discard)
	mustNoErr(t, err)
	if gotAuth, _ := clients.GetEnv(userAuthCmd.Env, grok.EnvAuthPath); gotAuth != "/custom/auth.json" {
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
	gotHP, err := os.ReadFile(filepath.Join(grokOverlay, "hooks-paths")) // #nosec G304 -- test overlay file.
	mustNoErr(t, err)
	hpLines := strings.Split(strings.TrimSpace(string(gotHP)), "\n")
	resolvedGrokHome := clients.ResolvePath(grokHome)
	for _, want := range []string{
		"/opt/external/hook.sh",
		filepath.Join(resolvedGrokHome, "hooks"),
		filepath.Join(resolvedGrokHome, "hooks-paths"),
		filepath.Join(resolvedGrokHome, "config.toml"),
		filepath.Join(resolvedGrokHome, "trusted_folders.toml"),
		filepath.Join(resolvedGrokHome, "managed_config.toml"),
		filepath.Join(resolvedGrokHome, "requirements.toml"),
		filepath.Join(resolvedGrokHome, "sandbox.toml"),
	} {
		if !slices.Contains(hpLines, want) {
			t.Errorf("overlay hooks-paths missing protected entry %q:\n%s", want, gotHP)
		}
	}
	var mergedGrok map[string]any
	rawGrok, err := os.ReadFile(filepath.Join(grokOverlay, "config.toml")) // #nosec G304 -- test overlay file.
	mustNoErr(t, err)
	mustNoErr(t, toml.Unmarshal(rawGrok, &mergedGrok))
	grokIgnores := stringSliceFromAny(mergedGrok["skills"].(map[string]any)["ignore"])
	for _, want := range []string{
		filepath.Join(root, ".agents", "skills", "beta"),
		filepath.Join(root, ".claude", "skills", "beta"),
		filepath.Join(parentDir, ".agents", "skills", "retired"),
		filepath.Join(parentDir, ".claude", "skills", "retired"),
		filepath.Join(leafDir, ".agents", "skills", "beta"),
		"/custom/keep",
	} {
		if !slices.Contains(grokIgnores, want) {
			t.Errorf("grok skills.ignore missing %q: %v", want, grokIgnores)
		}
	}
	if slices.Contains(grokIgnores, filepath.Join(root, ".agents", "skills", "alpha")) ||
		slices.Contains(grokIgnores, filepath.Join(midDir, ".agents", "skills", "beta")) {
		t.Fatalf("grok skills.ignore kept allowlisted or nonexistent path: %v", grokIgnores)
	}
	writeTestFile(t, filepath.Join(grokOverlay, "sessions", "chat_history.jsonl"), "{\"ok\":true}\n", 0o600)
	mustNoErr(t, os.WriteFile(filepath.Join(grokOverlay, "sandbox-blocked.999"), nil, 0o000)) // #nosec G306 -- Grok 0000 sentinel fixture.
	mustNoErr(t, os.Mkdir(filepath.Join(grokOverlay, "locked-dir"), 0o500))
	mustNoErr(t, removeSessionMCPArtifacts(grokRun.Dir))
	if _, err := os.Lstat(grokOverlay); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("grok overlay not removed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(grokHome, "sessions", "chat_history.jsonl")); err != nil || !strings.Contains(string(got), `"ok":true`) { // #nosec G304 -- canonical test file.
		t.Fatalf("canonical grok session lost: %q, %v", got, err)
	}
	if got, _ := os.ReadFile(filepath.Join(grokHome, "config.toml")); string(got) != origGrokCfg { // #nosec G304 -- canonical test file.
		t.Fatalf("canonical grok config.toml mutated: %s", got)
	}
	// Symlinked canonical hooks-paths must fail closed instead of masking Grok's symlink rejection.
	mustNoErr(t, os.Remove(filepath.Join(grokHome, "hooks-paths")))
	mustNoErr(t, os.Symlink(filepath.Join(grokHome, "trusted_folders.toml"), filepath.Join(grokHome, "hooks-paths")))
	_, err = buildProviderCommandForSession(grokTarget, project, root, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, "", nil, allowAlpha, newRun(AgentGrok), io.Discard)
	requireDispatchExitCode(t, err, ExitConfig)
}

func TestSessionSkillsCodexLargeCatalogAndProfileOverflow(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	deep := filepath.Join(root, "d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8", "d9")
	mustNoErr(t, os.MkdirAll(deep, 0o700))
	for i := range 96 {
		name := fmt.Sprintf("repo-skill-%02d", i)
		writeTestSkill(t, root, "skills", name)
		writeProjectedSkill(t, root, ".agents", name)
		writeProjectedSkill(t, deep, ".agents", name)
	}
	project, err := loadWorkerProject(root)
	mustNoErr(t, err)
	codexTarget, _ := lookupTarget(AgentCodex)

	// 96 skills projected at root+deep (9 levels down, empty intermediates) stays well under 64 KiB inline.
	runInline, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], dispatchModeFresh)
	mustNoErr(t, err)
	t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(runInline.Dir) })
	cmdInline, err := buildProviderCommandForSession(codexTarget, project, deep, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, "", nil, skillListPtr(), runInline, io.Discard)
	mustNoErr(t, err)
	var inlineCfg string
	for _, arg := range cmdInline.Args {
		if strings.HasPrefix(arg, "skills.config=") {
			inlineCfg = arg
		}
	}
	if inlineCfg == "" || len(inlineCfg) >= 64*1024 {
		t.Fatalf("expected compact inline skills.config < 64 KiB, got len=%d", len(inlineCfg))
	}
	if strings.Contains(inlineCfg, "d5") {
		t.Fatalf("inline skills.config emitted nonexistent intermediate ancestor")
	}

	// Overflow beyond inline threshold switches to per-run $CODEX_HOME/<profile>.config.toml on both fresh and resume, and cleans up.
	prevLimit := codexMaxInlineSkillsConfigBytes
	codexMaxInlineSkillsConfigBytes = 1024
	t.Cleanup(func() { codexMaxInlineSkillsConfigBytes = prevLimit })

	for _, tc := range []struct {
		mode     string
		localDir bool
		env      []string
		wantHome string
	}{
		{dispatchModeFresh, true, []string{}, filepath.Join(root, ".codex")},
		{dispatchModeResume, false, []string{"HOME=" + filepath.Join(root, "fake-home")}, filepath.Join(root, "fake-home", ".codex")},
	} {
		projCopy := *project
		localDir := tc.localDir
		projCopy.Config.Agents.Codex.LocalConfigDir = &localDir
		runOver, err := newDispatchRun(root, AgentCodex, supportedProviderVersions[AgentCodex], tc.mode)
		mustNoErr(t, err)
		t.Cleanup(func() { _ = removeSessionMCPRuntimeDir(runOver.Dir) })
		cmdOver, err := buildProviderCommandForSession(codexTarget, &projCopy, deep, tc.env, []byte("hi"), "", "", false, tc.mode, runtimeSessionID, nil, skillListPtr("repo-skill-00"), runOver, io.Discard)
		mustNoErr(t, err)
		if len(cmdOver.Args) < 3 || cmdOver.Args[0] != execSubcommand || cmdOver.Args[1] != "-p" {
			t.Fatalf("mode=%s overflow args = %v, want exec -p <profile> ...", tc.mode, cmdOver.Args)
		}
		if tc.mode == dispatchModeResume && (len(cmdOver.Args) < 4 || cmdOver.Args[3] != "resume") {
			t.Fatalf("resume overflow args = %v, want exec -p <profile> resume ...", cmdOver.Args)
		}
		for _, arg := range cmdOver.Args {
			if strings.HasPrefix(arg, "skills.config=") {
				t.Fatalf("overflow should not pass inline skills.config: %v", cmdOver.Args)
			}
		}
		profilePath := filepath.Join(tc.wantHome, cmdOver.Args[2]+sessionSkillsCodexProfileSuffix)
		rawProf, err := os.ReadFile(profilePath) // #nosec G304 -- test staged profile.
		mustNoErr(t, err)
		var parsed struct {
			Skills struct {
				Config []struct {
					Path    string `toml:"path"`
					Enabled bool   `toml:"enabled"`
				} `toml:"config"`
			} `toml:"skills"`
		}
		mustNoErr(t, toml.Unmarshal(rawProf, &parsed))
		if len(parsed.Skills.Config) != 192 {
			t.Fatalf("profile skills.config entries = %d, want 192", len(parsed.Skills.Config))
		}
		var enabledCount int
		for _, entry := range parsed.Skills.Config {
			if !filepath.IsAbs(entry.Path) {
				t.Fatalf("profile path must be absolute: %q", entry.Path)
			}
			if entry.Enabled {
				enabledCount++
			}
		}
		if enabledCount != 2 {
			t.Fatalf("profile enabled entries = %d, want 2 (repo-skill-00 at root+deep)", enabledCount)
		}
		mustNoErr(t, removeSessionMCPArtifacts(runOver.Dir))
		if _, err := os.Lstat(profilePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("overflow profile file not cleaned up: %v", err)
		}
	}
}

func TestSessionSkillsRealWorkersConcurrencyContinueAndMCP(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	writeTestSkill(t, root, "skills", "alpha")
	writeTestSkill(t, root, "skills", "beta")

	// Real detached workers running a stub Codex provider that records exact argv per run.
	binDir := t.TempDir()
	gateFile := filepath.Join(t.TempDir(), "release.gate")
	codexStub := `printf '%s\n' "$*" > "$AL_RUN_DIR/observed-args.txt"
while [ ! -f "` + gateFile + `" ]; do sleep 0.05; done
printf '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}\n'
printf '{"type":"turn.completed"}\n'`
	writeDispatchStub(t, binDir, "codex", codexStub)
	t.Setenv("PATH", testPath(binDir))
	t.Setenv("AL_TEST_LOG", filepath.Join(t.TempDir(), "codex.log"))
	baseEnv := os.Environ()

	// 1. Start two concurrent real workers (reservation alpha-only + parallel empty scope) active together.
	var resBuf, s1Buf, s2Buf, contBuf bytes.Buffer
	mustNoErr(t, Reserve(ReserveOptions{Root: root, Stdout: &resBuf, Env: baseEnv}))
	var reserved Result
	mustNoErr(t, json.Unmarshal(resBuf.Bytes(), &reserved))
	mustNoErr(t, Start(StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "first",
		AllowedSkills: skillListPtr("alpha"), Reservation: &reserved.Handle,
		Stdout: &s1Buf, Env: baseEnv,
	}))
	mustNoErr(t, Start(StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "parallel",
		AllowedSkills: skillListPtr(), Stdout: &s2Buf, Env: baseEnv,
	}))
	var r1, r2 Result
	mustNoErr(t, json.Unmarshal(s1Buf.Bytes(), &r1))
	mustNoErr(t, json.Unmarshal(s2Buf.Bytes(), &r2))
	reapRun := func(id string) {
		if rec, err := loadRunRecord(root, id); err == nil && rec.SupervisorPID > 0 {
			waitForDetachedWorker(t, rec.SupervisorPID)
		}
	}
	t.Cleanup(func() { reapRun(r1.InvocationID); reapRun(r2.InvocationID) })

	// Prove BOTH real workers have launched the provider simultaneously while both runs are still running.
	obs1 := filepath.Join(filepathForRun(root, r1.InvocationID), "observed-args.txt")
	obs2 := filepath.Join(filepathForRun(root, r2.InvocationID), "observed-args.txt")
	deadline := time.Now().Add(8 * time.Second)
	bothActive := false
	for time.Now().Before(deadline) {
		_, e1 := os.Stat(obs1)
		_, e2 := os.Stat(obs2)
		if e1 == nil && e2 == nil {
			bothActive = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !bothActive {
		writeTestFile(t, gateFile, "go", 0o600)
		t.Fatalf("concurrent workers did not both reach provider gate within deadline (obs1=%v obs2=%v)", obs1, obs2)
	}
	for _, id := range []string{r1.InvocationID, r2.InvocationID} {
		rec, err := loadRunRecord(root, id)
		mustNoErr(t, err)
		if rec.State != dispatchStateRunning {
			writeTestFile(t, gateFile, "go", 0o600)
			t.Fatalf("invocation %s state = %q while gated, want running", id, rec.State)
		}
	}
	writeTestFile(t, gateFile, "go", 0o600)
	waitCompleted(t, root, r1.InvocationID)
	waitCompleted(t, root, r2.InvocationID)

	args1, err := os.ReadFile(obs1) // #nosec G304 -- test run capture.
	mustNoErr(t, err)
	args2, err := os.ReadFile(obs2) // #nosec G304 -- test run capture.
	mustNoErr(t, err)
	if !strings.Contains(string(args1), `{path=".agents/skills/alpha/SKILL.md",enabled=true}`) ||
		!strings.Contains(string(args1), `{path=".agents/skills/beta/SKILL.md",enabled=false}`) {
		t.Fatalf("concurrent alpha-only worker args = %s", args1)
	}
	if !strings.Contains(string(args2), `{path=".agents/skills/alpha/SKILL.md",enabled=false}`) ||
		!strings.Contains(string(args2), `{path=".agents/skills/beta/SKILL.md",enabled=false}`) {
		t.Fatalf("concurrent empty-scope worker args = %s", args2)
	}

	// 2. Add gamma, Continue conversation 1 without flags, verify resumed worker inherits ["alpha"] and excludes gamma.
	writeTestSkill(t, root, "skills", "gamma")
	mustNoErr(t, Continue(ContinueOptions{
		Root: root, WorkDir: root, Handle: r1.Handle, Prompt: "second",
		Stdout: &contBuf, Env: baseEnv,
	}))
	var rc Result
	mustNoErr(t, json.Unmarshal(contBuf.Bytes(), &rc))
	t.Cleanup(func() { reapRun(rc.InvocationID) })
	waitCompleted(t, root, rc.InvocationID)
	contArgs, err := os.ReadFile(filepath.Join(filepathForRun(root, rc.InvocationID), "observed-args.txt")) // #nosec G304 -- test run capture.
	mustNoErr(t, err)
	for _, want := range []string{
		"exec resume --json " + runtimeSessionID,
		`{path=".agents/skills/alpha/SKILL.md",enabled=true}`,
		`{path=".agents/skills/beta/SKILL.md",enabled=false}`,
		`{path=".agents/skills/gamma/SKILL.md",enabled=false}`,
	} {
		if !strings.Contains(string(contArgs), want) {
			t.Fatalf("resumed worker args missing %q:\n%s", want, contArgs)
		}
	}

	// 3. MCP dispatch_options + dispatch_start tri-state JSON (omitted, [], ["alpha"], invalid) observing real provider argv.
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
		{map[string]any{"agent": AgentCodex, "allowed_skills": []string{}, "prompt": "none"}, skillListPtr(), []string{
			`{path=".agents/skills/alpha/SKILL.md",enabled=false}`,
			`{path=".agents/skills/gamma/SKILL.md",enabled=false}`,
		}, ""},
		{map[string]any{"agent": AgentCodex, "allowed_skills": []string{"alpha"}, "prompt": "one"}, skillListPtr("alpha"), []string{
			`{path=".agents/skills/alpha/SKILL.md",enabled=true}`,
			`{path=".agents/skills/beta/SKILL.md",enabled=false}`,
			`{path=".agents/skills/gamma/SKILL.md",enabled=false}`,
		}, ""},
	} {
		started := decodeToolResult(t, callMCPTool(t, mcpSession, ToolStart, tc.args))
		t.Cleanup(func() { reapRun(started.InvocationID) })
		waitCompleted(t, root, started.InvocationID)
		loaded, err := loadSession(root, started.Handle)
		mustNoErr(t, err)
		if (tc.want == nil) != (loaded.SessionSkills == nil) || (tc.want != nil && !slices.Equal(*loaded.SessionSkills, *tc.want)) {
			t.Fatalf("MCP dispatch_start(%v) persisted = %#v, want %#v", tc.args, loaded.SessionSkills, tc.want)
		}
		mcpArgs, err := os.ReadFile(filepath.Join(filepathForRun(root, started.InvocationID), "observed-args.txt")) // #nosec G304 -- test run capture.
		mustNoErr(t, err)
		if tc.forbidSubstr != "" && strings.Contains(string(mcpArgs), tc.forbidSubstr) {
			t.Fatalf("MCP dispatch_start(%v) unexpectedly passed %q:\n%s", tc.args, tc.forbidSubstr, mcpArgs)
		}
		for _, want := range tc.wantSubstr {
			if !strings.Contains(string(mcpArgs), want) {
				t.Fatalf("MCP dispatch_start(%v) args missing %q:\n%s", tc.args, want, mcpArgs)
			}
		}
	}
}
