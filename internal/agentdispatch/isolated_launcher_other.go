//go:build !linux

package agentdispatch

import (
	"context"
	"fmt"
	"os"
	"runtime"
)

func prepareIsolatedLaunch(spec isolatedLaunchSpec) (*isolatedLaunch, error) {
	if _, err := validateIsolatedLaunchSpec(spec); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("isolated dispatch launcher requires Linux Bubblewrap; unsupported on %s", runtime.GOOS)
}

func runIsolatedLaunch(_ context.Context, spec isolatedLaunchSpec) error {
	_, err := prepareIsolatedLaunch(spec)
	return err
}

// RunIsolatedBridge fails closed on platforms without Linux Bubblewrap isolation.
func RunIsolatedBridge(_ []string) int {
	_, _ = fmt.Fprintf(os.Stderr, "isolated dispatch bridge requires Linux; unsupported on %s\n", runtime.GOOS)
	return 1
}
