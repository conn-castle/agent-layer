package versiondispatch

import (
	"context"
	"io"
	"runtime"
)

// PrefetchVersion ensures the requested release binary is cached locally.
// It validates the version, resolves the cache root, downloads the binary when missing,
// and writes download progress to progressOut. Canceling ctx stops a pending
// download or cache-lock wait.
func PrefetchVersion(ctx context.Context, versionInput string, progressOut io.Writer) error {
	_, err := EnsureCachedBinaryForPlatform(ctx, versionInput, runtime.GOOS, runtime.GOARCH, progressOut)
	if err != nil {
		return err
	}
	return ctx.Err()
}
