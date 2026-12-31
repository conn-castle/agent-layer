package sync

import (
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/skilltree"
)

// skillFS is the part of system used to publish a skill tree. Shared skills
// use paths relative to a pinned directory. Claude uses ordinary paths.
type skillFS interface {
	skilltree.FS
	Readlink(name string) (string, error)
	Symlink(oldname, newname string) error
	MkdirAll(path string, perm os.FileMode) error
	Chmod(path string, perm os.FileMode) error
	WriteFileAtomic(filename string, data []byte, perm os.FileMode) error
	RemoveAll(path string) error
	Rename(oldpath string, newpath string) error
}

// system is the path-based filesystem seam that lets package tests inject
// faults. Shared containment checks, no-follow reads, and operations pinned to
// an open directory use the OS directly: their guarantees depend on real
// descriptors or a complete ancestor walk.
type system interface {
	skillFS
	Stat(name string) (os.FileInfo, error)
	Remove(name string) error
	EvalSymlinks(path string) (string, error)
	EnsurePrivateDir(path string) error
}

// realSystem implements system using the OS.
type realSystem struct{ skilltree.OSFS }

func (realSystem) Stat(name string) (os.FileInfo, error)        { return os.Stat(name) }
func (realSystem) Readlink(name string) (string, error)         { return os.Readlink(name) }
func (realSystem) Symlink(oldname, newname string) error        { return os.Symlink(oldname, newname) }
func (realSystem) MkdirAll(path string, perm os.FileMode) error { return os.MkdirAll(path, perm) }
func (realSystem) Chmod(path string, perm os.FileMode) error    { return os.Chmod(path, perm) }
func (realSystem) Remove(name string) error                     { return os.Remove(name) }
func (realSystem) EvalSymlinks(path string) (string, error)     { return filepath.EvalSymlinks(path) }
func (realSystem) EnsurePrivateDir(path string) error           { return fsutil.EnsurePrivateDir(path) }
func (realSystem) RemoveAll(path string) error                  { return os.RemoveAll(path) }
func (realSystem) Rename(oldpath string, newpath string) error  { return os.Rename(oldpath, newpath) }

// WriteFileAtomic writes changed data atomically and preserves an identical
// regular file so no-op syncs do not emit configuration watcher events.
func (realSystem) WriteFileAtomic(filename string, data []byte, perm os.FileMode) error {
	return fsutil.WriteFileAtomicIfChanged(filename, data, perm)
}
