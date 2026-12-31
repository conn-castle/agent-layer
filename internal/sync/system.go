package sync

import (
	"os"

	"github.com/conn-castle/agent-layer/internal/fsutil"
)

// skillFS is the part of system used to publish a skill tree. Shared skills
// use paths relative to a pinned directory. Claude uses ordinary paths.
type skillFS interface {
	Lstat(name string) (os.FileInfo, error)
	Readlink(name string) (string, error)
	Symlink(oldname, newname string) error
	MkdirAll(path string, perm os.FileMode) error
	Chmod(path string, perm os.FileMode) error
	WriteFileAtomic(filename string, data []byte, perm os.FileMode) error
	ReadFile(name string) ([]byte, error)
	ReadDir(name string) ([]os.DirEntry, error)
	RemoveAll(path string) error
	Rename(oldpath string, newpath string) error
}

// system is the path-based filesystem seam that lets package tests inject
// faults. Symlink resolution and operations pinned to an open directory use the
// OS directly: their guarantees depend on real descriptors.
type system interface {
	skillFS
	Stat(name string) (os.FileInfo, error)
	Remove(name string) error
}

// realSystem implements system using the OS.
type realSystem struct{}

func (realSystem) Stat(name string) (os.FileInfo, error)        { return os.Stat(name) }
func (realSystem) Lstat(name string) (os.FileInfo, error)       { return os.Lstat(name) }
func (realSystem) Readlink(name string) (string, error)         { return os.Readlink(name) }
func (realSystem) Symlink(oldname, newname string) error        { return os.Symlink(oldname, newname) }
func (realSystem) MkdirAll(path string, perm os.FileMode) error { return os.MkdirAll(path, perm) }
func (realSystem) Chmod(path string, perm os.FileMode) error    { return os.Chmod(path, perm) }
func (realSystem) ReadDir(name string) ([]os.DirEntry, error)   { return os.ReadDir(name) }
func (realSystem) Remove(name string) error                     { return os.Remove(name) }
func (realSystem) RemoveAll(path string) error                  { return os.RemoveAll(path) }
func (realSystem) Rename(oldpath string, newpath string) error  { return os.Rename(oldpath, newpath) }

func (realSystem) ReadFile(name string) ([]byte, error) {
	return os.ReadFile(name) // #nosec G304 -- pass-through wrapper; sync internals are responsible for the path origin.
}

// WriteFileAtomic writes changed data atomically and preserves an identical
// regular file so no-op syncs do not emit configuration watcher events.
func (realSystem) WriteFileAtomic(filename string, data []byte, perm os.FileMode) error {
	return fsutil.WriteFileAtomicIfChanged(filename, data, perm)
}
