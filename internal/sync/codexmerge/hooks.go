package codexmerge

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/sync/chime"
	"github.com/conn-castle/agent-layer/internal/sync/nativehook"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

const (
	// ChimeBeginMarker opens the managed chime hook block.
	ChimeBeginMarker = "# BEGIN Agent Layer-managed chime hook. Source: .agent-layer/config.toml [notifications].chime."
	// ChimeEndMarker closes the managed chime hook block.
	ChimeEndMarker = "# END Agent Layer-managed chime hook."
	// HerdRBeginMarker opens the managed HerdR hook block.
	HerdRBeginMarker = "# BEGIN Agent Layer-managed HerdR recovery hook."
	// HerdREndMarker closes the managed HerdR hook block.
	HerdREndMarker = "# END Agent Layer-managed HerdR recovery hook."

	commandHookType = `type = "command"`
)

func applyCodexChimeHook(editor *tomlpatch.Editor, path string, enabled bool) (bool, error) {
	changed, err := removeCodexChimeHook(editor, path)
	if err != nil {
		return false, err
	}
	if !enabled {
		return changed, nil
	}
	if err := expandCodexHookAssignment(editor, path, nativehook.StopEvent); err != nil {
		return false, err
	}
	if editor.HasRootAssignment(nativehook.HooksKey) {
		return false, fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, nativehook.HooksKey)
	}
	editor.AppendBlock(ChimeBlock())
	return true, nil
}

// expandCodexHookAssignment converts an existing hooks.<event> assignment into
// array-table blocks so a managed hook block can be appended without creating a
// duplicate TOML path.
func expandCodexHookAssignment(editor *tomlpatch.Editor, path string, event string) error {
	eventPath := nativehook.HooksKey + "." + event
	eventHooksPath := eventPath + "." + nativehook.HooksKey
	var assignment tomlpatch.AssignmentInfo
	var found bool
	for info := range tomlpatch.Assignments(editor.Lines) {
		if slices.Equal(info.FullPath, []string{nativehook.HooksKey, event}) {
			assignment = info
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	fragment := strings.Join(editor.Lines[assignment.Start:assignment.End+1], "\n")
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(fragment), &parsed); err != nil {
		return fmt.Errorf(messages.SyncCodexExistingConfigInvalidFmt, path, err)
	}
	value, _ := tomlpatch.ValueAtPath(parsed, assignment.KeyPath)
	entries, ok := value.([]any)
	if !ok {
		return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, eventPath)
	}
	var lines []string
	for _, entry := range entries {
		entryMap, ok := entry.(map[string]any)
		if !ok {
			return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, eventPath)
		}
		lines = append(lines, "[["+eventPath+"]]")
		entryKeys := make([]string, 0, len(entryMap))
		for key := range entryMap {
			if key != nativehook.HooksKey {
				entryKeys = append(entryKeys, key)
			}
		}
		sort.Strings(entryKeys)
		for _, key := range entryKeys {
			lines = append(lines, tomlpatch.FormatKey(key)+" = "+tomlpatch.FormatValue(entryMap[key]))
		}
		if hooksValue, ok := entryMap[nativehook.HooksKey]; ok {
			hooks, ok := hooksValue.([]any)
			if !ok {
				return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, eventHooksPath)
			}
			if len(hooks) == 0 {
				lines = append(lines, nativehook.HooksKey+" = []")
				continue
			}
			for _, hook := range hooks {
				hookMap, ok := hook.(map[string]any)
				if !ok {
					return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, eventHooksPath)
				}
				lines = append(lines, "[["+eventHooksPath+"]]")
				hookKeys := slices.Sorted(maps.Keys(hookMap))
				for _, key := range hookKeys {
					lines = append(lines, tomlpatch.FormatKey(key)+" = "+tomlpatch.FormatValue(hookMap[key]))
				}
			}
		}
	}
	editor.Lines = slices.Delete(editor.Lines, assignment.Start, assignment.End+1)
	editor.AppendBlock(lines)
	return nil
}

