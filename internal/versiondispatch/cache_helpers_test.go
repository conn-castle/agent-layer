package versiondispatch

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// hostAsset is the release asset for the platform running the tests.
var hostAsset = assetName(runtime.GOOS, runtime.GOARCH)

// ensureCachedBinary returns the cached binary path, downloading and verifying it if missing.
// Progress lines are written to progressOut when a download is required.
func ensureCachedBinary(ctx context.Context, cacheRoot string, version string, progressOut io.Writer) (string, error) {
	return ensureCachedBinaryWithSystem(ctx, RealSystem{StderrWriter: progressOut}, cacheRoot, version)
}

// cachedBinaryPath returns where the host's binary for version is cached.
func cachedBinaryPath(cacheRoot, version string) string {
	return filepath.Join(cacheRoot, "versions", version, runtime.GOOS+"-"+runtime.GOARCH, hostAsset)
}

// writeCachedBinary caches an executable host binary for version and returns its path.
func writeCachedBinary(t *testing.T, cacheRoot, version string) string {
	t.Helper()
	path := cachedBinaryPath(cacheRoot, version)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("cached"), 0o700)) // #nosec G306 -- executable cache fixture.
	return path
}

// serveRelease makes a mock server the release host until the test ends. It
// serves each named file of version and answers 404 for everything else.
func serveRelease(t *testing.T, version string, files map[string]http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, _ := strings.CutPrefix(r.URL.Path, "/download/v"+version+"/")
		if handler := files[name]; handler != nil {
			handler(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	original := releaseBaseURL
	releaseBaseURL = server.URL
	t.Cleanup(func() { releaseBaseURL = original })
	return server
}

func respond(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// releaseFiles publishes content as each asset, with matching checksums.
func releaseFiles(content string, assets ...string) map[string]http.HandlerFunc {
	files := map[string]http.HandlerFunc{}
	checksums := ""
	for _, asset := range assets {
		files[asset] = respond(http.StatusOK, content)
		checksums += fmt.Sprintf("%x %s\n", sha256.Sum256([]byte(content)), asset)
	}
	files["checksums.txt"] = respond(http.StatusOK, checksums+"otherhash otherfile\n")
	return files
}
