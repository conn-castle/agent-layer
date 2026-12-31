package claude

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func writeResolvableClaude(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	testutil.WriteStub(t, binDir, "claude")
	t.Setenv("PATH", binDir)
	return filepath.Join(binDir, "claude")
}

func TestLaunchClaudeExecHandoff(t *testing.T) {
	root := t.TempDir()
	claudePath := writeResolvableClaude(t)
	call, execFn := testutil.ExecRecorder(t, nil)
	env := []string{"PATH=" + filepath.Dir(claudePath), "CUSTOM=1"}

	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Claude: config.ClaudeConfig{Model: "test-model"},
			},
		},
		Root: root,
	}

	if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, env, []string{"--print", "hello"}, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	call.AssertCalled(t, claudePath, []string{"claude", "--model", "test-model", "--print", "hello"})
	if !reflect.DeepEqual(call.Env, env) {
		t.Fatalf("expected env to pass through unchanged, got %#v want %#v", call.Env, env)
	}
}

func TestLaunchClaudeDoesNotApplyDispatchBackgroundWaitCeiling(t *testing.T) {
	const backgroundWaitCeilingEnv = "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS"
	root := t.TempDir()
	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Claude: config.ClaudeConfig{},
			},
		},
		Root: root,
	}

	for _, tt := range []struct {
		name string
		env  []string
	}{
		{name: "does not inject absent value"},
		{name: "does not replace caller value", env: []string{backgroundWaitCeilingEnv + "=600000"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			claudePath := writeResolvableClaude(t)
			call, execFn := testutil.ExecRecorder(t, nil)
			env := append([]string{"PATH=" + filepath.Dir(claudePath)}, tt.env...)

			if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, env, nil, clients.HandoffDeps{Exec: execFn}); err != nil {
				t.Fatalf("Launch error: %v", err)
			}
			call.AssertCalled(t, claudePath, []string{"claude"})
			if !reflect.DeepEqual(call.Env, env) {
				t.Fatalf("interactive environment changed: got %#v want %#v", call.Env, env)
			}
		})
	}
}

func TestLaunchClaudeExecError(t *testing.T) {
	root := t.TempDir()
	writeResolvableClaude(t)
	wantErr := errors.New("exec failed")
	_, execFn := testutil.ExecRecorder(t, wantErr)

	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Claude: config.ClaudeConfig{Model: "test-model"},
			},
		},
		Root: root,
	}

	err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, []string{}, nil, clients.HandoffDeps{Exec: execFn})
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected exec error to wrap %v, got %v", wantErr, err)
	}
	if !strings.Contains(err.Error(), "claude exec handoff failed") {
		t.Fatalf("expected exec handoff context, got %v", err)
	}
}

func TestLaunchClaudeMissingBinary(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())

	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Claude: config.ClaudeConfig{Model: "test-model"},
			},
		},
		Root: root,
	}

	err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, []string{}, nil, clients.HandoffDeps{Exec: testutil.ForbiddenExec(t)})
	if err == nil {
		t.Fatal("expected missing binary error")
	}
	if !strings.Contains(err.Error(), "claude launcher requires `claude` on PATH") {
		t.Fatalf("expected lookup error to name claude, got %v", err)
	}
}

func TestLaunchClaudeEffortArgs(t *testing.T) {
	root := t.TempDir()
	cases := []struct {
		name  string
		agent config.ClaudeConfig
		argv  []string
	}{
		{
			name: "max effort is passed",
			agent: config.ClaudeConfig{
				Model:           "opus",
				ReasoningEffort: "max",
			},
			argv: []string{"claude", "--model", "opus", "--effort", "max"},
		},
		{
			name: "non-max effort is passed",
			agent: config.ClaudeConfig{
				Model:           "opus",
				ReasoningEffort: "high",
			},
			argv: []string{"claude", "--model", "opus", "--effort", "high"},
		},
		{
			name:  "empty effort is omitted",
			agent: config.ClaudeConfig{Model: "opus"},
			argv:  []string{"claude", "--model", "opus"},
		},
		{
			name: "agent_specific effortLevel suppresses CLI effort",
			agent: config.ClaudeConfig{
				Model:           "opus",
				ReasoningEffort: "high",
				AgentSpecific: map[string]any{
					"effortLevel": "low",
				},
			},
			argv: []string{"claude", "--model", "opus"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claudePath := writeResolvableClaude(t)
			call, execFn := testutil.ExecRecorder(t, nil)
			cfg := &config.ProjectConfig{
				Config: config.Config{
					Agents: config.AgentsConfig{Claude: tc.agent},
				},
				Root: root,
			}

			if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, []string{}, nil, clients.HandoffDeps{Exec: execFn}); err != nil {
				t.Fatalf("Launch error: %v", err)
			}

			call.AssertCalled(t, claudePath, tc.argv)
		})
	}
}

