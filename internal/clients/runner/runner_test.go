package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/run"
	"github.com/conn-castle/agent-layer/internal/update"
	"github.com/conn-castle/agent-layer/internal/updatewarn"
)

func TestEnsureEnabled(t *testing.T) {
	name := "antigravity"
	if err := ensureEnabled(name, nil); err == nil {
		t.Fatalf("expected error for nil enabled")
	}

	disabled := false
	if err := ensureEnabled(name, &disabled); err == nil {
		t.Fatalf("expected error for disabled")
	}

	enabled := true
	if err := ensureEnabled(name, &enabled); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunPipeline(t *testing.T) {
	root := t.TempDir()
	minimalRepo().write(t, root)
	settingsPath := filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatalf("mkdir Antigravity settings dir: %v", err)
	}
	if err := os.WriteFile(settingsPath, []byte(`{"workspaceTrust":{"approved":true}}`), 0o600); err != nil {
		t.Fatalf("seed native Antigravity settings: %v", err)
	}

	var gotRun *run.Info
	var gotEnv []string
	var gotArgs []string
	launch := func(project *config.ProjectConfig, runInfo *run.Info, env []string, args []string) error {
		gotRun = runInfo
		gotEnv = env
		gotArgs = args
		return nil
	}

	passArgs := []string{"--debug", "true"}
	err := RunForWorkspaceWithStderr(context.Background(), projectroot.ProjectRoots{ConfigRoot: root, WorkspaceRoot: root}, "antigravity", func(cfg *config.Config) *bool {
		return cfg.Agents.Antigravity.Enabled
	}, launch, false, passArgs, "v1.0.0", os.Stderr)
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if gotRun == nil || gotRun.Dir == "" || gotRun.ID == "" {
		t.Fatalf("expected run info to be populated")
	}
	if _, err := os.Stat(gotRun.Dir); err != nil {
		t.Fatalf("expected run dir to exist: %v", err)
	}
	if value, ok := clients.GetEnv(gotEnv, "AL_RUN_DIR"); !ok || value == "" {
		t.Fatalf("expected AL_RUN_DIR to be set")
	}
	if value, ok := clients.GetEnv(gotEnv, "AL_RUN_ID"); !ok || value == "" {
		t.Fatalf("expected AL_RUN_ID to be set")
	}
	if strings.Join(gotArgs, ",") != strings.Join(passArgs, ",") {
		t.Fatalf("expected args %v, got %v", passArgs, gotArgs)
	}
	if _, err := os.Stat(filepath.Join(root, ".agy", "antigravity-cli", "settings.json")); err != nil {
		t.Fatalf("expected antigravity settings: %v", err)
	}
	settings, err := os.ReadFile(settingsPath) // #nosec G304 -- test-controlled path.
	if err != nil || !strings.Contains(string(settings), `"workspaceTrust"`) {
		t.Fatalf("expected launcher preparation to preserve native settings, got %q err=%v", settings, err)
	}
}

func TestRunWithStderrSurfacesCodexTitleRecoveryOptOut(t *testing.T) {
	root := t.TempDir()
	minimalRepo().write(t, root)
	paths := config.DefaultPaths(root)
	configToml, err := os.ReadFile(paths.ConfigPath) // #nosec G304 -- test-controlled configuration path.
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	updated := strings.Replace(string(configToml), "[agents.codex]\nenabled = false", "[agents.codex]\nenabled = true", 1) + `

[agents.codex.agent_specific.tui]
terminal_title = []
`
	if err := os.WriteFile(paths.ConfigPath, []byte(updated), 0o600); err != nil { // #nosec G703 -- test-controlled configuration path.
		t.Fatalf("write config: %v", err)
	}
	var stderr bytes.Buffer
	err = RunForWorkspaceWithStderr(context.Background(), projectroot.ProjectRoots{ConfigRoot: root, WorkspaceRoot: root}, "codex", func(cfg *config.Config) *bool {
		return cfg.Agents.Codex.Enabled
	}, func(*config.ProjectConfig, *run.Info, []string, []string) error { return nil }, false, nil, "v1.0.0", &stderr)
	if err != nil {
		t.Fatalf("RunForWorkspaceWithStderr: %v", err)
	}
	if !strings.Contains(stderr.String(), "CODEX_HERDR_TITLE_RECOVERY_UNAVAILABLE") {
		t.Fatalf("launch did not surface Codex title opt-out warning: %q", stderr.String())
	}
}

