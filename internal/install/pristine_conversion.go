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
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
)

// PristineConverter imports unmodified shipped copies during al upgrade. The
// installer holds the project lock, has recovered interrupted imports, and owns
// the upgrade snapshot; implementations must not take the lock again.
type PristineConverter interface {
	// Prepare fetches and validates every import the non-DeleteOnly items need
	// without writing to the project. It plans them as the commit will see the
	// project: with the DeleteOnly items' local copies already removed.
	Prepare(ctx context.Context, root string, items []PristineConversion) (PreparedConversion, error)
}

// PreparedConversion commits a preflighted conversion.
type PreparedConversion interface {
	// Import commits journaled imports (each also removing replaced
	// [[instructions.local]] blocks) and calls removeLocal for every item only
	// after that item's import commits.
	Import(ctx context.Context, items []PristineConversion, removeLocal func(PristineConversion) error) error
	// Close releases the preflight workspace.
	Close()
}

// PromptConvertPristineCopiesFunc asks whether to convert unmodified shipped
// copies to Git imports. Declining keeps them as user-managed local content.
type PromptConvertPristineCopiesFunc func(items []PristineConversion) (bool, error)

func (opts Options) confirmPristineCopies(imports []PristineConversion) (bool, error) {
	if opts.ApplyPolicy.NonInteractive && opts.OutWriter != nil {
		if err := WritePristineConversionAnnouncement(opts.OutWriter, imports); err != nil {
			return false, err
		}
	}
	return opts.Prompter.convertPristineCopies(imports)
}

// pristineConversionStep owns one upgrade's accepted copies and preflight
// workspace. Its zero value contributes no work or rollback targets.
type pristineConversionStep struct {
	root       string
	sys        System
	leftovers  []PristineConversion
	imports    []PristineConversion
	prepared   PreparedConversion
	removalDir string
	preserved  bool // An edited copy must survive cleanup and rollback.
}

// prepare runs under the project lock after recovery and before the snapshot
// or any project write. A fetch failure leaves the project untouched.
func (c *pristineConversionStep) prepare(ctx context.Context, converter PristineConverter, prompt PromptConvertPristineCopiesFunc, warn io.Writer) error {
	items, err := PlanPristineConversions(c.root, c.sys)
	if err != nil {
		return err
	}
	// Only new imports are a choice. A leftover copy of an intact import is
	// always removed: sync cannot load it beside its import.
	for _, item := range items {
		if item.DeleteOnly {
			c.leftovers = append(c.leftovers, item)
		} else {
			c.imports = append(c.imports, item)
		}
	}
	if len(c.imports) > 0 {
		accepted, err := prompt(c.imports)
		if err != nil {
			return err
		}
		if !accepted {
			_, _ = fmt.Fprintln(warn, messages.UpgradeConvertPristineDeclined)
			c.imports = nil
		}
	}
	if len(c.imports) > 0 {
		if converter == nil {
			return errors.New("converting unmodified shipped copies requires an import converter")
		}
		c.prepared, err = converter.Prepare(ctx, c.root, slices.Concat(c.leftovers, c.imports))
		if err != nil {
			return fmt.Errorf(messages.UpgradeConvertPristineFetchFmt, len(c.imports), err)
		}
	}
	// Announce leftover removals only once the preflight can no longer fail.
	for _, item := range c.leftovers {
		_, _ = fmt.Fprintf(warn, messages.UpgradeConvertPristineLeftoverFmt, item.Path, item.Selector)
	}
	return nil
}

func (c *pristineConversionStep) close() {
	if c.prepared != nil {
		c.prepared.Close()
		c.prepared = nil
	}
}

func (c *pristineConversionStep) transactionStep(ctx context.Context, seedConfig func() error) transactionStep {
	return transactionStep{
		name:            "convertPristineCopies",
		run:             func() error { return c.run(ctx, seedConfig) },
		rollbackTargets: c.rollbackTargets,
	}
}

// run executes inside the upgrade transaction after migrations
// and before the pin advances. Each import commits before its local copy is
// removed, so an interruption leaves the content local, imported, or both; the
// next al upgrade completes a leftover local copy as delete-only.
func (c *pristineConversionStep) run(ctx context.Context, seedConfig func() error) (err error) {
	if len(c.leftovers) == 0 && len(c.imports) == 0 {
		return nil
	}
	defer func() {
		if err != nil {
			err = c.preserveEdits(err)
		}
		// Keep the removal directory only when it holds a preserved edited copy.
		if c.removalDir != "" && !c.preserved {
			_ = c.sys.RemoveAll(c.removalDir)
		}
	}()
	current, err := PlanPristineConversions(c.root, c.sys)
	if err != nil {
		// A copy replaced after the snapshot (for example by a link) fails
		// planning; it must still be moved out of the rollback's reach.
		return err
	}
	verified := map[string]PristineConversion{}
	for _, item := range current {
		verified[item.Path] = item
	}
	for _, item := range slices.Concat(c.leftovers, c.imports) {
		if verified[item.Path] != item {
			return fmt.Errorf(messages.UpgradeConvertPristineChangedFmt, item.Path)
		}
	}
	for _, item := range c.leftovers {
		if err := c.removePristineCopy(item); err != nil {
			return err
		}
	}
	if len(c.imports) == 0 {
		return nil
	}
	// Imports edit configuration before writeTemplateFiles would seed it.
	if err := seedConfig(); err != nil {
		return err
	}
	return c.prepared.Import(ctx, c.imports, c.removePristineCopy)
}

