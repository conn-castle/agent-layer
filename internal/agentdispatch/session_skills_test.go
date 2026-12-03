package agentdispatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func skillListPtr(names ...string) *[]string {
	out := make([]string, len(names))
	copy(out, names)
	return &out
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
}

func TestSessionSkillsProviderCommandsAndCanonicalHomes(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	writeTestSkill(t, root, "skills", "alpha")
	writeTestSkill(t, root, "skills", "beta")
	subWorkDir := filepath.Join(root, "sub")
	mustNoErr(t, os.MkdirAll(subWorkDir, 0o700))

	agyAppData := filepath.Join(root, ".agy", "antigravity-cli")
	agyCfgDir := filepath.Join(root, ".agy", "config")
	origAgySkills := `{"exclude":["alpha","custom-keep"],"entries":[{"path":"/extra"}]}`
	writeTestFile(t, filepath.Join(agyAppData, "mcp_config.json"), `{"mcpServers":{}}`, 0o600)
	writeTestFile(t, filepath.Join(agyCfgDir, "skills.json"), origAgySkills, 0o600)

	grokHome := filepath.Join(root, ".grok-config")
	origGrokCfg := "[compat.claude]\nagents = false\n[skills]\nignore = [" + encodeTOMLBasicString(filepath.Join(root, ".agents", "skills", "alpha")) + ", \"/custom/keep\"]\n"
	writeTestFile(t, filepath.Join(grokHome, "auth.json"), `{"token":"t"}`, 0o600)
	writeTestFile(t, filepath.Join(grokHome, "trusted_folders.toml"), "[folders]\n", 0o600)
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
		if strings.Contains(joined, "skills.config") || strings.Contains(joined, "--settings") || strings.Contains(joined, "skills.activation") {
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

	// Codex: -c skills.config covers workspaceRoot and workDir.
	codexTarget, _ := lookupTarget(AgentCodex)
	codexCmd, err := buildProviderCommandForSession(codexTarget, project, subWorkDir, []string{}, []byte("hi"), "", "", false, dispatchModeResume, runtimeSessionID, nil, allowAlpha, newRun(AgentCodex), io.Discard)
	mustNoErr(t, err)
	for _, want := range []string{
		filepath.Join(root, ".agents", "skills", "alpha", "SKILL.md") + `",enabled=true}`,
		filepath.Join(root, ".agents", "skills", "beta", "SKILL.md") + `",enabled=false}`,
		filepath.Join(subWorkDir, ".agents", "skills", "beta", "SKILL.md") + `",enabled=false}`,
	} {
		if !strings.Contains(strings.Join(codexCmd.Args, "\n"), want) {
			t.Errorf("codex missing %q", want)
		}
	}

	// Claude: private --settings JSON with skillOverrides.
	claudeTarget, _ := lookupTarget(AgentClaude)
	claudeCmd, err := buildProviderCommandForSession(claudeTarget, project, root, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, nil, allowAlpha, newRun(AgentClaude), io.Discard)
	mustNoErr(t, err)
	idx := slices.Index(claudeCmd.Args, "--settings")
	if idx < 0 || idx+1 >= len(claudeCmd.Args) {
		t.Fatalf("claude missing --settings: %v", claudeCmd.Args)
	}
	rawSettings, err := os.ReadFile(claudeCmd.Args[idx+1]) // #nosec G304 -- test staged path.
	mustNoErr(t, err)
	var parsedClaude claudeSessionSkillsSettingsDoc
	mustNoErr(t, json.Unmarshal(rawSettings, &parsedClaude))
	if parsedClaude.SkillOverrides["alpha"] != "on" || parsedClaude.SkillOverrides["beta"] != "off" {
		t.Fatalf("claude skillOverrides = %v", parsedClaude.SkillOverrides)
	}

	// Muse: -c skills.activation.projects keyed by canonical resolved root.
	museTarget, _ := lookupTarget(AgentMuse)
	museCmd, err := buildProviderCommandForSession(museTarget, project, root, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, runtimeSessionID, nil, allowAlpha, newRun(AgentMuse), io.Discard)
	mustNoErr(t, err)
	var museProjects map[string]map[string]string
	for _, arg := range museCmd.Args {
		if after, ok := strings.CutPrefix(arg, "skills.activation.projects="); ok {
			mustNoErr(t, json.Unmarshal([]byte(after), &museProjects))
		}
	}
	canonRoot := clients.ResolvePath(root)
	if museProjects[canonRoot][".agents/skills/alpha/SKILL.md"] != "on" || museProjects[canonRoot][".agents/skills/beta/SKILL.md"] != "off" {
		t.Fatalf("muse skills map = %#v", museProjects)
	}

	// Antigravity: overlay symlinks canonical stores, blocks canonical migration corruption, preserves canonical writes on cleanup.
	agyTarget, _ := lookupTarget(AgentAntigravity)
	agyRun := newRun(AgentAntigravity)
	agyCmd, err := buildProviderCommandForSession(agyTarget, project, root, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, "", nil, allowAlpha, agyRun, io.Discard)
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
	if slices.Contains(excludes, "alpha") || !slices.Contains(excludes, "beta") || !slices.Contains(excludes, "custom-keep") {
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

	// Grok: symlinks canonical stores, copies sandbox-protected files, redirects auth via GROK_AUTH_PATH, strips injected env on nested dispatch, cleans 0000/0500 safely.
	grokTarget, _ := lookupTarget(AgentGrok)
	grokRun := newRun(AgentGrok)
	grokCmd, err := buildProviderCommandForSession(grokTarget, project, subWorkDir, []string{}, []byte("hi"), "", "", false, dispatchModeFresh, "", nil, allowAlpha, grokRun, io.Discard)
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
	for _, rel := range []string{"trusted_folders.toml", filepath.Join("hooks", "pre.sh")} {
		if info, err := os.Lstat(filepath.Join(grokOverlay, rel)); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("grok %s must be a regular copy", rel)
		}
	}
	var mergedGrok map[string]any
	rawGrok, err := os.ReadFile(filepath.Join(grokOverlay, "config.toml")) // #nosec G304 -- test overlay file.
	mustNoErr(t, err)
	mustNoErr(t, toml.Unmarshal(rawGrok, &mergedGrok))
	grokIgnores := stringSliceFromAny(mergedGrok["skills"].(map[string]any)["ignore"])
	if slices.Contains(grokIgnores, filepath.Join(root, ".agents", "skills", "alpha")) ||
		!slices.Contains(grokIgnores, filepath.Join(root, ".agents", "skills", "beta")) ||
		!slices.Contains(grokIgnores, filepath.Join(root, ".claude", "skills", "beta")) ||
		!slices.Contains(grokIgnores, filepath.Join(subWorkDir, ".agents", "skills", "beta")) ||
		!slices.Contains(grokIgnores, "/custom/keep") {
		t.Fatalf("merged grok skills.ignore = %v", grokIgnores)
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
}

func TestSessionSkillsPersistenceConcurrencyAndMCP(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	writeTestSkill(t, root, "skills", "alpha")
	writeTestSkill(t, root, "skills", "beta")

	var resBuf, startBuf, contBuf, noSkillsBuf bytes.Buffer
	mustNoErr(t, Reserve(ReserveOptions{Root: root, Stdout: &resBuf, Env: []string{}}))
	var reserved Result
	mustNoErr(t, json.Unmarshal(resBuf.Bytes(), &reserved))
	launcher := sessionMCPFakeWorkerLauncher(t)

	mustNoErr(t, Start(StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "first",
		AllowedSkills: skillListPtr("alpha"), Reservation: &reserved.Handle,
		Stdout: &startBuf, Env: []string{}, LookPath: alwaysFound,
		VersionLookup: supportedVersionsLookup, launchWorker: launcher,
	}))
	sess, err := loadSession(root, reserved.Handle)
	mustNoErr(t, err)
	if sess.SessionSkills == nil || !slices.Equal(*sess.SessionSkills, []string{"alpha"}) {
		t.Fatalf("persisted SessionSkills = %#v", sess.SessionSkills)
	}

	// Mark terminal, add gamma, verify Continue preserves ["alpha"] and excludes gamma.
	runDir := filepathForRun(root, reserved.InvocationID)
	now := time.Now().UTC()
	record, err := loadRunRecord(root, reserved.InvocationID)
	mustNoErr(t, err)
	writeTestFile(t, record.AnswerPath, "ok", 0o600)
	record.State, record.RecoveryState, record.CompletedAt = dispatchStateCompleted, recoveryResumeRequired, &now
	record.LaunchFenced, record.TerminationConfirmed, record.TerminationConfirmedAt = true, true, &now
	mustNoErr(t, writeRunRecord(runDir, &record))
	sess.ProviderSessionID, sess.State, sess.ActiveRunID, sess.ActiveClaimKnown = runtimeSessionID, sessionStateDurable, "", true
	mustNoErr(t, persistSession(root, sess))
	writeTestSkill(t, root, "skills", "gamma")

	mustNoErr(t, Continue(ContinueOptions{
		Root: root, WorkDir: root, Handle: reserved.Handle, Prompt: "second",
		Stdout: &contBuf, Env: []string{}, LookPath: alwaysFound,
		VersionLookup: supportedVersionsLookup, launchWorker: launcher,
	}))
	afterCont, err := loadSession(root, reserved.Handle)
	mustNoErr(t, err)
	project, err := loadWorkerProject(root)
	mustNoErr(t, err)
	codexTarget, _ := lookupTarget(AgentCodex)
	contRun, err := loadRunRecord(root, afterCont.RunID)
	mustNoErr(t, err)
	contCmd, err := buildProviderCommandForSession(codexTarget, project, root, []string{}, []byte("second"), "", "", true, dispatchModeResume, runtimeSessionID, nil, afterCont.SessionSkills, &dispatchRun{Record: contRun, Dir: filepathForRun(root, contRun.ID)}, io.Discard)
	mustNoErr(t, err)
	if !strings.Contains(strings.Join(contCmd.Args, " "), filepath.Join(root, ".agents", "skills", "gamma", "SKILL.md")+`",enabled=false}`) {
		t.Fatalf("gamma not excluded on Continue: %v", contCmd.Args)
	}

	// Concurrent empty-scope conversation stays isolated; shared .agents/skills/ untouched.
	mustNoErr(t, Start(StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "parallel",
		AllowedSkills: skillListPtr(), Stdout: &noSkillsBuf, Env: []string{},
		LookPath: alwaysFound, VersionLookup: supportedVersionsLookup, launchWorker: launcher,
	}))
	var parallelRes Result
	mustNoErr(t, json.Unmarshal(noSkillsBuf.Bytes(), &parallelRes))
	parallelSess, err := loadSession(root, parallelRes.Handle)
	mustNoErr(t, err)
	if parallelSess.SessionSkills == nil || len(*parallelSess.SessionSkills) != 0 {
		t.Fatalf("empty scope SessionSkills = %#v", parallelSess.SessionSkills)
	}
	for _, name := range []string{"alpha", "beta", "gamma"} {
		_, err := os.Stat(filepath.Join(root, ".agents", "skills", name, "SKILL.md"))
		mustNoErr(t, err)
	}

	// MCP dispatch_options + dispatch_start tri-state JSON (omitted, [], ["alpha"], errors).
	binDir := t.TempDir()
	writeDispatchStub(t, binDir, "codex", "exec sleep 60")
	t.Setenv("PATH", testPath(binDir))
	env := append(os.Environ(), "AL_TEST_LOG="+filepath.Join(t.TempDir(), "codex.log"))
	mcpSession := newMCPTestSession(t, newMCPTestTools(root, env...))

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
		args map[string]any
		want *[]string
	}{
		{map[string]any{"agent": AgentCodex, "prompt": "all"}, nil},
		{map[string]any{"agent": AgentCodex, "allowed_skills": []string{}, "prompt": "none"}, skillListPtr()},
		{map[string]any{"agent": AgentCodex, "allowed_skills": []string{"alpha"}, "prompt": "one"}, skillListPtr("alpha")},
	} {
		started := decodeToolResult(t, callMCPTool(t, mcpSession, ToolStart, tc.args))
		current, err := loadRunRecord(root, started.InvocationID)
		mustNoErr(t, err)
		t.Cleanup(func() {
			if current.SupervisorPID > 0 {
				waitForDetachedWorker(t, current.SupervisorPID)
			}
		})
		_ = decodeToolResult(t, callMCPTool(t, mcpSession, ToolCancel, HandleInput{Handle: started.Handle}))
		loaded, err := loadSession(root, started.Handle)
		mustNoErr(t, err)
		if (tc.want == nil) != (loaded.SessionSkills == nil) || (tc.want != nil && !slices.Equal(*loaded.SessionSkills, *tc.want)) {
			t.Fatalf("MCP dispatch_start(%v) persisted = %#v, want %#v", tc.args, loaded.SessionSkills, tc.want)
		}
	}
}
