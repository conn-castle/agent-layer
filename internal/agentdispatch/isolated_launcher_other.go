//go:build !linux

package agentdispatch

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
)

func isolatedUnsupported() *ExitError {
	return exitError(ExitUnavailable, fmt.Sprintf("isolated dispatch requires Linux Bubblewrap; unsupported on %s", runtime.GOOS))
}

func probeIsolatedSandbox(context.Context, func(string) (string, error)) CapabilityOption {
	return CapabilityOption{Reason: isolatedUnsupported().Message}
}

func validateIsolatedStartPrereqs(string, string, func(string) (string, error)) error {
	return isolatedUnsupported()
}

func prepareIsolatedLaunch(_ context.Context, spec isolatedLaunchSpec) (*exec.Cmd, func() error, error) {
	_ = spec.dialContext // Only the Linux launcher dials.
	return nil, nil, isolatedUnsupported()
}

func runIsolatedLaunch(ctx context.Context, _ isolatedLaunchSpec) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("isolated dispatch requires Linux Bubblewrap; unsupported on %s", runtime.GOOS)
}

// RunIsolatedBridge serves IsolatedBridgeCommand by failing closed on
// non-Linux platforms without Bubblewrap isolation.
func RunIsolatedBridge([]string) int {
	_, _ = fmt.Fprintf(os.Stderr, "isolated dispatch bridge requires Linux; unsupported on %s\n", runtime.GOOS)
	return 1
}
