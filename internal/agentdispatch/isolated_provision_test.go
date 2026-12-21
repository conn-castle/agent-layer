package agentdispatch

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

func TestIsolatedManifestComplete(t *testing.T) {
	hexDigest := regexp.MustCompile(`^[0-9a-f]{64}$`)
	agents := []string{AgentClaude, AgentCodex, AgentAntigravity, AgentGrok, AgentMuse}
	if len(isolatedManifest) != len(agents)*2 {
		t.Fatalf("manifest has %d entries, want %d", len(isolatedManifest), len(agents)*2)
	}
	for _, agent := range agents {
		for _, arch := range []string{"amd64", "arm64"} {
			a, ok := isolatedManifest[isolatedArtifactKey{agent, arch}]
			if !ok || a.Version == "" || !strings.HasPrefix(a.URL, "https://") || !hexDigest.MatchString(a.SHA256) {
				t.Errorf("%s/%s: invalid entry %+v", agent, arch, a)
			}
			if a.TarMember != "" && (path.Clean(a.TarMember) != a.TarMember || path.IsAbs(a.TarMember) || strings.HasPrefix(a.TarMember, "..")) {
				t.Errorf("%s/%s: unsafe tar member %q", agent, arch, a.TarMember)
			}
		}
	}
}

func TestEnsureIsolatedProviderBinary(t *testing.T) {
	var tgz bytes.Buffer
	gz := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "pkg/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	_ = tw.WriteHeader(&tar.Header{Name: "./pkg/bin/tool", Typeflag: tar.TypeReg, Mode: 0o644, Size: 4})
	_, _ = tw.Write([]byte("tool"))
	_ = tw.Close()
	_ = gz.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tgz" {
			_, _ = w.Write(tgz.Bytes())
			return
		}
		_, _ = w.Write([]byte("raw-binary"))
	}))
	defer server.Close()
	raw := isolatedArtifact{Version: "1", URL: server.URL + "/raw", SHA256: sha256Hex([]byte("raw-binary"))}
	archive := isolatedArtifact{Version: "1", URL: server.URL + "/tgz", SHA256: sha256Hex(tgz.Bytes()), TarMember: "pkg/bin/tool"}
	symlink := archive
	symlink.TarMember = "pkg/link"
	mismatch := raw
	mismatch.SHA256 = strings.Repeat("0", 64)

	for _, tc := range []struct {
		name, noNetwork, want, wantErr string
		artifact                       isolatedArtifact
	}{
		{name: "raw", artifact: raw, want: "raw-binary"},
		{name: "tar member", artifact: archive, want: "tool"},
		{name: "mismatch", artifact: mismatch, wantErr: "does not match"},
		{name: "symlink member", artifact: symlink, wantErr: "not a regular file"},
		{name: "no network", artifact: raw, noNetwork: "1", wantErr: versiondispatch.EnvNoNetwork},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(versiondispatch.EnvNoNetwork, tc.noNetwork)
			cacheRoot := t.TempDir()
			got, err := ensureIsolatedProviderBinary(context.Background(), server.Client(), cacheRoot, "tool", "amd64", tc.artifact)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if want := filepath.Join(cacheRoot, "isolated", "tool", "amd64", tc.artifact.SHA256, "tool"); err != nil || got != want {
				t.Fatalf("got %q, %v; want %q", got, err, want)
			}
			if data, _ := os.ReadFile(got); string(data) != tc.want { // #nosec G304 -- test cache path.
				t.Fatalf("content = %q, want %q", data, tc.want)
			}
			// A cache hit needs no network but still re-verifies raw binaries.
			t.Setenv(versiondispatch.EnvNoNetwork, "1")
			if _, err := ensureIsolatedProviderBinary(context.Background(), nil, cacheRoot, "tool", "amd64", tc.artifact); err != nil {
				t.Fatalf("cache hit: %v", err)
			}
			if err := os.WriteFile(got, []byte("tampered"), 0o755); err != nil { // #nosec G306 -- executable fixture.
				t.Fatal(err)
			}
			_, err = ensureIsolatedProviderBinary(context.Background(), nil, cacheRoot, "tool", "amd64", tc.artifact)
			if (tc.artifact.TarMember == "") != (err != nil) {
				t.Fatalf("tampered cache hit error = %v", err)
			}
		})
	}
}

