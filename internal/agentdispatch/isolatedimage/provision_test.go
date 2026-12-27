package isolatedimage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolateddocker"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

func TestIsolatedManifestComplete(t *testing.T) {
	hexDigest := regexp.MustCompile(`^[0-9a-f]{64}$`)
	require.Len(t, isolatedManifest, 5*2, "expected five providers on amd64 and arm64")
	for key, a := range isolatedManifest {
		if a.Version == "" || a.Version != PinnedVersion(key.Agent) || !strings.HasPrefix(a.URL, "https://") || !hexDigest.MatchString(a.SHA256) || (a.TarMember != "" && !fs.ValidPath(a.TarMember)) {
			t.Errorf("%v: invalid entry %+v", key, a)
		}
		require.Contains(t, []string{"amd64", "arm64"}, key.Arch)
		require.Contains(t, isolatedManifest, isolatedArtifactKey{key.Agent, "arm64"})
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := fsutil.ReadRegularFile(path)
	require.NoError(t, err)
	return string(data)
}

func TestEnsureIsolatedProviderBinary(t *testing.T) {
	var tgz bytes.Buffer
	gz := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}))
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "dir/../tool", Size: 3}))
	_, _ = tw.Write([]byte("bad"))
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./pkg/tool", Size: 4}))
	_, _ = tw.Write([]byte("tool"))
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stall":
			_, _ = w.Write([]byte("partial"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "/redirect":
			http.Redirect(w, r, "http://127.0.0.1:1/", http.StatusFound)
		default:
			_, _ = w.Write(tgz.Bytes())
		}
	}))
	defer server.Close()
	client := server.Client()
	client.CheckRedirect = isolatedHTTPClient.CheckRedirect
	digest := fmt.Sprintf("%x", sha256.Sum256(tgz.Bytes()))
	for _, tc := range []struct{ name, path, sha, member, offline, want, wantErr string }{
		{"raw", "/", digest, "", "", tgz.String(), ""},
		{"archive", "/", digest, "pkg/tool", "", "tool", ""},
		{"mismatch", "/", strings.Repeat("0", 64), "", "", "", "does not match"},
		{"archive mismatch", "/", strings.Repeat("0", 64), "pkg/tool", "", "", "does not match"},
		{"symlink", "/", digest, "link", "", "", "not a regular file"},
		{"traversal", "/", digest, "tool", "", "", "not found"},
		{"offline", "/", digest, "", " 1 ", "", versiondispatch.EnvNoNetwork},
		{"stall", "/stall", digest, "", "", "", "download stalled"},
		{"downgrade redirect", "/redirect", digest, "", "", "", "non-HTTPS redirect"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "stall" {
				saved := isolatedDownloadStall
				isolatedDownloadStall = 100 * time.Millisecond
				t.Cleanup(func() { isolatedDownloadStall = saved })
			}
			t.Setenv(versiondispatch.EnvNoNetwork, tc.offline)
			root := t.TempDir()
			artifact := isolatedArtifact{URL: server.URL + tc.path, SHA256: tc.sha, TarMember: tc.member}
			fetch := func() (string, error) {
				return ensureIsolatedProviderBinary(t.Context(), client, root, "tool", "amd64", artifact)
			}
			target := filepath.Join(root, "isolated", "tool", "amd64", tc.sha, "tool")
			got, err := fetch()
			if tc.wantErr != "" {
				if _, statErr := os.Stat(target); err == nil || !strings.Contains(err.Error(), tc.wantErr) || !os.IsNotExist(statErr) {
					t.Fatalf("want %q and no cached file, got %v, stat %v", tc.wantErr, err, statErr)
				}
				return
			}
			require.NoError(t, err)
			if got != target || readTestFile(t, got) != tc.want {
				t.Fatalf("wrong cache path or contents at %q", got)
			}
			t.Setenv(versiondispatch.EnvNoNetwork, "1")
			_, err = fetch()
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(got, []byte("tampered"), 0o600))
			if _, err := fetch(); (tc.member == "") != (err != nil) {
				t.Fatalf("tampered cache hit error = %v", err)
			}
		})
	}
}

func TestResolveIsolatedBridgeBinary(t *testing.T) {
	arch := "arm64"
	if arch == runtime.GOARCH {
		arch = "amd64"
	}
	exe := filepath.Join(t.TempDir(), "al")
	require.NoError(t, fsutil.WriteFileAtomic(exe, []byte("bridge"), 0o700))
	t.Setenv(isolatedBridgeBinEnv, exe)
	if got, err := resolveIsolatedBridgeBinary(t.Context(), "dev", arch); err != nil || got != exe {
		t.Fatalf("override = %q, %v", got, err)
	}
	require.NoError(t, os.Chmod(exe, 0o600))
	if _, err := resolveIsolatedBridgeBinary(t.Context(), "dev", arch); err == nil {
		t.Fatal("expected non-executable override error")
	}
	t.Setenv(isolatedBridgeBinEnv, "")
	_, err := resolveIsolatedBridgeBinary(t.Context(), "dev", arch)
	if err == nil || !strings.Contains(err.Error(), "GOARCH="+arch) || !strings.Contains(err.Error(), isolatedBridgeBinEnv) {
		t.Fatalf("dev build error = %v", err)
	}
}

