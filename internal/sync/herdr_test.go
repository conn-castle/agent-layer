package sync

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/sync/chime"
	"github.com/conn-castle/agent-layer/internal/sync/codexmerge"
	"github.com/conn-castle/agent-layer/internal/sync/nativehook"
)

func TestHerdRCommandPinsDevelopmentExecutableAtSync(t *testing.T) {
	root := t.TempDir()
	candidate := filepath.Join(root, "candidate", "al")
	if err := os.MkdirAll(filepath.Dir(candidate), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte("fixture"), 0o700); err != nil { // #nosec G306 -- executable development fixture.
		t.Fatal(err)
	}
	live := filepath.Join(root, "live", "bin", "al")
	if err := os.MkdirAll(filepath.Dir(live), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(candidate, live); err != nil {
		t.Fatal(err)
	}
	canonicalCandidate, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "1")
	t.Setenv("AL_DEV_EXECUTABLE", live)
	t.Setenv("AL_DEV_SOURCE_ROOT", "/scratch/project")
	command := mustHerdRCommand(t, "muse", "/scratch/project")
	if !strings.Contains(command, "AL_DEV_BYPASS_VERSION_DISPATCH=1") || !strings.Contains(command, "AL_DEV_EXECUTABLE='"+canonicalCandidate+"'") || !strings.Contains(command, "exec '"+canonicalCandidate+"' hook herdr muse '/scratch/project'") {
		t.Fatalf("development command did not pin its source executable: %q", command)
	}
	if strings.Contains(command, "$AL_DEV_EXECUTABLE") || !nativehook.IsHerdRHandler(herdrHandler(command)) {
		t.Fatalf("command relies on hook environment: %q", command)
	}
}

func TestHerdRCommandKeepsCanonicalCandidateWhenLiveSymlinkChanges(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"candidate/al-review", "candidate/al-corrected", "live/bin/al"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	first := filepath.Join(root, "candidate", "al-review")
	second := filepath.Join(root, "candidate", "al-corrected")
	for _, path := range []string{first, second} {
		if err := os.WriteFile(path, []byte("fixture"), 0o700); err != nil { // #nosec G306 -- executable development fixture.
			t.Fatal(err)
		}
	}
	live := filepath.Join(root, "live", "bin", "al")
	if err := os.Symlink(first, live); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "1")
	t.Setenv("AL_DEV_EXECUTABLE", live)
	t.Setenv("AL_DEV_SOURCE_ROOT", root)
	firstCommand := mustHerdRCommand(t, "codex", root)
	canonicalFirst, err := filepath.EvalSymlinks(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(second, live); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(firstCommand, "'"+canonicalFirst+"'") || strings.Contains(firstCommand, live) {
		t.Fatalf("generated hook did not retain canonical executable: %q", firstCommand)
	}
}

func TestHerdRCommandUsesReleaseResolutionWithoutDevelopmentContext(t *testing.T) {
	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "")
	t.Setenv("AL_DEV_EXECUTABLE", "/scratch/candidate/al")
	if got, want := mustHerdRCommand(t, "claude"), "exec al hook herdr claude # agent-layer-herdr"; got != want || !nativehook.IsHerdRHandler(herdrHandler(got)) {
		t.Fatalf("release command = %q, want %q", got, want)
	}
}

func TestMuseHerdRHooksRegisterFirstPromptAndPreserveBothEventGroups(t *testing.T) {
	root := t.TempDir()
	document := map[string]any{hooksKey: map[string]any{
		herdrMuseEvent:          []any{map[string]any{hooksKey: []any{map[string]any{"type": "command", "command": "echo start-user agent-layer-herdr"}}}},
		herdrMuseFirstTurnEvent: []any{map[string]any{hooksKey: []any{map[string]any{"type": "prompt", "command": "echo prompt-user # agent-layer-herdr"}}}},
	}}
	if err := injectMuseHerdRHook(RealSystem{}, document, true, root); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{herdrMuseEvent, herdrMuseFirstTurnEvent} {
		entries := document[hooksKey].(map[string]any)[event].([]any)
		if len(entries) != 2 || !nativehook.IsHerdRHandler(entries[1].(map[string]any)[hooksKey].([]any)[0]) {
			t.Fatalf("Muse %s hooks = %#v", event, entries)
		}
	}
	if err := injectMuseHerdRHook(RealSystem{}, document, true, root); err != nil {
		t.Fatal(err)
	}
	if err := injectMuseHerdRHook(RealSystem{}, document, false, root); err != nil {
		t.Fatal(err)
	}
	hooks := document[hooksKey].(map[string]any)
	for _, event := range []string{herdrMuseEvent, herdrMuseFirstTurnEvent} {
		entries := hooks[event].([]any)
		if len(entries) != 1 || nativehook.IsHerdRHandler(entries[0].(map[string]any)[hooksKey].([]any)[0]) {
			t.Fatalf("Muse %s cleanup = %#v", event, entries)
		}
	}
}

