package versiondispatch

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/alenv"
)

func TestPrefetchVersion_DownloadsToConfiguredCache(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(alenv.EnvCacheDir, cacheRoot)

	version := "1.2.3"
	content := "prefetch-binary-content"
	serveRelease(t, version, releaseFiles(content, hostAsset))

	var progress bytes.Buffer
	if err := PrefetchVersion(context.Background(), "v1.2.3", &progress); err != nil {
		t.Fatalf("PrefetchVersion: %v", err)
	}

	data, err := os.ReadFile(cachedBinaryPath(cacheRoot, version)) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatalf("read prefetched binary: %v", err)
	}
	if string(data) != content {
		t.Fatalf("prefetched content = %q, want %q", string(data), content)
	}
	if !strings.Contains(progress.String(), "Downloading al v1.2.3") {
		t.Fatalf("expected progress output, got %q", progress.String())
	}
}

func TestPrefetchVersion_CanceledWithCachedBinary(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(alenv.EnvCacheDir, cacheRoot)

	version := "1.2.3"
	writeCachedBinary(t, cacheRoot, version)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var progress bytes.Buffer
	err := PrefetchVersion(ctx, version, &progress)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if progress.Len() != 0 {
		t.Fatalf("expected no download progress for cached binary, got %q", progress.String())
	}
}

func TestPrefetchVersion_InvalidVersion(t *testing.T) {
	err := PrefetchVersion(context.Background(), "not-a-version", &bytes.Buffer{})
	if err == nil {
		t.Fatal("expected invalid version error")
	}
	if !strings.Contains(err.Error(), "invalid version") {
		t.Fatalf("unexpected error: %v", err)
	}
}
