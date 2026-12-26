package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/launchers"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/skillmigration"
	"github.com/conn-castle/agent-layer/internal/version"
)

// promptOverwriteFunc asks whether to overwrite a given path.
type promptOverwriteFunc func(path string) (bool, error)

// PromptDeleteUnknownAllFunc asks whether to delete all unknown paths.
type PromptDeleteUnknownAllFunc func(paths []string) (bool, error)

// PromptDeleteUnknownFunc asks whether to delete a specific unknown path.
type PromptDeleteUnknownFunc func(path string) (bool, error)

// PromptDeleteUnknownTmpAllFunc asks whether to delete every unknown path
// under .agent-layer/tmp/ as a single group, sparing the user a per-file
// prompt for that directory's contents.
type PromptDeleteUnknownTmpAllFunc func(paths []string) (bool, error)

// PromptSelectUnknownsToKeepFunc asks which unknown repo-relative paths should
// be persisted in the local upgrade keep list.
type PromptSelectUnknownsToKeepFunc func(paths []string) ([]string, error)

// ApplyPolicy controls category-scoped and non-interactive upgrade decisions.
// The zero value defers overwrite and deletion decisions to Prompter.
type ApplyPolicy struct {
	// NonInteractive accepts policy-enabled categories without prompting, uses
	// manifest defaults for required config migrations, skips interactive-only
	// keep-list and statusline source reviews, and converts unmodified shipped
	// copies automatically.
	NonInteractive bool
	// ApplyManagedUpdates selects managed template updates under .agent-layer/.
	ApplyManagedUpdates bool
	// ApplyMemoryUpdates selects section-aware memory updates under docs/agent-layer/.
	ApplyMemoryUpdates bool
	// ApplyDeletions selects unknown-path deletions outside .agent-layer/tmp/.
	ApplyDeletions bool
	// ApplyTmpDeletions selects destructive deletions under .agent-layer/tmp/.
	ApplyTmpDeletions bool
}

// ExplicitCategories reports whether any category-specific apply flag is set.
func (p ApplyPolicy) ExplicitCategories() bool {
	return p.ApplyManagedUpdates || p.ApplyMemoryUpdates || p.ApplyDeletions || p.ApplyTmpDeletions
}

// Options controls installer behavior.
type Options struct {
	Context      context.Context // nil preserves context-free callers.
	Overwrite    bool
	ApplyPolicy  ApplyPolicy
	Prompter     *PromptFuncs // nil is valid when Overwrite is false or ApplyPolicy.NonInteractive is true.
	OutWriter    io.Writer    // optional stdout writer for non-interactive announcements.
	WarnWriter   io.Writer
	PinVersion   string
	DiffMaxLines int
	System       System
	// Converter imports accepted unmodified shipped copies during upgrade.
	Converter PristineConverter
}

type installer struct {
	ctx                           context.Context
	root                          string
	overwrite                     bool
	policy                        ApplyPolicy
	overwriteAll                  bool
	overwriteAllDecided           bool
	overwriteMemoryAll            bool
	statuslineSourceSkipAnnounced bool
	prompter                      *PromptFuncs
	outWriter                     io.Writer
	warnWriter                    io.Writer
	diffs                         []string
	unknowns                      []string
	pinVersion                    string
	templateEntries               map[string][]templateEntry
	templateMatchCache            map[string]matchCacheEntry
	diffMaxLines                  int
	managedDiffPreviews           map[string]DiffPreview
	memoryDiffPreviews            map[string]DiffPreview
	pendingMigrationOps           []upgradeMigrationOperation
	migrationRollbackTargets      []string
	// Non-rename coverage filters managed reviews built after migrations run.
	migrationManifestCoverage map[string]struct{}
	migrationConfigMigrations []ConfigKeyMigration
	migrationReport           UpgradeMigrationReport
	migrationsPrepared        bool
	sys                       System
	converter                 PristineConverter
	// conversions are the accepted unmodified shipped copies to convert.
	conversions        []PristineConversion
	preparedConversion PreparedConversion
	// conversionRemovalDir receives local copies being deleted, see removePristineCopy.
	conversionRemovalDir string
	// conversionPreserved marks edited copies kept in conversionRemovalDir.
	conversionPreserved bool
}

type templateFile struct {
	path     string
	template string
	perm     fs.FileMode
}

type templateEntry struct {
	templatePath string
	destPath     string
	perm         fs.FileMode
}

type templateDir struct {
	templateRoot string
	destRoot     string
}

type matchCacheEntry struct {
	matches bool
	size    int64
	modTime int64
}

