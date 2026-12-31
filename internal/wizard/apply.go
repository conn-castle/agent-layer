package wizard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/fatih/color"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/envfile"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/skillmigration"
	"github.com/conn-castle/agent-layer/internal/sync"
)

// SyncFunc synchronizes the project after wizard or profile changes.
type SyncFunc func(ctx context.Context, root string) (*sync.Result, error)

// applyChanges writes config/env, catalog skill, and statusline source updates
// under one recovered project lock, then releases the lock before running sync.
// root/configPath/envPath identify files; c holds wizard selections; runSync is the sync function to call; returns an error on failure.
func (r *runner) applyChanges(ctx context.Context, root, configPath, envPath string, c *Choices, runSync SyncFunc, out io.Writer) error {
	if out == nil {
		out = os.Stdout
	}

	if err := skillmigration.WithCheckedRecovery(ctx, root, func() error { return install.CheckWizardSource(root, r.sys) }, func() error {
		if err := r.writeConfigEnv(root, configPath, envPath, c); err != nil {
			return err
		}

		// Embedded skills.
		// Run before sync so sync sees the final on-disk layout.
		skillsChangeSet, err := r.computeSkillsChangeSet(root, c)
		if err != nil {
			return fmt.Errorf(messages.WizardApplySkillsFailedFmt+"; config/env writes were applied; statusline source updates and sync were not run", err)
		}
		if err := r.applySkillsChanges(root, skillsChangeSet); err != nil {
			return fmt.Errorf(messages.WizardApplySkillsFailedFmt+"; config/env writes were applied; statusline source updates and sync were not run", err)
		}
		cfg, err := r.loadConfigLenient(configPath)
		if err != nil {
			return err
		}
		statuslineSourceChangeSet, err := r.computeStatuslineSourceChangeSet(root, cfg)
		if err != nil {
			return err
		}
		return r.applyStatuslineSourceChanges(root, statuslineSourceChangeSet)
	}); err != nil {
		return err
	}

	return syncAfterWrites(ctx, root, runSync, out)
}

// syncAfterWrites runs sync once wizard or profile writes are applied and
// prints its warnings.
func syncAfterWrites(ctx context.Context, root string, runSync SyncFunc, out io.Writer) error {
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
		for _, w := range result.Warnings {
			_, _ = warnColor.Fprintf(out, messages.WizardWarningFmt, w.Message)
		}
		_, _ = fmt.Fprintln(out)
	}
	return nil
}

func (r *runner) writeConfigEnv(root, configPath, envPath string, c *Choices) error {
	// Config
	rawConfig, err := os.ReadFile(configPath) // #nosec G304 -- configPath is the caller-resolved .agent-layer/config.toml path used by wizard apply.
	if err != nil {
		return err
	}
	configPerm, err := filePermOr(configPath, 0644)
	if err != nil {
		return err
	}
	// Prepare and validate the complete config before creating backups or writing.
	newConfig, err := PatchConfig(string(rawConfig), c)
	if err != nil {
		return fmt.Errorf(messages.WizardPatchConfigFailedFmt, err)
	}
	newConfig, err = config.MigrateInstructionOrderFS(os.DirFS(root), root, newConfig)
	if err != nil {
		return fmt.Errorf(messages.WizardPatchConfigFailedFmt, err)
	}
	// Env
	rawEnv, err := os.ReadFile(envPath) // #nosec G304 -- envPath is the caller-resolved .agent-layer/.env path used by wizard apply.
	envExists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	envPerm, err := filePermOr(envPath, 0600)
	if err != nil {
		return err
	}
	newEnv := envfile.Patch(string(rawEnv), c.Secrets)

	// Back up and write only documents whose bytes change, so an unchanged
	// document keeps its previous recovery backup. A missing .env is created.
	// An aborted apply restores the previous backups of unchanged documents.
	configChanged := newConfig != string(rawConfig)
	envChanged := !envExists || newEnv != string(rawEnv)
	var restores []func() error
	abort := func(err error) error {
		for _, restore := range restores {
			err = errors.Join(err, restore())
		}
		return err
	}
	if configChanged {
		if err := refuseLinkedConfig(configPath); err != nil {
			return err
		}
		restore, err := r.backupDocument(root, configBackupName, configPath, rawConfig, configPerm)
		if err != nil {
			return fmt.Errorf(messages.WizardBackupConfigFailedFmt, err)
		}
		restores = append(restores, restore)
	}
	if envExists && envChanged {
		restore, err := r.backupDocument(root, envBackupName, envPath, rawEnv, envPerm)
		if err != nil {
			return abort(fmt.Errorf(messages.WizardBackupEnvFailedFmt, err))
		}
		restores = append(restores, restore)
	}
	// Patch
	if configChanged {
		if err := r.sys.WriteFileAtomic(configPath, []byte(newConfig), configPerm); err != nil {
			return abort(fmt.Errorf(messages.WizardWriteConfigFailedFmt, err))
		}
	}
	if envChanged {
		if err := r.sys.WriteFileAtomic(envPath, []byte(newEnv), envPerm); err != nil {
			if !configChanged {
				return abort(fmt.Errorf(messages.WizardWriteEnvFailedFmt, err))
			}
			if rollbackErr := r.sys.WriteFileAtomic(configPath, rawConfig, configPerm); rollbackErr != nil {
				return abort(fmt.Errorf(messages.WizardWriteEnvRollbackConfigFailedFmt, err, rollbackErr))
			}
			return abort(fmt.Errorf(messages.WizardWriteEnvFailedFmt, err))
		}
	}

	return nil
}