func TestHookPathsReportUnusableParentsAsConflicts(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	for name, block := range map[string]func(string) error{
		"regular file":   func(path string) error { return os.WriteFile(path, nil, 0o600) },
		"link to file":   func(path string) error { return os.Symlink(file, path) },
		"link to itself": func(path string) error { return os.Symlink(path, path) },
		"external link":  func(path string) error { return os.Symlink(t.TempDir(), path) },
	} {
		for parent, provider := range map[string]string{
			".agy": "agy", ".agy/config": "agy", ".grok": "grok", ".grok/hooks": "grok",
			".github/hooks": "copilot", ".agents": "chime", ".agents/plugins": "chime",
		} {
			t.Run(name+" "+parent, func(t *testing.T) {
				root := t.TempDir()
				path := filepath.Join(root, parent)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(t, block(path))
				// HerdR cleanup leaves user-managed paths alone. Chime reports the conflict.
				switch provider {
				case "chime":
					require.ErrorContains(t, cleanAntigravityChimePlugin(RealSystem{}, root), path+" already exists")
				case "agy":
					require.ErrorContains(t, writeAgyHerdRHook(RealSystem{}, root), path)
					require.NoError(t, cleanAgyHerdRHook(RealSystem{}, root))
				default:
					require.ErrorContains(t, writeProviderHerdRHook(RealSystem{}, root, provider, "test"), path)
					require.NoError(t, cleanProviderHerdRHook(RealSystem{}, root, provider))
				}
			})
		}
	}
}

func TestProviderRecoveryProjectionPreservesUserHooksOnResyncAndDisable(t *testing.T) {
	for _, provider := range []string{"grok", "copilot"} {
		t.Run(provider, func(t *testing.T) {
			root := t.TempDir()
			path := providerHerdRHookPath(root, provider)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			event := "SessionStart"
			user := map[string]any{"matcher": "startup", hooksKey: []any{map[string]any{"type": "command", "command": "echo keep-user > agent-layer-herdr-observer.log"}}}
			document := map[string]any{"hooks": map[string]any{event: []any{user}, "Stop": []any{user}}, "user_metadata": "keep-metadata"}
			data, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := writeProviderHerdRHook(RealSystem{}, root, provider, mustHerdRCommand(t, provider)); err != nil {
					t.Fatal(err)
				}
			}
			data, err = os.ReadFile(path) // #nosec G304 -- test-owned hook path.
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(data), "keep-user") != 2 || strings.Count(string(data), nativehook.HerdRMarker) != 3 {
				t.Fatalf("resync lost or duplicated hooks: %s", data)
			}
			for range 2 {
				if err := cleanProviderHerdRHook(RealSystem{}, root, provider); err != nil {
					t.Fatal(err)
				}
			}
			data, err = os.ReadFile(path) // #nosec G304 -- test-owned hook path.
			if err != nil {
				t.Fatal(err)
			}
			var cleaned map[string]any
			if err := json.Unmarshal(data, &cleaned); err != nil || !reflect.DeepEqual(cleaned, document) {
				t.Fatalf("disable changed user hooks: %s", data)
			}
		})
	}
}

func TestRunHerdRCleanupPreservesExistingProviderSymlinkPolicy(t *testing.T) {
	for _, directory := range []string{filepath.Join(".github", "hooks"), filepath.Join(".grok", "hooks"), filepath.Join(".agy", "config")} {
		t.Run(directory, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			if err := copyFixtureRepo(filepath.Join("testdata", "fixture-repo"), root); err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(root, ".agent-layer", "config.toml")
			data, err := os.ReadFile(configPath) // #nosec G304 -- path is within the test-owned fixture.
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(configPath, []byte(strings.ReplaceAll(string(data), "enabled = true", "enabled = false")), 0o600); err != nil { // #nosec G703 -- fixed config path inside the test-owned fixture.
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(root, directory)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(root, directory)); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(outside, "user-hook.json")
			if err := os.WriteFile(sentinel, []byte("preserve"), 0o600); err != nil {
				t.Fatal(err)
			}
			// Chime cleanup skips a linked provider directory that holds no
			// managed hook; recovery cleanup must not introduce a failure.
			if _, err := RunContext(t.Context(), root); err != nil {
				t.Fatalf("recovery cleanup changed the existing symlink policy: %v", err)
			}
			got, err := os.ReadFile(sentinel) // #nosec G304 -- fixed sentinel inside the test-owned fixture.
			if err != nil || string(got) != "preserve" {
				t.Fatalf("unrelated provider state changed: %q %v", got, err)
			}
		})
	}
}

