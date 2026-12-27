// Package isolatedsession reads and snapshots container-written session trees.
// Dispatch owns the trusted mount roots, invocation state and retention policy.
package isolatedsession

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/fsutil"
)

// CheckpointDir holds a completed turn's private snapshot under its run directory.
const CheckpointDir = "isolated-checkpoint"

// OpenRegular opens a regular file beneath dir without following symlinks at
// any component of the container-written path or blocking on a FIFO.
func OpenRegular(dir string, parts ...string) (*os.File, error) {
	if len(parts) == 0 {
		return nil, fs.ErrInvalid
	}
	parent, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY, 0) // #nosec G304 -- dir is a trusted session root.
	if err != nil {
		return nil, err
	}
	for _, part := range parts[:len(parts)-1] {
		next, err := fsutil.OpenDirAt(parent, part)
		_ = parent.Close()
		if err != nil {
			return nil, err
		}
		parent = next
	}
	defer func() { _ = parent.Close() }()
	return fsutil.OpenRegularFileAt(parent, parts[len(parts)-1])
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// CopyTree copies directories and regular files into an existing private
// dstDir. Optional subdirs select a subtree beneath the trusted srcDir,
// checking each container-written directory component before descending.
func CopyTree(ctx context.Context, srcDir, dstDir string, subdirs ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := os.OpenRoot(srcDir)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	for _, part := range subdirs {
		if part == "." || !fs.ValidPath(part) || strings.ContainsRune(part, '/') {
			return fmt.Errorf("invalid session subdirectory %q", part)
		}
		info, lstatErr := src.Lstat(part)
		if lstatErr != nil {
			return lstatErr
		}
		if !info.IsDir() {
			return fmt.Errorf("isolated session contains symlink or special file %q", part)
		}
		next, openErr := src.OpenRoot(part)
		if openErr != nil {
			return openErr
		}
		_ = src.Close()
		src = next
	}
	dst, err := os.OpenRoot(dstDir)
	if err != nil {
		return err
	}
	defer func() { _ = dst.Close() }()
	return fs.WalkDir(src.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || rel == "." {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return dst.Mkdir(rel, 0o700)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("isolated session contains symlink or special file %q", rel)
		}
		parts := append(slices.Clone(subdirs), strings.Split(rel, "/")...)
		in, err := OpenRegular(srcDir, parts...)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		out, err := dst.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, ctxReader{ctx: ctx, r: in})
		return errors.Join(copyErr, out.Close())
	})
}

// SaveCheckpoint snapshots a completed turn's session history beside
// its invocation, where no container can change it.
func SaveCheckpoint(runDir, sessionDir string) error {
	stage, err := os.MkdirTemp(runDir, "."+CheckpointDir+"-*")
	if err != nil {
		return err
	}
	if err := CopyTree(context.Background(), sessionDir, stage); err != nil {
		return errors.Join(err, os.RemoveAll(stage))
	}
	if err := os.Rename(stage, filepath.Join(runDir, CheckpointDir)); err != nil {
		return errors.Join(err, os.RemoveAll(stage))
	}
	return nil
}
