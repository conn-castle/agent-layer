package sync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/musepolicy"
	"github.com/conn-castle/agent-layer/internal/projection"
)

// This local receipt authorizes bounded cleanup without probing native user
// state in projects that never enabled Muse. It contains no credentials.
type musePolicyReceipt = musepolicy.Receipt

func readMusePolicyReceipt(sys system, path string) (*musePolicyReceipt, error) {
	info, err := sys.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, musePolicyReceiptReadError(path, err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("read Muse policy ownership receipt %s: must be a regular file, not a symlink or special file", path)
	}
	data, err := sys.ReadFile(path)
	if err != nil {
		return nil, musePolicyReceiptReadError(path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("invalid Agent Layer Muse policy ownership receipt %s: empty document", path)
	}
	receipt, err := musepolicy.ParseReceipt(data)
	if err != nil {
		return nil, fmt.Errorf("invalid Agent Layer Muse policy ownership receipt %s: %w", path, err)
	}
	return receipt, nil
}

func musePolicyReceiptReadError(path string, err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = fmt.Errorf("%s: %w", pathErr.Op, pathErr.Err)
	}
	return fmt.Errorf("read Muse policy ownership receipt %s: %w", path, err)
}

// musePolicyRetirementDirectory returns the native policy directory recorded
// for this workspace. Directory and Root are forgeable local JSON; they are
// never used as SyncCommands arguments unless both paths are clean and Root
// exactly matches the trusted current workspace. A previous native directory
// for this same workspace may still be retired after HOME/XDG changes.
func musePolicyRetirementDirectory(receipt *musePolicyReceipt, root string) (string, error) {
	if receipt == nil {
		return "", nil
	}
	if receipt.Root != filepath.Clean(receipt.Root) || receipt.Directory != filepath.Clean(receipt.Directory) {
		return "", fmt.Errorf("workspace_root and directory must be clean paths")
	}
	if receipt.Root != root {
		return "", fmt.Errorf("workspace_root does not match the current workspace")
	}
	return receipt.Directory, nil
}

func writeMusePolicyReceipt(sys system, path, directory, root string) error {
	data, err := json.MarshalIndent(musePolicyReceipt{GeneratedBy: projection.ProjectMCPGeneratedBy, Directory: directory, Root: root}, "", "  ")
	if err != nil {
		return err
	}
	if err := sys.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return sys.WriteFileAtomic(path, append(data, '\n'), os.FileMode(0o600))
}
