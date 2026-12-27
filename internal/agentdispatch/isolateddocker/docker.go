// Package isolateddocker creates isolated dispatch containers on the local
// Docker daemon, removes them and proves their absence. Callers own run
// locking, durable records and termination decisions.
package isolateddocker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
)

const (
	// opTimeout bounds each container operation. The operations accept no
	// context because cleanup must still run after its dispatch is cancelled.
	opTimeout  = 30 * time.Second
	hostEnv    = "DOCKER_HOST"
	runIDLabel = "al.run_id"
)

// CheckLocalHost rejects a DOCKER_HOST in env that names a remote daemon.
// A nil env means the current process environment.
func CheckLocalHost(env []string) error {
	host := os.Getenv(hostEnv)
	if env != nil {
		host, _ = clients.GetEnv(env, hostEnv)
	}
	host = strings.ToLower(strings.TrimSpace(host))
	if strings.HasPrefix(host, "tcp://") || strings.HasPrefix(host, "ssh://") {
		return errors.New("isolated dispatch requires a local Docker daemon; DOCKER_HOST is remote")
	}
	return nil
}

// Run executes one docker command against the local daemon and returns its
// trimmed stdout. A nil env means the current process environment.
func Run(ctx context.Context, env []string, stdin io.Reader, args ...string) (string, error) {
	if err := CheckLocalHost(env); err != nil {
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

// Create runs a docker create command and returns the container ID. A failed
// create can still leave a container behind, so callers must clean up.
func Create(env, args []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	out, err := Run(ctx, env, nil, args...)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	if len(fields) != 1 {
		return "", fmt.Errorf("docker create returned unexpected container ID %q", out)
	}
	return fields[0], nil
}

// RemoveNamed forcibly removes the container with this exact name, if any.
func RemoveNamed(env []string, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	return remove(ctx, env, "name=^/"+name+"$")
}

// RunLabel is the label every container of a run must carry for
// RunContainers to find it.
func RunLabel(runID string) string {
	return runIDLabel + "=" + runID
}

// RunContainers identifies every container labelled for one run on the daemon
// that created them. Its methods fail unless that daemon answers.
type RunContainers struct {
	Env      []string
	DaemonID string
	RunID    string
}

// Remove forcibly removes the run's containers.
func (c RunContainers) Remove() error {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	if err := c.verifyDaemon(ctx); err != nil {
		return err
	}
	return remove(ctx, c.Env, c.filter())
}

// VerifyAbsent returns nil only when the originating daemon confirms that none
// of the run's containers remain.
func (c RunContainers) VerifyAbsent() error {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	if err := c.verifyDaemon(ctx); err != nil {
		return err
	}
	ids, err := list(ctx, c.Env, c.filter())
	if err != nil {
		return err
	}
	if len(ids) != 0 {
		return fmt.Errorf("isolated containers for run %s are still present: %s", c.RunID, strings.Join(ids, ", "))
	}
	return nil
}

// RemoveAndVerify removes the run's containers, then verifies their absence.
func (c RunContainers) RemoveAndVerify() error {
	if err := c.Remove(); err != nil {
		return err
	}
	return c.VerifyAbsent()
}

func (c RunContainers) filter() string {
	return "label=" + RunLabel(c.RunID)
}

func (c RunContainers) verifyDaemon(ctx context.Context) error {
	if c.RunID == "" || c.DaemonID == "" {
		return fmt.Errorf("cannot identify isolated containers for run %q on Docker daemon %q", c.RunID, c.DaemonID)
	}
	active, err := Run(ctx, c.Env, nil, "info", "--format", "{{.ID}}")
	if err != nil {
		return err
	}
	if active != c.DaemonID {
		return fmt.Errorf("isolated container for run %s belongs to Docker daemon %q, but active daemon is %q", c.RunID, c.DaemonID, active)
	}
	return nil
}

func list(ctx context.Context, env []string, filter string) ([]string, error) {
	out, err := Run(ctx, env, nil, "ps", "-a", "-q", "--no-trunc", "--filter", filter)
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

// remove forcibly removes the containers matching filter. When docker rm fails
// (e.g. due to a concurrent remover), absence is verified strictly through
// structured docker ps output rather than English stderr text.
func remove(ctx context.Context, env []string, filter string) error {
	ids, err := list(ctx, env, filter)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	args := append([]string{"rm", "-f"}, ids...)
	if _, rmErr := Run(ctx, env, nil, args...); rmErr != nil {
		remaining, listErr := list(ctx, env, filter)
		if listErr == nil && len(remaining) == 0 {
			return nil
		}
		return errors.Join(rmErr, listErr)
	}
	return nil
}