func removeCodexChimeHook(editor *tomlpatch.Editor, path string) (bool, error) {
	ranges, err := managedCodexChimeRegions(editor, path)
	if err != nil {
		return false, err
	}
	changed := false
	if len(ranges) > 0 {
		editor.RemoveRanges(ranges)
		changed = true
	}
	unmarked := unmarkedCodexChimeStopGroupRanges(editor)
	if len(unmarked) > 0 {
		editor.RemoveRanges(unmarked)
		changed = true
	}
	if err := rejectAmbiguousCodexChimeHook(editor, path); err != nil {
		return false, err
	}
	return changed, nil
}

// rejectAmbiguousCodexChimeHook reports remaining exact chime commands that
// cannot be proven to belong to an Agent Layer-managed hook region.
func rejectAmbiguousCodexChimeHook(editor *tomlpatch.Editor, path string) error {
	if !containsActiveCodexChimeCommand(editor.Lines) {
		return nil
	}
	content := editor.Render()
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(content), &parsed); err != nil {
		return fmt.Errorf(messages.SyncCodexExistingConfigInvalidFmt, path, err)
	}
	hooks, ok := parsed[nativehook.HooksKey]
	if !ok {
		return nil
	}
	if chime.ContainsCommand(hooks, chime.CommandVariants(chime.CodexHookCommand)) {
		return fmt.Errorf(messages.SyncCodexChimeOwnershipConflictFmt, path)
	}
	return nil
}

// containsActiveCodexChimeCommand finds an uncommented command assignment
// whose complete string value is an Agent Layer-managed Codex chime command.
func containsActiveCodexChimeCommand(lines []string) bool {
	commands := chime.CommandVariants(chime.CodexHookCommand)
	found := false
	tomlpatch.WalkLinesOutsideMultiline(lines, func(_ int, line string, state tomlpatch.StringState) tomlpatch.LineWalkResult {
		_, literal, ok := tomlpatch.ParseKeyValueWithState(line, nativehook.CommandKey, state)
		if !ok {
			return tomlpatch.LineWalkResult{}
		}
		command, err := strconv.Unquote(literal)
		if err != nil {
			return tomlpatch.LineWalkResult{}
		}
		if _, ok := commands[command]; ok {
			found = true
			return tomlpatch.LineWalkResult{Stop: true}
		}
		return tomlpatch.LineWalkResult{}
	})
	return found
}

func managedCodexChimeRegions(editor *tomlpatch.Editor, path string) ([]tomlpatch.LineRange, error) {
	lines := editor.Lines
	headers := editor.Tables()
	open := -1
	var invalid bool
	markerCount := 0
	var ranges []tomlpatch.LineRange
	tomlpatch.WalkLinesOutsideMultiline(lines, func(i int, line string, _ tomlpatch.StringState) tomlpatch.LineWalkResult {
		trimmed := strings.TrimSpace(line)
		switch trimmed {
		case ChimeBeginMarker:
			if open >= 0 {
				invalid = true
				return tomlpatch.LineWalkResult{Stop: true}
			}
			open = i
		case ChimeEndMarker:
			if open < 0 {
				invalid = true
				return tomlpatch.LineWalkResult{Stop: true}
			}
			if codexChimeRegionHasTrailingContent(lines, i+1) {
				invalid = true
				return tomlpatch.LineWalkResult{Stop: true}
			}
			removalRanges, ok := codexChimeRegionRemovalRanges(lines, headers, tomlpatch.LineRange{Start: open, End: i})
			if !ok {
				invalid = true
				return tomlpatch.LineWalkResult{Stop: true}
			}
			markerCount++
			ranges = append(ranges, removalRanges...)
			open = -1
		}
		return tomlpatch.LineWalkResult{}
	})
	if invalid || open >= 0 || markerCount > 1 {
		return nil, fmt.Errorf(messages.SyncCodexChimeMarkerConflictFmt, path)
	}
	return ranges, nil
}

