package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/sync/chime"
	"github.com/conn-castle/agent-layer/internal/sync/codexmerge"
	"github.com/conn-castle/agent-layer/internal/sync/nativehook"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

const agentLayerHerdRMarker = "agent-layer-herdr"

// linkDevelopmentExecutable points a live link at a new executable, selects the
// link as the development executable, and returns both paths.
func linkDevelopmentExecutable(t *testing.T, root string) (candidate, live string) {
	t.Helper()
	candidate, live = filepath.Join(root, "candidate", "al"), filepath.Join(root, "live", "bin", "al")
	require.NoError(t, os.MkdirAll(filepath.Dir(candidate), 0o700))
	require.NoError(t, os.WriteFile(candidate, []byte("fixture"), 0o700)) // #nosec G306 -- executable development fixture.
	require.NoError(t, os.MkdirAll(filepath.Dir(live), 0o700))
	require.NoError(t, os.Symlink(candidate, live))
	t.Setenv("AL_DEV_BYPASS_VERSION_DISPATCH", "1")
	t.Setenv("AL_DEV_EXECUTABLE", live)
	return testutil.PhysicalPath(t, candidate), live
}

func TestHerdRCommandPinsDevelopmentExecutableAtSync(t *testing.T) {
	candidate, _ := linkDevelopmentExecutable(t, t.TempDir())
	t.Setenv("AL_DEV_SOURCE_ROOT", "/scratch/project")
	command := mustHerdRCommand(t, "muse", "/scratch/project")
	require.Contains(t, command, "AL_DEV_BYPASS_VERSION_DISPATCH=1")
	require.Contains(t, command, "AL_DEV_EXECUTABLE='"+candidate+"'")
	require.Contains(t, command, "exec '"+candidate+"' hook herdr muse '/scratch/project'")
	require.NotContains(t, command, "$AL_DEV_EXECUTABLE", "command relies on hook environment")
	require.True(t, nativehook.IsHerdRHandler(herdrHandler(command)), command)
}

func TestHerdRCommandKeepsCanonicalCandidateWhenLiveSymlinkChanges(t *testing.T) {
	root := t.TempDir()
	candidate, live := linkDevelopmentExecutable(t, root)
	t.Setenv("AL_DEV_SOURCE_ROOT", root)
	command := mustHerdRCommand(t, "codex", root)
	corrected := filepath.Join(root, "candidate", "al-corrected")
	require.NoError(t, os.WriteFile(corrected, []byte("fixture"), 0o700)) // #nosec G306 -- executable development fixture.
	require.NoError(t, os.Remove(live))
	require.NoError(t, os.Symlink(corrected, live))
	require.Contains(t, command, "'"+candidate+"'")
	require.NotContains(t, command, live)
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
	for _, step := range []struct {
		enabled bool
		groups  int
	}{{true, 2}, {true, 2}, {false, 1}} {
		require.NoError(t, injectMuseHerdRHook(RealSystem{}, document, step.enabled, root))
		for _, event := range []string{herdrMuseEvent, herdrMuseFirstTurnEvent} {
			entries := document[hooksKey].(map[string]any)[event].([]any)
			require.Len(t, entries, step.groups, event)
			last := entries[len(entries)-1].(map[string]any)[hooksKey].([]any)[0]
			require.Equal(t, step.enabled, nativehook.IsHerdRHandler(last), "%s: %#v", event, entries)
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
	const document = `{"hooks":{
		"SessionStart":[{"matcher":"startup","hooks":[{"type":"command","command":"echo keep-user > agent-layer-herdr-observer.log"}]}],
		"Stop":[{"matcher":"startup","hooks":[{"type":"command","command":"echo keep-user > agent-layer-herdr-observer.log"}]}]
	},"user_metadata":"keep-metadata"}`
	for _, provider := range []string{"grok", "copilot"} {
		t.Run(provider, func(t *testing.T) {
			root := t.TempDir()
			path := providerHerdRHookPath(root, provider)
			writeTestFile(t, path, document)
			for range 2 {
				require.NoError(t, writeProviderHerdRHook(RealSystem{}, root, provider, mustHerdRCommand(t, provider)))
			}
			synced := readTestFile(t, path)
			require.Equal(t, 2, strings.Count(synced, "keep-user"), synced)
			require.Equal(t, 3, strings.Count(synced, agentLayerHerdRMarker), synced)
			for range 2 {
				require.NoError(t, cleanProviderHerdRHook(RealSystem{}, root, provider))
			}
			require.JSONEq(t, document, readTestFile(t, path))
		})
	}
}

func TestRunHerdRCleanupPreservesExistingProviderSymlinkPolicy(t *testing.T) {
	for _, directory := range []string{filepath.Join(".github", "hooks"), filepath.Join(".grok", "hooks"), filepath.Join(".agy", "config")} {
		t.Run(directory, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			require.NoError(t, copyFixtureRepo(filepath.Join("testdata", "fixture-repo"), root))
			configPath := filepath.Join(root, ".agent-layer", "config.toml")
			writeTestFile(t, configPath, strings.ReplaceAll(readTestFile(t, configPath), "enabled = true", "enabled = false"))
			link := filepath.Join(root, directory)
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o700))
			require.NoError(t, os.Symlink(outside, link))
			sentinel := filepath.Join(outside, "user-hook.json")
			writeTestFile(t, sentinel, "preserve")
			// Chime cleanup skips a linked provider directory that holds no
			// managed hook; recovery cleanup must not introduce a failure.
			_, err := RunContext(t.Context(), root)
			require.NoError(t, err)
			require.Equal(t, "preserve", readTestFile(t, sentinel))
		})
	}
}