// Run initializes the repository with the required Agent Layer structure.
func Run(root string, opts Options) error {
	if opts.Context == nil {
		opts.Context = context.Background()
	}
	if err := opts.Context.Err(); err != nil {
		return err
	}
	if root != "" && opts.System != nil {
		if err := validateUpgradeStateDirs(root, opts.System); err != nil {
			return err
		}
	}

	if opts.Overwrite && root != "" && opts.System != nil {
		return skillmigration.WithCheckedRecovery(opts.Context, root, func() error { return checkUpgradeSourceBeforeRecovery(root, opts.System) }, func() error {
			if err := skillmigration.CheckVersionLocked(root, opts.PinVersion); err != nil {
				return err
			}
			if err := checkUnconfiguredInstructions(root, opts.System); err != nil {
				return err
			}
			return run(root, opts)
		})
	}
	return run(root, opts)
}

func run(root string, opts Options) error {
	if root == "" {
		return fmt.Errorf(messages.InstallRootRequired)
	}

	overwrite := opts.Overwrite
	if err := validateUpgradeOptions(opts.Prompter, overwrite, opts.ApplyPolicy); err != nil {
		return err
	}

	sys := opts.System
	if sys == nil {
		return fmt.Errorf(messages.InstallSystemRequired)
	}
	warnWriter := opts.WarnWriter
	if warnWriter == nil {
		warnWriter = os.Stderr
	}
	inst := &installer{
		root:         root,
		ctx:          opts.Context,
		overwrite:    overwrite,
		policy:       opts.ApplyPolicy,
		prompter:     opts.Prompter,
		outWriter:    opts.OutWriter,
		warnWriter:   warnWriter,
		diffMaxLines: normalizeDiffMaxLines(opts.DiffMaxLines),
		sys:          sys,
		converter:    opts.Converter,
	}
	if strings.TrimSpace(opts.PinVersion) != "" {
		normalized, err := version.Normalize(opts.PinVersion)
		if err != nil {
			return fmt.Errorf(messages.InstallInvalidPinVersionFmt, err)
		}
		inst.pinVersion = normalized
	}
	if overwrite {
		if err := config.ValidateInstructionRootsFS(os.DirFS(root), root); err != nil {
			return err
		}
		// Overwrite upgrades need unknowns scanned before snapshot capture so the
		// snapshot can restore unknown paths that handleUnknowns may delete.
		if err := inst.scanUnknowns(); err != nil {
			return err
		}
		if err := inst.prepareUpgradeMigrations(); err != nil {
			return err
		}
		// Conversion consent and its network preflight precede every write.
		defer inst.closePreparedConversion()
		if err := inst.preparePristineConversions(); err != nil {
			return err
		}
		if err := inst.ctx.Err(); err != nil {
			return err
		}
		if err := inst.ensureBaseDirs(); err != nil {
			return err
		}
		snapshot, err := inst.createUpgradeSnapshot()
		if err != nil {
			return err
		}
		if err := inst.runUpgradeTransaction(&snapshot); err != nil {
			return err
		}
	} else {
		if err := inst.ctx.Err(); err != nil {
			return err
		}
		if err := inst.ensureBaseDirs(); err != nil {
			return err
		}
		steps := []func() error{
			inst.writeVersionFile,
			inst.writeTemplateFiles,
			inst.seedExistingMemoryTemplates,
			inst.updateGitignore,
			inst.writeVSCodeLaunchers,
		}
		if err := runSteps(steps); err != nil {
			return err
		}
	}
	baselineSource := baselineStateSourceWrittenByInit
	if overwrite {
		baselineSource = baselineStateSourceWrittenByUpgrade
	}
	if err := inst.writeManagedBaselineIfConsistent(baselineSource); err != nil {
		return err
	}

	inst.warnDifferences()
	inst.warnUnknowns()
	return nil
}

type transactionStep struct {
	name            string
	run             func() error
	rollbackTargets func() []string
}

// upgradeTransactionSteps is the single source of step rollback targets:
// snapshot capture covers the union of these targets, so every path a failed
// step can roll back has a snapshot entry to restore.
func (inst *installer) upgradeTransactionSteps(catalogDirs []templateDir) []transactionStep {
	return []transactionStep{
		{name: "runMigrations", run: inst.runMigrations, rollbackTargets: inst.runMigrationsTargetPaths},
		// The pin advances only after unmodified shipped copies are converted.
		{name: "convertPristineCopies", run: inst.convertPristineCopies, rollbackTargets: inst.convertPristineCopiesTargetPaths},
		{name: "writeVersionFile", run: inst.writeVersionFile, rollbackTargets: inst.writeVersionFileTargetPaths},
		{name: "writeTemplateFiles", run: inst.writeTemplateFiles, rollbackTargets: inst.writeTemplateFilesTargetPaths},
		{name: "writeTemplateDirs", run: inst.writeTemplateDirs, rollbackTargets: func() []string { return inst.writeTemplateDirsTargetPaths(catalogDirs) }},
		// Statusline sources run after the managed/memory template steps so their
		// interactive diff prompt comes after the main overwrite prompt rather than
		// ahead of it; when nothing else changes it is naturally the only prompt.
		// Must stay after runMigrations (it reads the post-migration statusline
		// config) and before writeVSCodeLaunchers (so a later-step rollback still
		// covers a source this step wrote).
		{name: "writeStatuslineSources", run: inst.writeStatuslineSources, rollbackTargets: inst.writeStatuslineSourcesTargetPaths},
		{name: "updateGitignore", run: inst.updateGitignore, rollbackTargets: inst.updateGitignoreTargetPaths},
		{name: stepWriteVSCodeLaunchers, run: inst.writeVSCodeLaunchers, rollbackTargets: inst.writeVSCodeLaunchersTargetPaths},
		{name: "handleUnknowns", run: inst.handleUnknowns, rollbackTargets: inst.handleUnknownsTargetPaths},
	}
}

