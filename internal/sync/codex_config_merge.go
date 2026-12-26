package sync

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

var codexManagedRootScalarKeys = []string{
	config.CodexModelKey,
	config.CodexReasoningEffortKey,
	config.CodexApprovalPolicyKey,
	config.CodexSandboxModeKey,
	config.CodexWebSearchKey,
}

const (
	codexStopKey          = "Stop"
	codexSessionStartKey  = "SessionStart"
	codexUserPromptKey    = "UserPromptSubmit"
	codexTUIKey           = "tui"
	codexTerminalTitleKey = "terminal_title"
	codexTitleActivity    = "activity"
	codexTitleSpinner     = "spinner"
	codexTitleSessionID   = "session-id"
	codexTitleThreadID    = "thread-id"
	codexTitleThreadName  = "thread-name"
	codexTitleProjectName = "project-name"
)

const codexWorktreeTrustMarker = "Agent Layer managed linked worktree trust"

type codexManagedConfig struct {
	Content            string
	TrustedRoot        string
	WorktreeTrustRoot  string
	PruneWorktreeTrust bool
	ProjectRoot        string
	WorkspaceRoot      string
	AgentSpecific      map[string]any
	ChimeEnabled       bool
	HerdREnabled       bool
}

type codexPathValue struct {
	path  []string
	value any
}

// codexManagedTerminalTitle preserves the explicit agent_specific order while
// ensuring a non-empty native TUI title emits a sufficiently early thread
// identifier for the HerdR recovery hook. An explicit empty list is Codex's
// supported title opt-out and deliberately disables title-based recovery.
func codexManagedTerminalTitle(agentSpecific, existingNative map[string]any) ([]string, error) {
	if tui, exists := agentSpecific[codexTUIKey]; exists {
		if _, ok := tui.(map[string]any); !ok {
			return nil, errors.New("agents.codex.agent_specific.tui must be a table")
		}
	}
	path := []string{codexTUIKey, codexTerminalTitleKey}
	if value, exists := tomlpatch.ValueAtPath(agentSpecific, path); exists {
		return codexTitleWithThreadID(value)
	}
	if value, exists := tomlpatch.ValueAtPath(existingNative, path); exists {
		return codexTitleWithThreadID(value)
	}
	return []string{codexTitleActivity, codexTitleThreadID, codexTitleThreadName, codexTitleProjectName}, nil
}

func codexTitleWithThreadID(value any) ([]string, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, errors.New("must be a list of non-empty title items")
	}
	if len(items) == 0 {
		return []string{}, nil
	}
	title := make([]string, 0, len(items)+1)
	for _, item := range items {
		name, ok := item.(string)
		if !ok || strings.TrimSpace(name) == "" {
			return nil, errors.New("must contain only non-empty title items")
		}
		title = append(title, name)
	}
	identity := codexTitleThreadID
	for index, item := range title {
		if item != codexTitleThreadID && item != codexTitleSessionID {
			continue
		}
		// Native titles are capped. Move an existing identity token into the
		// same early position we use for a missing token while retaining the
		// user's chosen alias and the relative order of every other item.
		identity = item
		title = append(title[:index], title[index+1:]...)
		break
	}
	insert := 0
	for insert < len(title) && (title[insert] == codexTitleActivity || title[insert] == codexTitleSpinner) {
		insert++
	}
	title = append(title, "")
	copy(title[insert+1:], title[insert:])
	title[insert] = identity
	return title, nil
}

func readExistingCodexConfig(sys System, path string) (string, error) {
	data, err := readRegularFile(sys, path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf(messages.SyncReadFailedFmt, path, err)
	}
	return string(data), nil
}

