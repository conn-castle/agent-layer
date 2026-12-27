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
)

// CheckpointDir holds a completed turn's private snapshot under its run directory.
const CheckpointDir = "isolated-checkpoint"

// OpenRegular opens a regular file below dir. Each part must be a single
// child name (no slash, "." or "..") because O_NOFOLLOW protects only the
// final component of each openat call. O_NONBLOCK avoids waiting on a FIFO.
func OpenRegular(dir string, parts ...string) (*os.File, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0) // #nosec G304 -- dir is a validated Agent Layer directory.
	for i, part := range parts {
		if err != nil {
			return nil, err
		}
		kind := unix.O_DIRECTORY
		if i == len(parts)-1 {
			kind = unix.O_NONBLOCK
		}
		parent := fd
		fd, err = unix.Openat(parent, part, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|kind, 0)
		_ = unix.Close(parent)
	}
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), filepath.Join(parts...)) //nolint:gosec // fd is a descriptor returned by unix.Openat.
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%q is not a regular file", file.Name())
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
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
// dstDir. Optional subdirs select a subtree beneath the trusted srcDir.
// Each must be a single child name as in OpenRegular.
func CopyTree(ctx context.Context, srcDir, dstDir string, subdirs ...string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := os.OpenRoot(srcDir)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	for _, part := range subdirs {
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
