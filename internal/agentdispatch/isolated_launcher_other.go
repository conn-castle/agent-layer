//go:build !linux

package agentdispatch

import (
	"context"
	"fmt"
	"os"
	"runtime"

	"github.com/conn-castle/agent-layer/internal/quota"
)

type isolatedLaunchSpec struct {
	Login quota.IsolatedCredentialRequest
	Path  string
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