func mergeCodexConfig(path string, existing string, managed codexManagedConfig) (string, *warnings.Warning, error) {
	var existingMap map[string]any
	if strings.TrimSpace(existing) != "" {
		if err := toml.Unmarshal([]byte(existing), &existingMap); err != nil {
			return "", nil, fmt.Errorf(messages.SyncCodexExistingConfigInvalidFmt, path, err)
		}
	}
	var managedMap map[string]any
	if err := toml.Unmarshal([]byte(managed.Content), &managedMap); err != nil {
		return "", nil, fmt.Errorf("generated Codex config is invalid TOML: %w", err)
	}

	if strings.TrimSpace(existing) == "" {
		return managed.Content, nil, nil
	}
	if err := validateCodexExistingShapes(path, existingMap, managedMap, managed.TrustedRoot, managed.WorktreeTrustRoot); err != nil {
		return "", nil, err
	}

	editor := tomlpatch.NewEditor(existing)
	replaceAgentLayerHeader(editor)
	var warning *warnings.Warning
	if managed.PruneWorktreeTrust && strings.Contains(existing, codexWorktreeTrustMarker) {
		if err := pruneWorktreeTrust(editor, existingMap, managed); err != nil {
			warning = &warnings.Warning{
				Code:     warnings.CodeCodexWorktreeTrustPruneFailed,
				Subject:  path,
				Message:  messages.WarningsCodexWorktreeTrustPruneFailed,
				Fix:      messages.WarningsCodexWorktreeTrustPruneFailedFix,
				Details:  []string{err.Error()},
				Source:   warnings.SourceInternal,
				Severity: warnings.SeverityWarning,
			}
		}
	}
	// Strip the managed chime before comparing managed paths so hooks.Stop compares
	// only user entries and [[hooks.Stop]] replacement cannot split a marker region.
	if _, err := removeCodexChimeHook(editor, path); err != nil {
		return "", nil, err
	}
	// Strip the managed HerdR block for the same reason: hooks.SessionStart then
	// compares only user entries, and the block is re-appended below.
	if _, err := applyCodexHerdRHook(editor, path, false); err != nil {
		return "", nil, err
	}
	existingMap = nil
	if err := toml.Unmarshal([]byte(editor.Render()), &existingMap); err != nil {
		return "", nil, fmt.Errorf(messages.SyncCodexExistingConfigInvalidFmt, path, err)
	}

	for _, key := range codexManagedRootScalarKeys {
		pathParts := []string{key}
		if value, ok := tomlpatch.ValueAtPath(managedMap, pathParts); ok {
			if err := setManagedCodexPath(editor, existingMap, pathParts, value); err != nil {
				return "", nil, err
			}
			continue
		}
		editor.RemovePath(pathParts)
	}

	for _, key := range config.CodexKnownManagedFeatureKeys() {
		pathParts := []string{codexFeaturesKey, key}
		if value, ok := tomlpatch.ValueAtPath(managedMap, pathParts); ok {
			if err := setManagedCodexPath(editor, existingMap, pathParts, value); err != nil {
				return "", nil, err
			}
			continue
		}
		editor.RemovePath(pathParts)
	}

	directOnlyNamespacesPath := []string{codexFeaturesKey, codexCodeModeKey, codexDirectOnlyToolNamespacesKey}
	if value, ok := tomlpatch.ValueAtPath(managedMap, directOnlyNamespacesPath); ok {
		if err := setManagedCodexPath(editor, existingMap, directOnlyNamespacesPath, value); err != nil {
			return "", nil, err
		}
	} else {
		editor.RemovePath(directOnlyNamespacesPath)
	}

	statuslinePath := []string{codexTUIKey, codexStatusLineKey}
	if value, ok := tomlpatch.ValueAtPath(managedMap, statuslinePath); ok {
		if err := setManagedCodexPath(editor, existingMap, statuslinePath, value); err != nil {
			return "", nil, err
		}
	} else {
		editor.RemovePath(statuslinePath)
	}
	if managed.HerdREnabled {
		titlePath := []string{codexTUIKey, codexTerminalTitleKey}
		title, err := codexManagedTerminalTitle(managed.AgentSpecific, existingMap)
		if err != nil {
			return "", nil, fmt.Errorf("invalid Codex tui.terminal_title in %s: %w", path, err)
		}
		titleValue := make([]any, len(title))
		for i := range title {
			titleValue[i] = title[i]
		}
		if err := setManagedCodexPath(editor, existingMap, titlePath, titleValue); err != nil {
			return "", nil, err
		}
	}

	managedHookEvents := codexManagedHookEvents(managed.ChimeEnabled, managed.HerdREnabled)
	for _, item := range agentSpecificLeafValues(managed.AgentSpecific) {
		if codexPathHandledElsewhere(item.path) {
			continue
		}
		if managed.HerdREnabled && slices.Equal(item.path, []string{codexTUIKey, codexTerminalTitleKey}) {
			continue
		}
		value := item.value
		if parsed, ok := tomlpatch.ValueAtPath(managedMap, item.path); ok {
			value = parsed
		}
		if slices.Equal(item.path, []string{hooksKey, codexStopKey}) {
			value = withoutCodexChimeStopEntries(value)
		}
		if slices.Equal(item.path, []string{hooksKey, codexSessionStartKey}) || slices.Equal(item.path, []string{hooksKey, codexUserPromptKey}) {
			value = withoutCodexHerdRSessionStartEntries(value)
		}
		// An empty user list beside a managed hook block adds nothing; writing it
		// would only declare a [hooks] parent that the expansion below leaves empty.
		if len(item.path) == 2 && item.path[0] == hooksKey && slices.Contains(managedHookEvents, item.path[1]) && isEmptyCodexHookList(value) {
			if _, exists := tomlpatch.ValueAtPath(existingMap, item.path); !exists {
				continue
			}
		}
		if err := setManagedCodexPath(editor, existingMap, item.path, value); err != nil {
			return "", nil, err
		}
	}

	// Seed missing projects before re-appending the managed mcp_servers block so
	// the emitted block order (projects, then mcp_servers) is stable across
	// repeated syncs regardless of whether the trusted-root project was present.
	editor.RemoveNamespace([]string{config.CodexMCPServersKey})
	if err := appendMissingProjects(editor, path, existingMap, managedMap, managed); err != nil {
		return "", nil, err
	}
	if managed.HerdREnabled {
		// Expand before the chime block is appended so user SessionStart groups
		// keep a stable position ahead of both managed hook blocks.
		if err := expandCodexHookAssignment(editor, path, codexSessionStartKey); err != nil {
			return "", nil, err
		}
		if err := expandCodexHookAssignment(editor, path, codexUserPromptKey); err != nil {
			return "", nil, err
		}
	}
	if _, err := applyCodexChimeHook(editor, path, managed.ChimeEnabled); err != nil {
		return "", nil, err
	}
	if _, err := applyCodexHerdRHook(editor, path, managed.HerdREnabled, managed.ProjectRoot, managed.WorkspaceRoot); err != nil {
		return "", nil, err
	}
	if fragment := tomlpatch.NewEditor(managed.Content).ExtractNamespace([]string{config.CodexMCPServersKey}); len(fragment) > 0 {
		editor.AppendBlock(fragment)
	}

	out := editor.Render()
	var renderCheck map[string]any
	if err := toml.Unmarshal([]byte(out), &renderCheck); err != nil {
		return "", nil, fmt.Errorf("merged Codex config is invalid TOML: %w", err)
	}
	return out, warning, nil
}

