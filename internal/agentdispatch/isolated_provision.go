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
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/executableimage"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/version"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

const (
	isolatedBridgeBinEnv = "AL_ISOLATED_BRIDGE_BIN"
	isolatedDockerHost   = "DOCKER_HOST"
	// isolatedMaxArtifactBytes bounds downloads and extraction; Muse is the largest.
	isolatedMaxArtifactBytes = int64(1 << 30)
	isolatedProbeTimeout     = 5 * time.Second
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

// isolatedImage identifies a locally built provider image by its immutable ID.
type isolatedImage struct {
	ImageID         string
	ProviderVersion string
	ProviderSHA256  string
	Arch            string
	DaemonID        string
}

type isolatedDockerInfo struct {
	Arch     string
	DaemonID string
}

// ensureIsolatedProviderImage builds missing layers for the Docker daemon's architecture.
func ensureIsolatedProviderImage(ctx context.Context, env []string, agent, alVersion string) (isolatedImage, error) {
	info, err := localDockerInfo(ctx, env)
	if err != nil {
		return isolatedImage{}, err
	}
	arch := info.Arch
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
	baseTag := "al-isolated-base:" + sha256Hex([]byte(arch+"\n"+isolatedBaseDockerfile))
	baseID, err := ensureDockerImage(ctx, env, baseTag, func() error {
		if versiondispatch.NoNetwork() {
			return fmt.Errorf("isolated base image %s is not built locally and %s is set", baseTag, versiondispatch.EnvNoNetwork)
		}
		return dockerBuild(ctx, env, baseTag, arch, isolatedBaseDockerfile, "", nil)
	})
	if err != nil {
		return isolatedImage{}, err
	}

	// BuildKit treats a local ID in FROM as a registry reference. Use the
	// base tag there and include its resolved ID in the provider tag.
	dockerfile := fmt.Sprintf("FROM %s\nCOPY --chmod=0755 %s al /opt/al/bin/\n", baseTag, agent)
	image := isolatedImage{ProviderVersion: artifact.Version, ProviderSHA256: artifact.SHA256, Arch: arch, DaemonID: info.DaemonID}
	tag := "al-isolated-" + agent + ":" + sha256Hex([]byte(baseID+"\n"+artifact.SHA256+"\n"+bridgeSHA+"\n"+arch+"\n"+dockerfile))
	image.ImageID, err = ensureDockerImage(ctx, env, tag, func() error {
		cacheRoot, err := versiondispatch.CacheRoot()
		if err != nil {
			return err
		}
		provider, err := ensureIsolatedProviderBinary(ctx, isolatedHTTPClient, cacheRoot, agent, arch, artifact)
		if err != nil {
			return err
		}
		return dockerBuild(ctx, env, tag, arch, dockerfile, filepath.Dir(provider), map[string]string{agent: provider, "al": bridge})
	})
	if err != nil {
		return isolatedImage{}, err
	}
	return image, nil
}

func checkLocalDockerHost(raw string) error {
	host := strings.ToLower(strings.TrimSpace(raw))
	if strings.HasPrefix(host, "tcp://") || strings.HasPrefix(host, "ssh://") {
		return errors.New("isolated dispatch requires a local Docker daemon; DOCKER_HOST is remote")
	}
	return nil
}

func checkLocalDockerHostEnv(env []string) error {
	if env == nil {
		return checkLocalDockerHost(os.Getenv(isolatedDockerHost))
	}
	host, _ := clients.GetEnv(env, isolatedDockerHost)
	return checkLocalDockerHost(host)
}

func normalizeDockerArch(raw string) (string, error) {
	switch raw {
	case "x86_64", isolatedArchAMD64:
		return isolatedArchAMD64, nil
	case "aarch64", isolatedArchARM64:
		return isolatedArchARM64, nil
	}
	return "", fmt.Errorf("isolated dispatch does not support Docker daemon architecture %q", raw)
}

func checkSupportedLinuxDockerSecurity(goos, securityOptions string) error {
	if goos != isolatedOSLinux {
		return nil
	}
	for _, opt := range strings.Fields(securityOptions) {
		if opt == "name=rootless" || strings.HasPrefix(opt, "name=rootless,") ||
			opt == "name=userns" || strings.HasPrefix(opt, "name=userns,") {
			return fmt.Errorf("isolated dispatch does not support %s Linux Docker daemons because host UIDs do not match the non-root container user; use standard local Docker Engine", opt)
		}
	}
	return nil
}

func localDockerInfo(ctx context.Context, env []string) (isolatedDockerInfo, error) {
	out, err := runDocker(ctx, env, nil, "info", "--format", "{{.Architecture}}\n{{.ID}}\n{{range .SecurityOptions}}{{.}} {{end}}")
	if err != nil {
		return isolatedDockerInfo{}, err
	}
	lines := strings.Split(out, "\n")
	arch, err := normalizeDockerArch(strings.TrimSpace(lines[0]))
	if err != nil {
		return isolatedDockerInfo{}, err
	}
	var daemonID, secOpts string
	if len(lines) >= 2 {
		daemonID = strings.TrimSpace(lines[1])
	}
	if daemonID == "" {
		return isolatedDockerInfo{}, errors.New("docker info returned an empty daemon ID")
	}
	if len(lines) >= 3 {
		secOpts = strings.TrimSpace(lines[2])
	}
	if err := checkSupportedLinuxDockerSecurity(runtime.GOOS, secOpts); err != nil {
		return isolatedDockerInfo{}, err
	}
	return isolatedDockerInfo{Arch: arch, DaemonID: daemonID}, nil
}

// probeIsolatedSandbox reports whether isolated dispatch can reach a supported
// local Docker daemon.
func probeIsolatedSandbox(ctx context.Context, env []string) CapabilityOption {
	ctx, cancel := context.WithTimeout(ctx, isolatedProbeTimeout)
	defer cancel()
	if _, err := localDockerInfo(ctx, env); err != nil {
		return CapabilityOption{Reason: "isolated dispatch requires a reachable local Docker daemon: " + err.Error()}
	}
	return CapabilityOption{Supported: true}
}

func localDockerDaemonID(ctx context.Context, env []string) (string, error) {
	out, err := runDocker(ctx, env, nil, "info", "--format", "{{.ID}}")
	if err != nil {
		return "", err
	}
	if out == "" {
		return "", errors.New("docker info returned an empty daemon ID")
	}
	return out, nil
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
	if versiondispatch.NoNetwork() {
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
func ensureDockerImage(ctx context.Context, env []string, tag string, build func() error) (string, error) {
	lookup := func() (string, error) {
		out, err := runDocker(ctx, env, nil, "image", "ls", "-q", "--no-trunc", "--filter", "reference="+tag)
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

// dockerBuild builds for linux/arch on the current context's built-in docker
// builder, so a selected docker-container or remote buildx builder cannot
// bypass the inspected daemon's image store. Large build contexts stay beside
// the cached provider, off the system temp volume.
func dockerBuild(ctx context.Context, env []string, tag, arch, dockerfile, parent string, files map[string]string) error {
	builder, err := runDocker(ctx, env, nil, "context", "show")
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(parent, ".build-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for name, src := range files {
		if err := copyBuildFile(src, filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	_, err = runDocker(ctx, env, strings.NewReader(dockerfile), "build", "--quiet", "--tag", tag, "--file", "-",
		"--builder", builder, "--platform", "linux/"+arch, dir)
	return err
}

func copyBuildFile(src, dst string) error {
	in, err := fsutil.OpenRegularFile(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst) // #nosec G304 -- fixed filenames in a private build context.
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

func runDocker(ctx context.Context, env []string, stdin io.Reader, args ...string) (string, error) {
	if err := checkLocalDockerHostEnv(env); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "docker", args...) // #nosec G204 -- fixed Docker commands with Agent Layer-built arguments.
	cmd.WaitDelay = time.Second
	if env != nil {
		cmd.Env = env
	}
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = stdin, &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}