func TestHerdRHookCanonicalRootMatchesLogicalAndPhysicalLaunch(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "project")
	require.NoError(t, os.Symlink(root, link))
	require.Equal(t, mustHerdRCommand(t, "codex", root), mustHerdRCommand(t, "codex", link))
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
			writeTestFile(t, path, `{"user":{"id":9007199254740993}}`)
			require.NoError(t, tc.write(root))
			updated := readTestFile(t, path)
			require.Contains(t, updated, `"id": 9007199254740993`)
			require.Contains(t, updated, agentLayerHerdRMarker)
		})
		t.Run(tc.name+"/symlink", func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(t.TempDir(), "user-hooks.json")
			content := `{"` + agentLayerHerdRMarker + `":{"enabled":true},"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"exec al hook herdr # ` + agentLayerHerdRMarker + `"}]}]}}`
			writeTestFile(t, target, content)
			link := filepath.Join(root, tc.path)
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o700))
			require.NoError(t, os.Symlink(target, link))
			require.Error(t, tc.write(root), "writer accepted a symlinked hook file")
			require.NoError(t, tc.clean(root))
			info, err := os.Lstat(link)
			require.NoError(t, err)
			require.NotZero(t, info.Mode()&os.ModeSymlink, "symlinked hook file was replaced")
			require.Equal(t, content, readTestFile(t, target))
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
			escaped := strings.ReplaceAll(tc.input, "agent-layer-herdr", `agent-layer-\u0068erdr`)
			writeTestFile(t, path, escaped)
			require.NoError(t, tc.clean(RealSystem{}, root))
			cleaned := readTestFile(t, path)
			require.Contains(t, cleaned, "9007199254740993")
			require.JSONEq(t, strings.Replace(tc.input, tc.owned, "", 1), cleaned)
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
				if diagnostic == "" {
					require.NoError(t, err, content)
				} else {
					require.ErrorContains(t, err, diagnostic, content)
				}
			}
		})
	}
}

func TestHerdRHooksTolerateFileRemovedBeforeRead(t *testing.T) {
	root := t.TempDir()
	path := providerHerdRHookPath(root, herdrGrokProvider)
	for name, run := range map[string]func(system) error{
		"clean": func(sys system) error { return cleanProviderHerdRHook(sys, root, herdrGrokProvider) },
		"write": func(sys system) error { return writeProviderHerdRHook(sys, root, herdrGrokProvider, "true") },
	} {
		t.Run(name, func(t *testing.T) {
			writeTestFile(t, path, "{}")
			require.NoError(t, run(&MockSystem{ReadFileFunc: func(name string) ([]byte, error) {
				require.NoError(t, os.Remove(name))
				return os.ReadFile(name) // #nosec G304 -- test-owned path.
			}}))
		})
	}
}

