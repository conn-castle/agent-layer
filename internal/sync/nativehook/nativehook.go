// Package nativehook describes the hook groups clients read from their native
// configuration and identifies the handlers Agent Layer owns in them.
package nativehook

import (
	"errors"
	"strings"
)

const (
	// HooksKey names both the root hooks table and a group's handler list.
	HooksKey = "hooks"
	// TypeKey is the handler field naming its type.
	TypeKey = "type"
	// CommandKey is the handler field holding its shell command.
	CommandKey = "command"
	// CommandType is the TypeKey value for shell command handlers.
	CommandType = "command" //nolint:goconst // The type value is independent from the same-named field key.
	// TimeoutKey is the handler field bounding its run time in seconds.
	TimeoutKey = "timeout"

	// StopEvent fires when a turn ends.
	StopEvent = "Stop"
	// SessionStartEvent fires when a session starts or resumes.
	SessionStartEvent = "SessionStart"
	// UserPromptEvent fires when the user submits a prompt.
	UserPromptEvent = "UserPromptSubmit"

	// HerdRMarker ends every managed HerdR recovery command.
	HerdRMarker = "agent-layer-herdr"
)

// FilterGroupHandlers removes handlers matching drop from every hook
// group whose hooks value is a list, updating kept groups in place. Groups
// emptied by filtering with no other keys are dropped; other entries are kept
// unchanged. When nonListHooksErr is non-nil, a group whose present hooks
// value is not a list stops filtering with that error, leaving groups already
// filtered as updated. It reports whether any handler or group was removed.
func FilterGroupHandlers(entries []any, drop func(any) bool, nonListHooksErr error) ([]any, bool, error) {
	changed := false
	result := make([]any, 0, len(entries))
	for _, entry := range entries {
		group, ok := entry.(map[string]any)
		if !ok {
			result = append(result, entry)
			continue
		}
		handlersValue, present := group[HooksKey]
		handlers, ok := handlersValue.([]any)
		if !ok {
			if present && nonListHooksErr != nil {
				return nil, false, nonListHooksErr
			}
			result = append(result, entry)
			continue
		}
		kept := make([]any, 0, len(handlers))
		for _, handler := range handlers {
			if drop(handler) {
				changed = true
				continue
			}
			kept = append(kept, handler)
		}
		if len(handlers) > 0 && len(kept) == 0 && len(group) == 1 {
			continue
		}
		group[HooksKey] = kept
		result = append(result, group)
	}
	return result, changed, nil
}

// IsHerdRHandler reports whether value is a HerdR recovery handler that Agent
// Layer wrote.
func IsHerdRHandler(value any) bool {
	handler, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if handler[TypeKey] != CommandType {
		return false
	}
	command, _ := handler[CommandKey].(string)
	// Release and development hooks have always emitted this terminal marker.
	// A marker in an argument or filename does not establish hook ownership.
	return strings.HasSuffix(command, " # "+HerdRMarker)
}

// RemoveHerdRHandlers filters managed HerdR handlers from an event's group list
// and reports whether it removed any.
func RemoveHerdRHandlers(value any) ([]any, bool, error) {
	if value == nil {
		return nil, false, nil
	}
	entries, ok := value.([]any)
	if !ok {
		return nil, false, errors.New("must be an array")
	}
	return FilterGroupHandlers(entries, IsHerdRHandler, nil)
}