func TestHerdRHookCanonicalRootMatchesLogicalAndPhysicalLaunch(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "project")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if got, want := mustHerdRCommand(t, "codex", link), mustHerdRCommand(t, "codex", root); got != want {
		t.Fatalf("logical root changes trusted hook: got %q want %q", got, want)
	}
}

func TestHerdRHookFiles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		path  string
		write func(root string) error
		clean func(root string) error
	}{
		{
			name:  "antigravity",
			path:  filepath.Join(".agy", "config", "hooks.json"),
			write: func(root string) error { return writeAgyHerdRHook(RealSystem{}, root) },
			clean: func(root string) error { return cleanAgyHerdRHook(RealSystem{}, root) },
		},
		{
			name: "grok",
			path: filepath.Join(".grok", "hooks", "agent-layer-herdr.json"),
			write: func(root string) error {
				return writeProviderHerdRHook(RealSystem{}, root, herdrGrokProvider, "exec al hook herdr grok # agent-layer-herdr")
			},
			clean: func(root string) error { return cleanProviderHerdRHook(RealSystem{}, root, herdrGrokProvider) },
		},
	} {
		t.Run(tc.name+"/insert", func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, tc.path)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(`{"user":{"id":9007199254740993}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := tc.write(root); err != nil {
				t.Fatal(err)
			}
			updated := readTestFile(t, path)
			if !strings.Contains(updated, `"id": 9007199254740993`) || !strings.Contains(updated, nativehook.HerdRMarker) {
				t.Fatalf("insertion lost user ID or managed hook: %s", updated)
			}
		})
		t.Run(tc.name+"/symlink", func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(t.TempDir(), "user-hooks.json")
			content := `{"` + nativehook.HerdRMarker + `":{"enabled":true},"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"exec al hook herdr # ` + nativehook.HerdRMarker + `"}]}]}}`
			if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(root, tc.path)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if err := tc.write(root); err == nil {
				t.Fatal("HerdR hook writer accepted a symlinked hook file")
			}
			if err := tc.clean(root); err != nil {
				t.Fatalf("HerdR cleanup failed on a symlinked hook file: %v", err)
			}
			if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("symlinked hook file was replaced or removed: info=%v err=%v", info, err)
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != content { // #nosec G304 -- test-owned path.
				t.Fatalf("linked hook file changed: %q %v", got, err)
			}
		})
	}
}

func TestHerdRJSONCleanup(t *testing.T) {
	const user = `{"id":9007199254740993,"type":"command","command":"echo keep-user > agent-layer-herdr-observer.log"}`
	const managed = `{"type":"command","command":"al hook # agent-layer-herdr"},`
	const mixed = `{"hooks":{"SessionStart":[{"hooks":[]},{"hooks":[` + managed + user + `]}],"Stop":[]}}`
	const agy = `"agent-layer-herdr":{},`
	for _, tc := range []struct {
		path, input, owned string
		clean              func(system, string) error
	}{
		{".claude/settings.json", mixed, managed, cleanClaudeHerdRHook},
		{".grok/hooks/agent-layer-herdr.json", mixed, managed, func(sys system, root string) error {
			return cleanProviderHerdRHook(sys, root, herdrGrokProvider)
		}},
		{".agy/config/hooks.json", `{` + agy + `"user":` + user + `}`, agy, cleanAgyHerdRHook},
	} {
		t.Run(tc.path, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, tc.path)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			escaped := strings.ReplaceAll(tc.input, "agent-layer-herdr", `agent-layer-\u0068erdr`)
			if err := os.WriteFile(path, []byte(escaped), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := tc.clean(RealSystem{}, root); err != nil {
				t.Fatal(err)
			}
			cleaned := readTestFile(t, path)
			if !strings.Contains(cleaned, "9007199254740993") {
				t.Fatalf("cleanup changed user ID: %s", cleaned)
			}
			var got, want any
			if json.Unmarshal([]byte(cleaned), &got) != nil ||
				json.Unmarshal([]byte(strings.Replace(tc.input, tc.owned, "", 1)), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %#v, want %#v", got, want)
			}
			sys := &MockSystem{
				WriteFileAtomicFunc: func(string, []byte, os.FileMode) error { t.Fatal("unexpected write"); return nil },
				RemoveFunc:          func(string) error { t.Fatal("unexpected removal"); return nil },
			}
			diagnostics := map[string]string{cleaned: "", "": "", "{not json": "", "{agent-layer-herdr": "invalid", tc.input + " {}": "trailing data after JSON value"}
			if path == providerHerdRHookPath(root, herdrGrokProvider) {
				diagnostics[strings.Replace(escaped, `"Stop":[]`, `"Stop":{}`, 1)] = "clean grok hooks.Stop: must be an array"
			}
			for content, diagnostic := range diagnostics {
				sys.ReadFileFunc = func(string) ([]byte, error) { return []byte(content), nil }
				err := tc.clean(sys, root)
				if (err != nil) != (diagnostic != "") || err != nil && !strings.Contains(err.Error(), diagnostic) {
					t.Fatalf("cleanup of %q returned %v", content, err)
				}
			}
		})
	}
}