func TestRunProjectsTheSingleLockedSkillSnapshot(t *testing.T) {
	root := t.TempDir()
	minimalRepo().write(t, root)
	source := filepath.Join(root, ".agent-layer", "skills", "alpha", "SKILL.md")
	original, err := os.ReadFile(source) // #nosec G304 -- test-controlled path.
	if err != nil {
		t.Fatal(err)
	}
	mutated := []byte("---\nname: alpha\ndescription: mutated\n---\nnew bytes")
	var selectorCalls atomic.Int32
	err = RunForWorkspaceWithStderr(context.Background(), projectroot.ProjectRoots{ConfigRoot: root, WorkspaceRoot: root}, "antigravity", func(cfg *config.Config) *bool {
		if selectorCalls.Add(1) == 2 {
			if writeErr := os.WriteFile(source, mutated, 0o600); writeErr != nil {
				t.Fatalf("mutate source: %v", writeErr)
			}
		}
		return cfg.Agents.Antigravity.Enabled
	}, func(*config.ProjectConfig, *run.Info, []string, []string) error { return nil }, false, nil, "v1.0.0", os.Stderr)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := selectorCalls.Load(); got != 2 {
		t.Fatalf("expected enabled selector to run twice (pre-lock and locked), got %d", got)
	}
	projected, err := os.ReadFile(filepath.Join(root, ".agents", "skills", "alpha", "SKILL.md")) // #nosec G304 -- test-controlled path.
	if err != nil || string(projected) != string(original) {
		t.Fatalf("projection did not use the locked snapshot: %q, %v", projected, err)
	}
	current, err := os.ReadFile(source) // #nosec G304 -- test-controlled path.
	if err != nil || string(current) != string(mutated) {
		t.Fatalf("test mutation did not occur: %q, %v", current, err)
	}
}

func TestRunRespectsCanceledContext(t *testing.T) {
	t.Run("canceled before lock", func(t *testing.T) {
		root := t.TempDir()
		minimalRepo().write(t, root)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		launched := false
		err := RunForWorkspaceWithStderr(ctx, projectroot.ProjectRoots{ConfigRoot: root, WorkspaceRoot: root}, "antigravity", func(cfg *config.Config) *bool {
			return cfg.Agents.Antigravity.Enabled
		}, func(*config.ProjectConfig, *run.Info, []string, []string) error {
			launched = true
			return nil
		}, false, nil, "v1.0.0", os.Stderr)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if launched {
			t.Fatal("launch should not run when context is canceled")
		}
	})

	t.Run("canceled after load skips sync and launch", func(t *testing.T) {
		root := t.TempDir()
		minimalRepo().write(t, root)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var calls atomic.Int32
		launched := false
		err := RunForWorkspaceWithStderr(ctx, projectroot.ProjectRoots{ConfigRoot: root, WorkspaceRoot: root}, "antigravity", func(cfg *config.Config) *bool {
			if calls.Add(1) == 2 {
				cancel()
			}
			return cfg.Agents.Antigravity.Enabled
		}, func(*config.ProjectConfig, *run.Info, []string, []string) error {
			launched = true
			return nil
		}, false, nil, "v1.0.0", os.Stderr)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if launched {
			t.Fatal("launch should not run when context is canceled")
		}
		if _, statErr := os.Stat(filepath.Join(root, "AGENTS.md")); !os.IsNotExist(statErr) {
			t.Fatalf("expected sync to be skipped after pre-sync cancel, stat err=%v", statErr)
		}
	})
}