func TestNormalizeDockerArch(t *testing.T) {
	for raw, want := range map[string]string{"x86_64\n": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64", "riscv64": ""} {
		got, err := normalizeDockerArch(raw)
		if got != want || (want == "") != (err != nil) {
			t.Errorf("normalizeDockerArch(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, host := range []string{"tcp://10.0.0.1:2376", "ssh://user@host"} {
		t.Setenv("DOCKER_HOST", host)
		if _, err := localDockerArch(context.Background()); err == nil || !strings.Contains(err.Error(), "local Docker daemon") {
			t.Errorf("DOCKER_HOST=%s: error = %v", host, err)
		}
	}
}

func TestResolveIsolatedBridgeBinary(t *testing.T) {
	dir := t.TempDir()
	exe, plain := filepath.Join(dir, "al"), filepath.Join(dir, "plain")
	_ = os.WriteFile(exe, []byte("bridge"), 0o755) // #nosec G306 -- executable fixture.
	_ = os.WriteFile(plain, []byte("bridge"), 0o600)
	otherArch := map[string]string{"amd64": "arm64"}[runtime.GOARCH]
	if otherArch == "" {
		otherArch = "amd64"
	}
	t.Setenv(isolatedBridgeBinEnv, exe)
	if got, err := resolveIsolatedBridgeBinary(context.Background(), "dev", otherArch); err != nil || got != exe {
		t.Fatalf("override = %q, %v", got, err)
	}
	t.Setenv(isolatedBridgeBinEnv, plain)
	if _, err := resolveIsolatedBridgeBinary(context.Background(), "dev", otherArch); err == nil {
		t.Fatal("expected non-executable override error")
	}
	t.Setenv(isolatedBridgeBinEnv, "")
	_, err := resolveIsolatedBridgeBinary(context.Background(), "dev", otherArch)
	if err == nil || !strings.Contains(err.Error(), "GOARCH="+otherArch) || !strings.Contains(err.Error(), isolatedBridgeBinEnv) {
		t.Fatalf("dev build error = %v", err)
	}
}

const fakeDockerScript = `#!/bin/sh
state="$FAKE_DOCKER_STATE"
case "$1" in
info) echo aarch64 ;;
image) f="$state/$(echo "$5" | tr : _)"
  if [ -f "$f" ]; then cat "$f"; else echo "Error: No such image: $5" >&2; exit 1; fi ;;
build) f="$state/$(echo "$4" | tr : _)"
  cat > "$f.Dockerfile"; ls "$7" > "$f.context"
  echo "sha256:$(printf %s "$4" | cksum | cut -d' ' -f1)" > "$f"; echo "$4" >> "$state/builds" ;;
esac
`

func TestEnsureIsolatedProviderImageFakeDocker(t *testing.T) {
	bin, state, cacheRoot := t.TempDir(), t.TempDir(), t.TempDir()
	_ = os.WriteFile(filepath.Join(bin, "docker"), []byte(fakeDockerScript), 0o755) // #nosec G306 -- fake docker executable.
	_ = os.WriteFile(filepath.Join(bin, "al"), []byte("bridge"), 0o755)             // #nosec G306 -- executable fixture.
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DOCKER_STATE", state)
	t.Setenv("DOCKER_HOST", "")
	t.Setenv(versiondispatch.EnvCacheDir, cacheRoot)
	t.Setenv(isolatedBridgeBinEnv, filepath.Join(bin, "al"))

	key := isolatedArtifactKey{AgentClaude, "arm64"}
	saved := isolatedManifest[key]
	t.Cleanup(func() { isolatedManifest[key] = saved })
	isolatedManifest[key] = isolatedArtifact{Version: "9.9.9", URL: "https://invalid.example/claude", SHA256: sha256Hex([]byte("claude"))}
	cached := filepath.Join(cacheRoot, "isolated", AgentClaude, "arm64", isolatedManifest[key].SHA256, AgentClaude)
	_ = os.MkdirAll(filepath.Dir(cached), 0o750)
	_ = os.WriteFile(cached, []byte("claude"), 0o755) // #nosec G306 -- executable fixture.
	builds := func() string {
		data, _ := os.ReadFile(filepath.Join(state, "builds")) // #nosec G304 -- test state path.
		return string(data)
	}

	t.Setenv(versiondispatch.EnvNoNetwork, "1")
	if _, err := ensureIsolatedProviderImage(context.Background(), AgentClaude, "dev"); err == nil || !strings.Contains(err.Error(), "is not built locally") || builds() != "" {
		t.Fatalf("offline uncached base: err = %v, builds = %q", err, builds())
	}
	t.Setenv(versiondispatch.EnvNoNetwork, "")
	image, err := ensureIsolatedProviderImage(context.Background(), AgentClaude, "dev")
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	tags := strings.Fields(builds())
	if len(tags) != 2 || !strings.HasPrefix(tags[0], "al-isolated-base:") || !strings.HasPrefix(tags[1], "al-isolated-claude:") {
		t.Fatalf("builds = %q", tags)
	}
	provider := filepath.Join(state, strings.ReplaceAll(tags[1], ":", "_"))
	dockerfile, _ := os.ReadFile(provider + ".Dockerfile") // #nosec G304 -- test state path.
	contextFiles, _ := os.ReadFile(provider + ".context")  // #nosec G304 -- test state path.
	if !strings.Contains(string(dockerfile), "FROM "+tags[0]+"\nCOPY claude /opt/al/bin/claude\nCOPY al /opt/al/bin/al") || string(contextFiles) != "al\nclaude\n" {
		t.Fatalf("provider build Dockerfile = %q, context = %q", dockerfile, contextFiles)
	}
	want := isolatedImage{ImageID: image.ImageID, ProviderVersion: "9.9.9", ProviderSHA256: isolatedManifest[key].SHA256, Arch: "arm64"}
	if !strings.HasPrefix(image.ImageID, "sha256:") || image != want {
		t.Fatalf("image = %+v", image)
	}

	t.Setenv(versiondispatch.EnvNoNetwork, "1")
	again, err := ensureIsolatedProviderImage(context.Background(), AgentClaude, "dev")
	if err != nil || again != image || len(strings.Fields(builds())) != 2 {
		t.Fatalf("cache hit = %+v, %v, builds = %q", again, err, builds())
	}
}
