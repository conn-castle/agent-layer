package agentdispatch

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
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

	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

func TestIsolatedManifestComplete(t *testing.T) {
	hexDigest := regexp.MustCompile(`^[0-9a-f]{64}$`)
	if len(isolatedManifest) != len(targetRegistry())*2 {
		t.Fatalf("manifest has %d entries", len(isolatedManifest))
	}
	for _, target := range targetRegistry() {
		pin := isolatedManifest[isolatedArtifactKey{target.Name, isolatedArchAMD64}].Version
		for _, arch := range []string{"amd64", "arm64"} {
			key := isolatedArtifactKey{target.Name, arch}
			a := isolatedManifest[key]
			if a.Version == "" || a.Version != pin || !strings.HasPrefix(a.URL, "https://") || !hexDigest.MatchString(a.SHA256) || (a.TarMember != "" && !fs.ValidPath(a.TarMember)) {
				t.Errorf("%v: invalid entry %+v", key, a)
			}
		}
		version, err := isolatedPinnedProviderVersion(target.Name)
		mustNoErr(t, err)
		_, err = providerVersionCompatibility(target.Name, version)
		mustNoErr(t, err)
		caps := isolatedCapabilities(target.Name)
		want := target.Name != AgentCodex
		if caps.Continue.Supported != want || caps.Fork.Supported != want || (!want && (caps.Continue.Reason == "" || caps.Fork.Reason == "")) {
			t.Errorf("%s isolated capabilities = %+v, want supported=%v", target.Name, caps, want)
		}
	}
	if version, err := parseProviderVersion(AgentMuse, "1.5.1-R11278.1"); err != nil || version != "1.5.1" {
		t.Errorf("Muse release parsed as %q, %v; want 1.5.1", version, err)
	}
}