func codexChimeRegionRemovalRanges(lines []string, headers []tomlpatch.Table, marker tomlpatch.LineRange) ([]tomlpatch.LineRange, bool) {
	ranges := []tomlpatch.LineRange{
		{Start: marker.Start, End: marker.Start},
		{Start: marker.End, End: marker.End},
	}
	removedChimeGroup := false
	for i, header := range headers {
		if header.Start <= marker.Start || header.Start >= marker.End {
			continue
		}
		if !header.Parsed {
			return nil, false
		}
		if !header.IsArray || !slices.Equal(header.Path, []string{nativehook.HooksKey, nativehook.StopEvent}) {
			continue
		}
		if removedChimeGroup {
			return nil, false
		}
		group := codexStopGroupRange(headers[i:])
		group.End = min(group.End, marker.End-1)
		if !codexStopGroupIsExactChimeOnly(lines, group) {
			return nil, false
		}
		ranges = append(ranges, group)
		removedChimeGroup = true
	}
	if !removedChimeGroup {
		return nil, false
	}
	return ranges, true
}

func codexChimeRegionHasTrailingContent(lines []string, start int) bool {
	for i := start; i < len(lines); i++ {
		line := lines[i]
		if _, _, ok := tomlpatch.ParseHeader(line); ok {
			return false
		}
		trimmed := strings.TrimSpace(tomlpatch.StripLineComment(line))
		if trimmed == "" {
			continue
		}
		return true
	}
	return false
}

func unmarkedCodexChimeStopGroupRanges(editor *tomlpatch.Editor) []tomlpatch.LineRange {
	lines := editor.Lines
	headers := editor.Tables()
	var ranges []tomlpatch.LineRange
	for i, header := range headers {
		if !header.Parsed || !header.IsArray || !slices.Equal(header.Path, []string{nativehook.HooksKey, nativehook.StopEvent}) {
			continue
		}
		r := codexStopGroupRange(headers[i:])
		if codexStopGroupIsExactChimeOnly(lines, r) {
			ranges = append(ranges, r)
		}
	}
	return ranges
}

// A Stop group includes its consecutive nested tables, up to the next event.
func codexStopGroupRange(tables []tomlpatch.Table) tomlpatch.LineRange {
	group := tables[0].LineRange
	for _, next := range tables[1:] {
		if !next.Parsed || len(next.Path) <= len(tables[0].Path) || !tomlpatch.PathHasPrefix(next.Path, tables[0].Path) {
			break
		}
		group.End = next.End
	}
	return group
}

func codexStopGroupIsExactChimeOnly(lines []string, r tomlpatch.LineRange) bool {
	fragment := strings.Join(lines[r.Start:r.End+1], "\n")
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(fragment), &parsed); err != nil {
		return false
	}
	hooks, ok := parsed[nativehook.HooksKey].(map[string]any)
	if !ok || len(hooks) != 1 {
		return false
	}
	stop, ok := hooks[nativehook.StopEvent].([]any)
	if !ok || len(stop) != 1 {
		return false
	}
	return codexStopEntryIsExactChimeOnly(stop[0])
}

func codexStopEntryIsExactChimeOnly(entry any) bool {
	stopEntry, ok := entry.(map[string]any)
	if !ok || len(stopEntry) != 1 {
		return false
	}
	stopHooks, ok := stopEntry[nativehook.HooksKey].([]any)
	if !ok || len(stopHooks) != 1 {
		return false
	}
	return chime.MatchesAny(stopHooks[0], chime.CommandVariants(chime.CodexHookCommand))
}

