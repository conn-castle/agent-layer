//go:build unix

package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/messages"
)

const (
	dirOpenFlags   = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	privateDirMode = uint32(privateDirPerm)
)

var privateDirFchmod = unix.Fchmod

// EnsureOwnedPrivateDir applies EnsurePrivateDir, then requires the result to be
// a real directory with mode exactly 0700 that the current user owns.
func EnsureOwnedPrivateDir(path string) error {
	if err := EnsurePrivateDir(path); err != nil {
		return err
	}
	return VerifyOwnedPrivateDir(path)
}

// VerifyOwnedPrivateDir requires path to be a real directory with mode exactly
// 0700 that the current user owns. It creates and changes nothing.
func VerifyOwnedPrivateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf(messages.FsutilPrivateDirNotDirectoryFmt, path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	uid := os.Getuid()
	if !ok || uid < 0 || uint64(stat.Uid) != uint64(uid) {
		return fmt.Errorf("private directory %q is not owned by current user", path)
	}
	if info.Mode().Perm() != privateDirPerm {
		return fmt.Errorf("private directory %q has mode %o, want 0700", path, info.Mode().Perm())
	}
	return nil
}

func ensurePrivateDir(path, parent, name string) error {
	parentFD, err := unix.Open(parent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf(messages.FsutilPrivateDirStatFmt, path, err)
	}
	defer func() { _ = unix.Close(parentFD) }()

	if err := unix.Mkdirat(parentFD, name, privateDirMode); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf(messages.FsutilPrivateDirCreateFmt, path, err)
	}

	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf(messages.FsutilPrivateDirStatFmt, path, err)
	}
	if !isPrivateDirMode(st) {
		return fmt.Errorf(messages.FsutilPrivateDirNotDirectoryFmt, path)
	}
	if st.Mode&0o077 == 0 {
		return nil
	}

	fd, err := unix.Openat(parentFD, name, dirOpenFlags, 0)
	if err != nil {
		if IsNoFollowTypeError(err) {
			return fmt.Errorf(messages.FsutilPrivateDirNotDirectoryFmt, path)
		}
		return fmt.Errorf(messages.FsutilPrivateDirStatFmt, path, err)
	}
	defer func() { _ = unix.Close(fd) }()

	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf(messages.FsutilPrivateDirStatFmt, path, err)
	}
	if !isPrivateDirMode(st) {
		return fmt.Errorf(messages.FsutilPrivateDirNotDirectoryFmt, path)
	}
	if st.Mode&0o077 == 0 {
		return nil
	}
	if err := privateDirFchmod(fd, privateDirMode); err != nil {
		return fmt.Errorf(messages.FsutilPrivateDirChmodFmt, path, err)
	}
	return nil
}

func isPrivateDirMode(st unix.Stat_t) bool {
	return st.Mode&unix.S_IFMT == unix.S_IFDIR
}

// IsNoFollowTypeError reports a symlink or non-directory encountered during a no-follow directory open.
func IsNoFollowTypeError(err error) bool {
	return errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR)
}

// OpenDirAt opens one child directory without following a symlink.
func OpenDirAt(parent *os.File, name string) (*os.File, error) {
	return openChild(parent, name, dirOpenFlags)
}

func openChild(parent *os.File, name string, flags int) (*os.File, error) {
	if !validPathComponent(name) {
		return nil, fmt.Errorf("invalid child name %q", name)
	}
	path := filepath.Join(parent.Name(), name)
	fd, err := unix.Openat(int(parent.Fd()), name, flags, 0) //nolint:gosec // File descriptors fit in int on Unix.
	runtime.KeepAlive(parent)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil //nolint:gosec // Openat returned a valid descriptor.
}