// codexHookProject returns a Codex-enabled project with agent-specific hooks.
func codexHookProject(chimeEnabled bool, hooks map[string]any) *config.ProjectConfig {
	project := chimeProject(chimeEnabled)
	project.Config.Agents.Codex.Enabled = new(true)
	project.Config.Agents.Codex.AgentSpecific = map[string]any{hooksKey: hooks}
	return project
}

func TestCodexHerdRExpandsExistingUserAssignments(t *testing.T) {
	for event, assignment := range map[string]string{
		codexSessionStartKey: `SessionStart = [{ matcher = "startup", hooks = [{ type = "command", command = "echo user-start", timeout = 3 }] }]`,
		codexUserPromptKey:   `UserPromptSubmit = [{ matcher = "prompt", hooks = [{ type = "command", command = "echo user-prompt" }] }]`,
	} {
		t.Run(event, func(t *testing.T) {
			existing := codexPartialHeader + "\n[hooks]\n" + assignment + "\n"
			project := codexProject("", config.CodexConfig{Enabled: new(true)})
			if event == codexSessionStartKey {
				project.Config.Notifications.Chime = new(true)
			}
			merged := runCodexMerge(t, existing, project)
			groups := parseCodexConfig(t, merged)[hooksKey].(map[string]any)[event].([]any)
			require.Len(t, groups, 2, merged)
			require.Equal(t, parseCodexConfig(t, existing)[hooksKey].(map[string]any)[event], groups[:1])
			require.True(t, nativehook.IsHerdRHandler(groups[1].(map[string]any)[hooksKey].([]any)[0]), merged)
		})
	}
}

// TestWriteCodexConfigHerdRTitleBoundary exercises the public config writer,
// rather than the title helper, for the ownership-bearing native settings.
func TestWriteCodexConfigHerdRTitleBoundary(t *testing.T) {
	cases := []struct {
		name, existing string
		agentSpecific  map[string]any
		wantTitle      []any
		wantError      string
	}{
		{
			name:      "native repeated identity aliases remain valid",
			existing:  codexPartialHeader + "\n[tui]\nterminal_title = [\"project-name\", \"session-id\", \"thread-id\"]\n",
			wantTitle: []any{"session-id", "project-name", "thread-id"},
		},
		{
			name:      "existing identity stays after spinner",
			existing:  codexPartialHeader + "\n[tui]\nterminal_title = ['spinner', 'thread-id', 'project-name']\n",
			wantTitle: []any{"spinner", "thread-id", "project-name"},
		},
		{
			name:      "late alias moves after activity",
			existing:  codexPartialHeader + "\n[tui]\nterminal_title = ['activity', 'project-name', 'thread-name', 'session-id']\n",
			wantTitle: []any{"activity", "session-id", "project-name", "thread-name"},
		},
		{
			name:      "existing title retains user order after activity",
			existing:  codexPartialHeader + "\n[tui]\nterminal_title = [\"activity\", \"project-name\", \"thread-name\"]\n",
			wantTitle: []any{"activity", "thread-id", "project-name", "thread-name"},
		},
		{
			name:     "explicit agent title wins and shares tui status line",
			existing: codexPartialHeader + "\n[tui]\nterminal_title = [\"project-name\"]\n",
			agentSpecific: map[string]any{codexmerge.TUIKey: map[string]any{
				herdr.CodexTitleKey:      []any{"spinner", "project-name"},
				codexmerge.StatusLineKey: []any{"model"},
			}},
			wantTitle: []any{"spinner", "thread-id", "project-name"},
		},
		{
			name:      "malformed existing title fails without overwrite",
			existing:  codexPartialHeader + "\n[tui]\nterminal_title = \"not-a-list\"\n",
			wantError: "invalid Codex tui.terminal_title",
		},
		{
			name:      "non-string existing title item fails without overwrite",
			existing:  codexPartialHeader + "\n[tui]\nterminal_title = [\"project-name\", 3]\n",
			wantError: "invalid Codex tui.terminal_title",
		},
		{
			name:      "native empty title is preserved and idempotent",
			existing:  codexPartialHeader + "\n[tui]\nterminal_title = []\n",
			wantTitle: []any{},
		},
		{
			name:     "explicit empty title wins against native title",
			existing: codexPartialHeader + "\n[tui]\nterminal_title = [\"activity\", \"project-name\"]\n",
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
			project := codexProject("", config.CodexConfig{Enabled: new(true), AgentSpecific: tc.agentSpecific})
			if tc.wantError != "" {
				root := t.TempDir()
				writeExistingCodexConfig(t, root, tc.existing)
				require.ErrorContains(t, writeCodexConfig(RealSystem{}, root, project), tc.wantError)
				require.Equal(t, tc.existing, readCodexConfig(t, root))
				return
			}
			merged := runCodexMerge(t, tc.existing, project)
			assertCodexValues(t, merged, map[string]any{codexmerge.TUIKey + "." + herdr.CodexTitleKey: tc.wantTitle})
			if tc.agentSpecific != nil {
				require.Equal(t, 1, strings.Count(merged, "[tui]"), merged)
			}
		})
	}
}

