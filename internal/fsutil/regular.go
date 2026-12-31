package fsutil

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/conn-castle/agent-layer/internal/messages"
)

// ErrNotRegularFile identifies document paths that resolve to special files or directories.
var ErrNotRegularFile = errors.New(messages.FsutilNotRegularFile)

// RequireRegularFile checks the resolved file kind and names the path on failure.
func RequireRegularFile(info fs.FileInfo, path string) error {
	if !info.Mode().IsRegular() {
		return fmt.Errorf(messages.FsutilRequireRegularFileFmt, path, ErrNotRegularFile)
	}
	return nil
}

// OpenRegularFile follows symlinks and refuses non-regular targets before reading.
func OpenRegularFile(path string) (*os.File, error) {
	return checkedRegularFile(openRegularFile(path))
}

// checkedRegularFile validates the opened descriptor and closes it on failure.
func checkedRegularFile(file *os.File, err error) (*os.File, error) {
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil {
		err = RequireRegularFile(info, file.Name())
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// ReadRegularFile reads a regular file without blocking on a FIFO's open.
func ReadRegularFile(path string) ([]byte, error) {
	data, _, err := ReadRegularFileWithMode(path)
	return data, err
}

// ReadRegularFileWithMode also returns the mode of the file it read, so a
// concurrent replacement cannot pair one file's bytes with another's mode.
func ReadRegularFileWithMode(path string) ([]byte, os.FileMode, error) {
	file, err := OpenRegularFile(path)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, 0, err
	}
	data, err := io.ReadAll(file)
	return data, info.Mode(), err
}

// SHA256File streams a regular file into its hex SHA-256 identity.
// Nonblocking regular-file opening prevents a replaced source from becoming a FIFO hang.
func SHA256File(path string) (string, error) {
	file, err := OpenRegularFile(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