func (inst *installer) runUpgradeTransaction(snapshot *upgradeSnapshot) error {
	catalogDirs, err := inst.installedCatalogSkillTemplateDirs()
	if err != nil {
		return err
	}
	var completedTargets []string
	for _, step := range inst.upgradeTransactionSteps(catalogDirs) {
		currentStepTargets := step.rollbackTargets()
		stepErr := inst.ctx.Err()
		if stepErr == nil {
			stepErr = step.run()
		}
		if stepErr == nil {
			stepErr = inst.ctx.Err()
		}
		if err := stepErr; err != nil {
			snapshot.Status = upgradeSnapshotStatusRollbackFailed
			snapshot.FailureStep = step.name
			snapshot.FailureError = err.Error()

			rollbackErr := inst.rollbackUpgradeSnapshot(snapshot, slices.Concat(completedTargets, currentStepTargets))
			if rollbackErr != nil {
				snapshot.FailureError = fmt.Sprintf("upgrade failed: %v; rollback failed: %v", err, rollbackErr)
				if writeErr := inst.writeUpgradeSnapshot(*snapshot, false); writeErr != nil {
					return fmt.Errorf("upgrade step %s failed: %w; rollback failed: %v; failed to write snapshot state: %v", step.name, err, rollbackErr, writeErr)
				}
				_, _ = fmt.Fprintf(inst.warnOutput(), messages.InstallUpgradeSnapshotRollbackFailedFmt, step.name, snapshot.SnapshotID, rollbackErr)
				return fmt.Errorf("upgrade step %s failed: %w; rollback failed: %v", step.name, err, rollbackErr)
			}
			snapshot.Status = upgradeSnapshotStatusAutoRolledBack
			if writeErr := inst.writeUpgradeSnapshot(*snapshot, false); writeErr != nil {
				return fmt.Errorf("upgrade step %s failed: %w; rollback succeeded; failed to write snapshot state: %v", step.name, err, writeErr)
			}
			_, _ = fmt.Fprintf(inst.warnOutput(), messages.InstallUpgradeSnapshotRolledBackFmt, step.name, snapshot.SnapshotID)
			return fmt.Errorf("upgrade step %s failed (rolled back to pre-upgrade state): %w", step.name, err)
		}
		completedTargets = append(completedTargets, currentStepTargets...)
	}

	snapshot.Status = upgradeSnapshotStatusApplied
	snapshot.FailureStep = ""
	snapshot.FailureError = ""
	if err := inst.writeUpgradeSnapshot(*snapshot, false); err != nil {
		return fmt.Errorf("mark upgrade snapshot %s as applied: %w", snapshot.SnapshotID, err)
	}
	return nil
}

func runSteps(steps []func() error) error {
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

func validateUpgradeOptions(prompter *PromptFuncs, overwrite bool, policy ApplyPolicy) error {
	if !overwrite || policy.NonInteractive {
		return nil
	}
	return prompter.validateForPolicy(policy)
}

func (inst *installer) ensureBaseDirs() error {
	root := inst.root
	sys := inst.sys
	dirs := []string{
		filepath.Join(root, ".agent-layer", instructionsDirName),
		filepath.Join(root, ".agent-layer", "skills"),
		filepath.Join(root, projectpaths.Working),
		filepath.Join(root, projectpaths.Cache),
		filepath.Join(root, projectpaths.Worktrees),
	}
	for _, dir := range dirs {
		if err := sys.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf(messages.InstallCreateDirFailedFmt, dir, err)
		}
	}
	return nil
}