func TestHerdRHooksTolerateFileRemovedBeforeRead(t *testing.T) {
	root := t.TempDir()
	path := providerHerdRHookPath(root, herdrGrokProvider)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	for name, run := range map[string]func(system) error{
		"clean": func(sys system) error { return cleanProviderHerdRHook(sys, root, herdrGrokProvider) },
		"write": func(sys system) error { return writeProviderHerdRHook(sys, root, herdrGrokProvider, "true") },
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
			require.NoError(t, run(&MockSystem{ReadFileFunc: func(name string) ([]byte, error) {
				require.NoError(t, os.Remove(name))
				return os.ReadFile(name) // #nosec G304 -- test-owned path.
			}}))
		})
	}
}

func TestCodexHerdRExpandsExistingSessionStartAssignment(t *testing.T) {
	root := t.TempDir()
	enabled := true
	project := &config.ProjectConfig{
		Config: config.Config{
			Agents:        config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}},
			Notifications: config.NotificationsConfig{Chime: &enabled},
		},
		Env: map[string]string{},
	}
	writeExistingCodexConfig(t, root, codexmerge.Header+`
[hooks]
SessionStart = [{ matcher = "startup", hooks = [{ type = "command", command = "echo user-start", timeout = 3 }] }]
`)
	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("writeCodexConfig: %v", err)
	}
	first := readCodexConfig(t, root)
	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("second writeCodexConfig: %v", err)
	}
	if second := readCodexConfig(t, root); second != first {
		t.Fatalf("expected idempotent merge\nfirst:\n%s\nsecond:\n%s", first, second)
	}
	sessionStart, ok := parseCodexConfig(t, first)[hooksKey].(map[string]any)["SessionStart"].([]any)
	if !ok || len(sessionStart) != 2 {
		t.Fatalf("expected user and HerdR SessionStart groups:\n%s", first)
	}
	user := sessionStart[0].(map[string]any)
	userHook := user[hooksKey].([]any)[0].(map[string]any)
	if user["matcher"] != "startup" || userHook["command"] != "echo user-start" || userHook["timeout"] != int64(3) {
		t.Fatalf("user SessionStart group changed: %#v", user)
	}
	if !nativehook.IsHerdRHandler(sessionStart[1].(map[string]any)[hooksKey].([]any)[0]) {
		t.Fatalf("managed HerdR SessionStart group missing: %#v", sessionStart[1])
	}
}