func TestCodexHerdRPreservesAgentSpecificSessionStartAcrossResyncs(t *testing.T) {
	for _, chime := range []bool{false, true} {
		t.Run(fmt.Sprintf("chime %t", chime), func(t *testing.T) {
			root := t.TempDir()
			syncStart := func(command string, count int) string {
				t.Helper()
				group := codexHookGroup(command, int64(3))
				group["matcher"] = "startup"
				user := []any{group}
				project := codexHookProject(chime, map[string]any{codexSessionStartKey: user})
				content := syncCodexConfig(t, root, project, count)
				assertCodexManagedHookEvents(t, content, true, chime, map[string][]any{codexSessionStartKey: user})
				require.Equal(t, 1, strings.Count(content, codexHerdREndMarker), content)
				return content
			}
			syncStart("echo user-start", 3)
			require.NotContains(t, syncStart("echo user-edited", 2), "echo user-start")
		})
	}
}

func TestCodexEmptySessionStartReleaseRegression(t *testing.T) {
	root := t.TempDir()
	project := codexHookProject(false, map[string]any{codexSessionStartKey: []any{}})
	project.Config.Notifications.Chime = nil
	require.NoError(t, writeCodexConfig(RealSystem{}, root, project))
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
			hooks: map[string]any{codexSessionStartKey: []any{}},
		},
		"empty UserPromptSubmit": {
			hooks: map[string]any{codexUserPromptKey: []any{}},
		},
		"empty Stop": {
			hooks: map[string]any{codexStopKey: []any{}},
		},
		"empty SessionStart and Stop with nonempty other event": {
			hooks: map[string]any{codexSessionStartKey: []any{}, codexUserPromptKey: []any{}, codexStopKey: []any{}, "PreToolUse": userPreToolUse},
			user:  map[string][]any{"PreToolUse": userPreToolUse},
		},
		"empty SessionStart with nonempty Stop": {
			hooks: map[string]any{codexSessionStartKey: []any{}, codexUserPromptKey: []any{}, codexStopKey: userStop},
			user:  map[string][]any{codexStopKey: userStop},
		},
	}
	for name, tc := range cases {
		for _, chime := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s chime %t", name, chime), func(t *testing.T) {
				root := t.TempDir()
				project := codexHookProject(chime, tc.hooks)
				syncUntilStable := func(step string, codexEnabled, chimeEnabled bool) {
					t.Helper()
					project.Config.Agents.Codex.Enabled = &codexEnabled
					project.Config.Notifications.Chime = &chimeEnabled
					var first string
					for i := range 3 {
						// Codex disabled with VS Code enabled still projects shared settings.
						require.NoError(t, writeCodexConfigWithCLISettings(RealSystem{}, root, project, codexEnabled), "%s sync %d", step, i)
						content := readCodexConfig(t, root)
						assertCodexManagedHookEvents(t, content, codexEnabled, chimeEnabled, tc.user)
						if i == 0 {
							first = content
						}
						require.Equal(t, first, content, "%s sync %d changed converged content", step, i)
					}
				}

				syncUntilStable("fresh", true, chime)
				syncUntilStable("chime toggled", true, !chime)
				syncUntilStable("chime restored", true, chime)
				syncUntilStable("codex disabled with vscode", false, chime)
				syncUntilStable("codex re-enabled", true, chime)

				require.NoError(t, cleanCodexChimeHook(RealSystem{}, root))
				content := readCodexConfig(t, root)
				parseCodexConfig(t, content)
				require.NotContains(t, content, codexHerdRBeginMarker)
				require.NotContains(t, content, codexChimeBeginMarker)
				syncUntilStable("codex re-enabled after cleanup", true, chime)
			})
		}
	}
}