func TestEnsureIsolatedProviderImageFakeDocker(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, fsutil.WriteFileAtomic(filepath.Join(dir, "docker"), []byte(`#!/bin/sh
set -eu
cd "$AL_CACHE_DIR"
if [ "$1" = "$FAIL_DOCKER" ]; then echo "$1 failed" >&2; exit 1; fi
case "$1" in
info)
  printf '%s\n%s\n%s\n' "$ARCH" "$DAEMON_ID" "$SEC_OPTS" ;;
context) echo desktop-linux ;;
image)
  tag="${6#reference=}"
  if [ "$2" = "ls" ] && [ -f "$tag" ]; then cat "$tag"; fi ;;
build) cat > "$4.Dockerfile"; echo "$7 $8 $9 ${10}" > "$4.flags"; ls "${11}" > "$4.context"
  echo "sha256:$4" > "$4"; echo "$4" >> builds ;;
esac
`), 0o700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(versiondispatch.EnvCacheDir, dir)
	t.Setenv("FAIL_DOCKER", "")
	t.Setenv("DAEMON_ID", "daemon-1")
	t.Setenv("SEC_OPTS", "")
	docker := isolateddocker.CLI{}
	for _, host := range []string{"tcp://10.0.0.1:2376", "ssh://user@host"} {
		t.Setenv("DOCKER_HOST", host)
		if _, err := docker.Info(t.Context()); err == nil || !strings.Contains(err.Error(), "local Docker daemon") {
			t.Errorf("DOCKER_HOST=%s: error = %v", host, err)
		}
	}
	t.Setenv("DOCKER_HOST", "")
	_, err := docker.Create(nil)
	require.ErrorContains(t, err, "missing Docker command")
	for raw, want := range map[string]string{"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64", "riscv64": ""} {
		t.Setenv("ARCH", raw)
		if got, err := docker.Info(t.Context()); got.Arch != want || (want == "") != (err != nil) {
			t.Errorf("architecture %q = %+v, %v; want %q", raw, got, err, want)
		}
	}
	t.Setenv("ARCH", "aarch64")
	for _, opt := range []string{"name=rootless", "name=userns"} {
		t.Setenv("SEC_OPTS", "name=seccomp "+opt)
		_, err := docker.Info(t.Context())
		if runtime.GOOS == isolatedOSLinux {
			require.ErrorContains(t, err, opt)
		} else {
			require.NoError(t, err)
		}
	}
	t.Setenv("SEC_OPTS", "")
	t.Setenv(isolatedBridgeBinEnv, filepath.Join(dir, "al"))
	require.NoError(t, fsutil.WriteFileAtomic(filepath.Join(dir, "al"), []byte("bridge"), 0o700))
	pin := isolatedManifest[isolatedArtifactKey{"codex", "arm64"}]
	cached := filepath.Join(dir, "isolated", "codex", "arm64", pin.SHA256, "codex")
	require.NoError(t, os.MkdirAll(filepath.Dir(cached), 0o700))
	require.NoError(t, fsutil.WriteFileAtomic(cached, []byte("codex"), 0o700))
	builds := filepath.Join(dir, "builds")
	require.NoError(t, os.WriteFile(builds, nil, 0o600))
	ensure := func() (Image, error) { return Ensure(t.Context(), nil, "codex", "dev") }

	t.Setenv(versiondispatch.EnvNoNetwork, "1")
	t.Run("missing daemon identity", func(t *testing.T) {
		t.Setenv("DAEMON_ID", "")
		_, err := ensure()
		require.ErrorContains(t, err, "empty daemon ID")
	})
	if _, err := ensure(); err == nil || !strings.Contains(err.Error(), "is not built locally") || readTestFile(t, builds) != "" {
		t.Fatalf("offline uncached base: %v", err)
	}
	t.Setenv(versiondispatch.EnvNoNetwork, "")
	for _, command := range []string{"image", "build"} {
		t.Run(command+" failure", func(t *testing.T) {
			t.Setenv("FAIL_DOCKER", command)
			_, err := ensure()
			require.ErrorContains(t, err, command+" failed")
			require.Empty(t, readTestFile(t, builds))
		})
	}
	image, err := ensure()
	require.NoError(t, err)
	tags := strings.Fields(readTestFile(t, builds))
	if len(tags) != 2 || !strings.HasPrefix(tags[0], "al-isolated-base:") || !strings.HasPrefix(tags[1], "al-isolated-codex:") {
		t.Fatalf("builds = %q", tags)
	}
	for _, tag := range tags {
		if got := readTestFile(t, filepath.Join(dir, tag+".flags")); got != "--builder desktop-linux --platform linux/arm64\n" {
			t.Fatalf("%s build flags = %q", tag, got)
		}
	}
	provider := filepath.Join(dir, tags[1])
	require.Contains(t, readTestFile(t, provider+".Dockerfile"), "FROM "+tags[0]+"\nCOPY --chmod=0755 codex al /opt/al/bin/\n")
	if got := readTestFile(t, provider+".context"); got != "al\ncodex\n" {
		t.Fatalf("provider context = %q", got)
	}
	if image != (Image{"sha256:" + tags[1], "0.179.0", pin.SHA256, "arm64", "daemon-1"}) {
		t.Fatalf("image = %+v", image)
	}
	t.Setenv(versiondispatch.EnvNoNetwork, "1")
	require.NoError(t, os.Remove(cached))
	if again, err := ensure(); err != nil || again != image || len(strings.Fields(readTestFile(t, builds))) != 2 {
		t.Fatalf("cache hit = %+v, %v", again, err)
	}
	require.NoError(t, os.Remove(provider))
	_, err = ensure()
	require.ErrorContains(t, err, versiondispatch.EnvNoNetwork)
	require.Equal(t, tags, strings.Fields(readTestFile(t, builds)))
}