// TestWriteCodexConfigHerdRTitleBoundary exercises the public config writer,
// rather than the title helper, for the ownership-bearing native settings.
func TestWriteCodexConfigHerdRTitleBoundary(t *testing.T) {
	enabled := true
	cases := []struct {
		name, existing string
		agentSpecific  map[string]any
		wantTitle      []any
		wantError      string
	}{
		{
			name:      "native repeated identity aliases remain valid",
			existing:  codexmerge.Header + "\n[tui]\nterminal_title = [\"project-name\", \"session-id\", \"thread-id\"]\n",
			wantTitle: []any{"session-id", "project-name", "thread-id"},
		},
		{
			name:      "existing identity stays after spinner",
			existing:  codexmerge.Header + "\n[tui]\nterminal_title = ['spinner', 'thread-id', 'project-name']\n",
			wantTitle: []any{"spinner", "thread-id", "project-name"},
		},
		{
			name:      "late alias moves after activity",
			existing:  codexmerge.Header + "\n[tui]\nterminal_title = ['activity', 'project-name', 'thread-name', 'session-id']\n",
			wantTitle: []any{"activity", "session-id", "project-name", "thread-name"},
		},
		{
			name:      "existing title retains user order after activity",
			existing:  codexmerge.Header + "\n[tui]\nterminal_title = [\"activity\", \"project-name\", \"thread-name\"]\n",
			wantTitle: []any{"activity", "thread-id", "project-name", "thread-name"},
		},
		{
			name:     "explicit agent title wins and shares tui status line",
			existing: codexmerge.Header + "\n[tui]\nterminal_title = [\"project-name\"]\n",
			agentSpecific: map[string]any{codexmerge.TUIKey: map[string]any{
				herdr.CodexTitleKey:      []any{"spinner", "project-name"},
				codexmerge.StatusLineKey: []any{"model"},
			}},
			wantTitle: []any{"spinner", "thread-id", "project-name"},
		},
		{
			name:      "malformed existing title fails without overwrite",
			existing:  codexmerge.Header + "\n[tui]\nterminal_title = \"not-a-list\"\n",
			wantError: "invalid Codex tui.terminal_title",
		},
		{
			name:      "non-string existing title item fails without overwrite",
			existing:  codexmerge.Header + "\n[tui]\nterminal_title = [\"project-name\", 3]\n",
			wantError: "invalid Codex tui.terminal_title",
		},
		{
			name:      "native empty title is preserved and idempotent",
			existing:  codexmerge.Header + "\n[tui]\nterminal_title = []\n",
			wantTitle: []any{},
		},
		{
			name:     "explicit empty title wins against native title",
			existing: codexmerge.Header + "\n[tui]\nterminal_title = [\"activity\", \"project-name\"]\n",
			agentSpecific: map[string]any{codexmerge.TUIKey: map[string]any{
				herdr.CodexTitleKey: []any{},
			}},
			wantTitle: []any{},
		},
		{
			name: "empty title item remains malformed",
			agentSpecific: map[string]any{codexmerge.TUIKey: map[string]any{
				herdr.CodexTitleKey: []any{""},
			}},
			wantError: "must contain only non-empty title items",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeExistingCodexConfig(t, root, tc.existing)
			project := &config.ProjectConfig{Config: config.Config{Agents: config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled, AgentSpecific: tc.agentSpecific}}}, Env: map[string]string{}}
			err := writeCodexConfig(RealSystem{}, root, project)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("writeCodexConfig error = %v, want %q", err, tc.wantError)
				}
				if got := readCodexConfig(t, root); got != tc.existing {
					t.Fatalf("failed merge overwrote user config:\n%s", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			first := readCodexConfig(t, root)
			if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
				t.Fatal(err)
			}
			if second := readCodexConfig(t, root); second != first {
				t.Fatalf("second sync was not byte-idempotent\nfirst:\n%s\nsecond:\n%s", first, second)
			}
			parsed := parseCodexConfig(t, first)
			tui := parsed[codexmerge.TUIKey].(map[string]any)
			if got := tui[herdr.CodexTitleKey]; !reflect.DeepEqual(got, tc.wantTitle) {
				t.Fatalf("terminal_title = %#v, want %#v", got, tc.wantTitle)
			}
			if tc.agentSpecific != nil && strings.Count(first, "[tui]") != 1 {
				t.Fatalf("expected one tui table:\n%s", first)
			}
		})
	}

	root := t.TempDir()
	user := codexmerge.Header + `
[hooks]
UserPromptSubmit = [{ matcher = "prompt", hooks = [{ type = "command", command = "echo user-prompt" }] }]
`
	writeExistingCodexConfig(t, root, user)
	project := &config.ProjectConfig{Config: config.Config{Agents: config.AgentsConfig{Codex: config.CodexConfig{Enabled: &enabled}}}, Env: map[string]string{}}
	for range 2 {
		if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
			t.Fatal(err)
		}
	}
	content := readCodexConfig(t, root)
	hooks := parseCodexConfig(t, content)[hooksKey].(map[string]any)[nativehook.UserPromptEvent].([]any)
	if len(hooks) != 2 || hooks[0].(map[string]any)["matcher"] != "prompt" || !nativehook.IsHerdRHandler(hooks[1].(map[string]any)[hooksKey].([]any)[0]) {
		t.Fatalf("UserPromptSubmit order/dedupe = %#v\n%s", hooks, content)
	}
}

