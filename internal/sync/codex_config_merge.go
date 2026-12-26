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
	"github.com/conn-castle/agent-layer/internal/projection"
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

type codexTomlEditor struct {
	lines []string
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
	if value, exists := valueAtPath(agentSpecific, path); exists {
		return codexTitleWithThreadID(value)
	}
	if value, exists := valueAtPath(existingNative, path); exists {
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

	editor := newCodexTomlEditor(existing)
	editor.replaceAgentLayerHeader()
	var warning *warnings.Warning
	if managed.PruneWorktreeTrust && strings.Contains(existing, codexWorktreeTrustMarker) {
		if err := editor.pruneWorktreeTrust(existingMap, managed); err != nil {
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
	if _, err := editor.removeCodexChimeHook(path); err != nil {
		return "", nil, err
	}
	// Strip the managed HerdR block for the same reason: hooks.SessionStart then
	// compares only user entries, and the block is re-appended below.
	if _, err := editor.applyCodexHerdRHook(path, false); err != nil {
		return "", nil, err
	}
	existingMap = nil
	if err := toml.Unmarshal([]byte(editor.render()), &existingMap); err != nil {
		return "", nil, fmt.Errorf(messages.SyncCodexExistingConfigInvalidFmt, path, err)
	}

	for _, key := range codexManagedRootScalarKeys {
		pathParts := []string{key}
		if value, ok := valueAtPath(managedMap, pathParts); ok {
			if err := setManagedCodexPath(editor, existingMap, pathParts, value); err != nil {
				return "", nil, err
			}
			continue
		}
		editor.removePath(pathParts)
	}

	for _, key := range config.CodexKnownManagedFeatureKeys() {
		pathParts := []string{codexFeaturesKey, key}
		if value, ok := valueAtPath(managedMap, pathParts); ok {
			if err := setManagedCodexPath(editor, existingMap, pathParts, value); err != nil {
				return "", nil, err
			}
			continue
		}
		editor.removePath(pathParts)
	}

	directOnlyNamespacesPath := []string{codexFeaturesKey, codexCodeModeKey, codexDirectOnlyToolNamespacesKey}
	if value, ok := valueAtPath(managedMap, directOnlyNamespacesPath); ok {
		if err := setManagedCodexPath(editor, existingMap, directOnlyNamespacesPath, value); err != nil {
			return "", nil, err
		}
	} else {
		editor.removePath(directOnlyNamespacesPath)
	}

	statuslinePath := []string{codexTUIKey, codexStatusLineKey}
	if value, ok := valueAtPath(managedMap, statuslinePath); ok {
		if err := setManagedCodexPath(editor, existingMap, statuslinePath, value); err != nil {
			return "", nil, err
		}
	} else {
		editor.removePath(statuslinePath)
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
		if parsed, ok := valueAtPath(managedMap, item.path); ok {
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
			if _, exists := valueAtPath(existingMap, item.path); !exists {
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
	editor.removeNamespace([]string{config.CodexMCPServersKey})
	if err := editor.appendMissingProjects(path, existingMap, managedMap, managed); err != nil {
		return "", nil, err
	}
	if managed.HerdREnabled {
		// Expand before the chime block is appended so user SessionStart groups
		// keep a stable position ahead of both managed hook blocks.
		if err := editor.expandCodexHookAssignment(path, codexSessionStartKey); err != nil {
			return "", nil, err
		}
		if err := editor.expandCodexHookAssignment(path, codexUserPromptKey); err != nil {
			return "", nil, err
		}
	}
	if _, err := editor.applyCodexChimeHook(path, managed.ChimeEnabled); err != nil {
		return "", nil, err
	}
	if _, err := editor.applyCodexHerdRHook(path, managed.HerdREnabled, managed.ProjectRoot, managed.WorkspaceRoot); err != nil {
		return "", nil, err
	}
	if fragment := extractNamespaceLines(managed.Content, []string{config.CodexMCPServersKey}); len(fragment) > 0 {
		editor.appendBlock(fragment)
	}

	out := editor.render()
	var renderCheck map[string]any
	if err := toml.Unmarshal([]byte(out), &renderCheck); err != nil {
		return "", nil, fmt.Errorf("merged Codex config is invalid TOML: %w", err)
	}
	return out, warning, nil
}

func setManagedCodexPath(editor *codexTomlEditor, existing map[string]any, path []string, value any) error {
	if current, ok := valueAtPath(existing, path); ok && reflect.DeepEqual(current, value) {
		return nil
	}
	literal, err := tomlLiteral(value)
	if err != nil {
		return err
	}
	editor.setPathValue(path, literal, value)
	return nil
}

// cleanCodexChimeHook removes only Agent Layer-owned Codex chime hooks from
// .codex/config.toml. It is used when Codex is disabled, so the normal Codex
// config merge path will not run. A symlinked config path is left alone unless
// it holds the hook, which fails instead of rewriting a file outside the
// repository.
func cleanCodexChimeHook(sys System, root string) error {
	target, exists, err := existingChimeCleanupTarget(sys, root, projection.CodexConfigPath)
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
	editor := newCodexTomlEditor(existing)
	changed, err := editor.applyCodexChimeHook(path, false)
	if err != nil {
		return err
	}
	if herdRChanged, herdRErr := editor.applyCodexHerdRHook(path, false); herdRErr != nil {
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
	out := editor.render()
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
		if value, ok := valueAtPath(existing, managedPath); ok {
			if _, table := value.(map[string]any); !table {
				return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, strings.Join(managedPath, "."))
			}
		}
	}
	for _, rootPath := range trustedRoots {
		if rootPath == "" {
			continue
		}
		if value, ok := valueAtPath(existing, []string{codexProjectsKey, rootPath}); ok {
			if _, table := value.(map[string]any); !table {
				return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, "projects."+tomlpatch.FormatKey(rootPath))
			}
		}
	}
	// A managed root scalar that we will write (e.g. model) cannot coexist with an
	// existing table of the same name (a [model] header); emit the actionable shape
	// message instead of the opaque go-toml render-check error.
	for _, key := range codexManagedRootScalarKeys {
		if _, willSet := valueAtPath(managed, []string{key}); !willSet {
			continue
		}
		if value, ok := valueAtPath(existing, []string{key}); ok {
			if _, table := value.(map[string]any); table {
				return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, key)
			}
		}
	}
	return nil
}

func newCodexTomlEditor(content string) *codexTomlEditor {
	return &codexTomlEditor{lines: strings.Split(content, "\n")}
}

func (e *codexTomlEditor) render() string {
	lines := collapseConsecutiveBlankLines(tomlpatch.TrimTrailingEmptyLines(e.lines))
	return strings.Join(lines, "\n") + "\n"
}

func (e *codexTomlEditor) replaceAgentLayerHeader() {
	newHeaderLines := headerLines(codexPartialHeader)
	preambleEnd := e.leadingPreambleEnd()
	for _, known := range []string{codexHeader, codexHeaderWithStatusline, codexPartialHeader} {
		knownLines := headerLines(known)
		if start, ok := findLineSequence(e.lines[:preambleEnd], knownLines); ok {
			e.lines = replaceLineRange(e.lines, start, start+len(knownLines), newHeaderLines)
			return
		}
	}
	e.lines = append(append([]string{}, newHeaderLines...), e.lines...)
}

func (e *codexTomlEditor) leadingPreambleEnd() int {
	for i, line := range e.lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		return i
	}
	return len(e.lines)
}

func (e *codexTomlEditor) setPathValue(path []string, literal string, value any) {
	if len(path) > 1 && e.mutateRootInlineTable(path[0], func(table map[string]any) {
		setNestedValue(table, path[1:], literalValue{literal: literal})
	}) {
		return
	}
	// Update an existing key line in place so repeated syncs stay byte-stable and a
	// user's inline comment and the surrounding blank lines are preserved. Only
	// fall through to a fresh insert when the key is absent.
	if ranges := e.rangesForExactPath(path); len(ranges) > 0 {
		e.replaceAssignmentValue(ranges, literal)
		return
	}
	// A value stored as [[path]] array tables has no assignment line. Replace those
	// tables (and their descendants) in place, without declaring a parent table.
	if ranges := e.rangesForArrayTablePath(path); len(ranges) > 0 {
		first := ranges[0].start
		e.removeRanges(ranges)
		if replacement := arrayTableLines(path, value); len(replacement) > 0 {
			e.lines = replaceLineRange(e.lines, first, first, replacement)
			return
		}
		// Empty arrays and scalars need an assignment in an existing ancestor's
		// context, or at the root. A new parent header could redeclare a table
		// already defined by a dotted sibling assignment.
		tableStart, prefixLen := -1, 0
		for _, header := range e.headerLines() {
			if header.parsed && len(header.path) > prefixLen && len(header.path) < len(path) && pathHasPrefix(path, header.path) {
				tableStart, prefixLen = header.index, len(header.path)
			}
		}
		line := tomlpatch.FormatDottedKeyPath(path[prefixLen:]) + " = " + literal
		if tableStart >= 0 {
			e.lines = replaceLineRange(e.lines, tableStart+1, tableStart+1, []string{line})
		} else {
			e.insertRootLine(line)
		}
		return
	}
	if len(path) == 1 {
		e.insertRootLine(tomlpatch.FormatDottedKeyPath(path) + " = " + literal)
		return
	}
	tablePath := path[:len(path)-1]
	key := path[len(path)-1]
	tableStart, ok := e.tableHeaderIndex(tablePath)
	if !ok {
		// A [tablePath] header would redeclare a table that dotted keys already
		// define, so extend those dotted keys in their own context instead.
		if sibling, ok := e.dottedAncestorAssignment(tablePath); ok {
			startLine := e.lines[sibling.start]
			indent := startLine[:len(startLine)-len(strings.TrimLeft(startLine, " \t"))]
			line := indent + tomlpatch.FormatDottedKeyPath(path[len(sibling.tablePath):]) + " = " + literal
			e.lines = replaceLineRange(e.lines, sibling.end+1, sibling.end+1, []string{line})
			return
		}
		e.appendBlock([]string{"[" + tomlpatch.FormatDottedKeyPath(tablePath) + "]"})
		tableStart = len(e.lines) - 1
	}
	insertAt := tableStart + 1
	e.lines = append(e.lines[:insertAt], append([]string{tomlpatch.FormatKey(key) + " = " + literal}, e.lines[insertAt:]...)...)
}

// replaceAssignmentValue rewrites the first assignment range's value with literal
// (keeping its left-hand side, and any inline comment when it is a single line)
// and deletes any duplicate ranges for the same key.
func (e *codexTomlEditor) replaceAssignmentValue(ranges []lineRange, literal string) {
	for i := len(ranges) - 1; i >= 1; i-- {
		r := ranges[i]
		e.lines = append(e.lines[:r.start], e.lines[r.end+1:]...)
	}
	e.rewriteAssignment(ranges[0].start, ranges[0].end, literal)
}

// rewriteAssignment replaces the assignment spanning lines start..end with a
// single line that keeps its left-hand side, and any inline comment when it is
// a single line, followed by value.
func (e *codexTomlEditor) rewriteAssignment(start int, end int, value string) {
	startLine := e.lines[start]
	// Callers pass assignment lines only, so the key/value `=` is always
	// present; Cut returns the whole (comment-stripped) line as lhs otherwise.
	lhs, _, _ := strings.Cut(stripLineComment(startLine), "=")
	newLine := strings.TrimRight(lhs, " \t") + " = " + value
	if start == end {
		if comment := tomlpatch.InlineComment(startLine, tomlpatch.StateNone); comment != "" {
			newLine += " " + comment
		}
	}
	e.lines = replaceLineRange(e.lines, start, end+1, []string{newLine})
}

func stripLineComment(line string) string {
	commentPos, _ := tomlpatch.ScanLineForComment(line, tomlpatch.StateNone)
	if commentPos < 0 {
		return line
	}
	return line[:commentPos]
}

func (e *codexTomlEditor) removePath(path []string) {
	if len(path) > 1 && e.mutateRootInlineTable(path[0], func(table map[string]any) {
		deleteNestedValue(table, path[1:])
	}) {
		return
	}
	ranges := e.rangesForExactPath(path)
	e.removeRanges(ranges)
}

func (e *codexTomlEditor) removeNamespace(path []string) {
	ranges := e.rangesForNamespace(path)
	e.removeRanges(ranges)
}

func (e *codexTomlEditor) appendBlock(block []string) {
	block = tomlpatch.TrimEmptyLines(block)
	if len(block) == 0 {
		return
	}
	e.lines = tomlpatch.TrimTrailingEmptyLines(e.lines)
	if len(e.lines) > 0 && strings.TrimSpace(e.lines[len(e.lines)-1]) != "" {
		e.lines = append(e.lines, "")
	}
	e.lines = append(e.lines, block...)
}

func (e *codexTomlEditor) applyCodexChimeHook(path string, enabled bool) (bool, error) {
	changed, err := e.removeCodexChimeHook(path)
	if err != nil {
		return false, err
	}
	if !enabled {
		return changed, nil
	}
	if err := e.expandCodexHookAssignment(path, codexStopKey); err != nil {
		return false, err
	}
	if e.rootInlineTableExists(hooksKey) {
		return false, fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, hooksKey)
	}
	var builder strings.Builder
	appendCodexChimeBlock(&builder)
	e.appendBlock(strings.Split(strings.TrimSuffix(builder.String(), "\n"), "\n"))
	return true, nil
}

// expandCodexHookAssignment converts an existing hooks.<event> assignment into
// array-table blocks so a managed hook block can be appended without creating a
// duplicate TOML path.
func (e *codexTomlEditor) expandCodexHookAssignment(path string, event string) error {
	eventPath := hooksKey + "." + event
	eventHooksPath := eventPath + "." + hooksKey
	var assignment assignmentInfo
	var found bool
	e.walkAssignments(func(info assignmentInfo) {
		if slices.Equal(info.fullPath, []string{hooksKey, event}) {
			assignment = info
			found = true
		}
	})
	if !found {
		return nil
	}
	fragment := strings.Join(e.lines[assignment.start:assignment.end+1], "\n")
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(fragment), &parsed); err != nil {
		return fmt.Errorf(messages.SyncCodexExistingConfigInvalidFmt, path, err)
	}
	value, _ := valueAtPath(parsed, assignment.keyPath)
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
			lines = append(lines, tomlpatch.FormatKey(key)+" = "+formatInlineValue(entryMap[key]))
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
					lines = append(lines, tomlpatch.FormatKey(key)+" = "+formatInlineValue(hookMap[key]))
				}
			}
		}
	}
	e.removeRanges([]lineRange{{start: assignment.start, end: assignment.end}})
	e.appendBlock(lines)
	return nil
}