// preserveEdits moves local copies edited since the snapshot out of rollback's
// reach. Delete-only copies are outside rollback, so edits stay in place.
func (c *pristineConversionStep) preserveEdits(cause error) error {
	var preserved []error
	for _, item := range c.imports {
		path := c.localCopyPath(item)
		if _, err := c.sys.Lstat(path); err != nil || c.verifyPristineCopy(item, path) == nil {
			continue
		}
		preserved = append(preserved, c.preserveEditedCopy(item))
	}
	if len(preserved) == 0 {
		return cause
	}
	return errors.Join(append([]error{cause}, preserved...)...)
}

func (c *pristineConversionStep) localCopyPath(item PristineConversion) string {
	return filepath.Join(c.root, filepath.FromSlash(item.Path))
}

// removePristineCopy deletes one converted local copy. It first renames the
// copy into the working directory, so an interruption never leaves a partial tree
// at the original path, then re-verifies the moved copy against the shipped
// content. A copy edited during the upgrade is kept there, outside the
// rollback's reach, and the step fails. Without an atomic rename the step
// fails rather than deleting in place.
func (c *pristineConversionStep) removePristineCopy(item PristineConversion) error {
	// Re-check the import right before deleting the only other copy.
	cfg, err := loadTransitionConfig(c.root, c.sys)
	if err != nil {
		return err
	}
	if err := intactImport(c.root, cfg, item); err != nil {
		return fmt.Errorf(messages.UpgradeConvertPristineNotActiveFmt, item.Path, err)
	}

	src := c.localCopyPath(item)
	dest, err := c.removalPath(item)
	if err == nil {
		err = c.sys.Rename(src, dest)
	}
	if err != nil {
		return fmt.Errorf(messages.UpgradeConvertPristineMoveFmt, item.Path, err)
	}
	if c.verifyPristineCopy(item, dest) != nil {
		c.preserved = true
		return fmt.Errorf(messages.UpgradeConvertPristineEditedFmt, item.Path, c.displayPath(dest))
	}
	return c.sys.RemoveAll(dest)
}

// preserveEditedCopy moves (or, across filesystems, copies) a local copy edited
// during the upgrade into the working directory, which rollback never touches, and
// returns the error that fails the step. The full rollback still runs, so when
// neither works it restores the shipped copy and the edit is lost; the error
// names the path.
func (c *pristineConversionStep) preserveEditedCopy(item PristineConversion) error {
	src := c.localCopyPath(item)
	dest, err := c.removalPath(item)
	if err == nil {
		if err = c.sys.Rename(src, dest); err != nil {
			err = copyLocalTree(c.sys, src, dest)
		}
	}
	if err != nil {
		return fmt.Errorf(messages.UpgradeConvertPristineEditedUnpreservedFmt, item.Path, err)
	}
	c.preserved = true
	return fmt.Errorf(messages.UpgradeConvertPristineEditedFmt, item.Path, c.displayPath(dest))
}

// removalPath returns item's location in this run's removal
// directory under the working directory, on the project's filesystem.
func (c *pristineConversionStep) removalPath(item PristineConversion) (string, error) {
	if c.removalDir == "" {
		c.removalDir = filepath.Join(c.root, projectpaths.Working, "upgrade-conversion-"+newUpgradeSnapshotID(time.Now()))
	}
	dest := filepath.Join(c.removalDir, filepath.FromSlash(item.Path))
	if err := c.sys.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return "", err
	}
	return dest, nil
}

// verifyPristineCopy re-checks that path still holds item's shipped content.
func (c *pristineConversionStep) verifyPristineCopy(item PristineConversion, path string) error {
	manifests, err := loadAllTemplateManifests()
	if err != nil {
		return err
	}
	pristine := false
	if item.Kind == PristineConversionSkill {
		pristine, err = pristineSkillDir(path, item.Path, c.sys, manifests)
	} else {
		var info os.FileInfo
		if info, err = c.sys.Lstat(path); err == nil && info.Mode().IsRegular() {
			var data []byte
			if data, err = c.sys.ReadFile(path); err == nil {
				pristine = pristineFile(manifests, item.Path, data)
			}
		}
	}
	if err != nil {
		return err
	}
	if !pristine {
		return errors.New("local copy no longer matches the shipped content")
	}
	return nil
}

func (c *pristineConversionStep) displayPath(path string) string {
	return normalizeRelPath(relativePath(c.root, path))
}