func setManagedCodexPath(editor *tomlpatch.Editor, existing map[string]any, path []string, value any) error {
	if current, ok := tomlpatch.ValueAtPath(existing, path); ok && reflect.DeepEqual(current, value) {
		return nil
	}
	if _, ok := value.(map[string]any); ok {
		return fmt.Errorf("cannot render TOML table as scalar literal")
	}
	editor.SetPathValue(path, value)
	return nil
}

// cleanCodexChimeHook removes only Agent Layer-owned Codex chime hooks from
// .codex/config.toml. It is used when Codex is disabled, so the normal Codex
// config merge path will not run. A symlinked config path is left alone unless
// it holds the hook, which fails instead of rewriting a file outside the
// repository.
func cleanCodexChimeHook(sys System, root string) error {
	target, exists, err := existingChimeCleanupTarget(sys, root, ".codex", "config.toml")
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	path := target.path
	existing, err := readExistingCodexConfig(sys, path)
	if err != nil {
		return err
	}
	if strings.TrimSpace(existing) == "" {
		return nil
	}
	editor := tomlpatch.NewEditor(existing)
	changed, err := applyCodexChimeHook(editor, path, false)
	if err != nil {
		return err
	}
	if herdRChanged, herdRErr := applyCodexHerdRHook(editor, path, false); herdRErr != nil {
		return herdRErr
	} else {
		changed = changed || herdRChanged
	}
	if !changed {
		return nil
	}
	if err := target.checkWritable(); err != nil {
		return err
	}
	out := editor.Render()
	var renderCheck map[string]any
	if err := toml.Unmarshal([]byte(out), &renderCheck); err != nil {
		return fmt.Errorf("merged Codex config is invalid TOML: %w", err)
	}
	if err := sys.WriteFileAtomic(path, []byte(out), target.mode); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}
	return nil
}