func (e *codexTomlEditor) removeCodexChimeHook(path string) (bool, error) {
	ranges, err := e.managedCodexChimeRegions(path)
	if err != nil {
		return false, err
	}
	changed := false
	if len(ranges) > 0 {
		e.removeRanges(ranges)
		changed = true
	}
	unmarked := e.unmarkedCodexChimeStopGroupRanges()
	if len(unmarked) > 0 {
		e.removeRanges(unmarked)
		changed = true
	}
	if err := e.rejectAmbiguousCodexChimeHook(path); err != nil {
		return false, err
	}
	return changed, nil
}

// rejectAmbiguousCodexChimeHook reports remaining exact chime commands that
// cannot be proven to belong to an Agent Layer-managed hook region.
func (e *codexTomlEditor) rejectAmbiguousCodexChimeHook(path string) error {
	if !e.containsActiveCodexChimeCommand() {
		return nil
	}
	content := e.render()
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
func (e *codexTomlEditor) containsActiveCodexChimeCommand() bool {
	commands := managedChimeCommandVariants(agentLayerCodexChimeCommand)
	found := false
	tomlpatch.WalkLinesOutsideMultiline(e.lines, func(_ int, line string, state tomlpatch.StringState) tomlpatch.LineWalkResult {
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

func (e *codexTomlEditor) managedCodexChimeRegions(path string) ([]lineRange, error) {
	open := -1
	var invalid bool
	markerCount := 0
	var ranges []lineRange
	tomlpatch.WalkLinesOutsideMultiline(e.lines, func(i int, line string, _ tomlpatch.StringState) tomlpatch.LineWalkResult {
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
			if e.codexChimeRegionHasTrailingContent(i + 1) {
				invalid = true
				return tomlpatch.LineWalkResult{Stop: true}
			}
			removalRanges, ok := e.codexChimeRegionRemovalRanges(lineRange{start: open, end: i})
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

func (e *codexTomlEditor) codexChimeRegionRemovalRanges(marker lineRange) ([]lineRange, bool) {
	ranges := []lineRange{
		{start: marker.start, end: marker.start},
		{start: marker.end, end: marker.end},
	}
	removedChimeGroup := false
	headers := e.headerLines()
	for i, header := range headers {
		if header.index <= marker.start || header.index >= marker.end {
			continue
		}
		if !header.parsed {
			return nil, false
		}
		if !header.isArray || !slices.Equal(header.path, []string{hooksKey, codexStopKey}) {
			continue
		}
		if removedChimeGroup {
			return nil, false
		}
		groupEnd := marker.end - 1
		for j := i + 1; j < len(headers); j++ {
			next := headers[j]
			if next.index >= marker.end {
				break
			}
			if next.index <= header.index {
				continue
			}
			if !next.parsed {
				return nil, false
			}
			if slices.Equal(next.path, []string{hooksKey, codexStopKey}) || !pathHasPrefix(next.path, []string{hooksKey, codexStopKey}) {
				groupEnd = next.index - 1
				break
			}
		}
		group := lineRange{start: header.index, end: groupEnd}
		if !e.codexStopGroupIsExactChimeOnly(group) {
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

func (e *codexTomlEditor) codexChimeRegionHasTrailingContent(start int) bool {
	for i := start; i < len(e.lines); i++ {
		line := e.lines[i]
		if _, _, ok := tomlpatch.ParseHeader(line); ok {
			return false
		}
		trimmed := strings.TrimSpace(stripLineComment(line))
		if trimmed == "" {
			continue
		}
		return true
	}
	return false
}

func (e *codexTomlEditor) unmarkedCodexChimeStopGroupRanges() []lineRange {
	headers := e.headerLines()
	var ranges []lineRange
	for i, header := range headers {
		if !header.parsed || !header.isArray || !slices.Equal(header.path, []string{hooksKey, codexStopKey}) {
			continue
		}
		end := len(e.lines)
		for j := i + 1; j < len(headers); j++ {
			next := headers[j]
			if !next.parsed {
				end = next.index
				break
			}
			if slices.Equal(next.path, []string{hooksKey, codexStopKey}) || !pathHasPrefix(next.path, []string{hooksKey, codexStopKey}) {
				end = next.index
				break
			}
		}
		r := lineRange{start: header.index, end: end - 1}
		if e.codexStopGroupIsExactChimeOnly(r) {
			ranges = append(ranges, r)
		}
	}
	return ranges
}

func (e *codexTomlEditor) codexStopGroupIsExactChimeOnly(r lineRange) bool {
	fragment := strings.Join(e.lines[r.start:r.end+1], "\n")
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

func (e *codexTomlEditor) insertRootLine(line string) {
	insertAt := e.firstTableIndex()
	if insertAt < len(e.lines) {
		for insertAt > 0 && strings.HasPrefix(strings.TrimSpace(e.lines[insertAt-1]), "#") {
			insertAt--
		}
	}
	if insertAt > 0 && strings.TrimSpace(e.lines[insertAt-1]) != "" {
		e.lines = append(e.lines[:insertAt], append([]string{"", line}, e.lines[insertAt:]...)...)
		return
	}
	e.lines = append(e.lines[:insertAt], append([]string{line}, e.lines[insertAt:]...)...)
}

// codexHeaderLine is a real TOML table header line (outside any multiline
// string) with its parsed dotted path.
type codexHeaderLine struct {
	index   int
	path    []string
	parsed  bool
	isArray bool
}

// headerLines returns every real table-header line in order. Header-looking
// lines inside multiline string bodies are skipped so shared user config that
// embeds such text (e.g. a "[mcp_servers.x]" line in a triple-quoted value) is
// not misparsed as a table and corrupted on sync.
func (e *codexTomlEditor) headerLines() []codexHeaderLine {
	var out []codexHeaderLine
	tomlpatch.WalkLinesOutsideMultiline(e.lines, func(i int, line string, _ tomlpatch.StringState) tomlpatch.LineWalkResult {
		name, isArray, ok := tomlpatch.ParseHeader(line)
		if !ok {
			return tomlpatch.LineWalkResult{}
		}
		path, parsed := tomlpatch.ParseKeyPath(name)
		out = append(out, codexHeaderLine{index: i, path: path, parsed: parsed, isArray: isArray})
		return tomlpatch.LineWalkResult{}
	})
	return out
}

func (e *codexTomlEditor) firstTableIndex() int {
	if headers := e.headerLines(); len(headers) > 0 {
		return headers[0].index
	}
	return len(e.lines)
}

func (e *codexTomlEditor) tableHeaderIndex(path []string) (int, bool) {
	for _, header := range e.headerLines() {
		if header.isArray || !header.parsed {
			continue
		}
		if slices.Equal(header.path, path) {
			return header.index, true
		}
	}
	return 0, false
}

// dottedAncestorAssignment finds an assignment whose dotted key defines
// tablePath or one of its ancestors, such as `features.multi_agent = true` at
// the root for tablePath [features]. Only the context of the deepest ancestor
// header (or the root) can hold one, because a dotted key in a shallower
// context cannot define a table that a deeper header declares.
func (e *codexTomlEditor) dottedAncestorAssignment(tablePath []string) (assignmentInfo, bool) {
	var context []string
	for _, header := range e.headerLines() {
		if header.parsed && !header.isArray && len(header.path) > len(context) && len(header.path) < len(tablePath) && pathHasPrefix(tablePath, header.path) {
			context = header.path
		}
	}
	var found assignmentInfo
	ok := false
	e.walkAssignments(func(info assignmentInfo) {
		if ok || !info.standardContext || !slices.Equal(info.tablePath, context) {
			return
		}
		depth := len(info.tablePath)
		for depth < len(tablePath) && depth < len(info.fullPath)-1 && info.fullPath[depth] == tablePath[depth] {
			depth++
		}
		if depth > len(info.tablePath) {
			found, ok = info, true
		}
	})
	return found, ok
}

func (e *codexTomlEditor) rangesForExactPath(path []string) []lineRange {
	var ranges []lineRange
	e.walkAssignments(func(info assignmentInfo) {
		if slices.Equal(info.fullPath, path) {
			ranges = append(ranges, lineRange{start: info.start, end: info.end})
		}
	})
	return ranges
}

// arrayTableLines renders a non-empty array of tables as [[path]] blocks with
// inline values, or returns nil when value is not an array of tables.
func arrayTableLines(path []string, value any) []string {
	entries, ok := value.([]any)
	if !ok || len(entries) == 0 {
		return nil
	}
	var lines []string
	for _, entry := range entries {
		entryMap, ok := entry.(map[string]any)
		if !ok {
			return nil
		}
		lines = append(lines, "[["+tomlpatch.FormatDottedKeyPath(path)+"]]")
		keys := slices.Sorted(maps.Keys(entryMap))
		for _, key := range keys {
			lines = append(lines, tomlpatch.FormatKey(key)+" = "+formatInlineValue(entryMap[key]))
		}
	}
	return lines
}

// rangesForArrayTablePath returns the blocks of every header at or below path
// when path is stored as [[path]] array tables. Trailing blank and comment lines
// are left in place because they lead the following table.
func (e *codexTomlEditor) rangesForArrayTablePath(path []string) []lineRange {
	headers := e.headerLines()
	found := false
	for _, header := range headers {
		if header.parsed && header.isArray && slices.Equal(header.path, path) {
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	var ranges []lineRange
	for i, header := range headers {
		if !header.parsed || !pathHasPrefix(header.path, path) {
			continue
		}
		end := len(e.lines)
		if i+1 < len(headers) {
			end = headers[i+1].index
		}
		ranges = append(ranges, lineRange{start: header.index, end: end - 1})
	}
	ranges = mergeLineRanges(ranges)
	// Lines inside a multiline string body are value content, never trimmable comments.
	outsideMultiline := make([]bool, len(e.lines))
	tomlpatch.WalkLinesOutsideMultiline(e.lines, func(i int, _ string, _ tomlpatch.StringState) tomlpatch.LineWalkResult {
		outsideMultiline[i] = true
		return tomlpatch.LineWalkResult{}
	})
	for i := range ranges {
		for ranges[i].end > ranges[i].start && outsideMultiline[ranges[i].end] {
			line := strings.TrimSpace(e.lines[ranges[i].end])
			if line != "" && !strings.HasPrefix(line, "#") {
				break
			}
			ranges[i].end--
		}
	}
	return ranges
}

func (e *codexTomlEditor) rangesForNamespace(path []string) []lineRange {
	var ranges []lineRange
	headers := e.headerLines()
	for k, header := range headers {
		if !header.parsed || !pathHasPrefix(header.path, path) {
			continue
		}
		// The block runs from this header to the line before the next real header
		// (or end of file). Using the multiline-aware header list means a
		// header-looking line inside a string body cannot truncate the block early.
		end := len(e.lines)
		if k+1 < len(headers) {
			end = headers[k+1].index
		}
		ranges = append(ranges, lineRange{start: header.index, end: end - 1})
	}
	e.walkAssignments(func(info assignmentInfo) {
		if pathHasPrefix(info.fullPath, path) {
			ranges = append(ranges, lineRange{start: info.start, end: info.end})
		}
	})
	return ranges
}

func (e *codexTomlEditor) removeRanges(ranges []lineRange) {
	if len(ranges) == 0 {
		return
	}
	ranges = mergeLineRanges(ranges)
	for i := len(ranges) - 1; i >= 0; i-- {
		r := ranges[i]
		e.lines = append(e.lines[:r.start], e.lines[r.end+1:]...)
	}
}

func (e *codexTomlEditor) walkAssignments(fn func(assignmentInfo)) {
	var tablePath []string
	standardContext := true
	tomlpatch.WalkLinesOutsideMultiline(e.lines, func(i int, line string, state tomlpatch.StringState) tomlpatch.LineWalkResult {
		if name, isArray, ok := tomlpatch.ParseHeader(line); ok {
			var parsedOK bool
			tablePath, parsedOK = tomlpatch.ParseKeyPath(name)
			standardContext = parsedOK && !isArray
			return tomlpatch.LineWalkResult{}
		}
		keyPath, ok := tomlpatch.AssignmentKeyPath(line, state)
		if !ok {
			return tomlpatch.LineWalkResult{}
		}
		end := tomlpatch.MultilineValueEndIndex(e.lines, i)
		fullPath := append(append([]string(nil), tablePath...), keyPath...)
		fn(assignmentInfo{start: i, end: end, fullPath: fullPath, keyPath: keyPath, tablePath: tablePath, standardContext: standardContext})
		return tomlpatch.LineWalkResult{AdvanceTo: end}
	})
}

func (e *codexTomlEditor) mutateRootInlineTable(top string, mutate func(map[string]any)) bool {
	var target *assignmentInfo
	e.walkAssignments(func(info assignmentInfo) {
		if target != nil || len(info.tablePath) != 0 || len(info.keyPath) != 1 || info.keyPath[0] != top {
			return
		}
		target = &info
	})
	if target == nil {
		return false
	}
	assignment := strings.Join(e.lines[target.start:target.end+1], "\n")
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(assignment), &parsed); err != nil {
		return false
	}
	table, ok := parsed[top].(map[string]any)
	if !ok {
		return false
	}
	mutate(table)
	replacement := []string{}
	if len(table) > 0 {
		startLine := e.lines[target.start]
		indent := startLine[:len(startLine)-len(strings.TrimLeft(startLine, " \t"))]
		newLine := indent + tomlpatch.FormatKey(top) + " = " + formatInlineValue(table)
		// Preserve a single-line inline table's trailing comment; a multiline inline
		// table has no single unambiguous comment line to carry over.
		if target.start == target.end {
			if comment := tomlpatch.InlineComment(startLine, tomlpatch.StateNone); comment != "" {
				newLine += " " + comment
			}
		}
		replacement = []string{newLine}
	}
	e.lines = replaceLineRange(e.lines, target.start, target.end+1, replacement)
	return true
}

func (e *codexTomlEditor) appendMissingProjects(path string, existing, managedMap map[string]any, managed codexManagedConfig) error {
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
		if e.rootInlineTableExists(config.CodexProjectsKey) {
			return fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, config.CodexProjectsKey)
		}
		_, explicit := valueAtPath(managed.AgentSpecific, []string{config.CodexProjectsKey, projectPath})
		tracked := projectPath == managed.WorktreeTrustRoot && projectPath != managed.TrustedRoot && !explicit
		e.appendBlock(renderProjectBlock(projectPath, entry, tracked))
	}
	return nil
}

func (e *codexTomlEditor) pruneWorktreeTrust(existing map[string]any, managed codexManagedConfig) error {
	// The marker is attached only to seeded trust assignments. An unmarked
	// entry may predate tracking or belong to the user, even at a worktree path.
	var grants []assignmentInfo
	e.walkAssignments(func(info assignmentInfo) {
		if !info.standardContext || len(info.tablePath) != 2 || info.tablePath[0] != config.CodexProjectsKey ||
			!slices.Equal(info.keyPath, []string{codexTrustLevelKey}) || info.start != info.end {
			return
		}
		line := e.lines[info.start]
		comment := tomlpatch.InlineComment(line, tomlpatch.StateNone)
		if strings.TrimSpace(strings.TrimPrefix(comment, "#")) != codexWorktreeTrustMarker {
			return
		}
		level, _ := valueAtPath(existing, info.fullPath)
		if explicitLevel, explicit := valueAtPath(managed.AgentSpecific, info.fullPath); explicit {
			if !reflect.DeepEqual(level, explicitLevel) {
				// Only the original generated grant can be replaced here.
				if level != codexTrustLevelTrusted {
					return
				}
				e.rewriteAssignment(info.start, info.end, formatInlineValue(explicitLevel))
			}
			e.lines[info.start] = strings.TrimRight(stripLineComment(e.lines[info.start]), " \t")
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
	var remove []lineRange
	for _, grant := range grants {
		if slices.ContainsFunc(live, func(path string) bool {
			return providerhome.SamePath(path, grant.tablePath[1])
		}) {
			continue
		}
		remove = append(remove, lineRange{start: grant.start, end: grant.end})
		value, _ := valueAtPath(existing, grant.tablePath)
		entry, _ := value.(map[string]any)
		// Drop the empty table, keeping user keys and adjacent comments in place.
		if len(entry) == 1 {
			if header, ok := e.tableHeaderIndex(grant.tablePath); ok {
				remove = append(remove, lineRange{start: header, end: header})
			}
		}
	}
	e.removeRanges(remove)
	return nil
}

// rootInlineTableExists reports whether top is defined as a single root-level
// assignment (an inline table such as `projects = { ... }`), which forbids a
// later `[top.<key>]` table header.
func (e *codexTomlEditor) rootInlineTableExists(top string) bool {
	found := false
	e.walkAssignments(func(info assignmentInfo) {
		if len(info.tablePath) == 0 && len(info.keyPath) == 1 && info.keyPath[0] == top {
			found = true
		}
	})
	return found
}

type assignmentInfo struct {
	start     int
	end       int
	fullPath  []string
	keyPath   []string
	tablePath []string
	// standardContext reports that the assignment is at the root or under a
	// parsed [table] header, not an array table or an unparsable header.
	standardContext bool
}

type lineRange struct {
	start int
	end   int
}

type literalValue struct {
	literal string
}

func extractNamespaceLines(content string, namespace []string) []string {
	editor := newCodexTomlEditor(content)
	ranges := editor.rangesForNamespace(namespace)
	ranges = mergeLineRanges(ranges)
	var out []string
	for _, r := range ranges {
		if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
			out = append(out, "")
		}
		out = append(out, tomlpatch.TrimEmptyLines(editor.lines[r.start:r.end+1])...)
	}
	return out
}

func renderProjectBlock(projectPath string, entry map[string]any, trackedWorktreeTrust bool) []string {
	keys := slices.Sorted(maps.Keys(entry))
	lines := make([]string, 0, 1+len(keys))
	lines = append(lines, "[projects."+tomlpatch.FormatKey(projectPath)+"]")
	for _, key := range keys {
		line := tomlpatch.FormatKey(key) + " = " + formatInlineValue(entry[key])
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

func valueAtPath(root map[string]any, path []string) (any, bool) {
	var current any = root
	for _, part := range path {
		table, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = table[part]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

func setNestedValue(table map[string]any, path []string, value literalValue) {
	if len(path) == 1 {
		table[path[0]] = value
		return
	}
	next, ok := table[path[0]].(map[string]any)
	if !ok {
		next = map[string]any{}
	}
	table[path[0]] = next
	setNestedValue(next, path[1:], value)
}

func deleteNestedValue(table map[string]any, path []string) {
	if len(path) == 1 {
		delete(table, path[0])
		return
	}
	next, ok := table[path[0]].(map[string]any)
	if !ok {
		return
	}
	deleteNestedValue(next, path[1:])
	if len(next) == 0 {
		delete(table, path[0])
	}
}

func tomlLiteral(value any) (string, error) {
	if _, ok := value.(map[string]any); ok {
		return "", fmt.Errorf("cannot render TOML table as scalar literal")
	}
	return formatInlineValue(value), nil
}

func formatInlineValue(value any) string {
	switch v := value.(type) {
	case literalValue:
		return v.literal
	case string:
		return fmt.Sprintf("%q", v)
	case bool:
		return strconv.FormatBool(v)
	case int64:
		return fmt.Sprintf("%d", v)
	case float64:
		return fmt.Sprintf("%v", v)
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			parts = append(parts, formatInlineValue(item))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []string:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			parts = append(parts, formatInlineValue(item))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := slices.Sorted(maps.Keys(v))
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			parts = append(parts, tomlpatch.FormatKey(key)+" = "+formatInlineValue(v[key]))
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	default:
		return fmt.Sprintf("%v", v)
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

func replaceLineRange(lines []string, start int, end int, replacement []string) []string {
	out := make([]string, 0, len(lines)-(end-start)+len(replacement))
	out = append(out, lines[:start]...)
	out = append(out, replacement...)
	out = append(out, lines[end:]...)
	return out
}

func mergeLineRanges(ranges []lineRange) []lineRange {
	if len(ranges) == 0 {
		return nil
	}
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].start == ranges[j].start {
			return ranges[i].end < ranges[j].end
		}
		return ranges[i].start < ranges[j].start
	})
	merged := []lineRange{ranges[0]}
	for _, r := range ranges[1:] {
		last := &merged[len(merged)-1]
		if r.start <= last.end+1 {
			if r.end > last.end {
				last.end = r.end
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged
}

func collapseConsecutiveBlankLines(lines []string) []string {
	out := make([]string, 0, len(lines))
	previousBlank := false
	for _, line := range lines {
		blank := strings.TrimSpace(line) == ""
		if blank && previousBlank {
			continue
		}
		out = append(out, line)
		previousBlank = blank
	}
	return out
}

func pathHasPrefix(path []string, prefix []string) bool {
	if len(path) < len(prefix) {
		return false
	}
	return slices.Equal(path[:len(prefix)], prefix)
}
