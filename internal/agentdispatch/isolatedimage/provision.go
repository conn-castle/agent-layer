// Package isolatedimage provisions pinned provider images on the local Docker daemon.
package isolatedimage

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolateddocker"
	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/executableimage"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/version"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

const (
	isolatedBridgeBinEnv = "AL_ISOLATED_BRIDGE_BIN"
	// isolatedMaxArtifactBytes bounds downloads and extraction; Muse is the largest.
	isolatedMaxArtifactBytes = int64(1 << 30)
)

// isolatedDownloadStall bounds how long a provider download may go without data.
var isolatedDownloadStall = 30 * time.Second

var errIsolatedDownloadStalled = errors.New("download stalled")

// isolatedHTTPClient refuses redirects that would leave HTTPS.
var isolatedHTTPClient = &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("refusing non-HTTPS redirect to %s", req.URL.Redacted())
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}}

// isolatedBaseDockerfile is the shared runtime layer for every provider image.
const isolatedBaseDockerfile = `FROM docker.io/library/debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 1000 agent \
 && useradd --uid 1000 --gid 1000 --home-dir /home/agent --create-home agent \
 && mkdir -p /workspace /run/al-isolated /run/al-session /opt/al/bin \
 && chown agent:agent /workspace /run/al-isolated /run/al-session
USER 1000:1000
WORKDIR /workspace
`

// Image identifies a locally built provider image by its immutable ID.
type Image struct {
	ImageID         string
	ProviderVersion string
	ProviderSHA256  string
	Arch            string
	DaemonID        string
}

// Ensure builds missing layers for the Docker daemon's architecture.
func Ensure(ctx context.Context, env []string, agent, alVersion string) (Image, error) {
	docker := isolateddocker.CLI{Env: env}
	info, err := docker.Info(ctx)
	if err != nil {
		return Image{}, err
	}
	arch := info.Arch
	artifact, ok := isolatedManifest[isolatedArtifactKey{agent, arch}]
	if !ok {
		return Image{}, fmt.Errorf("isolated dispatch has no pinned %s binary for linux/%s", agent, arch)
	}
	bridge, err := resolveIsolatedBridgeBinary(ctx, alVersion, arch)
	if err != nil {
		return Image{}, err
	}
	bridgeSHA, err := fsutil.SHA256File(bridge)
	if err != nil {
		return Image{}, fmt.Errorf("hash isolated al bridge binary %s: %w", bridge, err)
	}
	baseTag := fmt.Sprintf("al-isolated-base:%x", sha256.Sum256([]byte(arch+"\n"+isolatedBaseDockerfile)))
	baseID, err := ensureDockerImage(ctx, docker, baseTag, func() error {
		if alenv.NoNetwork() {
			return fmt.Errorf("isolated base image %s is not built locally and %s is set", baseTag, alenv.EnvNoNetwork)
		}
		return docker.Build(ctx, baseTag, arch, isolatedBaseDockerfile, "", nil)
	})
	if err != nil {
		return Image{}, err
	}

	// BuildKit treats a local ID in FROM as a registry reference. Use the
	// base tag there and include its resolved ID in the provider tag.
	dockerfile := fmt.Sprintf("FROM %s\nCOPY --chmod=0755 %s al /opt/al/bin/\n", baseTag, agent)
	image := Image{ProviderVersion: artifact.Version, ProviderSHA256: artifact.SHA256, Arch: arch, DaemonID: info.DaemonID}
	key := baseID + "\n" + artifact.SHA256 + "\n" + bridgeSHA + "\n" + arch + "\n" + dockerfile
	tag := fmt.Sprintf("al-isolated-%s:%x", agent, sha256.Sum256([]byte(key)))
	image.ImageID, err = ensureDockerImage(ctx, docker, tag, func() error {
		cacheRoot, err := versiondispatch.CacheRoot()
		if err != nil {
			return err
		}
		provider, err := ensureIsolatedProviderBinary(ctx, isolatedHTTPClient, cacheRoot, agent, arch, artifact)
		if err != nil {
			return err
		}
		return docker.Build(ctx, tag, arch, dockerfile, filepath.Dir(provider), map[string]string{agent: provider, "al": bridge})
	})
	if err != nil {
		return Image{}, err
	}
	return image, nil
}

// resolveIsolatedBridgeBinary returns a Linux al binary for targetArch.
func resolveIsolatedBridgeBinary(ctx context.Context, alVersion, targetArch string) (string, error) {
	if override := strings.TrimSpace(os.Getenv(isolatedBridgeBinEnv)); override != "" {
		info, err := os.Stat(override) // #nosec G703 -- developer-selected bridge binary; only validated and copied into a local image.
		if err == nil {
			err = fsutil.RequireExecutable(override, info)
		}
		if err != nil {
			return "", fmt.Errorf("%s=%s must name an executable regular file: %w", isolatedBridgeBinEnv, override, err)
		}
		return override, nil
	}
	if runtime.GOOS == isolatedOSLinux && runtime.GOARCH == targetArch {
		return executableimage.Self()
	}
	if !version.IsDev(alVersion) {
		return versiondispatch.EnsureCachedBinaryForPlatform(ctx, alVersion, isolatedOSLinux, targetArch, io.Discard)
	}
	return "", fmt.Errorf("isolated dispatch needs a linux/%[1]s al binary, which a development build cannot download; build one with `CGO_ENABLED=0 GOOS=linux GOARCH=%[1]s go build -o <path> ./cmd/al` and set %[2]s=<path>", targetArch, isolatedBridgeBinEnv)
}