func TestCodexHerdRPreservesAgentSpecificSessionStartAcrossResyncs(t *testing.T) {
	for _, chime := range []bool{false, true} {
		t.Run(fmt.Sprintf("chime %t", chime), func(t *testing.T) {
			root := t.TempDir()
			enabled := true
			userSessionStart := func(command string) map[string]any {
				return map[string]any{hooksKey: map[string]any{"SessionStart": []any{map[string]any{
					"matcher": "startup",
					hooksKey:  []any{map[string]any{"type": "command", "command": command, "timeout": int64(3)}},
				}}}}
			}
			project := &config.ProjectConfig{
				Config: config.Config{
					Agents: config.AgentsConfig{Codex: config.CodexConfig{
						Enabled:       &enabled,
						AgentSpecific: userSessionStart("echo user-start"),
					}},
					Notifications: config.NotificationsConfig{Chime: &chime},
				},
				Env: map[string]string{},
			}
			assertSessionStart := func(t *testing.T, content, userCommand string) {
				t.Helper()
				sessionStart, ok := parseCodexConfig(t, content)[hooksKey].(map[string]any)["SessionStart"].([]any)
				if !ok {
					t.Fatalf("expected SessionStart groups:\n%s", content)
				}
				herdRHandlers := 0
				var userGroups []map[string]any
				for _, raw := range sessionStart {
					group := raw.(map[string]any)
					managed := false
					for _, handler := range group[hooksKey].([]any) {
						if nativehook.IsHerdRHandler(handler) {
							herdRHandlers++
							managed = true
						}
					}
					if !managed {
						userGroups = append(userGroups, group)
					}
				}
				if herdRHandlers != 1 {
					t.Fatalf("expected exactly one HerdR handler, got %d:\n%s", herdRHandlers, content)
				}
				if len(userGroups) != 1 {
					t.Fatalf("expected exactly one user SessionStart group, got %d:\n%s", len(userGroups), content)
				}
				userHook := userGroups[0][hooksKey].([]any)[0].(map[string]any)
				if userGroups[0]["matcher"] != "startup" || userHook["command"] != userCommand || userHook["timeout"] != int64(3) {
					t.Fatalf("user SessionStart group changed: %#v\n%s", userGroups[0], content)
				}
				if got := strings.Count(content, codexmerge.HerdRBeginMarker); got != 1 {
					t.Fatalf("expected one HerdR begin marker, got %d:\n%s", got, content)
				}
				if got := strings.Count(content, codexmerge.HerdREndMarker); got != 1 {
					t.Fatalf("expected one HerdR end marker, got %d:\n%s", got, content)
				}
			}

			var previous string
			for i := range 3 {
				if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
					t.Fatalf("sync %d: %v", i, err)
				}
				content := readCodexConfig(t, root)
				assertValidTOML(t, content)
				assertSessionStart(t, content, "echo user-start")
				if i > 0 && content != previous {
					t.Fatalf("sync %d changed converged content\nprevious:\n%s\ncurrent:\n%s", i, previous, content)
				}
				previous = content
			}

			project.Config.Agents.Codex.AgentSpecific = userSessionStart("echo user-edited")
			for i := range 2 {
				if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
					t.Fatalf("edited sync %d: %v", i, err)
				}
				content := readCodexConfig(t, root)
				assertValidTOML(t, content)
				assertSessionStart(t, content, "echo user-edited")
				if strings.Contains(content, "echo user-start") {
					t.Fatalf("stale user command remained after edit:\n%s", content)
				}
				if i > 0 && content != previous {
					t.Fatalf("edited sync %d changed converged content\nprevious:\n%s\ncurrent:\n%s", i, previous, content)
				}
				previous = content
			}
		})
	}
}

func TestCodexEmptySessionStartReleaseRegression(t *testing.T) {
	root := t.TempDir()
	enabled := true
	project := &config.ProjectConfig{
		Root: root,
		Env:  map[string]string{},
		Config: config.Config{
			Agents: config.AgentsConfig{Codex: config.CodexConfig{
				Enabled: &enabled,
				AgentSpecific: map[string]any{
					hooksKey: map[string]any{nativehook.SessionStartEvent: []any{}},
				},
			}},
		},
	}
	if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
		t.Fatalf("valid empty SessionStart prevents sync: %v", err)
	}
	assertCodexManagedHookEvents(t, readCodexConfig(t, root), true, false, nil)
}

