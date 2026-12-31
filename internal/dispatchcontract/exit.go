package dispatchcontract

import (
	"errors"
	"fmt"
	"strings"
)

// Dispatch exit categories shared by agentdispatch and its subpackages.
const (
	// ExitUsage is the stable dispatch usage/resolution failure exit code.
	ExitUsage = 64
	// ExitConfig is the stable dispatch configuration/state failure exit code.
	ExitConfig = 65
	// ExitUnavailable is the stable dispatch target-unavailable exit code.
	ExitUnavailable = 69
	// ExitTargetFailure is the stable dispatch target/adapter failure exit code.
	ExitTargetFailure = 70
)

// ExitError carries a dispatch-owned exit category and the text the CLI
// wrapper writes to stderr, the MCP server returns, and failed run evidence
// records.
type ExitError struct {
	Code    int
	Message string
	Err     error
	// ClassifyOnly marks Err as a sentinel for errors.Is alone, so its text is
	// not appended to Message.
	ClassifyOnly bool
}

// Error returns the user-facing dispatch error text: Message followed by the
// wrapped cause, so a caller can act on the underlying failure. A cause that
// Message already contains is not repeated.
func (e *ExitError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		if e.Err != nil {
			return e.Err.Error()
		}
		return fmt.Sprintf("dispatch exit %d", e.Code)
	}
	if e.Err == nil || e.ClassifyOnly {
		return e.Message
	}
	cause := e.Err.Error()
	if cause == "" || strings.Contains(e.Message, cause) {
		return e.Message
	}
	return e.Message + ": " + cause
}

// Unwrap returns the wrapped lower-level error.
func (e *ExitError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ExitCode returns the process exit code for a non-nil dispatch error.
func ExitCode(err error) int {
	var dispatchErr *ExitError
	if errors.As(err, &dispatchErr) && dispatchErr.Code > 0 {
		return dispatchErr.Code
	}
	// runMain exits 1 for uncategorized errors. Retain that exact behavior
	// rather than reclassifying an unexpected internal failure as a provider
	// failure when another process replays it through wait.
	return 1
}