func validateCodexExistingShapes(path string, existing map[string]any, managed map[string]any, trustedRoots ...string) error {
	for _, managedPath := range [][]string{{codexFeaturesKey}, {codexTUIKey}, {codexProjectsKey}} {
		if value, ok := tomlpatch.ValueAtPath(existing, managedPath); ok {
			if _, table := value.(map[string]any); !table {
				return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, strings.Join(managedPath, "."))
			}
		}
	}
	for _, rootPath := range trustedRoots {
		if rootPath == "" {
			continue
		}
		if value, ok := tomlpatch.ValueAtPath(existing, []string{codexProjectsKey, rootPath}); ok {
			if _, table := value.(map[string]any); !table {
				return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, "projects."+tomlpatch.FormatKey(rootPath))
			}
		}
	}
	// A managed root scalar that we will write (e.g. model) cannot coexist with an
	// existing table of the same name (a [model] header); emit the actionable shape
	// message instead of the opaque go-toml render-check error.
	for _, key := range codexManagedRootScalarKeys {
		if _, willSet := tomlpatch.ValueAtPath(managed, []string{key}); !willSet {
			continue
		}
		if value, ok := tomlpatch.ValueAtPath(existing, []string{key}); ok {
			if _, table := value.(map[string]any); table {
				return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, key)
			}
		}
	}
	return nil
}

func replaceAgentLayerHeader(editor *tomlpatch.Editor) {
	newHeaderLines := headerLines(codexPartialHeader)
	lines := editor.Lines()
	preambleEnd := leadingPreambleEnd(lines)
	for _, known := range []string{codexHeader, codexHeaderWithStatusline, codexPartialHeader} {
		knownLines := headerLines(known)
		if start, ok := findLineSequence(lines[:preambleEnd], knownLines); ok {
			editor.ReplaceLines(start, start+len(knownLines), newHeaderLines)
			return
		}
	}
	editor.ReplaceLines(0, 0, newHeaderLines)
}

func leadingPreambleEnd(lines []string) int {
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		return i
	}
	return len(lines)
}

func applyCodexChimeHook(editor *tomlpatch.Editor, path string, enabled bool) (bool, error) {
	changed, err := removeCodexChimeHook(editor, path)
	if err != nil {
		return false, err
	}
	if !enabled {
		return changed, nil
	}
	if err := expandCodexHookAssignment(editor, path, codexStopKey); err != nil {
		return false, err
	}
	if editor.HasRootAssignment(hooksKey) {
		return false, fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, hooksKey)
	}
	var builder strings.Builder
	appendCodexChimeBlock(&builder)
	editor.AppendBlock(strings.Split(strings.TrimSuffix(builder.String(), "\n"), "\n"))
	return true, nil
}