// copyLocalTree copies a file or directory tree, preserving symlinks.
func copyLocalTree(sys System, src, dest string) error {
	return sys.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		info, err := sys.Lstat(path)
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			return sys.MkdirAll(target, 0o700)
		case info.Mode()&os.ModeSymlink != 0:
			link, err := sys.Readlink(path)
			if err != nil {
				return err
			}
			return sys.Symlink(link, target)
		default:
			data, err := sys.ReadFile(path)
			if err != nil {
				return err
			}
			return sys.WriteFileAtomic(target, data, info.Mode().Perm())
		}
	})
}

// rollbackTargets covers every path a conversion writes:
// configuration, local copies, lock files, and both imported tiers whole. An
// import can materialize other exact selectors already configured in the same
// catalog block, and its journal stages under the tier, so rollback restores
// each tier exactly rather than only the converted names.
func (c *pristineConversionStep) rollbackTargets() []string {
	if len(c.leftovers) == 0 && len(c.imports) == 0 {
		return nil
	}
	paths := config.DefaultPaths(c.root)
	targets := []string{paths.ConfigPath}
	if len(c.imports) > 0 {
		targets = append(targets, paths.SkillsLockPath, paths.InstructionsLockPath, paths.ImportedSkillsDir, paths.ImportedInstructionsDir)
	}
	for _, item := range c.imports {
		targets = append(targets, c.localCopyPath(item))
	}
	return uniqueNormalizedPaths(targets)
}

// isDeleteOnly reports whether path is the local copy of a
// delete-only conversion. Such a copy is an unmodified leftover of an import
// that already committed, so the upgrade neither snapshots it nor lets any
// rollback recreate it beside that import.
func (c *pristineConversionStep) isDeleteOnly(path string) bool {
	for _, item := range c.leftovers {
		if c.localCopyPath(item) == filepath.Clean(path) {
			return true
		}
	}
	return false
}

// WritePristineConversionAnnouncement lists proposed imports before consent or automatic conversion.
func WritePristineConversionAnnouncement(out io.Writer, items []PristineConversion) error {
	var b strings.Builder
	fmt.Fprintf(&b, messages.UpgradeConvertPristineHeaderFmt, len(items))
	for _, item := range items {
		format := messages.UpgradeConvertPristineItemFmt
		if item.DeleteOnly {
			format = messages.UpgradeConvertPristineDeleteFmt
		}
		fmt.Fprintf(&b, format, item.Path, item.Selector)
	}
	_, err := io.WriteString(out, b.String())
	return err
}

// conversionRestore reports which imports a snapshot fully reverses.
type conversionRestore struct {
	// tiers maps each imported tier the snapshot captured whole (present or
	// absent) to the import names it held at snapshot time.
	tiers map[string]map[string]bool
}

// covers reports whether rollback removes the import name with its ownership:
// its tier is restored whole and did not hold the name at snapshot time.
func (r conversionRestore) covers(name string) bool {
	paths := config.DefaultPaths("")
	tier := filepath.ToSlash(paths.ImportedSkillsDir)
	if skilljournal.LegacyInstruction(name) != "" {
		tier = filepath.ToSlash(paths.ImportedInstructionsDir)
	}
	held, captured := r.tiers[tier]
	return captured && !held[name]
}

// conversionRestoredImports reports the imports a snapshot fully reverses: it
// restores configuration (or its absence, when the conversion seeded it) and
// both lock files to their pre-conversion state and
// captures the import's whole tier, so rollback removes every import committed
// after it. Only these imports may have their local slots recreated by a
// manual rollback.
func conversionRestoredImports(snapshot upgradeSnapshot) conversionRestore {
	paths := config.DefaultPaths("")
	rel := filepath.ToSlash
	entries := map[string]upgradeSnapshotEntry{}
	for _, entry := range snapshot.Entries {
		entries[normalizeRelPath(filepath.Clean(filepath.FromSlash(entry.Path)))] = entry
	}
	restore := conversionRestore{tiers: map[string]map[string]bool{}}
	// An absent configuration was seeded by the conversion; rollback removes it.
	if kind := entries[rel(paths.ConfigPath)].Kind; kind != upgradeSnapshotEntryKindFile && kind != upgradeSnapshotEntryKindAbsent {
		return restore
	}
	for _, lock := range []string{paths.SkillsLockPath, paths.InstructionsLockPath} {
		if _, ok := entries[rel(lock)]; !ok {
			return restore
		}
	}
	for _, tier := range []string{rel(paths.ImportedSkillsDir), rel(paths.ImportedInstructionsDir)} {
		entry, ok := entries[tier]
		if !ok || (entry.Kind != upgradeSnapshotEntryKindDir && entry.Kind != upgradeSnapshotEntryKindAbsent) {
			continue
		}
		held := map[string]bool{}
		for path := range entries {
			if name, ok := strings.CutPrefix(path, tier+"/"); ok {
				held[strings.SplitN(name, "/", 2)[0]] = true
			}
		}
		restore.tiers[tier] = held
	}
	return restore
}
