package wizard

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestRunProfileCancellationStopsLockWaitAndReplacement(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), []byte(basicAgentConfig()), 0o600))
	profilePath := filepath.Join(root, "profile.toml")
	profile := strings.ReplaceAll(basicAgentConfig(), `mode = "none"`, `mode = "all"`)
	require.NoError(t, os.WriteFile(profilePath, []byte(profile), 0o600))
	var syncCalled atomic.Bool
	runWith := func(ctx context.Context, r *runner) error {
		return r.runProfile(ctx, root, func(context.Context, string) (*alsync.Result, error) {
			syncCalled.Store(true)
			return &alsync.Result{}, nil
		}, "", profilePath, true, io.Discard)
	}
	run := func(ctx context.Context) error { return runWith(ctx, newRunner()) }
	testutil.AssertCanceledLockWaitPreservesProject(t, root, run)

	userDir := filepath.Join(t.TempDir(), "agent-layer")
	t.Setenv(config.EnvXDGConfigHome, filepath.Dir(userDir))
	t.Setenv(config.EnvNoUserConfig, "")
	t.Setenv(config.EnvBenchmarkWorkspace, "")
	t.Setenv(config.EnvBenchmarkDispatchTargets, "")
	require.NoError(t, config.InitUserConfig(userDir))
	_, err := newRunner().writeBackup(root, configBackupName, []byte("previous"), 0o600)
	require.NoError(t, err)
	before := testutil.SnapshotEvidence(t, root)
	t.Run("cancel during backup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := runnerWithWrites(func(path string, data []byte, perm os.FileMode) error {
			if path == backupPath(root, configBackupName) {
				cancel()
			}
			return fsutil.WriteFileAtomic(path, data, perm)
		})
		require.ErrorIs(t, runWith(ctx, r), context.Canceled)
		require.Equal(t, before, testutil.SnapshotEvidence(t, root))
	})

	synctest.Test(t, func(t *testing.T) {
		sys := projectlock.RealSystem{}
		require.NoError(t, projectlock.WithDirContext(t.Context(), sys, userDir, func() error {
			ctx, cancel := context.WithCancel(t.Context())
			// Virtual time advances only once validation blocks on the user lock.
			start := time.Now()
			time.AfterFunc(time.Second, cancel)
			require.ErrorIs(t, run(ctx), context.Canceled)
			require.Less(t, time.Since(start), 5*time.Second)
			return nil
		}))
		require.NoError(t, projectlock.With(sys, root, func() error { return nil }))
	})
	require.Equal(t, before, testutil.SnapshotEvidence(t, root))
	require.False(t, syncCalled.Load())
}

func TestWizardCancellationStopsProjectLockWait(t *testing.T) {
	for _, mode := range []string{"answers", "interactive", "after init"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			setupRepo(t, root)
			require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), []byte(basicAgentConfig()), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", ".env"), []byte("AL_EXAMPLE=before\n"), 0o600))
			var ui UI = &MockUI{}
			if mode == "answers" {
				label, _ := approvalModeLabelForValue(config.ApprovalModeAll)
				ui = &ScriptedUI{used: map[string]struct{}{}, answers: scriptedAnswers{
					Select: map[string]string{messages.WizardApprovalModeTitle: label},
					MultiSelect: map[string][]string{
						messages.WizardEnableAgentsTitle:    {},
						messages.WizardEnableCLISkillsTitle: {}, messages.WizardEnableDefaultMCPServersTitle: {},
					},
					Confirm: map[string]bool{messages.WizardStatuslinePrompt: false, messages.WizardEnableWarningsPrompt: false, messages.WizardApplyChangesPrompt: true},
				}}
			}
			run := RunWithWriter
			if mode == "after init" {
				run = RunAfterFreshInitWithWriter
			}
			var syncCalled atomic.Bool
			testutil.AssertCanceledLockWaitPreservesProject(t, root, func(ctx context.Context) error {
				return run(ctx, root, ui, func(context.Context, string) (*alsync.Result, error) {
					syncCalled.Store(true)
					return &alsync.Result{}, nil
				}, "", io.Discard)
			})
			require.False(t, syncCalled.Load())
		})
	}
}

func TestApplyChangesCancellationStopsProjectLockWait(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	envPath := filepath.Join(root, ".agent-layer", ".env")
	require.NoError(t, os.WriteFile(configPath, []byte(basicAgentConfig()), 0o600))
	require.NoError(t, os.WriteFile(envPath, []byte("AL_EXAMPLE=before\n"), 0o600))
	choices := NewChoices()
	choices.ApprovalMode = config.ApprovalModeAll
	choices.Secrets["AL_EXAMPLE"] = "after"
	var syncCalled atomic.Bool
	testutil.AssertCanceledLockWaitPreservesProject(t, root, func(ctx context.Context) error {
		return newRunner().applyChanges(ctx, root, configPath, envPath, choices, func(context.Context, string) (*alsync.Result, error) {
			syncCalled.Store(true)
			return &alsync.Result{}, nil
		}, io.Discard)
	})
	require.False(t, syncCalled.Load())
}
