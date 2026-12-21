//go:build !linux

package agentdispatch

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
)

func probeIsolatedSandbox(_ context.Context, _ func(string) (string, error)) CapabilityOption {
	return CapabilityOption{
		Supported: false,
		Reason:    fmt.Sprintf("isolated sandbox requires Linux Bubblewrap; unsupported on %s", runtime.GOOS),
	}
}

func validateIsolatedStartPrereqs(_ string, _ string, _ func(string) (string, error)) error {
	return exitError(ExitUnavailable, fmt.Sprintf("isolated dispatch requires Linux Bubblewrap; unsupported on %s", runtime.GOOS))
}

func prepareIsolatedLaunchPlatform(ctx context.Context, spec isolatedLaunchSpec) (*exec.Cmd, func() error, error) {
	_ = spec.dialContext
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return nil, nil, exitError(ExitUnavailable, fmt.Sprintf("isolated dispatch requires Linux Bubblewrap; unsupported on %s", runtime.GOOS))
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