// TestCodexEmptyManagedHookEventsAcrossSyncsAndTransitions covers explicitly
// empty agent_specific lists for every hook event Agent Layer appends as
// [[hooks.<event>]] array tables: fresh generation, repeated sync, and chime and
// Codex enabled/disabled transitions must stay valid and keep user entries.
func TestCodexEmptyManagedHookEventsAcrossSyncsAndTransitions(t *testing.T) {
	userPreToolUse := []any{map[string]any{
		"matcher": "Bash",
		hooksKey:  []any{map[string]any{"type": "command", "command": "echo user-pre", "timeout": int64(4)}},
	}}
	userStop := []any{map[string]any{
		"matcher": "done",
		hooksKey:  []any{map[string]any{"type": "command", "command": "echo user-stop", "timeout": int64(2)}},
	}}
	cases := map[string]struct {
		hooks map[string]any
		user  map[string][]any
	}{
		"empty SessionStart": {
			hooks: map[string]any{nativehook.SessionStartEvent: []any{}},
		},
		"empty UserPromptSubmit": {
			hooks: map[string]any{nativehook.UserPromptEvent: []any{}},
		},
		"empty Stop": {
			hooks: map[string]any{nativehook.StopEvent: []any{}},
		},
		"empty SessionStart and Stop with nonempty other event": {
			hooks: map[string]any{nativehook.SessionStartEvent: []any{}, nativehook.UserPromptEvent: []any{}, nativehook.StopEvent: []any{}, "PreToolUse": userPreToolUse},
			user:  map[string][]any{"PreToolUse": userPreToolUse},
		},
		"empty SessionStart with nonempty Stop": {
			hooks: map[string]any{nativehook.SessionStartEvent: []any{}, nativehook.UserPromptEvent: []any{}, nativehook.StopEvent: userStop},
			user:  map[string][]any{nativehook.StopEvent: userStop},
		},
	}
	for name, tc := range cases {
		for _, chime := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s chime %t", name, chime), func(t *testing.T) {
				root := t.TempDir()
				codexEnabled := true
				chimeEnabled := chime
				project := &config.ProjectConfig{
					Root: root,
					Env:  map[string]string{},
					Config: config.Config{
						Agents: config.AgentsConfig{Codex: config.CodexConfig{
							Enabled:       &codexEnabled,
							AgentSpecific: map[string]any{hooksKey: tc.hooks},
						}},
						Notifications: config.NotificationsConfig{Chime: &chimeEnabled},
					},
				}
				syncUntilStable := func(t *testing.T, step string, herdR bool) {
					t.Helper()
					var previous string
					for i := range 3 {
						var err error
						if herdR {
							err = writeCodexConfig(RealSystem{}, root, project)
						} else {
							// Codex disabled with VS Code enabled still projects shared settings.
							err = writeCodexConfigWithCLISettings(RealSystem{}, root, project, false)
						}
						if err != nil {
							t.Fatalf("%s sync %d: %v", step, i, err)
						}
						content := readCodexConfig(t, root)
						assertCodexManagedHookEvents(t, content, herdR, chimeEnabled, tc.user)
						if i > 0 && content != previous {
							t.Fatalf("%s sync %d changed converged content\nprevious:\n%s\ncurrent:\n%s", step, i, previous, content)
						}
						previous = content
					}
				}

				syncUntilStable(t, "fresh", true)

				chimeEnabled = !chime
				syncUntilStable(t, "chime toggled", true)
				chimeEnabled = chime
				syncUntilStable(t, "chime restored", true)

				codexEnabled = false
				syncUntilStable(t, "codex disabled with vscode", false)
				codexEnabled = true
				syncUntilStable(t, "codex re-enabled", true)

				codexEnabled = false
				if err := cleanCodexChimeHook(RealSystem{}, root); err != nil {
					t.Fatalf("clean disabled codex hooks: %v", err)
				}
				content := readCodexConfig(t, root)
				assertValidTOML(t, content)
				if strings.Contains(content, codexmerge.HerdRBeginMarker) || strings.Contains(content, codexmerge.ChimeBeginMarker) {
					t.Fatalf("managed hooks remained after Codex was disabled:\n%s", content)
				}
				codexEnabled = true
				syncUntilStable(t, "codex re-enabled after cleanup", true)
			})
		}
	}
}