func TestLaunchClaudeYOLO(t *testing.T) {
	root := t.TempDir()
	claudePath := writeResolvableClaude(t)
	call, execFn := testutil.ExecRecorder(t, nil)

	cfg := &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO},
			Agents: config.AgentsConfig{
				Claude: config.ClaudeConfig{Model: "test-model"},
			},
		},
		Root: root,
	}

	if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, []string{}, nil, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	call.AssertCalled(t, claudePath, []string{"claude", "--model", "test-model", "--dangerously-skip-permissions"})
}

func TestLaunchClaudeNoLocalConfigDir(t *testing.T) {
	root := t.TempDir()
	claudePath := writeResolvableClaude(t)
	call, execFn := testutil.ExecRecorder(t, nil)

	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Claude: config.ClaudeConfig{Model: "test-model"},
			},
		},
		Root: root,
	}

	if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, []string{"PATH=" + filepath.Dir(claudePath)}, nil, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	if _, ok := clients.GetEnv(call.Env, "CLAUDE_CONFIG_DIR"); ok {
		t.Fatal("expected CLAUDE_CONFIG_DIR to NOT be set when local_config_dir is nil")
	}
}

func TestConfigureEnvironmentClaudeConfigDirRelativeValues(t *testing.T) {
	cases := []struct {
		name      string
		cwd       string
		value     string
		nestedDir bool
		viaAlias  bool
		// keep is the root-relative user directory that must be passed on, with
		// a warning, when local config is enabled and made absolute when it is
		// disabled; empty means the repo directory, which is pinned when enabled
		// and cleared as stale when disabled.
		keep string
	}{
		{name: "root-relative from subfolder", cwd: "subfolder", value: ".claude-config"},
		{name: "dot-prefixed root-relative from nested subfolder", cwd: "subfolder/nested", value: "./.claude-config"},
		{name: "caller-relative from subfolder", cwd: "subfolder", value: "../.claude-config"},
		{name: "caller-relative through root alias", cwd: "subfolder", value: "../.claude-config", viaAlias: true},
		{name: "from root", cwd: ".", value: ".claude-config"},
		{name: "existing caller-relative directory kept", cwd: "subfolder", value: ".claude-config", nestedDir: true, keep: "subfolder/.claude-config"},
		{name: "other relative directory kept", cwd: "subfolder", value: "other-config", keep: "subfolder/other-config"},
		{name: "nonlocal value naming directory from root kept", cwd: "subfolder", value: "../{base}/.claude-config", keep: "{base}/.claude-config"},
	}

	for _, tc := range cases {
		for _, enabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/local_config_dir=%t", tc.name, enabled), func(t *testing.T) {
				root := t.TempDir()
				physicalRoot := testutil.PhysicalPath(t, root)
				expected := filepath.Join(root, ".claude-config")
				for _, dir := range []string{expected, filepath.Join(root, "subfolder", "nested")} {
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatalf("mkdir %s: %v", dir, err)
					}
				}
				if tc.nestedDir {
					if err := os.Mkdir(filepath.Join(root, "subfolder", ".claude-config"), 0o700); err != nil {
						t.Fatalf("mkdir nested config dir: %v", err)
					}
				}
				callerRoot := root
				if tc.viaAlias {
					callerRoot = filepath.Join(t.TempDir(), "alias")
					if err := os.Symlink(root, callerRoot); err != nil {
						t.Fatalf("symlink root: %v", err)
					}
				}
				t.Chdir(filepath.Join(callerRoot, tc.cwd))
				current := strings.ReplaceAll(tc.value, "{base}", filepath.Base(root))
				cfg := config.ClaudeConfig{LocalConfigDir: &enabled}
				var warning strings.Builder

				out := ConfigureEnvironment(root, []string{"CLAUDE_CONFIG_DIR=" + current}, cfg, &warning)

				value, ok := clients.GetEnv(out, "CLAUDE_CONFIG_DIR")
				if !enabled {
					if warning.Len() != 0 {
						t.Fatalf("expected no warning when disabled, got %q", warning.String())
					}
					if tc.keep == "" && ok {
						t.Fatalf("expected stale CLAUDE_CONFIG_DIR %q to be cleared, got %q", current, value)
					}
					if tc.keep != "" && value != filepath.Join(physicalRoot, strings.ReplaceAll(tc.keep, "{base}", filepath.Base(root))) {
						t.Fatalf("expected user CLAUDE_CONFIG_DIR %q to be kept, got %q (present=%t)", current, value, ok)
					}
					return
				}
				if tc.keep == "" {
					if value != expected || warning.Len() != 0 {
						t.Fatalf("expected CLAUDE_CONFIG_DIR %s without warning, got %q with warning %q", expected, value, warning.String())
					}
					return
				}
				want := filepath.Join(physicalRoot, strings.ReplaceAll(tc.keep, "{base}", filepath.Base(root)))
				wantWarning := fmt.Sprintf(messages.ClientsClaudeConfigDirWarningFmt, current, expected)
				if value != want || warning.String() != wantWarning {
					t.Fatalf("expected CLAUDE_CONFIG_DIR %s with warning %q, got %q with warning %q", want, wantWarning, value, warning.String())
				}
			})
		}
	}
}