// writeVSCodeLaunchers writes the VS Code launchers only when agents.vscode is
// enabled, matching sync. Upgrade runs it after migrations, so it reads the
// post-migration config.
func (inst *installer) writeVSCodeLaunchers() error {
	cfg, err := config.LoadConfigLenient(filepath.Join(inst.root, ".agent-layer", configFileName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !config.IsAgentEnabled(cfg.Agents.VSCode.Enabled) {
		return nil
	}
	return launchers.WriteVSCodeLaunchers(inst.sys, inst.root)
}

func (inst *installer) writeTemplateFiles() error {
	for _, file := range inst.userOwnedSeedFiles() {
		missing, err := inst.seedFileMissing(file.path)
		if err != nil {
			return err
		}
		if !missing {
			continue
		}
		if err := inst.writeTemplateFile(file.path, file.template, file.perm, nil, nil); err != nil {
			return err
		}
	}

	// Agent-owned internal files: always overwrite to enforce safety invariants.
	alwaysOverwrite := func(string) (bool, error) { return true, nil }
	for _, file := range inst.agentOnlyFiles() {
		if err := inst.writeTemplateFile(file.path, file.template, file.perm, alwaysOverwrite, nil); err != nil {
			return err
		}
	}

	// Upgrade-managed files: overwrite behavior is controlled by init/upgrade flags.
	for _, file := range inst.managedTemplateFiles() {
		if err := inst.writeTemplateFile(file.path, file.template, file.perm, inst.shouldOverwrite, inst.recordDiff); err != nil {
			return err
		}
	}
	return nil
}

// writeVersionFile writes .agent-layer/al.version when pinning is enabled.
// During upgrades (overwrite mode) the pin is always written without prompting —
// updating the version pin is the point of running an upgrade. During init the
// pin is only written when missing or corrupt.
func (inst *installer) writeVersionFile() error {
	if inst.pinVersion == "" {
		return nil
	}
	sys := inst.sys
	path := filepath.Join(inst.root, ".agent-layer", "al.version")
	existingBytes, err := sys.ReadFile(path)
	if err == nil {
		normalized, ok, parseErr := version.ParsePin(existingBytes)
		switch {
		case !ok || parseErr != nil:
			// Empty or corrupt pin file: auto-repair by falling through to write.
			existing := strings.TrimSpace(string(existingBytes))
			_, _ = fmt.Fprintf(inst.warnOutput(), messages.InstallAutoRepairPinWarningFmt, path, existing, inst.pinVersion)
		case normalized == inst.pinVersion:
			return nil
		default:
			// During upgrade the pin write is unconditional — it's the whole
			// point. During init, prompt before overwriting a valid pin.
			if !inst.overwrite {
				overwrite, promptErr := inst.shouldOverwrite(path)
				if promptErr != nil {
					return promptErr
				}
				if !overwrite {
					return nil
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf(messages.InstallFailedReadFmt, path, err)
	}

	if err := sys.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf(messages.InstallFailedCreateDirForFmt, path, err)
	}
	content := []byte(inst.pinVersion + "\n")
	if err := sys.WriteFileAtomic(path, content, 0o644); err != nil {
		return fmt.Errorf(messages.InstallFailedWriteFmt, path, err)
	}
	return nil
}

func (inst *installer) writeTemplateDirs() error {
	dirs, err := inst.activeAllTemplateDirs()
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		if err := inst.writeTemplateDirCached(dir); err != nil {
			return err
		}
	}
	return nil
}

func (inst *installer) recordDiff(path string) {
	inst.diffs = append(inst.diffs, path)
}

func (inst *installer) warnOutput() io.Writer {
	if inst.warnWriter != nil {
		return inst.warnWriter
	}
	return os.Stderr
}

func (inst *installer) warnDifferences() {
	if inst.overwrite || len(inst.diffs) == 0 {
		return
	}

	sort.Strings(inst.diffs)
	out := inst.warnOutput()
	// NOTE: Errors from warning-output writes are intentionally discarded. These
	// are non-critical warning messages; failing to display a warning should not
	// abort the operation or propagate an error to the caller.
	_, _ = fmt.Fprintln(out, messages.InstallDiffHeader)
	for _, path := range inst.diffs {
		rel, err := filepath.Rel(inst.root, path)
		if err != nil {
			rel = path
		}
		_, _ = fmt.Fprintf(out, messages.InstallDiffLineFmt, rel)
	}
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintln(out, messages.InstallDiffFooter)
	_, _ = fmt.Fprintln(out)
}

func (inst *installer) warnUnknowns() {
	if inst.overwrite || len(inst.unknowns) == 0 {
		return
	}

	out := inst.warnOutput()
	_, _ = fmt.Fprintln(out, messages.InstallUnknownHeader)
	for _, path := range inst.unknowns {
		rel := inst.relativePath(path)
		_, _ = fmt.Fprintf(out, messages.InstallDiffLineFmt, rel)
	}
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintln(out, messages.InstallUnknownFooter)
	_, _ = fmt.Fprintln(out)
}
