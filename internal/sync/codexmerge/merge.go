// Package codexmerge overlays managed settings on an existing Codex config.toml.
package codexmerge

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/providertrust"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/sync/chime"
	"github.com/conn-castle/agent-layer/internal/sync/nativehook"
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
	// FeaturesKey is the Codex feature toggle table.
	FeaturesKey = "features"
	// CodeModeKey is the code mode table under FeaturesKey.
	CodeModeKey = "code_mode"
	// DirectOnlyToolNamespacesKey lists, under CodeModeKey, tool namespaces kept
	// outside code mode.
	DirectOnlyToolNamespacesKey = "direct_only_tool_namespaces"
	// TUIKey is the Codex terminal UI table.
	TUIKey = "tui"
	// StatusLineKey is the status line entry under TUIKey.
	StatusLineKey = "status_line"
)

const codexHeader = `# ` + projection.GeneratedFileMarker + ` — MAY CONTAIN SECRETS
# This file is gitignored. Do not commit or share it.
# Source: .agent-layer/config.toml
# Regenerate: al sync

`

const codexHeaderWithStatusline = `# GENERATED FILE — MAY CONTAIN SECRETS
# This file is gitignored. Do not commit or share it.
# Sources:
# - .agent-layer/config.toml
# - .agent-layer/codex-statusline.toml
# Regenerate: al sync

`

// Header opens every Codex config file Agent Layer writes or merges.
const Header = `# PARTIALLY GENERATED FILE - MAY CONTAIN SECRETS
# This file is gitignored. Do not commit or share it.
# Agent Layer refreshes known managed entries from .agent-layer/config.toml.
# Agent Layer-owned entries (model, approvals, statusline, feature toggles, mcp_servers, and this repo's project trust) are refreshed or replaced from source; unrelated Codex/user runtime entries are preserved.
# Removed arbitrary passthrough entries outside known Agent Layer-owned paths may need manual cleanup.
# Regenerate managed entries: al sync

`

const codexWorktreeTrustMarker = "Agent Layer managed linked worktree trust"

// Managed is the Agent Layer-owned state to overlay on a Codex config.
type Managed struct {
	Content            string // Generated TOML, used verbatim for a new file.
	TrustedRoot        string
	WorktreeTrustRoot  string
	PruneWorktreeTrust bool
	AgentSpecific      map[string]any
	ChimeEnabled       bool
	HerdRCommand       string // Empty disables HerdR.
}

type codexPathValue struct {
	path  []string
	value any
}

// ForOutput prepares passthrough settings for a fresh file. Merge needs the
// original title and empty event lists to distinguish overrides from defaults.
func ForOutput(agentSpecific map[string]any, chimeEnabled, herdREnabled bool) (map[string]any, error) {
	out := make(map[string]any, len(agentSpecific))
	maps.Copy(out, agentSpecific)
	if herdREnabled {
		title, err := terminalTitle(agentSpecific, nil)
		if err != nil {
			return nil, err
		}
		tui, _ := agentSpecific[TUIKey].(map[string]any)
		settings := make(map[string]any, len(tui)+1)
		maps.Copy(settings, tui)
		settings[herdr.CodexTitleKey] = title
		out[TUIKey] = settings
	}
	// TOML cannot combine an empty array assignment with [[hooks.<event>]].
	if hooks, _ := agentSpecific[hooksKey].(map[string]any); len(hooks) > 0 {
		filtered := maps.Clone(hooks)
		for _, event := range codexManagedHookEvents(chimeEnabled, herdREnabled) {
			if isEmptyCodexHookList(hooks[event]) {
				delete(filtered, event)
			}
		}
		if len(filtered) == 0 {
			delete(out, hooksKey)
		} else {
			out[hooksKey] = filtered
		}
	}
	return out, nil
}

