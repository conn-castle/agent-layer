// Package isolateddocker runs local Docker commands and manages containers for isolated dispatch runs.
// Dispatch owns locking, durable records and termination decisions.
package isolateddocker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/fsutil"
)

// Cleanup must still run after dispatch cancellation.
const opTimeout = 30 * time.Second

// CLI runs Docker with the selected environment. A nil Env inherits the process environment.
type CLI struct {
	Env []string
}

const dockerHost = "DOCKER_HOST"

// CheckLocal rejects remote Docker hosts before dispatch records launch intent.
func (docker CLI) CheckLocal() error {
	var raw string
	if docker.Env == nil {
		raw = os.Getenv(dockerHost)
	} else {
		raw, _ = clients.GetEnv(docker.Env, dockerHost)
	}
	host := strings.ToLower(strings.TrimSpace(raw))
	if strings.HasPrefix(host, "tcp://") || strings.HasPrefix(host, "ssh://") {
		return errors.New("isolated dispatch requires a local Docker daemon; DOCKER_HOST is remote")
	}
	return nil
}

// Run executes a local Docker command and returns trimmed stdout.
func (docker CLI) Run(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	if err := docker.CheckLocal(); err != nil {
		return "", err
	}
	if len(args) == 0 {
		return "", errors.New("missing Docker command")
	}
	cmd := exec.CommandContext(ctx, "docker", args...) // #nosec G204 -- fixed Docker commands with Agent Layer-built arguments.
	cmd.WaitDelay = time.Second
	cmd.Env = docker.Env
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = stdin, &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// Info identifies the supported local daemon used for a build.
type Info struct {
	Arch     string
	DaemonID string
}

func normalizeDockerArch(raw string) (string, error) {
	switch raw {
	case "x86_64", "amd64":
		return "amd64", nil
	case "aarch64", "arm64":
		return "arm64", nil
	}
	return "", fmt.Errorf("isolated dispatch does not support Docker daemon architecture %q", raw)
}

func checkSupportedLinuxDockerSecurity(securityOptions string) error {
	if runtime.GOOS != "linux" {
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

// Info checks daemon support and identifies its architecture and image store.
func (docker CLI) Info(ctx context.Context) (Info, error) {
	out, err := docker.Run(ctx, nil, "info", "--format", "{{.Architecture}}\n{{.ID}}\n{{range .SecurityOptions}}{{.}} {{end}}")
	if err != nil {
		return Info{}, err
	}
	lines := strings.Split(out, "\n")
	arch, err := normalizeDockerArch(strings.TrimSpace(lines[0]))
	if err != nil {
		return Info{}, err
	}
	var daemonID, secOpts string
	if len(lines) >= 2 {
		daemonID = strings.TrimSpace(lines[1])
	}
	if daemonID == "" {
		return Info{}, errors.New("docker info returned an empty daemon ID")
	}
	if len(lines) >= 3 {
		secOpts = strings.TrimSpace(lines[2])
	}
	if err := checkSupportedLinuxDockerSecurity(secOpts); err != nil {
		return Info{}, err
	}
	return Info{Arch: arch, DaemonID: daemonID}, nil
}

// Build creates a Linux image on the current context's built-in Docker
// builder, so a selected docker-container or remote buildx builder cannot
// bypass the inspected daemon's image store. Large build contexts stay beside
// the cached provider, off the system temp volume.
func (docker CLI) Build(ctx context.Context, tag, arch, dockerfile, parent string, files map[string]string) error {
	builder, err := docker.Run(ctx, nil, "context", "show")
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
	_, err = docker.Run(ctx, strings.NewReader(dockerfile), "build", "--quiet", "--tag", tag, "--file", "-",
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

// Create returns the container ID. Even a failed create can leave a container.
func (docker CLI) Create(args []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	out, err := docker.Run(ctx, nil, args...)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	if len(fields) != 1 {
		return "", fmt.Errorf("docker create returned unexpected container ID %q", out)
	}
	return fields[0], nil
}

// RemoveNamed removes only the named helper container.
func (docker CLI) RemoveNamed(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	return docker.remove(ctx, "name=^/"+name+"$")
}

// RunLabel identifies all containers for a run, including failed creates.
func RunLabel(runID string) string { return "al.run_id=" + runID }

// RunContainers identifies a run's containers on their originating daemon.
type RunContainers struct {
	Docker   CLI
	DaemonID string
	RunID    string
}

func (c RunContainers) verifiedFilter(ctx context.Context) (string, error) {
	if c.RunID == "" || c.DaemonID == "" {
		return "", fmt.Errorf("cannot identify isolated containers for run %q on Docker daemon %q", c.RunID, c.DaemonID)
	}
	active, err := c.Docker.Run(ctx, nil, "info", "--format", "{{.ID}}")
	if err != nil {
		return "", err
	}
	if active != c.DaemonID {
		return "", fmt.Errorf("isolated container for run %s belongs to Docker daemon %q, but active daemon is %q", c.RunID, c.DaemonID, active)
	}
	return "label=" + RunLabel(c.RunID), nil
}

// Remove forcibly removes the run's containers.
func (c RunContainers) Remove() error {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	filter, err := c.verifiedFilter(ctx)
	if err != nil {
		return err
	}
	return c.Docker.remove(ctx, filter)
}

// VerifyAbsent requires the originating daemon to confirm an empty list.
func (c RunContainers) VerifyAbsent() error {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	filter, err := c.verifiedFilter(ctx)
	if err != nil {
		return err
	}
	ids, err := c.Docker.list(ctx, filter)
	if err != nil {
		return err
	}
	if len(ids) != 0 {
		return fmt.Errorf("isolated containers for run %s are still present: %s", c.RunID, strings.Join(ids, ", "))
	}
	return nil
}

// RemoveAndVerify rechecks the daemon and run label after removal.
func (c RunContainers) RemoveAndVerify() error {
	if err := c.Remove(); err != nil {
		return err
	}
	return c.VerifyAbsent()
}

func (docker CLI) list(ctx context.Context, filter string) ([]string, error) {
	out, err := docker.Run(ctx, nil, "ps", "-a", "-q", "--no-trunc", "--filter", filter)
	return strings.Fields(out), err
}

func (docker CLI) remove(ctx context.Context, filter string) error {
	ids, err := docker.list(ctx, filter)
	if err != nil || len(ids) == 0 {
		return err
	}
	args := append([]string{"rm", "-f"}, ids...)
	if _, err := docker.Run(ctx, nil, args...); err != nil {
		// A concurrent remover can win. Trust only a successful empty listing.
		remaining, listErr := docker.list(ctx, filter)
		if listErr != nil || len(remaining) != 0 {
			return errors.Join(err, listErr)
		}
	}
	return nil
}
