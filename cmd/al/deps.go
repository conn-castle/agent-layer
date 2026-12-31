package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/conn-castle/agent-layer/internal/chime"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/organizescratch"
	"github.com/conn-castle/agent-layer/internal/probe"
	probeantigravity "github.com/conn-castle/agent-layer/internal/probe/antigravity"
	probegrok "github.com/conn-castle/agent-layer/internal/probe/grok"
	"github.com/conn-castle/agent-layer/internal/quota"
	"github.com/conn-castle/agent-layer/internal/root"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/terminal"
	"github.com/conn-castle/agent-layer/internal/update"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
	"github.com/conn-castle/agent-layer/internal/wizard"
)

// cliDeps holds the build metadata and external operations the CLI uses.
// It is passed by value: set overrides before constructing a command.
type cliDeps struct {
	version, commit, buildDate string

	// Startup.
	maybeExec func(context.Context, versiondispatch.System, []string, string, string) error
	// maybeExecMCPServer dispatches `al dispatch mcp-server`, which also moves a
	// selected dev or pinned server to an immutable image so replacement does
	// not make it stale.
	maybeExecMCPServer func(context.Context, versiondispatch.System, []string, string, string) error
	execute            func(context.Context, cliDeps, []string, io.Writer, io.Writer) error
	// spawnDetachedRefresh detaches the refresh helper in the fork intermediate.
	spawnDetachedRefresh func()

	// Process and project environment.
	getwd            func() (string, error)
	isTerminal       func() bool
	lookPath         func(string) (string, error)
	findProjectRoots func(string) (root.ProjectRoots, bool, error)
	checkForUpdate   func(context.Context, string) (update.CheckResult, error)

	// init, wizard, and upgrade.
	statAgentLayerPath             func(string) (os.FileInfo, error)
	validatePinnedRelease          func(ctx context.Context, pinVersion string) error
	installRun                     func(string, install.Options) error
	installRollbackUpgradeSnapshot func(string, string, install.RollbackUpgradeSnapshotOptions) error
	installRepairGitignoreBlock    func(string, install.RepairGitignoreBlockOptions) error
	syncRun                        func(context.Context, string) (*alsync.Result, error)
	prefetchVersion                func(context.Context, string, io.Writer) error
	newUpgradeKeepListUI           func(context.Context) upgradeKeepListUI
	runWizard                      func(ctx context.Context, root, pinVersion string) error
	runWizardAfterInit             func(ctx context.Context, root, pinVersion string) error
	runWizardProfile               func(ctx context.Context, root, pinVersion, profilePath string, apply bool, out io.Writer) error
	runWizardAnswers               func(ctx context.Context, root, pinVersion, answersPath string, out io.Writer) error
	cleanupWizardBackups           func(string) ([]string, error)

	// Remaining commands.
	updater              update.SelfUpdater
	doctor               doctorChecks
	quotaQuery           func(context.Context, quota.Request) quota.Response
	chimeSoundRunner     chime.SoundRunner
	mcpExec              func(string, []string, []string) error
	completionExec       func(string, ...string) *exec.Cmd
	benchmarkExec        func(string, []string, []string) error
	benchmarkReadVersion func(context.Context, string) (string, error)
	runAntigravityProbe  func(context.Context, string, probe.Auth) (*probeantigravity.Result, error)
	runGrokProbe         func(context.Context, string, string, probe.Auth) (*probegrok.Result, error)
	runOrganizeScratch   func(context.Context, organizescratch.Options, io.Writer, io.Writer) error
}

// defaultCLIDeps returns the production dependencies.
func defaultCLIDeps() cliDeps {
	return cliDeps{
		version:   Version,
		commit:    Commit,
		buildDate: BuildDate,

		maybeExec:            versiondispatch.MaybeExec,
		maybeExecMCPServer:   versiondispatch.MaybeExecMCPServer,
		execute:              execute,
		spawnDetachedRefresh: update.SpawnDetachedRefresh,

		getwd:            os.Getwd,
		isTerminal:       terminal.IsInteractive,
		lookPath:         exec.LookPath,
		findProjectRoots: root.FindProjectRoots,
		checkForUpdate:   update.Check,

		statAgentLayerPath: os.Stat,
		validatePinnedRelease: func(ctx context.Context, pinVersion string) error {
			return validatePinnedReleaseVersion(ctx, &http.Client{Timeout: 10 * time.Second}, update.ReleasesBaseURL, pinVersion)
		},
		installRun:                     install.Run,
		installRollbackUpgradeSnapshot: install.RollbackUpgradeSnapshot,
		installRepairGitignoreBlock:    install.RepairGitignoreBlock,
		syncRun:                        alsync.RunContext,
		prefetchVersion:                versiondispatch.PrefetchVersion,
		newUpgradeKeepListUI:           func(ctx context.Context) upgradeKeepListUI { return wizard.NewHuhUIWithContext(ctx) },
		runWizard: func(ctx context.Context, root, pinVersion string) error {
			return wizard.RunWithWriter(ctx, root, wizard.NewHuhUIWithContext(ctx), alsync.RunContext, pinVersion, os.Stdout)
		},
		runWizardAfterInit: func(ctx context.Context, root, pinVersion string) error {
			return wizard.RunAfterFreshInitWithWriter(ctx, root, wizard.NewHuhUIWithContext(ctx), alsync.RunContext, pinVersion, os.Stdout)
		},
		runWizardProfile: func(ctx context.Context, root, pinVersion, profilePath string, apply bool, out io.Writer) error {
			return wizard.RunProfile(ctx, root, alsync.RunContext, pinVersion, profilePath, apply, out)
		},
		runWizardAnswers: func(ctx context.Context, root, pinVersion, answersPath string, out io.Writer) error {
			ui, err := wizard.NewScriptedUIFromFile(answersPath)
			if err != nil {
				return err
			}
			return wizard.RunWithWriter(ctx, root, ui, alsync.RunContext, pinVersion, out)
		},
		cleanupWizardBackups: wizard.CleanupBackups,

		doctor:               defaultDoctorChecks(),
		quotaQuery:           quota.Query,
		chimeSoundRunner:     chime.SystemSoundRunner{},
		mcpExec:              syscall.Exec,
		completionExec:       exec.Command,
		benchmarkExec:        clients.ExecHandoff,
		benchmarkReadVersion: readBenchmarkVersion,
		runAntigravityProbe:  probeantigravity.ProbeWithOptions,
		runGrokProbe:         probegrok.ProbeWithOptions,
		runOrganizeScratch:   organizescratch.Run,
	}
}
