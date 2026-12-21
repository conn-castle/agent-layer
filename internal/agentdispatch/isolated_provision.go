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
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/conn-castle/agent-layer/internal/executableimage"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/version"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

const (
	// isolatedBridgeBinEnv names a prebuilt Linux al binary for development
	// builds that cannot reuse themselves or download a release.
	isolatedBridgeBinEnv = "AL_ISOLATED_BRIDGE_BIN"
	// isolatedMaxArtifactBytes bounds downloads and extraction; Muse is the largest.
	isolatedMaxArtifactBytes = int64(1 << 30)
	isolatedBinDir           = "/opt/al/bin"
)

// isolatedBaseDockerfile is the shared runtime layer for every provider image.
const isolatedBaseDockerfile = `FROM docker.io/library/debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 1000 agent \
 && useradd --uid 1000 --gid 1000 --home-dir /home/agent --create-home agent \
 && mkdir -p /workspace /run/al-isolated /run/al-session ` + isolatedBinDir + ` \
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

// ensureIsolatedProviderImage returns the local image for agent on the local
// Docker daemon's architecture, building the base and provider layers only
// when their content-addressed tags are missing.
func ensureIsolatedProviderImage(ctx context.Context, agent, alVersion string) (isolatedImage, error) {
	arch, err := localDockerArch(ctx)
	if err != nil {
		return isolatedImage{}, err
	}
	artifact, ok := isolatedManifest[isolatedArtifactKey{Agent: agent, Arch: arch}]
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
		dir, err := os.MkdirTemp("", "al-isolated-base-*")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		return dockerBuild(ctx, baseTag, isolatedBaseDockerfile, dir)
	})
	if err != nil {
		return isolatedImage{}, err
	}

	image := isolatedImage{ProviderVersion: artifact.Version, ProviderSHA256: artifact.SHA256, Arch: arch}
	tag := "al-isolated-" + agent + ":" + sha256Hex([]byte(strings.Join([]string{baseID, artifact.SHA256, bridgeSHA, arch}, "\n")))
	image.ImageID, err = ensureDockerImage(ctx, tag, func() error {
		cacheRoot, err := versiondispatch.CacheRoot()
		if err != nil {
			return err
		}
		provider, err := ensureIsolatedProviderBinary(ctx, http.DefaultClient, cacheRoot, agent, arch, artifact)
		if err != nil {
			return err
		}
		// Build-context copies stay beside the cache so large binaries avoid a small /tmp.
		dir, err := os.MkdirTemp(filepath.Join(cacheRoot, "isolated"), ".build-*")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		if err := copyExecutable(provider, filepath.Join(dir, agent)); err != nil {
			return err
		}
		if err := copyExecutable(bridge, filepath.Join(dir, "al")); err != nil {
			return err
		}
		// BuildKit cannot resolve a local image ID in FROM (it tries to pull
		// docker.io/library/sha256:<id>), so use the content-addressed base tag;
		// baseID in the provider tag forces a rebuild whenever the base changes.
		dockerfile := fmt.Sprintf("FROM %s\nCOPY %s %s/%s\nCOPY al %s/al\n", baseTag, agent, isolatedBinDir, agent, isolatedBinDir)
		return dockerBuild(ctx, tag, dockerfile, dir)
	})
	if err != nil {
		return isolatedImage{}, err
	}
	return image, nil
}

// localDockerArch fails closed on remote daemons so credentials never leave
// the host, then reports the local daemon's normalized architecture.
func localDockerArch(ctx context.Context) (string, error) {
	host := strings.ToLower(strings.TrimSpace(os.Getenv("DOCKER_HOST")))
	if strings.HasPrefix(host, "tcp://") || strings.HasPrefix(host, "ssh://") {
		return "", fmt.Errorf("isolated dispatch requires a local Docker daemon; DOCKER_HOST=%s is remote", host)
	}
	out, err := runDocker(ctx, nil, "info", "--format", "{{.Architecture}}")
	if err != nil {
		return "", err
	}
	return normalizeDockerArch(out)
}

func normalizeDockerArch(raw string) (string, error) {
	switch strings.TrimSpace(raw) {
	case "x86_64", isolatedArchAMD64:
		return isolatedArchAMD64, nil
	case "aarch64", isolatedArchARM64:
		return isolatedArchARM64, nil
	}
	return "", fmt.Errorf("isolated dispatch does not support Docker daemon architecture %q", strings.TrimSpace(raw))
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
			if err := requireSHA256(target, artifact.SHA256); err != nil {
				return "", err
			}
		}
		return target, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("check cached isolated %s binary %s: %w", agent, target, err)
	}
	if os.Getenv(versiondispatch.EnvNoNetwork) != "" {
		return "", fmt.Errorf("isolated %s %s binary is not cached at %s and %s is set", agent, artifact.Version, target, versiondispatch.EnvNoNetwork)
	}
	if !strings.HasPrefix(artifact.URL, "https://") {
		return "", fmt.Errorf("isolated %s artifact URL must use HTTPS: %s", agent, artifact.URL)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil { // #nosec G301 -- user cache directory holding executables copied into local images.
		return "", fmt.Errorf("create isolated cache directory: %w", err)
	}
	download, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = download.Close(); _ = os.Remove(download.Name()) }()
	if err := downloadVerified(ctx, client, artifact.URL, artifact.SHA256, download); err != nil {
		return "", err
	}
	staged := download
	if artifact.TarMember != "" {
		if staged, err = os.CreateTemp(dir, ".extract-*"); err != nil {
			return "", err
		}
		defer func() { _ = staged.Close(); _ = os.Remove(staged.Name()) }()
		if _, err := download.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		if err := extractTarMember(download, artifact.TarMember, staged); err != nil {
			return "", fmt.Errorf("extract %s from %s: %w", artifact.TarMember, artifact.URL, err)
		}
	}
	if err := staged.Chmod(0o755); err != nil { // #nosec G302 -- provider executable.
		return "", err
	}
	if err := staged.Sync(); err != nil {
		return "", err
	}
	if err := staged.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(staged.Name(), target); err != nil {
		return "", fmt.Errorf("commit isolated %s binary: %w", agent, err)
	}
	return target, nil
}

// downloadVerified streams url into dst and requires its exact SHA-256.
func downloadVerified(ctx context.Context, client *http.Client, url, expected string, dst io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req) // #nosec G704 -- URLs come from the static isolated manifest.
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: unexpected status %s", url, resp.Status)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(resp.Body, isolatedMaxArtifactBytes+1))
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	if n > isolatedMaxArtifactBytes {
		return fmt.Errorf("download %s exceeds %d bytes", url, isolatedMaxArtifactBytes)
	}
	if actual := hex.EncodeToString(h.Sum(nil)); actual != expected {
		return fmt.Errorf("download %s: SHA-256 %s does not match pinned %s", url, actual, expected)
	}
	return nil
}

// extractTarMember copies the single regular file named member from a .tar.gz.
func extractTarMember(r io.Reader, member string, dst io.Writer) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("member not found")
		}
		if err != nil {
			return err
		}
		if path.Clean(hdr.Name) != member {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return fmt.Errorf("member is not a regular file (type %q)", hdr.Typeflag)
		}
		n, err := io.Copy(dst, io.LimitReader(tr, isolatedMaxArtifactBytes+1))
		if err == nil && n > isolatedMaxArtifactBytes {
			err = fmt.Errorf("member exceeds %d bytes", isolatedMaxArtifactBytes)
		}
		return err
	}
}

func requireSHA256(file, expected string) error {
	actual, err := imageSHA256(file)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("%s SHA-256 %s does not match pinned %s", file, actual, expected)
	}
	return nil
}

func copyExecutable(src, dst string) error {
	in, err := fsutil.OpenRegularFile(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755) // #nosec G302,G304 -- fresh file in a private build context.
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Chmod(0o755); err != nil { // #nosec G302 -- executable copied into the image; COPY preserves this mode.
		_ = out.Close()
		return err
	}
	return out.Close()
}

// ensureDockerImage returns tag's image ID, running build first when the tag is absent.
func ensureDockerImage(ctx context.Context, tag string, build func() error) (string, error) {
	if id, ok, err := dockerImageID(ctx, tag); err != nil || ok {
		return id, err
	}
	if err := build(); err != nil {
		return "", fmt.Errorf("build isolated image %s: %w", tag, err)
	}
	id, ok, err := dockerImageID(ctx, tag)
	if err == nil && !ok {
		err = fmt.Errorf("isolated image %s is missing after build", tag)
	}
	return id, err
}

func dockerImageID(ctx context.Context, tag string) (string, bool, error) {
	out, err := runDocker(ctx, nil, "image", "inspect", "--format", "{{.Id}}", tag)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such image") {
			return "", false, nil
		}
		return "", false, err
	}
	id := strings.TrimSpace(out)
	if !strings.HasPrefix(id, "sha256:") {
		return "", false, fmt.Errorf("docker image inspect %s returned unexpected ID %q", tag, id)
	}
	return id, true, nil
}

func dockerBuild(ctx context.Context, tag, dockerfile, contextDir string) error {
	_, err := runDocker(ctx, strings.NewReader(dockerfile), "build", "--quiet", "--tag", tag, "--file", "-", contextDir)
	return err
}

func runDocker(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...) // #nosec G204 -- fixed docker subcommands with Agent Layer-built arguments.
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
