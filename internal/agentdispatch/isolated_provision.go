package agentdispatch

import (
	"archive/tar"
	"bytes"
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
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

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

// isolatedImage identifies a locally built provider image by its immutable ID.
type isolatedImage struct {
	ImageID         string
	ProviderVersion string
	ProviderSHA256  string
	Arch            string
}

// ensureIsolatedProviderImage builds missing layers for the Docker daemon's architecture.
func ensureIsolatedProviderImage(ctx context.Context, agent, alVersion string) (isolatedImage, error) {
	arch, err := localDockerArch(ctx)
	if err != nil {
		return isolatedImage{}, err
	}
	artifact, ok := isolatedManifest[isolatedArtifactKey{agent, arch}]
	if !ok {
		return isolatedImage{}, fmt.Errorf("isolated dispatch has no pinned %s binary for linux/%s", agent, arch)
	}
	bridge, err := resolveIsolatedBridgeBinary(ctx, alVersion, arch)
	if err != nil {
		return isolatedImage{}, err
	}
	bridgeSHA, err := imageSHA256(bridge)
	if err != nil {
		return isolatedImage{}, fmt.Errorf("hash isolated al bridge binary %s: %w", bridge, err)
	}
	baseTag := "al-isolated-base:" + sha256Hex([]byte(isolatedBaseDockerfile))
	baseID, err := ensureDockerImage(ctx, baseTag, func() error {
		if os.Getenv(versiondispatch.EnvNoNetwork) != "" {
			return fmt.Errorf("isolated base image %s is not built locally and %s is set", baseTag, versiondispatch.EnvNoNetwork)
		}
		return dockerBuild(ctx, baseTag, isolatedBaseDockerfile, "", nil)
	})
	if err != nil {
		return isolatedImage{}, err
	}

	image := isolatedImage{ProviderVersion: artifact.Version, ProviderSHA256: artifact.SHA256, Arch: arch}
	tag := "al-isolated-" + agent + ":" + sha256Hex([]byte(baseID+"\n"+artifact.SHA256+"\n"+bridgeSHA+"\n"+arch))
	image.ImageID, err = ensureDockerImage(ctx, tag, func() error {
		cacheRoot, err := versiondispatch.CacheRoot()
		if err != nil {
			return err
		}
		provider, err := ensureIsolatedProviderBinary(ctx, http.DefaultClient, cacheRoot, agent, arch, artifact)
		if err != nil {
			return err
		}
		// BuildKit treats a local ID in FROM as a registry reference. Use the
		// base tag there and include its resolved ID in the provider tag.
		dockerfile := fmt.Sprintf("FROM %s\nCOPY --chmod=0755 %s al /opt/al/bin/\n", baseTag, agent)
		return dockerBuild(ctx, tag, dockerfile, filepath.Dir(provider), map[string]string{agent: provider, "al": bridge})
	})
	if err != nil {
		return isolatedImage{}, err
	}
	return image, nil
}

func localDockerArch(ctx context.Context) (string, error) {
	host := strings.ToLower(strings.TrimSpace(os.Getenv("DOCKER_HOST")))
	if strings.HasPrefix(host, "tcp://") || strings.HasPrefix(host, "ssh://") {
		return "", errors.New("isolated dispatch requires a local Docker daemon; DOCKER_HOST is remote")
	}
	out, err := runDocker(ctx, nil, "info", "--format", "{{.Architecture}}")
	if err != nil {
		return "", err
	}
	switch out {
	case "x86_64", isolatedArchAMD64:
		return isolatedArchAMD64, nil
	case "aarch64", isolatedArchARM64:
		return isolatedArchARM64, nil
	}
	return "", fmt.Errorf("isolated dispatch does not support Docker daemon architecture %q", out)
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
	if runtime.GOOS == "linux" && runtime.GOARCH == targetArch {
		return executableimage.Self()
	}
	if !version.IsDev(alVersion) {
		return versiondispatch.EnsureCachedBinaryForPlatform(ctx, alVersion, "linux", targetArch, io.Discard)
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
			actual, err := imageSHA256(target)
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
	if os.Getenv(versiondispatch.EnvNoNetwork) != "" {
		return "", fmt.Errorf("isolated %s %s binary is not cached at %s and %s is set", agent, artifact.Version, target, versiondispatch.EnvNoNetwork)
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

func (a isolatedArtifact) downloadVerified(ctx context.Context, client *http.Client, dst io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return err
	}
	if req.URL.Scheme != "https" {
		return fmt.Errorf("isolated artifact URL must use HTTPS: %s", a.URL)
	}
	resp, err := client.Do(req) // #nosec G704 -- URLs come from the static isolated manifest.
	if err != nil {
		return fmt.Errorf("download %s: %w", a.URL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: unexpected status %s", a.URL, resp.Status)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(resp.Body, isolatedMaxArtifactBytes+1))
	if err != nil {
		return fmt.Errorf("download %s: %w", a.URL, err)
	}
	if n > isolatedMaxArtifactBytes {
		return fmt.Errorf("download %s exceeds %d bytes", a.URL, isolatedMaxArtifactBytes)
	}
	if actual := hex.EncodeToString(h.Sum(nil)); actual != a.SHA256 {
		return fmt.Errorf("download %s: SHA-256 %s does not match pinned %s", a.URL, actual, a.SHA256)
	}
	return nil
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
func ensureDockerImage(ctx context.Context, tag string, build func() error) (string, error) {
	inspect := func() (string, error) {
		return runDocker(ctx, nil, "image", "inspect", "--format", "{{.Id}}", tag)
	}
	id, err := inspect()
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "no such image") {
		if err := build(); err != nil {
			return "", fmt.Errorf("build isolated image %s: %w", tag, err)
		}
		id, err = inspect()
	}
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(id, "sha256:") {
		return "", fmt.Errorf("docker image inspect %s returned unexpected ID %q", tag, id)
	}
	return id, nil
}

// Keep large build contexts beside the cached provider, off the system temp volume.
func dockerBuild(ctx context.Context, tag, dockerfile, parent string, files map[string]string) error {
	dir, err := os.MkdirTemp(parent, ".build-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for name, src := range files {
		in, err := fsutil.OpenRegularFile(src)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		out, err := os.Create(filepath.Join(dir, name)) // #nosec G304 -- fixed filenames in a private build context.
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		if err := errors.Join(err, out.Close()); err != nil {
			return err
		}
	}
	_, err = runDocker(ctx, strings.NewReader(dockerfile), "build", "--quiet", "--tag", tag, "--file", "-", dir)
	return err
}

func runDocker(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...) // #nosec G204 -- fixed Docker commands with Agent Layer-built arguments.
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = stdin, &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}