func TestRunDisabled(t *testing.T) {
	root := t.TempDir()
	minimalRepo().write(t, root)

	disabled := false
	err := RunForWorkspaceWithStderr(context.Background(), projectroot.ProjectRoots{ConfigRoot: root, WorkspaceRoot: root}, "antigravity", func(cfg *config.Config) *bool {
		return &disabled
	}, func(project *config.ProjectConfig, runInfo *run.Info, env []string, args []string) error {
		return nil
	}, false, nil, "v1.0.0", os.Stderr)
	if err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("expected disabled error, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, ".agent-layer", "sync.lock")); !os.IsNotExist(statErr) {
		t.Fatalf("disabled launch should fail before creating project lock, stat err=%v", statErr)
	}
}

func TestRunMissingConfig(t *testing.T) {
	root := t.TempDir()
	err := RunForWorkspaceWithStderr(context.Background(), projectroot.ProjectRoots{ConfigRoot: root, WorkspaceRoot: root}, "antigravity", func(cfg *config.Config) *bool {
		return cfg.Agents.Antigravity.Enabled
	}, func(project *config.ProjectConfig, runInfo *run.Info, env []string, args []string) error {
		return nil
	}, false, nil, "v1.0.0", os.Stderr)
	if err == nil || !strings.Contains(err.Error(), "missing config file") {
		t.Fatalf("expected missing config error, got %v", err)
	}
}

func TestRunWithStderrWarnings(t *testing.T) {
	visible := minimalRepo()
	visible.extraWarnings = "version_update_on_sync = true"
	quiet := visible
	quiet.mode = "yolo"
	quiet.tokenThreshold = 1
	quiet.instructions = strings.Repeat("quiet warning ", 50)
	configured := quiet
	configured.extraWarnings += "\nnoise_mode = \"quiet\""

	for _, tc := range []struct {
		name       string
		repo       runnerRepo
		quietFlag  bool
		wantUpdate bool
	}{
		{name: "visible update", repo: visible, wantUpdate: true},
		{name: "explicit quiet", repo: quiet, quietFlag: true},
		{name: "configured quiet", repo: configured},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.repo.write(t, root)
			t.Setenv(updatewarn.EnvSuppress, "")
			origCheck, origRefresh := updatewarn.CachedCheckForUpdate, updatewarn.RefreshUpdateCache
			t.Cleanup(func() {
				updatewarn.CachedCheckForUpdate, updatewarn.RefreshUpdateCache = origCheck, origRefresh
			})
			updatewarn.RefreshUpdateCache = func() {}
			calls := 0
			updatewarn.CachedCheckForUpdate = func(context.Context, string) (update.CheckResult, error) {
				calls++
				return update.CheckResult{Current: "1.0.0", Latest: "2.0.0", Outdated: true}, nil
			}

			var stderr bytes.Buffer
			err := RunForWorkspaceWithStderr(context.Background(), projectroot.ProjectRoots{ConfigRoot: root, WorkspaceRoot: root}, "antigravity", func(cfg *config.Config) *bool {
				return cfg.Agents.Antigravity.Enabled
			}, func(*config.ProjectConfig, *run.Info, []string, []string) error { return nil }, tc.quietFlag, nil, "v1.0.0", &stderr)
			if err != nil {
				t.Fatalf("RunForWorkspaceWithStderr: %v", err)
			}
			if calls != 1 {
				t.Fatalf("expected update check to run once, got %d", calls)
			}
			if tc.wantUpdate {
				if !strings.Contains(stderr.String(), "update available") {
					t.Fatalf("expected update warning, got %q", stderr.String())
				}
			} else if stderr.Len() != 0 {
				t.Fatalf("expected no stderr output in quiet mode, got %q", stderr.String())
			}
		})
	}
}

type runnerRepo struct {
	mode           string
	tokenThreshold int
	instructions   string
	extraWarnings  string
}

func minimalRepo() runnerRepo {
	return runnerRepo{mode: "all", tokenThreshold: 50000, instructions: "base"}
}

