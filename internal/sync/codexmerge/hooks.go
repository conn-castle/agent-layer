package codexmerge

import (
	"fmt"
	"slices"
	"strings"

	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/sync/chime"
	"github.com/conn-castle/agent-layer/internal/sync/nativehook"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

const (
	codexChimeBeginMarker = "# BEGIN Agent Layer-managed chime hook. Source: .agent-layer/config.toml [notifications].chime."
	codexChimeEndMarker   = "# END Agent Layer-managed chime hook."
	codexHerdRBeginMarker = "# BEGIN Agent Layer-managed HerdR recovery hook."
	codexHerdREndMarker   = "# END Agent Layer-managed HerdR recovery hook."
	hooksKey              = nativehook.HooksKey
	codexStopKey          = "Stop"
	codexSessionStartKey  = "SessionStart"
	codexUserPromptKey    = "UserPromptSubmit"
	commandHookType       = `type = "command"`
)

// applyCodexHerdRHook replaces the managed HerdR block. An empty command only
// removes it.
func applyCodexHerdRHook(editor *tomlpatch.Editor, path, command string) (bool, error) {
	// Markers inside multiline strings are user content, not an owned block.
	start, end := -1, -1
	var markerErr error
	tomlpatch.WalkLinesOutsideMultiline(editor.Lines, func(index int, line string, _ tomlpatch.StringState) tomlpatch.LineWalkResult {
		switch strings.TrimSpace(line) {
		case codexHerdRBeginMarker:
			if start >= 0 {
				markerErr = fmt.Errorf("duplicate HerdR hook markers in %s", path)
				return tomlpatch.LineWalkResult{Stop: true}
			}
			start = index
		case codexHerdREndMarker:
			if start < 0 || end >= 0 {
				markerErr = fmt.Errorf("invalid HerdR hook markers in %s", path)
				return tomlpatch.LineWalkResult{Stop: true}
			}
			end = index
		}
		return tomlpatch.LineWalkResult{}
	})
	if markerErr != nil {
		return false, markerErr
	}
	if start >= 0 && end < 0 {
		return false, fmt.Errorf("unterminated HerdR hook marker in %s", path)
	}
	var preserved []string
	if start >= 0 {
		preserved = preserveCodexNativeHookState(editor.Lines[start+1 : end])
		editor.Lines = slices.Delete(editor.Lines, start, end+1)
	}
	if command != "" {
		if editor.HasRootAssignment(hooksKey) {
			return false, fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, hooksKey)
		}
		editor.AppendBlock(HerdRBlock(command))
	}
	editor.AppendBlock(preserved)
	return start >= 0 || command != "", nil
}

func preserveCodexNativeHookState(lines []string) []string {
	for index, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "[hooks.state") {
			return append([]string(nil), lines[index:]...)
		}
	}
	return nil
}

// codexManagedHookEvents lists the hook events that receive a managed
// [[hooks.<event>]] array table: Stop for the chime, and SessionStart plus
// UserPromptSubmit for HerdR.
func codexManagedHookEvents(chimeEnabled bool, herdREnabled bool) []string {
	var events []string
	if chimeEnabled {
		events = append(events, codexStopKey)
	}
	if herdREnabled {
		events = append(events, codexSessionStartKey, codexUserPromptKey)
	}
	return events
}

// isEmptyCodexHookList reports whether value is an explicitly empty hook list.
func isEmptyCodexHookList(value any) bool {
	entries, ok := value.([]any)
	return ok && len(entries) == 0
}

// ChimeBlock renders the marked chime hook lines.
func ChimeBlock() []string {
	return []string{
		codexChimeBeginMarker,
		"[[hooks.Stop]]", "[[hooks.Stop.hooks]]",
		commandHookType, fmt.Sprintf("command = %q", chime.CodexHookCommand), fmt.Sprintf("timeout = %d", chime.HookTimeoutSeconds),
		codexChimeEndMarker,
	}
}

// HerdRBlock renders the marked HerdR hook lines that run command.
func HerdRBlock(command string) []string {
	handler := []string{commandHookType, fmt.Sprintf("command = %q", command), fmt.Sprintf("timeout = %d", herdr.HookTimeoutSeconds)}
	return slices.Concat(
		[]string{codexHerdRBeginMarker, "[[hooks.SessionStart]]", "[[hooks.SessionStart.hooks]]"}, handler,
		[]string{"[[hooks.UserPromptSubmit]]", "[[hooks.UserPromptSubmit.hooks]]"}, handler,
		[]string{codexHerdREndMarker},
	)
}