func TestCodexEmptyManagedHookEventsReplaceExistingUserEntries(t *testing.T) {
	existing := map[string]string{
		// v0.23.1 rendered explicitly empty lists as assignments with no managed hooks.
		"v0.23.1 empty assignments": codexPartialHeader + "[hooks]\nSessionStart = []\nUserPromptSubmit = []\nStop = []\n",
		"previous user array tables": codexPartialHeader + `[[hooks.SessionStart]]
matcher = "startup"
[[hooks.SessionStart.hooks]]
type = "command"
command = "echo old-start"

[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "command"
command = "echo old-stop"
`,
		"previous user inline lists": codexPartialHeader + `[hooks]
SessionStart = [{ hooks = [{ type = "command", command = "echo old-start" }] }]
Stop = [{ hooks = [{ type = "command", command = "echo old-stop" }] }]
`,
	}
	for name, content := range existing {
		for _, chime := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s chime %t", name, chime), func(t *testing.T) {
				project := codexHookProject(chime, map[string]any{codexSessionStartKey: []any{}, codexUserPromptKey: []any{}, codexStopKey: []any{}})
				output := runCodexMerge(t, content, project)
				assertCodexManagedHookEvents(t, output, true, chime, nil)
				require.NotContains(t, output, "echo old-")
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
		require.True(t, ok, "hooks.%s is not an array:\n%s", event, content)
		var user []any
		for _, entry := range entries {
			group, _ := entry.(map[string]any)
			handlers, _ := group[hooksKey].([]any)
			if len(handlers) == 1 && (event == codexSessionStartKey || event == codexUserPromptKey) && nativehook.IsHerdRHandler(handlers[0]) {
				managedCounts[event]++
				continue
			}
			if len(handlers) == 1 && event == codexStopKey && chime.MatchesAny(handlers[0], chime.CommandVariants(chime.CodexHookCommand)) {
				managedCounts[event]++
				continue
			}
			user = append(user, entry)
		}
		if len(user) == 0 && len(want[event]) == 0 {
			continue
		}
		require.Equal(t, want[event], user, "hooks.%s user entries in:\n%s", event, content)
	}
	for event := range want {
		require.Contains(t, hooks, event, content)
	}
	wantManaged := map[string]bool{codexSessionStartKey: herdR, codexUserPromptKey: herdR, codexStopKey: chimeEnabled}
	markers := map[string]string{codexSessionStartKey: codexHerdRBeginMarker, codexUserPromptKey: codexHerdRBeginMarker, codexStopKey: codexChimeBeginMarker}
	for event, enabled := range wantManaged {
		want := 0
		if enabled {
			want = 1
		}
		require.Equal(t, want, managedCounts[event], "managed hooks.%s handlers in:\n%s", event, content)
		require.Equal(t, want, strings.Count(content, markers[event]), "managed hooks.%s markers in:\n%s", event, content)
	}
}

func mustHerdRCommand(t *testing.T, provider string, arguments ...string) string {
	t.Helper()
	command, err := herdrCommand(RealSystem{}, provider, arguments...)
	require.NoError(t, err)
	return command
}
