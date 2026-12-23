//go:build linux

package agentdispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/musepolicy"
)

func isolatedBridgeExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, evalErr := filepath.EvalSymlinks(exe); evalErr == nil && resolved != "" {
		return resolved, nil
	}
	return exe, nil
}

// RunIsolatedBridge executes the hidden container bridge entrypoint on Linux.
// It refuses to run unless invoked from /opt/al/bin/al.
func RunIsolatedBridge(ctx context.Context, args []string, stderr io.Writer) int {
	if stderr == nil {
		stderr = os.Stderr
	}
	exe, err := isolatedBridgeExecutable()
	if err != nil || filepath.Clean(exe) != isolatedBridgeBinaryPath {
		_, _ = fmt.Fprintf(stderr, "%s may only run from %s\n", IsolatedBridgeCommand, isolatedBridgeBinaryPath)
		return 1
	}
	if len(args) == 2 && args[0] == "--mcp-socket" && args[1] != "" {
		return runIsolatedMCPSocketRelay(ctx, args[1], os.Stdin, os.Stdout, stderr)
	}
	if len(args) == 2 && args[0] == isolatedBridgeMuseMCPAllowFlag {
		// Muse runs this as its PermissionRequest hook.
		if err := musepolicy.AllowMCPServers(strings.Split(args[1], ","), os.Stdin, os.Stdout); err != nil {
			_, _ = fmt.Fprintf(stderr, "answer Muse permission request: %v\n", err)
			return 1
		}
		return 0
	}
	if len(args) != 0 {
		_, _ = fmt.Fprintf(stderr, "usage: %s [--mcp-socket <path> | %s <servers>]\n", IsolatedBridgeCommand, isolatedBridgeMuseMCPAllowFlag)
		return 2
	}
	transport, err := openNonblockingBridgeStdio(os.Stdin, os.Stdout)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "prepare isolated bridge stdio: %v\n", err)
		return 1
	}
	return runIsolatedBridgeServer(ctx, defaultIsolatedBridgeConfig(), transport, stderr)
}

func defaultIsolatedBridgeConfig() isolatedBridgeConfig {
	return isolatedBridgeConfig{
		HomeDir:         isolatedContainerHomeDir,
		WorkDir:         isolatedContainerWorkspaceDir,
		SessionMountDir: isolatedContainerSessionDir,
		MCPSocketDir:    isolatedContainerMCPDir,
		HomeSeedDir:     isolatedContainerConfigDir + "/" + isolatedHomeSeedSubdir,
	}
}

// openNonblockingBridgeStdio duplicates stdin and stdout with O_NONBLOCK so Go's
// netpoller can unblock yamux reads immediately on Close() inside containers.
func openNonblockingBridgeStdio(stdin, stdout *os.File) (io.ReadWriteCloser, error) {
	dupIn, err := unix.FcntlInt(stdin.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.SetNonblock(dupIn, true); err != nil {
		_ = unix.Close(dupIn)
		return nil, err
	}
	dupOut, err := unix.FcntlInt(stdout.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		_ = unix.Close(dupIn)
		return nil, err
	}
	if err := unix.SetNonblock(dupOut, true); err != nil {
		_ = unix.Close(dupIn)
		_ = unix.Close(dupOut)
		return nil, err
	}
	inFile := os.NewFile(uintptr(dupIn), "isolated-bridge-stdin")
	outFile := os.NewFile(uintptr(dupOut), "isolated-bridge-stdout")
	if inFile == nil || outFile == nil {
		return nil, errors.New("wrap nonblocking bridge stdio descriptors")
	}
	return &isolatedStdioRWC{ReadCloser: inFile, WriteCloser: outFile}, nil
}