// expandCodexHookAssignment converts an existing hooks.<event> assignment into
// array-table blocks so a managed hook block can be appended without creating a
// duplicate TOML path.
func expandCodexHookAssignment(editor *tomlpatch.Editor, path string, event string) error {
	eventPath := hooksKey + "." + event
	eventHooksPath := eventPath + "." + hooksKey
	var assignment tomlpatch.AssignmentInfo
	var found bool
	editor.WalkAssignments(func(info tomlpatch.AssignmentInfo) {
		if slices.Equal(info.FullPath, []string{hooksKey, event}) {
			assignment = info
			found = true
		}
	})
	if !found {
		return nil
	}
	editorLines := editor.Lines()
	fragment := strings.Join(editorLines[assignment.Start:assignment.End+1], "\n")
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
			if key != hooksKey {
				entryKeys = append(entryKeys, key)
			}
		}
		sort.Strings(entryKeys)
		for _, key := range entryKeys {
			lines = append(lines, tomlpatch.FormatKey(key)+" = "+tomlpatch.FormatInlineValue(entryMap[key]))
		}
		if hooksValue, ok := entryMap[hooksKey]; ok {
			hooks, ok := hooksValue.([]any)
			if !ok {
				return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, eventHooksPath)
			}
			if len(hooks) == 0 {
				lines = append(lines, hooksKey+" = []")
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
					lines = append(lines, tomlpatch.FormatKey(key)+" = "+tomlpatch.FormatInlineValue(hookMap[key]))
				}
			}
		}
	}
	editor.RemoveRanges([]tomlpatch.LineRange{{Start: assignment.Start, End: assignment.End}})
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
	if !containsActiveCodexChimeCommand(editor.Lines()) {
		return nil
	}
	content := editor.Render()
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(content), &parsed); err != nil {
		return fmt.Errorf(messages.SyncCodexExistingConfigInvalidFmt, path, err)
	}
	hooks, ok := parsed[hooksKey]
	if !ok {
		return nil
	}
	if containsExactChimeCommand(hooks, managedChimeCommandVariants(agentLayerCodexChimeCommand)) {
		return fmt.Errorf(messages.SyncCodexChimeOwnershipConflictFmt, path)
	}
	return nil
}

