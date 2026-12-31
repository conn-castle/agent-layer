package sync

import "os"

// Keep the real filesystem fixture local to the test suite.
type RealSystem = realSystem

// MockSystem uses the real filesystem except for the operations under test.
type MockSystem struct {
	RealSystem
	LstatFunc           func(name string) (os.FileInfo, error)
	SymlinkFunc         func(oldname, newname string) error
	MkdirAllFunc        func(path string, perm os.FileMode) error
	ChmodFunc           func(path string, perm os.FileMode) error
	WriteFileAtomicFunc func(filename string, data []byte, perm os.FileMode) error
	ReadFileFunc        func(name string) ([]byte, error)
	ReadDirFunc         func(name string) ([]os.DirEntry, error)
	RemoveFunc          func(name string) error
	RemoveAllFunc       func(path string) error
	RenameFunc          func(oldpath string, newpath string) error
}

func (m *MockSystem) Lstat(name string) (os.FileInfo, error) {
	if m.LstatFunc != nil {
		return m.LstatFunc(name)
	}
	return m.RealSystem.Lstat(name)
}

func (m *MockSystem) MkdirAll(path string, perm os.FileMode) error {
	if m.MkdirAllFunc != nil {
		return m.MkdirAllFunc(path, perm)
	}
	return m.RealSystem.MkdirAll(path, perm)
}

func (m *MockSystem) Chmod(path string, perm os.FileMode) error {
	if m.ChmodFunc != nil {
		return m.ChmodFunc(path, perm)
	}
	return m.RealSystem.Chmod(path, perm)
}

func (m *MockSystem) Symlink(oldname, newname string) error {
	if m.SymlinkFunc != nil {
		return m.SymlinkFunc(oldname, newname)
	}
	return m.RealSystem.Symlink(oldname, newname)
}

func (m *MockSystem) WriteFileAtomic(filename string, data []byte, perm os.FileMode) error {
	if m.WriteFileAtomicFunc != nil {
		return m.WriteFileAtomicFunc(filename, data, perm)
	}
	return m.RealSystem.WriteFileAtomic(filename, data, perm)
}

func (m *MockSystem) ReadFile(name string) ([]byte, error) {
	if m.ReadFileFunc != nil {
		return m.ReadFileFunc(name)
	}
	return m.RealSystem.ReadFile(name)
}

func (m *MockSystem) ReadDir(name string) ([]os.DirEntry, error) {
	if m.ReadDirFunc != nil {
		return m.ReadDirFunc(name)
	}
	return m.RealSystem.ReadDir(name)
}

func (m *MockSystem) Remove(name string) error {
	if m.RemoveFunc != nil {
		return m.RemoveFunc(name)
	}
	return m.RealSystem.Remove(name)
}

func (m *MockSystem) RemoveAll(path string) error {
	if m.RemoveAllFunc != nil {
		return m.RemoveAllFunc(path)
	}
	return m.RealSystem.RemoveAll(path)
}

// Rename injects publication and rollback faults for skill projection.
func (m *MockSystem) Rename(oldpath string, newpath string) error {
	if m.RenameFunc != nil {
		return m.RenameFunc(oldpath, newpath)
	}
	return m.RealSystem.Rename(oldpath, newpath)
}
