// Package isolateddocker manages local containers for isolated dispatch runs.
// Dispatch owns locking, durable records and termination decisions.
package isolateddocker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Cleanup must still run after dispatch cancellation.
const opTimeout = 30 * time.Second

// CLI runs Docker in the selected local environment and returns trimmed stdout.
type CLI func(ctx context.Context, args ...string) (string, error)

// Create returns the container ID. Even a failed create can leave a container.
func (docker CLI) Create(args []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	out, err := docker(ctx, args...)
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
	active, err := c.Docker(ctx, "info", "--format", "{{.ID}}")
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
	out, err := docker(ctx, "ps", "-a", "-q", "--no-trunc", "--filter", filter)
	return strings.Fields(out), err
}

func (docker CLI) remove(ctx context.Context, filter string) error {
	ids, err := docker.list(ctx, filter)
	if err != nil || len(ids) == 0 {
		return err
	}
	args := append([]string{"rm", "-f"}, ids...)
	if _, err := docker(ctx, args...); err != nil {
		// A concurrent remover can win. Trust only a successful empty listing.
		remaining, listErr := docker.list(ctx, filter)
		if listErr != nil || len(remaining) != 0 {
			return errors.Join(err, listErr)
		}
	}
	return nil
}