func TestLaunchClaudeSetsClaudeConfigDirWhenEnabled(t *testing.T) {
	root := t.TempDir()
	claudePath := writeResolvableClaude(t)
	call, execFn := testutil.ExecRecorder(t, nil)

	localConfigDir := true
	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Claude: config.ClaudeConfig{
					Model:          "test-model",
					LocalConfigDir: &localConfigDir,
				},
			},
		},
		Root: root,
	}

	if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, []string{"PATH=" + filepath.Dir(claudePath)}, nil, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	expected := filepath.Join(root, ".claude-config")
	value, ok := clients.GetEnv(call.Env, "CLAUDE_CONFIG_DIR")
	if !ok || value != expected {
		t.Fatalf("expected CLAUDE_CONFIG_DIR=%s, got %#v", expected, call.Env)
	}
}

func TestLaunchClaudeClearsStaleClaudeConfigDir(t *testing.T) {
	root := t.TempDir()
	claudePath := writeResolvableClaude(t)
	call, execFn := testutil.ExecRecorder(t, nil)

	stale := filepath.Join(root, ".claude-config")
	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Claude: config.ClaudeConfig{Model: "test-model"},
			},
		},
		Root: root,
	}

	env := []string{"PATH=" + filepath.Dir(claudePath), "CLAUDE_CONFIG_DIR=" + stale}
	if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, env, nil, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	if _, ok := clients.GetEnv(call.Env, "CLAUDE_CONFIG_DIR"); ok {
		t.Fatal("expected stale CLAUDE_CONFIG_DIR to be cleared when local_config_dir is disabled")
	}
}

func TestLaunchClaudePreservesUserClaudeConfigDir(t *testing.T) {
	root := t.TempDir()
	claudePath := writeResolvableClaude(t)
	call, execFn := testutil.ExecRecorder(t, nil)

	userDir := filepath.Join(t.TempDir(), "my-custom-claude")
	cfg := &config.ProjectConfig{
		Config: config.Config{
			Agents: config.AgentsConfig{
				Claude: config.ClaudeConfig{Model: "test-model"},
			},
		},
		Root: root,
	}

	env := []string{"PATH=" + filepath.Dir(claudePath), "CLAUDE_CONFIG_DIR=" + userDir}
	if err := launchWithDeps(cfg, &run.Info{ID: "id", Dir: root}, env, nil, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatalf("Launch error: %v", err)
	}

	value, ok := clients.GetEnv(call.Env, "CLAUDE_CONFIG_DIR")
	if !ok || value != userDir {
		t.Fatalf("expected user CLAUDE_CONFIG_DIR to be preserved, got %#v", call.Env)
	}
}

func TestLaunchExplicitOptionsReplaceDefaults(t *testing.T) {
	root := t.TempDir()
	binDir := t.TempDir()
	testutil.WriteStub(t, binDir, "claude")
	t.Setenv("PATH", binDir)
	call, execFn := testutil.ExecRecorder(t, nil)
	cfg := &config.ProjectConfig{Root: root, Config: config.Config{
		Approvals: config.ApprovalsConfig{Mode: config.ApprovalModeYOLO},
		Agents:    config.AgentsConfig{Claude: config.ClaudeConfig{Model: "default-model", ReasoningEffort: "high"}},
	}}
	if err := launchWithDeps(cfg, nil, nil, []string{"--model=chosen", "--effort", "low", "--dangerously-skip-permissions"}, clients.HandoffDeps{Exec: execFn}); err != nil {
		t.Fatal(err)
	}
	call.AssertCalled(t, filepath.Join(binDir, "claude"), []string{"claude", "--model=chosen", "--effort", "low", "--dangerously-skip-permissions"})
}