// containsActiveCodexChimeCommand finds an uncommented command assignment
// whose complete string value is an Agent Layer-managed Codex chime command.
func containsActiveCodexChimeCommand(lines []string) bool {
	commands := managedChimeCommandVariants(agentLayerCodexChimeCommand)
	found := false
	tomlpatch.WalkLinesOutsideMultiline(lines, func(_ int, line string, state tomlpatch.StringState) tomlpatch.LineWalkResult {
		_, literal, ok := tomlpatch.ParseKeyValueWithState(line, chimeHandlerCommandKey, state)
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
	lines := editor.Lines()
	headers := editor.Headers()
	open := -1
	var invalid bool
	markerCount := 0
	var ranges []tomlpatch.LineRange
	tomlpatch.WalkLinesOutsideMultiline(lines, func(i int, line string, _ tomlpatch.StringState) tomlpatch.LineWalkResult {
		trimmed := strings.TrimSpace(line)
		switch trimmed {
		case codexChimeBeginMarker:
			if open >= 0 {
				invalid = true
				return tomlpatch.LineWalkResult{Stop: true}
			}
			open = i
		case codexChimeEndMarker:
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

func codexChimeRegionRemovalRanges(lines []string, headers []tomlpatch.HeaderLine, marker tomlpatch.LineRange) ([]tomlpatch.LineRange, bool) {
	ranges := []tomlpatch.LineRange{
		{Start: marker.Start, End: marker.Start},
		{Start: marker.End, End: marker.End},
	}
	removedChimeGroup := false
	for i, header := range headers {
		if header.Index <= marker.Start || header.Index >= marker.End {
			continue
		}
		if !header.Parsed {
			return nil, false
		}
		if !header.IsArray || !slices.Equal(header.Path, []string{hooksKey, codexStopKey}) {
			continue
		}
		if removedChimeGroup {
			return nil, false
		}
		groupEnd := marker.End - 1
		for j := i + 1; j < len(headers); j++ {
			next := headers[j]
			if next.Index >= marker.End {
				break
			}
			if next.Index <= header.Index {
				continue
			}
			if !next.Parsed {
				return nil, false
			}
			if slices.Equal(next.Path, []string{hooksKey, codexStopKey}) || !tomlpatch.PathHasPrefix(next.Path, []string{hooksKey, codexStopKey}) {
				groupEnd = next.Index - 1
				break
			}
		}
		group := tomlpatch.LineRange{Start: header.Index, End: groupEnd}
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
	lines := editor.Lines()
	headers := editor.Headers()
	var ranges []tomlpatch.LineRange
	for i, header := range headers {
		if !header.Parsed || !header.IsArray || !slices.Equal(header.Path, []string{hooksKey, codexStopKey}) {
			continue
		}
		end := len(lines)
		for j := i + 1; j < len(headers); j++ {
			next := headers[j]
			if !next.Parsed {
				end = next.Index
				break
			}
			if slices.Equal(next.Path, []string{hooksKey, codexStopKey}) || !tomlpatch.PathHasPrefix(next.Path, []string{hooksKey, codexStopKey}) {
				end = next.Index
				break
			}
		}
		r := tomlpatch.LineRange{Start: header.Index, End: end - 1}
		if codexStopGroupIsExactChimeOnly(lines, r) {
			ranges = append(ranges, r)
		}
	}
	return ranges
}

func codexStopGroupIsExactChimeOnly(lines []string, r tomlpatch.LineRange) bool {
	fragment := strings.Join(lines[r.Start:r.End+1], "\n")
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(fragment), &parsed); err != nil {
		return false
	}
	hooks, ok := parsed[hooksKey].(map[string]any)
	if !ok || len(hooks) != 1 {
		return false
	}
	stop, ok := hooks[codexStopKey].([]any)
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
	stopHooks, ok := stopEntry[hooksKey].([]any)
	if !ok || len(stopHooks) != 1 {
		return false
	}
	return chimeHandlerMatchesAny(stopHooks[0], managedChimeCommandVariants(agentLayerCodexChimeCommand))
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
	entries, err := removeManagedHandlers(value)
	if err != nil {
		return value
	}
	return entries
}

func appendMissingProjects(editor *tomlpatch.Editor, path string, existing, managedMap map[string]any, managed codexManagedConfig) error {
	managedProjects, ok := managedMap[config.CodexProjectsKey].(map[string]any)
	if !ok || len(managedProjects) == 0 {
		return nil
	}
	existingProjects, _ := existing[config.CodexProjectsKey].(map[string]any)
	projectKeys := slices.Sorted(maps.Keys(managedProjects))
	for _, projectPath := range projectKeys {
		if _, exists := existingProjects[projectPath]; exists {
			continue
		}
		entry, ok := managedProjects[projectPath].(map[string]any)
		if !ok {
			return fmt.Errorf(messages.SyncCodexAgentSpecificProjectEntryTableFmt, projectPath)
		}
		// A new [projects."<path>"] header cannot extend a root inline-table
		// `projects = { ... }`; fail with the actionable shape message rather than
		// the opaque go-toml render-check error.
		if editor.HasRootAssignment(config.CodexProjectsKey) {
			return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, config.CodexProjectsKey)
		}
		_, explicit := tomlpatch.ValueAtPath(managed.AgentSpecific, []string{config.CodexProjectsKey, projectPath})
		tracked := projectPath == managed.WorktreeTrustRoot && projectPath != managed.TrustedRoot && !explicit
		editor.AppendBlock(renderProjectBlock(projectPath, entry, tracked))
	}
	return nil
}

func pruneWorktreeTrust(editor *tomlpatch.Editor, existing map[string]any, managed codexManagedConfig) error {
	// The marker is attached only to seeded trust assignments. An unmarked
	// entry may predate tracking or belong to the user, even at a worktree path.
	var grants []tomlpatch.AssignmentInfo
	editor.WalkAssignments(func(info tomlpatch.AssignmentInfo) {
		if !info.StandardContext || len(info.TablePath) != 2 || info.TablePath[0] != config.CodexProjectsKey ||
			!slices.Equal(info.KeyPath, []string{codexTrustLevelKey}) || info.Start != info.End {
			return
		}
		line := editor.Lines()[info.Start]
		comment := tomlpatch.InlineComment(line, tomlpatch.StateNone)
		if strings.TrimSpace(strings.TrimPrefix(comment, "#")) != codexWorktreeTrustMarker {
			return
		}
		level, _ := tomlpatch.ValueAtPath(existing, info.FullPath)
		if explicitLevel, explicit := tomlpatch.ValueAtPath(managed.AgentSpecific, info.FullPath); explicit {
			if !reflect.DeepEqual(level, explicitLevel) {
				// Only the original generated grant can be replaced here.
				if level != codexTrustLevelTrusted {
					return
				}
				editor.RewriteAssignment(info.Start, info.End, tomlpatch.FormatInlineValue(explicitLevel))
			}
			stripped := strings.TrimRight(tomlpatch.StripLineComment(editor.Lines()[info.Start]), " \t")
			editor.ReplaceLines(info.Start, info.Start+1, []string{stripped})
			return
		}
		if level == codexTrustLevelTrusted {
			grants = append(grants, info)
		}
	})
	if len(grants) == 0 {
		return nil
	}
	configRoot := managed.TrustedRoot
	gitRoot, worktrees, err := projectroot.LiveWorktreeRoots(configRoot)
	if err != nil {
		return fmt.Errorf("check Codex worktree trust in %s: %w", configRoot, err)
	}
	// A monorepo project trusts its corresponding subdirectory in each worktree.
	var live []string
	if gitRoot != "" {
		rel, err := filepath.Rel(gitRoot, configRoot)
		if err != nil {
			return err
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil
		}
		live = make([]string, 0, len(worktrees))
		for _, root := range worktrees {
			live = append(live, filepath.Join(root, rel))
		}
	}
	var remove []tomlpatch.LineRange
	for _, grant := range grants {
		if slices.ContainsFunc(live, func(path string) bool {
			return providerhome.SamePath(path, grant.TablePath[1])
		}) {
			continue
		}
		remove = append(remove, tomlpatch.LineRange{Start: grant.Start, End: grant.End})
		value, _ := tomlpatch.ValueAtPath(existing, grant.TablePath)
		entry, _ := value.(map[string]any)
		// Drop the empty table, keeping user keys and adjacent comments in place.
		if len(entry) == 1 {
			if header, ok := editor.TableHeaderIndex(grant.TablePath); ok {
				remove = append(remove, tomlpatch.LineRange{Start: header, End: header})
			}
		}
	}
	editor.RemoveRanges(remove)
	return nil
}

func renderProjectBlock(projectPath string, entry map[string]any, trackedWorktreeTrust bool) []string {
	keys := slices.Sorted(maps.Keys(entry))
	lines := make([]string, 0, 1+len(keys))
	lines = append(lines, "[projects."+tomlpatch.FormatKey(projectPath)+"]")
	for _, key := range keys {
		line := tomlpatch.FormatKey(key) + " = " + tomlpatch.FormatInlineValue(entry[key])
		if trackedWorktreeTrust && key == codexTrustLevelKey {
			line += " # " + codexWorktreeTrustMarker
		}
		lines = append(lines, line)
	}
	return lines
}

func agentSpecificLeafValues(agentSpecific map[string]any) []codexPathValue {
	var out []codexPathValue
	collectLeafValues(nil, agentSpecific, &out)
	sort.Slice(out, func(i, j int) bool {
		return strings.Join(out[i].path, "\x00") < strings.Join(out[j].path, "\x00")
	})
	return out
}

func collectLeafValues(prefix []string, value any, out *[]codexPathValue) {
	table, ok := value.(map[string]any)
	if !ok {
		*out = append(*out, codexPathValue{path: append([]string(nil), prefix...), value: value})
		return
	}
	keys := slices.Sorted(maps.Keys(table))
	for _, key := range keys {
		collectLeafValues(append(prefix, key), table[key], out)
	}
}

func codexPathHandledElsewhere(path []string) bool {
	if slices.Equal(path, []string{codexFeaturesKey, codexCodeModeKey, codexDirectOnlyToolNamespacesKey}) {
		return true
	}
	if len(path) == 1 {
		return slices.Contains(codexManagedRootScalarKeys, path[0])
	}
	switch path[0] {
	case config.CodexProjectsKey, config.CodexMCPServersKey:
		return true
	case codexFeaturesKey:
		return slices.Contains(config.CodexKnownManagedFeatureKeys(), path[1])
	case codexTUIKey:
		return path[1] == codexStatusLineKey
	default:
		return false
	}
}

func headerLines(header string) []string {
	return strings.Split(strings.TrimSuffix(header, "\n"), "\n")
}

func findLineSequence(lines []string, seq []string) (int, bool) {
	if len(seq) == 0 || len(seq) > len(lines) {
		return 0, false
	}
	for i := 0; i <= len(lines)-len(seq); i++ {
		if slices.Equal(lines[i:i+len(seq)], seq) {
			return i, true
		}
	}
	return 0, false
}