func (repo runnerRepo) write(t *testing.T, root string) {
	t.Helper()
	paths := config.DefaultPaths(root)
	dirs := []string{paths.InstructionsDir, paths.SkillsDir}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	configToml := fmt.Sprintf(`
[[instructions.local]]
selectors = ["00_rules.md"]
order = 0

[approvals]
mode = %q

[agents.antigravity]
enabled = true

[agents.claude]
enabled = false

[agents.claude_vscode]
enabled = false

[agents.codex]
enabled = false

[agents.vscode]
enabled = false

[agents.copilot_cli]
enabled = false

[agents.grok]
enabled = false

[warnings]
instruction_token_threshold = %d
mcp_server_threshold = 5
%s
`, repo.mode, repo.tokenThreshold, repo.extraWarnings)
	if err := os.WriteFile(paths.ConfigPath, []byte(configToml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(paths.EnvPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	gitignoreBlock := "# test gitignore content\n"
	if err := os.WriteFile(filepath.Join(paths.Root, ".agent-layer", "gitignore.block"), []byte(gitignoreBlock), 0o600); err != nil {
		t.Fatalf("write gitignore.block: %v", err)
	}
	if err := os.WriteFile(filepath.Join(paths.InstructionsDir, "00_rules.md"), []byte(repo.instructions), 0o600); err != nil {
		t.Fatalf("write instructions: %v", err)
	}
	command := `---
name: alpha
description: test
---

Do it.`
	alphaDir := filepath.Join(paths.SkillsDir, "alpha")
	if err := os.MkdirAll(alphaDir, 0o700); err != nil {
		t.Fatalf("mkdir skill dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(alphaDir, "SKILL.md"), []byte(command), 0o600); err != nil {
		t.Fatalf("write skill: %v", err)
	}
	if err := os.WriteFile(paths.CommandsAllow, []byte(""), 0o600); err != nil {
		t.Fatalf("write commands allow: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "al"), []byte("stub"), 0o755); err != nil { // #nosec G306 -- test writes a fixture whose perm value drives the production code path under test.
		t.Fatalf("write al stub: %v", err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestRunNoSync_Success(t *testing.T) {
	root := t.TempDir()
	minimalRepo().write(t, root)

	called := false
	err := RunNoSyncForWorkspaceWithStderr(projectroot.ProjectRoots{ConfigRoot: root, WorkspaceRoot: root}, "antigravity", func(cfg *config.Config) *bool {
		return cfg.Agents.Antigravity.Enabled
	}, func(project *config.ProjectConfig, runInfo *run.Info, env []string, args []string) error {
		called = true
		if runInfo == nil || runInfo.Dir == "" || runInfo.ID == "" {
			t.Fatalf("expected run info")
		}
		return nil
	}, false, []string{"--arg"}, os.Stderr)
	if err != nil {
		t.Fatalf("RunNoSync: %v", err)
	}
	if !called {
		t.Fatal("expected launch to be called")
	}
}

func TestRunNoSync_YOLOWarning(t *testing.T) {
	root := t.TempDir()
	repo := minimalRepo()
	repo.mode = "yolo"
	repo.write(t, root)

	var stderr bytes.Buffer
	err := RunNoSyncForWorkspaceWithStderr(projectroot.ProjectRoots{ConfigRoot: root, WorkspaceRoot: root}, "antigravity", func(cfg *config.Config) *bool {
		return cfg.Agents.Antigravity.Enabled
	}, func(project *config.ProjectConfig, runInfo *run.Info, env []string, args []string) error {
		return nil
	}, false, nil, &stderr)
	if err != nil {
		t.Fatalf("RunNoSyncForWorkspaceWithStderr: %v", err)
	}
	output := stderr.String()
	if !strings.Contains(output, "[yolo]") {
		t.Fatalf("expected [yolo] acknowledgement in stderr, got %q", output)
	}
	if strings.Contains(output, "WARNING") {
		t.Fatalf("expected single-line ack, not structured warning, got %q", output)
	}
}

func TestRunNoSync_Disabled(t *testing.T) {
	root := t.TempDir()
	minimalRepo().write(t, root)
	disabled := false
	err := RunNoSyncForWorkspaceWithStderr(projectroot.ProjectRoots{ConfigRoot: root, WorkspaceRoot: root}, "antigravity", func(cfg *config.Config) *bool {
		return &disabled
	}, func(project *config.ProjectConfig, runInfo *run.Info, env []string, args []string) error {
		return nil
	}, false, nil, os.Stderr)
	if err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("expected disabled error, got %v", err)
	}
}