// Explicit agent settings take precedence over the existing native title.
func terminalTitle(agentSpecific, existingNative map[string]any) ([]any, error) {
	if tui, exists := agentSpecific[TUIKey]; exists {
		if _, ok := tui.(map[string]any); !ok {
			return nil, errors.New("agents.codex.agent_specific.tui must be a table")
		}
	}
	path := []string{TUIKey, herdr.CodexTitleKey}
	value, exists := tomlpatch.ValueAtPath(agentSpecific, path)
	if !exists {
		value, exists = tomlpatch.ValueAtPath(existingNative, path)
	}
	return herdr.CodexTerminalTitle(value, exists)
}

// Merge overlays managed on existing, preserving user-owned entries, and returns
// the new contents. path only identifies the file in errors and warnings. The
// warning reports worktree trust that could not be pruned.
func Merge(path string, existing string, managed Managed) (string, *warnings.Warning, error) {
	herdREnabled := managed.HerdRCommand != ""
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
	// Compare only user hook groups. Replacing an array table inside a
	// managed block would separate its markers.
	if _, err := removeManagedHooks(editor, path); err != nil {
		return "", nil, err
	}
	existingMap = nil
	if err := toml.Unmarshal([]byte(editor.Render()), &existingMap); err != nil {
		return "", nil, fmt.Errorf(messages.SyncCodexExistingConfigInvalidFmt, path, err)
	}

	// Refresh each owned path, removing settings no longer projected.
	var paths [][]string
	for _, key := range codexManagedRootScalarKeys {
		paths = append(paths, []string{key})
	}
	for _, key := range config.CodexKnownManagedFeatureKeys() {
		paths = append(paths, []string{FeaturesKey, key})
	}
	paths = append(paths,
		[]string{FeaturesKey, CodeModeKey, DirectOnlyToolNamespacesKey},
		[]string{TUIKey, StatusLineKey},
	)
	for _, parts := range paths {
		value, ok := tomlpatch.ValueAtPath(managedMap, parts)
		if !ok {
			editor.RemovePath(parts)
			continue
		}
		if err := setManagedCodexPath(editor, existingMap, parts, value); err != nil {
			return "", nil, err
		}
	}
	if herdREnabled {
		titlePath := []string{TUIKey, herdr.CodexTitleKey}
		title, err := terminalTitle(managed.AgentSpecific, existingMap)
		if err != nil {
			return "", nil, fmt.Errorf("invalid Codex tui.terminal_title in %s: %w", path, err)
		}
		if err := setManagedCodexPath(editor, existingMap, titlePath, title); err != nil {
			return "", nil, err
		}
	}

	managedHookEvents := codexManagedHookEvents(managed.ChimeEnabled, herdREnabled)
	for _, item := range agentSpecificLeafValues(managed.AgentSpecific) {
		if codexPathHandledElsewhere(item.path) {
			continue
		}
		if herdREnabled && slices.Equal(item.path, []string{TUIKey, herdr.CodexTitleKey}) {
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
	if herdREnabled {
		// Expand before the chime block is appended so user SessionStart groups
		// keep a stable position ahead of both managed hook blocks.
		if err := expandCodexHookAssignment(editor, path, codexSessionStartKey); err != nil {
			return "", nil, err
		}
		if err := expandCodexHookAssignment(editor, path, codexUserPromptKey); err != nil {
			return "", nil, err
		}
	}
	if err := applyCodexChimeHook(editor, path, managed.ChimeEnabled); err != nil {
		return "", nil, err
	}
	if _, err := applyCodexHerdRHook(editor, path, managed.HerdRCommand); err != nil {
		return "", nil, err
	}
	if fragment := tomlpatch.NewEditor(managed.Content).ExtractNamespace([]string{config.CodexMCPServersKey}); len(fragment) > 0 {
		editor.AppendBlock(fragment)
	}

	out := editor.Render()
	if err := checkMergedTOML(out); err != nil {
		return "", nil, err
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

// RemoveManagedHooks strips Agent Layer's chime and HerdR hooks from existing and
// reports whether it held any. changed stays true when only the resulting TOML
// is invalid, so callers can rank that error against their own write checks.
func RemoveManagedHooks(path, existing string) (content string, changed bool, err error) {
	editor := tomlpatch.NewEditor(existing)
	changed, err = removeManagedHooks(editor, path)
	if err != nil || !changed {
		return existing, false, err
	}
	content = editor.Render()
	return content, true, checkMergedTOML(content)
}

func removeManagedHooks(editor *tomlpatch.Editor, path string) (bool, error) {
	chimeChanged, err := removeCodexChimeHook(editor, path)
	if err != nil {
		return false, err
	}
	herdRChanged, err := applyCodexHerdRHook(editor, path, "")
	return chimeChanged || herdRChanged, err
}

func checkMergedTOML(content string) error {
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(content), &parsed); err != nil {
		return fmt.Errorf("merged Codex config is invalid TOML: %w", err)
	}
	return nil
}

func validateCodexExistingShapes(path string, existing map[string]any, managed map[string]any, trustedRoots ...string) error {
	for _, managedPath := range [][]string{{FeaturesKey}, {TUIKey}, {config.CodexProjectsKey}} {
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
		if value, ok := tomlpatch.ValueAtPath(existing, []string{config.CodexProjectsKey, rootPath}); ok {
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
	newHeaderLines := headerLines(Header)
	lines := editor.Lines
	preambleEnd := leadingPreambleEnd(lines)
	for _, known := range []string{codexHeader, codexHeaderWithStatusline, Header} {
		knownLines := headerLines(known)
		if start, ok := findLineSequence(lines[:preambleEnd], knownLines); ok {
			editor.Lines = slices.Replace(lines, start, start+len(knownLines), newHeaderLines...)
			return
		}
	}
	editor.Lines = slices.Insert(lines, 0, newHeaderLines...)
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

func applyCodexChimeHook(editor *tomlpatch.Editor, path string, enabled bool) error {
	if _, err := removeCodexChimeHook(editor, path); err != nil || !enabled {
		return err
	}
	if err := expandCodexHookAssignment(editor, path, codexStopKey); err != nil {
		return err
	}
	if editor.HasRootAssignment(hooksKey) {
		return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, hooksKey)
	}
	editor.AppendBlock(ChimeBlock())
	return nil
}

// expandCodexHookAssignment converts an existing hooks.<event> assignment into
// array-table blocks so a managed hook block can be appended without creating a
// duplicate TOML path.
func expandCodexHookAssignment(editor *tomlpatch.Editor, path string, event string) error {
	eventPath := hooksKey + "." + event
	eventHooksPath := eventPath + "." + hooksKey
	var assignment tomlpatch.AssignmentInfo
	var found bool
	for info := range tomlpatch.Assignments(editor.Lines) {
		if slices.Equal(info.FullPath, []string{hooksKey, event}) {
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
			if key != hooksKey {
				entryKeys = append(entryKeys, key)
			}
		}
		sort.Strings(entryKeys)
		for _, key := range entryKeys {
			lines = append(lines, tomlpatch.FormatKey(key)+" = "+tomlpatch.FormatValue(entryMap[key]))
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
	editor.RemoveRanges(ranges)
	unmarked := unmarkedCodexChimeStopGroupRanges(editor)
	editor.RemoveRanges(unmarked)
	return len(ranges) > 0 || len(unmarked) > 0, rejectAmbiguousCodexChimeHook(editor, path)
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
	hooks, ok := parsed[hooksKey]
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
		if !header.IsArray || !slices.Equal(header.Path, []string{hooksKey, codexStopKey}) {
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
		if !header.Parsed || !header.IsArray || !slices.Equal(header.Path, []string{hooksKey, codexStopKey}) {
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
	return chime.MatchesAny(stopHooks[0], chime.CommandVariants(chime.CodexHookCommand))
}

func withoutCodexChimeStopEntries(value any) any {
	entries, ok := value.([]any)
	if !ok {
		return value
	}
	return slices.DeleteFunc(slices.Clone(entries), codexStopEntryIsExactChimeOnly)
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

func appendMissingProjects(editor *tomlpatch.Editor, path string, existing, managedMap map[string]any, managed Managed) error {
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
		editor.AppendBlock(ProjectBlock(projectPath, entry, tracked))
	}
	return nil
}

func pruneWorktreeTrust(editor *tomlpatch.Editor, existing map[string]any, managed Managed) error {
	// The marker is attached only to seeded trust assignments. An unmarked
	// entry may predate tracking or belong to the user, even at a worktree path.
	var grants []tomlpatch.AssignmentInfo
	for info := range tomlpatch.Assignments(editor.Lines) {
		if !info.StandardContext || len(info.TablePath) != 2 || info.TablePath[0] != config.CodexProjectsKey ||
			!slices.Equal(info.KeyPath, []string{providertrust.CodexTrustLevelKey}) || info.Start != info.End {
			continue
		}
		line := editor.Lines[info.Start]
		comment := tomlpatch.InlineComment(line, tomlpatch.StateNone)
		if strings.TrimSpace(strings.TrimPrefix(comment, "#")) != codexWorktreeTrustMarker {
			continue
		}
		level, _ := tomlpatch.ValueAtPath(existing, info.FullPath)
		if explicitLevel, explicit := tomlpatch.ValueAtPath(managed.AgentSpecific, info.FullPath); explicit {
			if !reflect.DeepEqual(level, explicitLevel) {
				// Only the original generated grant can be replaced here.
				if level != providertrust.CodexTrustLevelTrusted {
					continue
				}
				editor.RewriteAssignment(info.LineRange, tomlpatch.FormatValue(explicitLevel))
			}
			editor.Lines[info.Start] = strings.TrimRight(tomlpatch.StripLineComment(editor.Lines[info.Start]), " \t")
			continue
		}
		if level == providertrust.CodexTrustLevelTrusted {
			grants = append(grants, info)
		}
	}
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
		remove = append(remove, grant.LineRange)
		value, _ := tomlpatch.ValueAtPath(existing, grant.TablePath)
		entry, _ := value.(map[string]any)
		// Drop the empty table, keeping user keys and adjacent comments in place.
		if len(entry) == 1 {
			if table, ok := editor.FindTable(grant.TablePath); ok {
				remove = append(remove, tomlpatch.LineRange{Start: table.Start, End: table.Start})
			}
		}
	}
	editor.RemoveRanges(remove)
	return nil
}

// ProjectBlock renders one [projects."<path>"] table. A tracked grant is marked
// so a later merge can prune it once its worktree is gone.
func ProjectBlock(projectPath string, entry map[string]any, trackedWorktreeTrust bool) []string {
	keys := slices.Sorted(maps.Keys(entry))
	lines := make([]string, 0, 1+len(keys))
	lines = append(lines, "[projects."+tomlpatch.FormatKey(projectPath)+"]")
	for _, key := range keys {
		line := tomlpatch.FormatKey(key) + " = " + tomlpatch.FormatValue(entry[key])
		if trackedWorktreeTrust && key == providertrust.CodexTrustLevelKey {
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
	if slices.Equal(path, []string{FeaturesKey, CodeModeKey, DirectOnlyToolNamespacesKey}) {
		return true
	}
	if len(path) == 1 {
		return slices.Contains(codexManagedRootScalarKeys, path[0])
	}
	switch path[0] {
	case config.CodexProjectsKey, config.CodexMCPServersKey:
		return true
	case FeaturesKey:
		return slices.Contains(config.CodexKnownManagedFeatureKeys(), path[1])
	case TUIKey:
		return path[1] == StatusLineKey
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