// ensureIsolatedProviderBinary returns the verified provider executable from
// <cacheRoot>/isolated/<agent>/<arch>/<sha256>/<agent>, downloading it when absent.
func ensureIsolatedProviderBinary(ctx context.Context, client *http.Client, cacheRoot, agent, arch string, artifact isolatedArtifact) (string, error) {
	dir := filepath.Join(cacheRoot, "isolated", agent, arch, artifact.SHA256)
	target := filepath.Join(dir, agent)
	if info, err := os.Lstat(target); err == nil {
		if err := fsutil.RequireExecutable(target, info); err != nil {
			return "", fmt.Errorf("cached isolated %s binary %s is unusable: %w", agent, target, err)
		}
		// Extracted members are only committed after their archive verified.
		if artifact.TarMember == "" {
			actual, err := fsutil.SHA256File(target)
			if err != nil {
				return "", err
			}
			if actual != artifact.SHA256 {
				return "", fmt.Errorf("%s SHA-256 %s does not match pinned %s", target, actual, artifact.SHA256)
			}
		}
		return target, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("check cached isolated %s binary %s: %w", agent, target, err)
	}
	if alenv.NoNetwork() {
		return "", fmt.Errorf("isolated %s %s binary is not cached at %s and %s is set", agent, artifact.Version, target, alenv.EnvNoNetwork)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil { // #nosec G301 -- user cache directory holding executables copied into local images.
		return "", fmt.Errorf("create isolated cache directory: %w", err)
	}
	err := fsutil.WriteFileAtomicFunc(target, 0o755, func(dst io.Writer) error {
		if artifact.TarMember == "" {
			return artifact.downloadVerified(ctx, client, dst)
		}
		// Verify the entire archive before decompressing the selected member.
		archive, err := os.CreateTemp(dir, ".download-*")
		if err != nil {
			return err
		}
		defer func() { _ = archive.Close(); _ = os.Remove(archive.Name()) }()
		if err := artifact.downloadVerified(ctx, client, archive); err != nil {
			return err
		}
		if _, err := archive.Seek(0, io.SeekStart); err != nil {
			return err
		}
		return extractTarMember(archive, artifact.TarMember, dst)
	})
	if err != nil {
		return "", err
	}
	return target, nil
}

// downloadVerified streams the artifact into dst, failing if no data arrives
// for isolatedDownloadStall or the bytes do not match the pinned SHA-256.
func (a isolatedArtifact) downloadVerified(ctx context.Context, client *http.Client, dst io.Writer) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := time.AfterFunc(isolatedDownloadStall, func() { cancel(errIsolatedDownloadStalled) })
	defer stall.Stop()
	fail := func(err error) error {
		if cause := context.Cause(ctx); errors.Is(cause, errIsolatedDownloadStalled) {
			err = fmt.Errorf("%w: no data for %s", cause, isolatedDownloadStall)
		}
		return fmt.Errorf("download %s: %w", a.URL, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return err
	}
	if req.URL.Scheme != "https" {
		return fmt.Errorf("isolated artifact URL must use HTTPS: %s", a.URL)
	}
	resp, err := client.Do(req) // #nosec G704 -- URLs come from the static isolated manifest.
	if err != nil {
		return fail(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: unexpected status %s", a.URL, resp.Status)
	}
	h := sha256.New()
	body := stallResetReader{r: resp.Body, timer: stall}
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(body, isolatedMaxArtifactBytes+1))
	if err != nil {
		return fail(err)
	}
	if n > isolatedMaxArtifactBytes {
		return fmt.Errorf("download %s exceeds %d bytes", a.URL, isolatedMaxArtifactBytes)
	}
	if actual := hex.EncodeToString(h.Sum(nil)); actual != a.SHA256 {
		// Cancellation closes the connection, and the server's reply to that can
		// end the truncated body with a clean EOF instead of a read error.
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		return fmt.Errorf("download %s: SHA-256 %s does not match pinned %s", a.URL, actual, a.SHA256)
	}
	return nil
}

type stallResetReader struct {
	r     io.Reader
	timer *time.Timer
}

func (s stallResetReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.timer.Reset(isolatedDownloadStall)
	}
	return n, err
}

// extractTarMember copies the single regular file named member from a .tar.gz.
func extractTarMember(r io.Reader, member string, dst io.Writer) error {
	if !fs.ValidPath(member) {
		return fmt.Errorf("invalid archive member %q", member)
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("archive member %q not found", member)
		}
		if err != nil {
			return err
		}
		if strings.TrimPrefix(hdr.Name, "./") != member {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return fmt.Errorf("archive member %q is not a regular file", member)
		}
		if hdr.Size > isolatedMaxArtifactBytes {
			return fmt.Errorf("member %q exceeds %d bytes", member, isolatedMaxArtifactBytes)
		}
		_, err = io.CopyN(dst, tr, hdr.Size)
		return err
	}
}

// ensureDockerImage builds only on a confirmed miss and returns the immutable ID.
func ensureDockerImage(ctx context.Context, docker isolateddocker.CLI, tag string, build func() error) (string, error) {
	lookup := func() (string, error) {
		out, err := docker.Run(ctx, nil, "image", "ls", "-q", "--no-trunc", "--filter", "reference="+tag)
		if err != nil {
			return "", err
		}
		lines := strings.Fields(out)
		if len(lines) == 0 {
			return "", nil
		}
		return lines[0], nil
	}
	id, err := lookup()
	if err != nil {
		return "", err
	}
	if id == "" {
		if err := build(); err != nil {
			return "", fmt.Errorf("build isolated image %s: %w", tag, err)
		}
		id, err = lookup()
		if err != nil {
			return "", err
		}
	}
	if !strings.HasPrefix(id, "sha256:") {
		return "", fmt.Errorf("docker image ls %s returned unexpected ID %q", tag, id)
	}
	return id, nil
}
