package agentdispatch

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const (
	dispatchWaitInterval = 100 * time.Millisecond
	dispatchWaitTimeout  = 8 * time.Minute
	// mcpWaitPollInterval is the coarser cadence used by the long MCP wait.
	mcpWaitPollInterval = time.Second
)

// waitOutcome separates a structured wait observation from a CLI-only exit
// status for a terminal failed invocation. MCP callers return Result as data;
// CLI callers render Result and then exit with terminalErr when non-nil.
type waitOutcome struct {
	result      Result
	terminalErr error
}

// Wait blocks until the selected condition is met or the bounded wait
// expires. Expiration reports the current observation and whether the
// requested condition was met. A handle is resolved once; an invocation ID
// never follows a later continuation.
func Wait(request WaitRequest) error {
	outcome, err := waitInvocation(request)
	if err != nil {
		return err
	}
	if err := writeJSONResult(request.Stdout, outcome.result); err != nil {
		return err
	}
	return outcome.terminalErr
}

func waitInvocation(request WaitRequest) (waitOutcome, error) {
	ctx := request.Context
	if ctx == nil {
		ctx = context.Background()
	}
	condition, err := waitConditionName(request.Condition)
	if err != nil {
		return waitOutcome{}, err
	}
	record, err := resolveInvocationSelector(request.Root, request.ID, request.Handle, request.InvocationID)
	if err != nil {
		return waitOutcome{}, err
	}
	timeout := request.Timeout
	if timeout <= 0 {
		timeout = dispatchWaitTimeout
	}
	interval := request.PollInterval
	if interval <= 0 {
		interval = dispatchWaitInterval
	}
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return waitOutcome{}, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			// The final poll reloads the record at the deadline, so it may show
			// a transition that no earlier check has seen.
			if waitConditionSatisfied(record, condition) {
				return resolveWaitOutcome(request.Root, record, condition)
			}
			result := publicResult(request.Root, record)
			if !terminalDispatchState(record.State) && record.State != dispatchStateReserved {
				result.State = dispatchStateRunning
				result.Error = ""
			}
			result.ConditionMet = boolPtr(false)
			return waitOutcome{result: result}, nil
		}
		updated, reconErr := tryReconcileOrphan(request.Root, record)
		if reconErr != nil {
			return waitOutcome{}, reconErr
		}
		record = updated
		if waitConditionSatisfied(record, condition) {
			return resolveWaitOutcome(request.Root, record, condition)
		}
		remaining = time.Until(deadline)
		if remaining <= 0 {
			continue
		}
		pollDelay := min(interval, remaining)
		select {
		case <-ctx.Done():
			return waitOutcome{}, ctx.Err()
		case <-time.After(pollDelay):
		}
		record, err = loadRunRecord(request.Root, record.ID)
		if err != nil {
			return waitOutcome{}, err
		}
	}
}

func currentSessionRun(root string, session Session) (RunRecord, error) {
	runID := session.ActiveRunID
	if runID == "" {
		runID = session.RunID
	}
	if runID == "" {
		return RunRecord{}, exitError(ExitConfig, fmt.Sprintf("dispatch conversation %q has no invocation", session.Name))
	}
	return loadRunRecord(root, runID)
}

func resolveWaitOutcome(root string, record RunRecord, condition string) (waitOutcome, error) {
	result := publicResult(root, record)
	result.ConditionMet = boolPtr(true)
	switch record.State {
	case dispatchStateCompleted:
		path, err := completedResultPath(root, record)
		if err != nil && condition == waitConditionTerminal {
			return waitOutcome{}, err
		}
		if err == nil {
			result.ResultPath = path
			result.Error = ""
		}
	case dispatchStateFailed, dispatchStateInterrupted:
		if result.Error == "" {
			result.Error = "dispatch invocation failed without a recorded reason"
		}
		if condition == waitConditionTerminal {
			code := record.TerminalExitCode
			if code == 0 {
				code = ExitTargetFailure
			}
			return waitOutcome{result: result, terminalErr: exitError(code, result.Error)}, nil
		}
	case dispatchStateCancelled:
		result.Error = ""
	default:
		if condition != waitConditionTerminationConfirmed || !record.TerminationConfirmed {
			return waitOutcome{}, exitError(ExitConfig, fmt.Sprintf("dispatch invocation %s has unsupported terminal state %q", record.ID, record.State))
		}
	}
	return waitOutcome{result: result}, nil
}

func completedResultPath(root string, record RunRecord) (string, error) {
	if strings.TrimSpace(record.AnswerPath) == "" {
		return "", exitError(ExitConfig, "completed dispatch result path is empty")
	}
	runDir := filepathForRun(root, record.ID)
	answerPath := record.AnswerPath
	if !filepath.IsAbs(answerPath) {
		answerPath = filepath.Join(runDir, answerPath)
	}
	file, err := openOwnedRegularFile(runDir, answerPath)
	if err != nil {
		return "", wrapExitError(ExitConfig, "open completed dispatch result", err)
	}
	_ = file.Close()
	path, err := filepath.Abs(answerPath)
	if err != nil {
		return "", wrapExitError(ExitConfig, "resolve dispatch result path", err)
	}
	return path, nil
}

// resolveWaitRun remains the single internal resolver used while preparing a
// continuation. Public callers address conversations only by handle.
func resolveWaitRun(root string, handle string) (RunRecord, error) {
	session, err := loadSession(root, handle)
	if err != nil {
		return RunRecord{}, err
	}
	return currentSessionRun(root, session)
}