func withoutCodexChimeStopEntries(value any) any {
	entries, ok := value.([]any)
	if !ok {
		return value
	}
	filtered := make([]any, 0, len(entries))
	for _, entry := range entries {
		if !codexStopEntryIsExactChimeOnly(entry) {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

// withoutCodexHerdRSessionStartEntries drops managed HerdR handlers merged into
// managed.Content so agent-specific SessionStart writes only user entries.
func withoutCodexHerdRSessionStartEntries(value any) any {
	entries, _, err := nativehook.RemoveHerdRHandlers(value)
	if err != nil {
		return value
	}
	return entries
}

// applyCodexHerdRHook replaces the managed HerdR block. An empty command only
// removes it.
func applyCodexHerdRHook(editor *tomlpatch.Editor, path, command string) (bool, error) {
	// Markers inside multiline strings are user content, not an owned block.
	start, end := -1, -1
	var markerErr error
	tomlpatch.WalkLinesOutsideMultiline(editor.Lines, func(index int, line string, _ tomlpatch.StringState) tomlpatch.LineWalkResult {
		switch strings.TrimSpace(line) {
		case HerdRBeginMarker:
			if start >= 0 {
				markerErr = fmt.Errorf("duplicate HerdR hook markers in %s", path)
				return tomlpatch.LineWalkResult{Stop: true}
			}
			start = index
		case HerdREndMarker:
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
	changed := false
	var preserved []string
	if start >= 0 {
		preserved = preserveCodexNativeHookState(editor.Lines[start+1 : end])
		editor.Lines = slices.Delete(editor.Lines, start, end+1)
		changed = true
	}
	if command == "" {
		if len(preserved) > 0 {
			editor.AppendBlock(preserved)
		}
		return changed, nil
	}
	if editor.HasRootAssignment(nativehook.HooksKey) {
		return false, fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, nativehook.HooksKey)
	}
	editor.AppendBlock(HerdRBlock(command))
	if len(preserved) > 0 {
		editor.AppendBlock(preserved)
	}
	return true, nil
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
		events = append(events, nativehook.StopEvent)
	}
	if herdREnabled {
		events = append(events, nativehook.SessionStartEvent, nativehook.UserPromptEvent)
	}
	return events
}

// isEmptyCodexHookList reports whether value is an explicitly empty hook list.
func isEmptyCodexHookList(value any) bool {
	entries, ok := value.([]any)
	return ok && len(entries) == 0
}

// WithoutEmptyManagedEvents returns agentSpecific without explicitly empty
// hooks.<event> lists for events that also receive a managed [[hooks.<event>]]
// array table. TOML cannot declare `<event> = []` alongside that array table,
// and an empty user list contributes no handlers, so the managed entry alone is
// the combined list. agentSpecific itself is left unchanged for the merge path.
func WithoutEmptyManagedEvents(agentSpecific map[string]any, chimeEnabled, herdREnabled bool) map[string]any {
	hooks, ok := agentSpecific[nativehook.HooksKey].(map[string]any)
	if !ok {
		return agentSpecific
	}
	var filtered map[string]any
	for _, event := range codexManagedHookEvents(chimeEnabled, herdREnabled) {
		if !isEmptyCodexHookList(hooks[event]) {
			continue
		}
		if filtered == nil {
			filtered = maps.Clone(hooks)
		}
		delete(filtered, event)
	}
	if filtered == nil {
		return agentSpecific
	}
	out := maps.Clone(agentSpecific)
	if len(filtered) == 0 {
		delete(out, nativehook.HooksKey)
	} else {
		out[nativehook.HooksKey] = filtered
	}
	return out
}

// ChimeBlock renders the marked chime hook lines.
func ChimeBlock() []string {
	return []string{
		ChimeBeginMarker,
		"[[hooks.Stop]]", "[[hooks.Stop.hooks]]",
		commandHookType, fmt.Sprintf("command = %q", chime.CodexHookCommand), fmt.Sprintf("timeout = %d", chime.HookTimeoutSeconds),
		ChimeEndMarker,
	}
}

// HerdRBlock renders the marked HerdR hook lines that run command.
func HerdRBlock(command string) []string {
	handler := []string{commandHookType, fmt.Sprintf("command = %q", command), fmt.Sprintf("timeout = %d", herdr.HookTimeoutSeconds)}
	return slices.Concat(
		[]string{HerdRBeginMarker, "[[hooks.SessionStart]]", "[[hooks.SessionStart.hooks]]"}, handler,
		[]string{"[[hooks.UserPromptSubmit]]", "[[hooks.UserPromptSubmit.hooks]]"}, handler,
		[]string{HerdREndMarker},
	)
}
