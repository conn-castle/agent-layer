package musepolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/projection"
)

// Receipt authorizes bounded cleanup of a workspace's native policy rules
// without probing native user state in projects that never enabled Muse. It
// contains no credentials. Keep this format compatible with existing syncs.
type Receipt struct {
	GeneratedBy string `json:"generated_by"`
	Directory   string `json:"directory"`
	Root        string `json:"workspace_root"`
}

// ReadReceipt reads and validates the ownership receipt at path. A missing
// receipt returns nil. Unclean recorded paths are returned as stored so enabled
// sync can repair them; RetirementDirectory refuses to act on them.
func ReadReceipt(path string) (*Receipt, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, receiptReadError(path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("read Muse policy ownership receipt %s: must be a regular file, not a symlink or special file", path)
	}
	data, err := os.ReadFile(path) // #nosec G304 -- workspace receipt path, checked regular above.
	if err != nil {
		return nil, receiptReadError(path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("invalid Agent Layer Muse policy ownership receipt %s: empty document", path)
	}
	receipt, err := parseReceipt(data)
	if err != nil {
		return nil, fmt.Errorf("invalid Agent Layer Muse policy ownership receipt %s: %w", path, err)
	}
	return receipt, nil
}

// receiptReadError names the path once, dropping the copy in a PathError.
func receiptReadError(path string, err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = fmt.Errorf("%s: %w", pathErr.Op, pathErr.Err)
	}
	return fmt.Errorf("read Muse policy ownership receipt %s: %w", path, err)
}

// WriteReceipt records at path that root owns rules in the native directory.
func WriteReceipt(path, directory, root string) error {
	data, err := json.MarshalIndent(Receipt{GeneratedBy: projection.ProjectMCPGeneratedBy, Directory: directory, Root: root}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomicIfChanged(path, append(data, '\n'), 0o600)
}

// RetirementDirectory returns the native policy directory recorded for this
// workspace, or "" without a receipt. Directory and Root are forgeable local
// JSON; they are never used as SyncCommands arguments unless both paths are
// clean and Root exactly matches the trusted current workspace. A previous
// native directory for this same workspace may still be retired after HOME/XDG
// changes.
func (receipt *Receipt) RetirementDirectory(root string) (string, error) {
	if receipt == nil {
		return "", nil
	}
	if !receipt.hasCleanPaths() {
		return "", fmt.Errorf("workspace_root and directory must be clean paths")
	}
	if receipt.Root != root {
		return "", fmt.Errorf("workspace_root does not match the current workspace")
	}
	return receipt.Directory, nil
}

func (receipt *Receipt) hasCleanPaths() bool {
	return filepath.Clean(receipt.Root) == receipt.Root && filepath.Clean(receipt.Directory) == receipt.Directory
}

func parseReceipt(data []byte) (*Receipt, error) {
	var receipt Receipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return nil, err
	}
	if receipt.GeneratedBy != projection.ProjectMCPGeneratedBy || !filepath.IsAbs(receipt.Directory) || !filepath.IsAbs(receipt.Root) || filepath.Base(receipt.Directory) != "muse" {
		return nil, fmt.Errorf("expected generated_by agent-layer, absolute directory and workspace_root, and a native directory named muse")
	}
	return &receipt, nil
}

// IsOrphan reports only provable loss of ownership in this native directory.
// Unreadable, malformed, symlinked and unexpected filesystem state is uncertain
// and must be kept. Sync calls this while holding approval-policy.lock; doctor
// uses the same predicate read-only and may observe a concurrent transition.
func IsOrphan(directory, root string) bool {
	return ownershipState(directory, root) == ownershipOrphan
}

type ownership int

const (
	ownershipUnknown ownership = iota
	ownershipValid
	ownershipOrphan
)

func ownershipState(directory, root string) ownership {
	info, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return ownershipOrphan
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return ownershipUnknown
	}
	if !info.IsDir() {
		return ownershipOrphan
	}
	receiptPath := filepath.Join(root, projection.MusePolicyReceiptPath)
	info, err = os.Lstat(filepath.Dir(receiptPath))
	if os.IsNotExist(err) {
		return ownershipOrphan
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return ownershipUnknown
	}
	receipt, err := ReadReceipt(receiptPath)
	if err != nil {
		return ownershipUnknown
	}
	if receipt == nil {
		return ownershipOrphan
	}
	// Receipts generated by sync contain clean paths. Cleaning unexpected
	// spellings here could change identity across symlink/.. components.
	if !receipt.hasCleanPaths() {
		return ownershipUnknown
	}
	if state := directoryOwnership(root, receipt.Root); state != ownershipValid {
		return state
	}
	return directoryOwnership(directory, receipt.Directory)
}

// Native config paths can differ through HOME or XDG symlink aliases. Path
// spelling alone cannot prove that a receipt names a different policy store.
func directoryOwnership(directory, recorded string) ownership {
	same, err := SameDirectory(directory, recorded)
	if err != nil {
		return ownershipUnknown
	}
	if same {
		return ownershipValid
	}
	return ownershipOrphan
}

// SameDirectory compares path spellings by filesystem identity, following
// symlinks. A missing recorded path proves a different directory; other stat
// errors are uncertain and callers must preserve the recorded grants.
func SameDirectory(directory, recorded string) (bool, error) {
	if directory == recorded {
		return true, nil
	}
	recordedInfo, err := os.Stat(recorded)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	currentInfo, err := os.Stat(directory)
	if err != nil {
		return false, err
	}
	return os.SameFile(recordedInfo, currentInfo), nil
}
