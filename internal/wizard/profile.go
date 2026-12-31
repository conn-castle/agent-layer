package wizard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aymanbagabas/go-udiff"
	"github.com/fatih/color"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/skillmigration"
	"github.com/conn-castle/agent-layer/internal/sync"
)

// RunProfile applies a non-interactive wizard profile from a TOML config file.
// root is the repo root; runSync executes sync after writes; pinVersion is used when install is required.
// profilePath points to a TOML file; apply controls whether writes are performed or preview-only output is shown.
// The profile is validated before any write, and a missing install is performed only when apply is true.
func RunProfile(ctx context.Context, root string, runSync SyncFunc, pinVersion string, profilePath string, apply bool, out io.Writer) error {
	return newRunner().runProfile(ctx, root, runSync, pinVersion, profilePath, apply, out)
}

func (r *runner) runProfile(ctx context.Context, root string, runSync SyncFunc, pinVersion string, profilePath string, apply bool, out io.Writer) error {
	if err := install.CheckWizardSource(root, r.sys); err != nil {
		return err
	}
	if out == nil {
		out = os.Stdout
	}
	if strings.TrimSpace(profilePath) == "" {
		return fmt.Errorf(messages.WizardProfilePathRequired)
	}

	profileBytes, err := fsutil.ReadRegularFile(profilePath)
	if err != nil {
		return fmt.Errorf(messages.WizardProfileReadFailedFmt, profilePath, err)
	}
	if _, err := config.ParseConfig(profileBytes, profilePath); err != nil {
		return fmt.Errorf(messages.WizardProfileInvalidFmt, err)
	}

	configPath := filepath.Join(root, ".agent-layer", "config.toml")
	installed := true
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		if apply {
			if err := install.Run(root, install.Options{Context: ctx, Overwrite: false, PinVersion: pinVersion, System: r.sys}); err != nil {
				return fmt.Errorf(messages.WizardInstallFailedFmt, err)
			}
		} else {
			// Preview against an empty config so preview mode writes nothing.
			installed = false
			_, _ = fmt.Fprintln(out, messages.WizardProfileInstallPreviewNote)
		}
	} else if err != nil {
		return err
	}

	write := func() error {
		return r.writeProfileConfig(ctx, root, configPath, profilePath, profileBytes, installed, apply, out)
	}
	if apply {
		err = skillmigration.WithCheckedRecovery(ctx, root, func() error { return install.CheckWizardSource(root, r.sys) }, write)
	} else {
		err = write()
	}
	if err != nil || !apply {
		return err
	}

	_, _ = fmt.Fprintln(out, messages.WizardRunningSync)
	result, err := runSync(ctx, root)
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf(messages.WizardSyncCanceledAfterWritesFmt, err)
	}
	if err != nil {
		return err
	}
	if len(result.Warnings) > 0 {
		_, _ = fmt.Fprintln(out)
		warnColor := color.New(color.FgYellow)
		for _, warningItem := range result.Warnings {
			_, _ = warnColor.Fprintf(out, messages.WizardWarningFmt, warningItem.Message)
		}
		_, _ = fmt.Fprintln(out)
	}

	_, _ = fmt.Fprintln(out, messages.WizardCompleted)
	return nil
}

// writeProfileConfig reads the current config and preserves full profile replacement.
// Apply callers hold the project lock; previews remain read-only and do not wait for it.
func (r *runner) writeProfileConfig(ctx context.Context, root, configPath, profilePath string, profileBytes []byte, installed, apply bool, out io.Writer) error {
	var err error
	var currentConfig []byte
	if installed {
		currentConfig, err = fsutil.ReadRegularFile(configPath)
		if err != nil {
			return err
		}
		if _, err := config.ParseConfigLenient(currentConfig, configPath); err != nil {
			_, _ = fmt.Fprintf(out, messages.WizardProfileExistingConfigInvalidWarnFmt+"\n", err)
		}
	}

	orderedProfile, err := config.MigrateInstructionOrderFS(os.DirFS(root), root, string(profileBytes))
	if err != nil {
		return err
	}
	profileBytes = []byte(orderedProfile)
	preview := strings.TrimSpace(udiff.Unified(
		".agent-layer/config.toml (current)",
		filepath.ToSlash(profilePath)+" (profile)",
		string(currentConfig),
		string(profileBytes),
	))
	if preview == "" {
		_, _ = fmt.Fprintln(out, messages.WizardProfileNoConfigChanges)
		if !apply {
			return nil
		}
	} else {
		_, _ = fmt.Fprintf(out, "%s\n\n%s\n", messages.WizardProfilePreviewHeader, preview)
		if !apply {
			_, _ = fmt.Fprintln(out, messages.WizardProfilePreviewOnly)
			return nil
		}
	}

	proposed, err := config.ParseConfig(profileBytes, profilePath)
	if err != nil {
		return fmt.Errorf(messages.WizardProfileInvalidFmt, err)
	}
	err = sync.ValidateConfigLocked(ctx, root, proposed)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		return fmt.Errorf("wizard profile is inconsistent with project sources; config was not written: %w", err)
	}

	// An unchanged config keeps its previous recovery backup.
	if bytes.Equal(currentConfig, profileBytes) {
		return nil
	}
	configPerm, err := filePermOr(configPath, 0o644)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	restoreBackup, err := r.backupDocument(root, configBackupName, configPath, currentConfig, configPerm)
	if err != nil {
		return fmt.Errorf(messages.WizardBackupConfigFailedFmt, err)
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, restoreBackup())
	}
	if err := r.sys.WriteFileAtomic(configPath, profileBytes, configPerm); err != nil {
		return errors.Join(fmt.Errorf(messages.WizardWriteConfigFailedFmt, err), restoreBackup())
	}

	return nil
}

// CleanupBackups removes wizard backup files and returns removed paths relative to repo root.
func CleanupBackups(root string) ([]string, error) {
	candidates := []string{
		filepath.Join(root, ".agent-layer", configBackupName),
		filepath.Join(root, ".agent-layer", envBackupName),
	}

	if err := validateBackupStorage(root); err != nil {
		return nil, err
	}
	backupDir := filepath.Dir(backupPath(root, configBackupName))
	entries, err := os.ReadDir(backupDir)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read wizard backup directory %s: %w", backupDir, err)
	}
	for _, entry := range entries {
		if isBackupName(entry.Name()) {
			candidates = append(candidates, backupPath(root, entry.Name()))
		}
	}

	removed := make([]string, 0, len(candidates))

	for _, path := range candidates {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect wizard backup %s: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("wizard backup %s must be a regular file", path)
		}
		if err := os.Remove(path); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			removed = append(removed, path)
			continue
		}
		removed = append(removed, filepath.ToSlash(rel))
	}

	sort.Strings(removed)
	return removed, nil
}
