package sync

import (
	"encoding/json"
	"os"
	"os/exec"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/projectlock"
)

// System abstracts system-level operations to enable dependency injection in sync logic.
type System interface {
	// OmitInstalledExecutable reports whether generated Agent Dispatch launchers omit
	// the host's installed al entry: true for portable staging such as benchmark
	// bundles; false for ordinary sync. Implementations must return a constant,
	// side-effect-free answer for the whole sync run because each launcher writer
	// reads it independently.
	OmitInstalledExecutable() bool
	// DisableCodexWebSearch reports whether benchmark policy disables native web search.
	DisableCodexWebSearch() bool
	// DisableUserConfig reports whether machine-level User Config loading is
	// disabled for this sync run.
	DisableUserConfig() bool
	LookPath(file string) (string, error)
	Stat(name string) (os.FileInfo, error)
	Lstat(name string) (os.FileInfo, error)
	Readlink(name string) (string, error)
	Symlink(oldname, newname string) error
	MkdirAll(path string, perm os.FileMode) error
	Chmod(path string, perm os.FileMode) error
	WriteFileAtomic(filename string, data []byte, perm os.FileMode) error
	MarshalIndent(v any, prefix, indent string) ([]byte, error)
	ReadFile(name string) ([]byte, error)
	ReadDir(name string) ([]os.DirEntry, error)
	Remove(name string) error
	RemoveAll(path string) error
	Rename(oldpath string, newpath string) error
	Close(file *os.File) error
	Flock(fd int, how int) error
	Now() time.Time
	Sleep(d time.Duration)
}

// RealSystem implements System using actual system calls.
type RealSystem struct{ projectlock.RealSystem }

// OmitInstalledExecutable returns false: ordinary sync records the installed entry.
func (RealSystem) OmitInstalledExecutable() bool { return false }

// DisableCodexWebSearch detects treatment processes and dispatches launched by the benchmark gate.
func (RealSystem) DisableCodexWebSearch() bool {
	return os.Getenv(config.EnvBenchmarkWorkspace) != "" || os.Getenv(config.EnvBenchmarkDispatchTargets) != ""
}

// DisableUserConfig disables machine-level User Config when AL_NO_USER_CONFIG
// or benchmark isolation markers are set in the process environment.
func (RealSystem) DisableUserConfig() bool {
	return config.UserConfigDisabledByEnv() ||
		os.Getenv(config.EnvBenchmarkWorkspace) != "" ||
		os.Getenv(config.EnvBenchmarkDispatchTargets) != ""
}

// LookPath searches for an executable named file in the directories named by the PATH environment variable.
func (RealSystem) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

// Stat returns a FileInfo describing the named file.
func (RealSystem) Stat(name string) (os.FileInfo, error) {
	return os.Stat(name)
}

// Lstat returns a FileInfo describing the named file without following symlinks.
func (RealSystem) Lstat(name string) (os.FileInfo, error) {
	return os.Lstat(name)
}

// Readlink returns the destination of a symbolic link.
func (RealSystem) Readlink(name string) (string, error) {
	return os.Readlink(name)
}

// Symlink creates a symbolic link without following an existing destination.
func (RealSystem) Symlink(oldname, newname string) error {
	return os.Symlink(oldname, newname)
}

// MkdirAll creates a directory named path, along with any necessary parents.
func (RealSystem) MkdirAll(path string, perm os.FileMode) error {
	return os.MkdirAll(path, perm)
}

// Chmod sets exact permissions on newly staged skill directories, regardless of umask.
func (RealSystem) Chmod(path string, perm os.FileMode) error {
	return os.Chmod(path, perm)
}

// WriteFileAtomic writes changed data atomically and preserves an identical
// regular file so no-op syncs do not emit configuration watcher events.
func (RealSystem) WriteFileAtomic(filename string, data []byte, perm os.FileMode) error {
	return fsutil.WriteFileAtomicIfChanged(filename, data, perm)
}

// MarshalIndent returns the JSON encoding of v with indentation.
func (RealSystem) MarshalIndent(v any, prefix, indent string) ([]byte, error) {
	return json.MarshalIndent(v, prefix, indent)
}

// ReadFile reads the named file and returns the contents.
func (RealSystem) ReadFile(name string) ([]byte, error) {
	return os.ReadFile(name) // #nosec G304 -- pass-through wrapper for the System abstraction; callers (sync internals) are responsible for the path origin.
}

// ReadDir reads the named directory and returns all directory entries.
func (RealSystem) ReadDir(name string) ([]os.DirEntry, error) {
	return os.ReadDir(name)
}

// Remove removes the named file or empty directory.
func (RealSystem) Remove(name string) error {
	return os.Remove(name)
}

// RemoveAll removes path and any children it contains.
func (RealSystem) RemoveAll(path string) error {
	return os.RemoveAll(path)
}

// Rename moves oldpath to newpath. Skill projection uses it to publish a fully
// staged skill tree and to roll a failed publication back.
func (RealSystem) Rename(oldpath string, newpath string) error {
	return os.Rename(oldpath, newpath)
}

// dispatchLauncherOptions reads the per-sync launcher capability.
func dispatchLauncherOptions(sys System) projection.DispatchLauncherOptions {
	return projection.DispatchLauncherOptions{OmitInstalledExecutable: sys.OmitInstalledExecutable()}
}