func TestEnsureIsolatedProviderBinary(t *testing.T) {
	var tgz bytes.Buffer
	gz := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(gz)
	mustNoErr(t, tw.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}))
	mustNoErr(t, tw.WriteHeader(&tar.Header{Name: "dir/../tool", Size: 3}))
	_, _ = tw.Write([]byte("bad"))
	mustNoErr(t, tw.WriteHeader(&tar.Header{Name: "./pkg/tool", Size: 4}))
	_, _ = tw.Write([]byte("tool"))
	mustNoErr(t, tw.Close())
	mustNoErr(t, gz.Close())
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
	digest := sha256Hex(tgz.Bytes())
	for _, tc := range []struct{ name, path, sha, member, offline, want, wantErr string }{
		{"raw", "/", digest, "", "", tgz.String(), ""},
		{"archive", "/", digest, "pkg/tool", "", "tool", ""},
		{"mismatch", "/", strings.Repeat("0", 64), "", "", "", "does not match"},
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
			mustNoErr(t, err)
			if got != target || readTestFile(t, got) != tc.want {
				t.Fatalf("wrong cache path or contents at %q", got)
			}
			t.Setenv(versiondispatch.EnvNoNetwork, "1")
			_, err = fetch()
			mustNoErr(t, err)
			writeExecutable(t, got, "tampered")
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
	writeExecutable(t, exe, "bridge")
	t.Setenv(isolatedBridgeBinEnv, exe)
	if got, err := resolveIsolatedBridgeBinary(t.Context(), "dev", arch); err != nil || got != exe {
		t.Fatalf("override = %q, %v", got, err)
	}
	mustNoErr(t, os.Chmod(exe, 0o600))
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
	writeExecutable(t, filepath.Join(dir, "docker"), `#!/bin/sh
set -eu
cd "$AL_CACHE_DIR"
case "$1" in
info)
  if [ "${3:-}" = "{{.ID}}" ]; then echo "${DAEMON_ID:-daemon-1}"; else printf '%s\n%s\n%s\n' "$ARCH" "${DAEMON_ID:-daemon-1}" "${SEC_OPTS:-}"; fi ;;
context) echo desktop-linux ;;
image)
  tag="${6#reference=}"
  if [ "$2" = "ls" ] && [ -f "$tag" ]; then cat "$tag"; fi ;;
build) cat > "$4.Dockerfile"; echo "$7 $8 $9 ${10}" > "$4.flags"; ls "${11}" > "$4.context"
  echo "sha256:$4" > "$4"; echo "$4" >> builds ;;
esac
`)
	t.Setenv("PATH", testPath(dir))
	t.Setenv(versiondispatch.EnvCacheDir, dir)
	for _, host := range []string{"tcp://10.0.0.1:2376", "ssh://user@host"} {
		t.Setenv("DOCKER_HOST", host)
		if _, err := localDockerInfo(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "local Docker daemon") {
			t.Errorf("DOCKER_HOST=%s: error = %v", host, err)
		}
	}
	t.Setenv("DOCKER_HOST", "")
	for raw, want := range map[string]string{"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64", "riscv64": ""} {
		t.Setenv("ARCH", raw)
		if got, err := localDockerInfo(t.Context(), nil); got.Arch != want || (want == "") != (err != nil) {
			t.Errorf("architecture %q = %+v, %v; want %q", raw, got, err, want)
		}
	}
	for _, opt := range []string{"name=rootless", "name=userns"} {
		if err := checkSupportedLinuxDockerSecurity(isolatedOSLinux, "name=seccomp "+opt); err == nil {
			t.Errorf("linux %s should be rejected", opt)
		}
		if err := checkSupportedLinuxDockerSecurity("darwin", opt); err != nil {
			t.Errorf("darwin %s unexpected error: %v", opt, err)
		}
	}
	t.Setenv("ARCH", "aarch64")
	if runtime.GOOS == isolatedOSLinux {
		t.Setenv("SEC_OPTS", "name=seccomp name=rootless")
		if _, err := localDockerInfo(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "rootless") {
			t.Fatalf("expected rootless preflight error, got %v", err)
		}
		t.Setenv("SEC_OPTS", "")
	}
	t.Setenv(isolatedBridgeBinEnv, filepath.Join(dir, "al"))
	writeExecutable(t, filepath.Join(dir, "al"), "bridge")
	pin := isolatedManifest[isolatedArtifactKey{AgentCodex, "arm64"}]
	cached := filepath.Join(dir, "isolated", AgentCodex, "arm64", pin.SHA256, AgentCodex)
	writeTestFile(t, cached, "codex", 0o755)
	builds := filepath.Join(dir, "builds")
	writeTestFile(t, builds, "", 0o600)
	ensure := func() (isolatedImage, error) { return ensureIsolatedProviderImage(t.Context(), nil, AgentCodex, "dev") }

	t.Setenv(versiondispatch.EnvNoNetwork, "1")
	if _, err := ensure(); err == nil || !strings.Contains(err.Error(), "is not built locally") || readTestFile(t, builds) != "" {
		t.Fatalf("offline uncached base: %v", err)
	}
	t.Setenv(versiondispatch.EnvNoNetwork, "")
	image, err := ensure()
	mustNoErr(t, err)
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
	assertFileContains(t, provider+".Dockerfile", "FROM "+tags[0]+"\nCOPY --chmod=0755 codex al /opt/al/bin/\n")
	if got := readTestFile(t, provider+".context"); got != "al\ncodex\n" {
		t.Fatalf("provider context = %q", got)
	}
	if image != (isolatedImage{"sha256:" + tags[1], "0.179.0", pin.SHA256, "arm64", "daemon-1"}) {
		t.Fatalf("image = %+v", image)
	}
	t.Setenv(versiondispatch.EnvNoNetwork, "1")
	mustNoErr(t, os.Remove(cached))
	if again, err := ensure(); err != nil || again != image || len(strings.Fields(readTestFile(t, builds))) != 2 {
		t.Fatalf("cache hit = %+v, %v", again, err)
	}
}