func TestLaunchClaudeAPIKeyAuth(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	writeResolvableClaude(t)
	cfg := &config.ProjectConfig{Root: t.TempDir()}
	cfg.Config.Agents.Claude.AuthMethod = new("api_key")
	require.ErrorContains(t, launchWithDeps(cfg, nil, nil, nil, clients.HandoffDeps{Exec: testutil.ForbiddenExec(t)}), "AL_CLAUDE_API_KEY")
	cfg.Env = map[string]string{"AL_CLAUDE_API_KEY": "key-ant-dotenv"}
	call, execFn := testutil.ExecRecorder(t, nil)
	env := []string{
		"ANTHROPIC_API_KEY=stale", "CLAUDE_CODE_OAUTH_TOKEN=sub",
		"CLAUDE_CODE_USE_BEDROCK=1", "CLAUDE_CODE_USE_VERTEX=1", "CLAUDE_CODE_USE_FOUNDRY=1",
	}
	require.NoError(t, launchWithDeps(cfg, nil, env, []string{"--settings", `{"theme":"dark"}`}, clients.HandoffDeps{Exec: execFn}))
	args := strings.Join(call.Argv, " ")
	require.NotContains(t, args, "key-ant-dotenv")
	require.Contains(t, args, `"forceLoginMethod":"console"`)
	require.Contains(t, args, `"apiKeyHelper"`)
	require.Contains(t, args, `"theme":"dark"`)
	require.Contains(t, call.Env, "AL_CLAUDE_API_KEY=key-ant-dotenv")
	for _, name := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"} {
		_, ok := clients.GetEnv(call.Env, name)
		require.False(t, ok, name)
	}
	// File-backed --settings stays out of argv and repo TMPDIR, and is removed on exit.
	repoWorking := filepath.Join(cfg.Root, ".agent-layer", "working")
	require.NoError(t, os.MkdirAll(repoWorking, 0o700))
	t.Setenv("TMPDIR", repoWorking)
	settingsFile := filepath.Join(t.TempDir(), "user-settings.json")
	require.NoError(t, os.WriteFile(settingsFile, []byte(`{"env":{"FILE_TOKEN":"keep-out-of-argv"}}`), 0o600))
	outDir := t.TempDir()
	binDir := t.TempDir()
	stub := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\nIFS= read -r body < \"$2\"\nprintf '%%s' \"$body\" > %q\nexit \"${TEST_EXIT:-0}\"\n", filepath.Join(outDir, "argv.txt"), filepath.Join(outDir, "merged.json"))
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "claude"), []byte(stub), 0o700)) // #nosec G306 -- executable test fixture.
	t.Setenv("PATH", binDir)
	for _, wantCode := range []int{0, 7} {
		err := launchWithDeps(cfg, nil, []string{"PATH=" + os.Getenv("PATH"), fmt.Sprintf("TEST_EXIT=%d", wantCode)}, []string{"--settings", settingsFile}, clients.HandoffDeps{Exec: testutil.ForbiddenExec(t)})
		if wantCode == 0 {
			require.NoError(t, err)
		} else {
			var exitCode *clients.ExitCodeError
			require.ErrorAs(t, err, &exitCode)
			require.Equal(t, wantCode, exitCode.Code)
		}
		argvRaw, readErr := os.ReadFile(filepath.Join(outDir, "argv.txt")) // #nosec G304 -- test-owned fixture output.
		require.NoError(t, readErr)
		argvLines := strings.Split(strings.TrimSpace(string(argvRaw)), "\n")
		require.Len(t, argvLines, 2)
		require.NotContains(t, string(argvRaw), "keep-out-of-argv")
		require.False(t, projectpaths.Contains(providerhome.ResolvePath(cfg.Root), providerhome.ResolvePath(argvLines[1])))
		require.NoFileExists(t, argvLines[1])
		merged, readErr := os.ReadFile(filepath.Join(outDir, "merged.json")) // #nosec G304 -- test-owned fixture output.
		require.NoError(t, readErr)
		require.Contains(t, string(merged), `"FILE_TOKEN":"keep-out-of-argv"`)
		require.Contains(t, string(merged), `"forceLoginMethod":"console"`)
	}
}