// configMissing reports whether configPath is absent. A dangling symlink is an
// error, not an absent config: neither install nor upgrade can repair it.
func configMissing(configPath string) (bool, error) {
	_, err := os.Stat(configPath)
	if !os.IsNotExist(err) {
		return false, err
	}
	if _, err := os.Lstat(configPath); err == nil {
		return false, fmt.Errorf(messages.WizardDanglingConfigFmt, configPath)
	} else if !os.IsNotExist(err) {
		return false, err
	}
	return true, nil
}

// refuseLinkedConfig stops a config change before any write when configPath is
// a symlink, because the atomic replace would disconnect it from its target.
func refuseLinkedConfig(configPath string) error {
	info, err := os.Lstat(configPath)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf(messages.WizardLinkedConfigFmt, configPath)
	}
	return nil
}

// filePermOr returns the file permission bits or a fallback when the file is missing.
// path is the file to inspect; fallback is the permission to use when the file does not exist.
func filePermOr(path string, fallback os.FileMode) (os.FileMode, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fallback, nil
		}
		return 0, err
	}
	return info.Mode().Perm(), nil
}

// writeBackup replaces the named wizard backup and returns a function that
// restores its previous state: the earlier regular file, or no backup.
// root is the repo root; name is the backup file name; data is the source content; perm is the file mode to apply.
func (r *runner) writeBackup(root, name string, data []byte, perm os.FileMode) (func() error, error) {
	if err := validateBackupStorage(root); err != nil {
		return nil, err
	}
	path := backupPath(root, name)
	if err := fsutil.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	restore := func() error {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("wizard backup %s must be a regular file", path)
		}
		previous, err := os.ReadFile(path) // #nosec G304 -- path is a fixed wizard backup path within validated backup storage.
		if err != nil {
			return nil, fmt.Errorf("read wizard backup %s: %w", path, err)
		}
		restore = func() error { return r.sys.WriteFileAtomic(path, previous, info.Mode().Perm()) }
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	restoreBackup := func() error {
		if err := restore(); err != nil {
			return fmt.Errorf("restore wizard backup %s: %w", path, err)
		}
		return nil
	}
	// A write can fail after its rename replaced the backup, so restore it.
	if err := r.sys.WriteFileAtomic(path, data, perm); err != nil {
		return nil, errors.Join(err, restoreBackup())
	}
	return restoreBackup, nil
}

// backupDocument backs up documentPath's original bytes and returns a function
// that restores the previous backup only while the document still holds those
// bytes; a document that may have changed keeps the backup of its original.
func (r *runner) backupDocument(root, name, documentPath string, original []byte, perm os.FileMode) (func() error, error) {
	restore, err := r.writeBackup(root, name, original, perm)
	if err != nil {
		return nil, err
	}
	return func() error {
		current, err := os.ReadFile(documentPath) // #nosec G304 -- documentPath is the caller-resolved wizard document being restored.
		if err == nil && bytes.Equal(current, original) {
			return restore()
		}
		return nil
	}, nil
}