func TestCodexEmptyManagedHookEventsReplaceExistingUserEntries(t *testing.T) {
	existing := map[string]string{
		// v0.23.1 rendered explicitly empty lists as assignments with no managed hooks.
		"v0.23.1 empty assignments": codexmerge.Header + "[hooks]\nSessionStart = []\nUserPromptSubmit = []\nStop = []\n",
		"previous user array tables": codexmerge.Header + `[[hooks.SessionStart]]
matcher = "startup"
[[hooks.SessionStart.hooks]]
type = "command"
command = "echo old-start"

[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "command"
command = "echo old-stop"
`,
		"previous user inline lists": codexmerge.Header + `[hooks]
SessionStart = [{ hooks = [{ type = "command", command = "echo old-start" }] }]
Stop = [{ hooks = [{ type = "command", command = "echo old-stop" }] }]
`,
	}
	for name, content := range existing {
		for _, chime := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s chime %t", name, chime), func(t *testing.T) {
				root := t.TempDir()
				enabled := true
				project := &config.ProjectConfig{
					Root: root,
					Env:  map[string]string{},
					Config: config.Config{
						Agents: config.AgentsConfig{Codex: config.CodexConfig{
							Enabled: &enabled,
							AgentSpecific: map[string]any{hooksKey: map[string]any{
								nativehook.SessionStartEvent: []any{},
								nativehook.UserPromptEvent:   []any{},
								nativehook.StopEvent:         []any{},
							}},
						}},
						Notifications: config.NotificationsConfig{Chime: &chime},
					},
				}
				writeExistingCodexConfig(t, root, content)
				var previous string
				for i := range 2 {
					if err := writeCodexConfig(RealSystem{}, root, project); err != nil {
						t.Fatalf("sync %d: %v", i, err)
					}
					output := readCodexConfig(t, root)
					assertCodexManagedHookEvents(t, output, true, chime, nil)
					if strings.Contains(output, "echo old-") {
						t.Fatalf("stale user hook remained after agent_specific emptied it:\n%s", output)
					}
					if i > 0 && output != previous {
						t.Fatalf("sync %d changed converged content\nprevious:\n%s\ncurrent:\n%s", i, previous, output)
					}
					previous = output
				}
			})
		}
	}
}

// assertCodexManagedHookEvents checks that content is valid TOML with exactly
// the expected managed SessionStart, UserPromptSubmit, and Stop handlers, and
// that every user hook event equals want (events absent from want must hold no
// user entries).
func assertCodexManagedHookEvents(t *testing.T, content string, herdR bool, chimeEnabled bool, want map[string][]any) {
	t.Helper()
	hooks, _ := parseCodexConfig(t, content)[hooksKey].(map[string]any)
	managedCounts := map[string]int{}
	for event, raw := range hooks {
		if event == "state" {
			continue
		}
		entries, ok := raw.([]any)
		if !ok {
			t.Fatalf("hooks.%s is not an array:\n%s", event, content)
		}
		var user []any
		for _, entry := range entries {
			group, _ := entry.(map[string]any)
			handlers, _ := group[hooksKey].([]any)
			if len(handlers) == 1 && (event == nativehook.SessionStartEvent || event == nativehook.UserPromptEvent) && nativehook.IsHerdRHandler(handlers[0]) {
				managedCounts[event]++
				continue
			}
			if len(handlers) == 1 && event == nativehook.StopEvent && chime.MatchesAny(handlers[0], chime.CommandVariants(chime.CodexHookCommand)) {
				managedCounts[event]++
				continue
			}
			user = append(user, entry)
		}
		if len(user) == 0 && len(want[event]) == 0 {
			continue
		}
		if !reflect.DeepEqual(user, want[event]) {
			t.Fatalf("hooks.%s user entries = %#v, want %#v:\n%s", event, user, want[event], content)
		}
	}
	for event := range want {
		if _, ok := hooks[event]; !ok {
			t.Fatalf("hooks.%s user entries missing:\n%s", event, content)
		}
	}
	wantManaged := map[string]bool{nativehook.SessionStartEvent: herdR, nativehook.UserPromptEvent: herdR, nativehook.StopEvent: chimeEnabled}
	markers := map[string]string{nativehook.SessionStartEvent: codexmerge.HerdRBeginMarker, nativehook.UserPromptEvent: codexmerge.HerdRBeginMarker, nativehook.StopEvent: codexmerge.ChimeBeginMarker}
	for event, enabled := range wantManaged {
		want := 0
		if enabled {
			want = 1
		}
		if managedCounts[event] != want || strings.Count(content, markers[event]) != want {
			t.Fatalf("expected %d managed hooks.%s handlers and markers, got %d handlers and %d markers:\n%s",
				want, event, managedCounts[event], strings.Count(content, markers[event]), content)
		}
	}
}

func mustHerdRCommand(t *testing.T, provider string, arguments ...string) string {
	t.Helper()
	command, err := herdrCommand(RealSystem{}, provider, arguments...)
	if err != nil {
		t.Fatal(err)
	}
	return command
}
