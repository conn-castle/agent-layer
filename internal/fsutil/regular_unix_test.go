//go:build unix

package fsutil

import (
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestReadRegularFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "document")
	if err := os.WriteFile(path, []byte("document\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{path, link} {
		data, err := ReadRegularFile(path)
		if err != nil || string(data) != "document\n" {
			t.Fatalf("read %s = %q, %v", path, data, err)
		}
	}
	if _, err := ReadRegularFile(filepath.Join(root, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing error = %v", err)
	}
}

func TestReadRegularFileRefusesSpecialFiles(t *testing.T) {
	for _, kind := range []string{"fifo", "linked-fifo", "directory", "socket"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "document")
			var fifo string
			switch kind {
			case "fifo", "linked-fifo":
				fifo = testutil.MakeFIFO(t, path, kind == "linked-fifo")
			case "directory":
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			case "socket":
				// Keep the socket path within macOS's sockaddr_un limit.
				root, err := os.MkdirTemp("", "al-sock-")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(root) })
				path = filepath.Join(root, "socket")
				listener, err := net.Listen("unix", path)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = listener.Close() }()
			}
			read := func() error { _, err := ReadRegularFile(path); return err }
			var err error
			if fifo != "" {
				err = testutil.BoundedFIFO(t, fifo, read)
			} else {
				err = read()
			}
			if !errors.Is(err, ErrNotRegularFile) || !strings.Contains(err.Error(), path) {
				t.Fatalf("error = %v, want non-regular path %s", err, path)
			}
		})
	}
}

func TestReadRegularFileAtRejectsReplacedMarker(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = dir.Close() }()
	path := filepath.Join(dir.Name(), "SKILL.md")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o600))
	entries, err := dir.ReadDir(-1)
	require.NoError(t, err)
	read := func() error {
		_, err := ReadRegularFileAt(dir, entries[0].Name())
		return err
	}
	require.NoError(t, os.Rename(path, path+".old"))
	require.NoError(t, os.Symlink("SKILL.md.old", path))
	require.ErrorIs(t, read(), unix.ELOOP)
	require.NoError(t, os.Remove(path))
	require.ErrorIs(t, testutil.BoundedFIFO(t, testutil.MakeFIFO(t, path, false), read), ErrNotRegularFile)
}

func TestOpenRegularFileNoFollow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "document")
	require.NoError(t, os.WriteFile(path, []byte("document"), 0o600))
	file, err := OpenRegularFileNoFollow(path)
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(file)
	require.NoError(t, err)
	require.Equal(t, "document", string(data))

	open := func(path string) error { _, err := OpenRegularFileNoFollow(path); return err }
	require.NoError(t, os.Symlink(path, path+".link"))
	require.ErrorIs(t, open(path+".link"), unix.ELOOP)
	fifo := testutil.MakeFIFO(t, path+".fifo", false)
	require.ErrorIs(t, testutil.BoundedFIFO(t, fifo, func() error { return open(fifo) }), ErrNotRegularFile)
}
