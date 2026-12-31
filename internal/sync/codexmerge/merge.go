// Package codexmerge overlays Agent Layer's managed Codex configuration on an
// existing Codex config.toml. It transforms file contents; its caller reads,
// checks, and publishes the file. Pruning worktree trust also asks Git which
// worktrees are live.
package codexmerge

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/providertrust"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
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
	// Content is the complete generated config, used verbatim when no config exists.
	Content string
	// TrustedRoot is the canonical project root that Content trusts.
	TrustedRoot string
	// WorktreeTrustRoot is the linked worktree that Content also trusts, if any.
	WorktreeTrustRoot string
	// PruneWorktreeTrust removes tracked trust for worktrees that no longer exist.
	PruneWorktreeTrust bool
	// AgentSpecific is the user's Codex passthrough configuration.
	AgentSpecific map[string]any
	// ChimeEnabled installs the managed chime hook.
	ChimeEnabled bool
	// HerdRCommand is the managed HerdR hook command. Empty means no hook.
	HerdRCommand string
}

type codexPathValue struct {
	path  []string
	value any
}

// TerminalTitle returns the terminal title items with the HerdR identity entry.
// Explicit agent settings take precedence over the existing native title.
func TerminalTitle(agentSpecific, existingNative map[string]any) ([]any, error) {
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
	// Strip the managed chime before comparing managed paths so hooks.Stop compares
	// only user entries and [[hooks.Stop]] replacement cannot split a marker region.
	if _, err := removeCodexChimeHook(editor, path); err != nil {
		return "", nil, err
	}
	// Strip the managed HerdR block for the same reason: hooks.SessionStart then
	// compares only user entries, and the block is re-appended below.
	if _, err := applyCodexHerdRHook(editor, path, ""); err != nil {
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
		pathParts := []string{FeaturesKey, key}
		if value, ok := tomlpatch.ValueAtPath(managedMap, pathParts); ok {
			if err := setManagedCodexPath(editor, existingMap, pathParts, value); err != nil {
				return "", nil, err
			}
			continue
		}
		editor.RemovePath(pathParts)
	}

	directOnlyNamespacesPath := []string{FeaturesKey, CodeModeKey, DirectOnlyToolNamespacesKey}
	if value, ok := tomlpatch.ValueAtPath(managedMap, directOnlyNamespacesPath); ok {
		if err := setManagedCodexPath(editor, existingMap, directOnlyNamespacesPath, value); err != nil {
			return "", nil, err
		}
	} else {
		editor.RemovePath(directOnlyNamespacesPath)
	}

	statuslinePath := []string{TUIKey, StatusLineKey}
	if value, ok := tomlpatch.ValueAtPath(managedMap, statuslinePath); ok {
		if err := setManagedCodexPath(editor, existingMap, statuslinePath, value); err != nil {
			return "", nil, err
		}
	} else {
		editor.RemovePath(statuslinePath)
	}
	if herdREnabled {
		titlePath := []string{TUIKey, herdr.CodexTitleKey}
		title, err := TerminalTitle(managed.AgentSpecific, existingMap)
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
		if slices.Equal(item.path, []string{nativehook.HooksKey, nativehook.StopEvent}) {
			value = withoutCodexChimeStopEntries(value)
		}
		if slices.Equal(item.path, []string{nativehook.HooksKey, nativehook.SessionStartEvent}) || slices.Equal(item.path, []string{nativehook.HooksKey, nativehook.UserPromptEvent}) {
			value = withoutCodexHerdRSessionStartEntries(value)
		}
		// An empty user list beside a managed hook block adds nothing; writing it
		// would only declare a [hooks] parent that the expansion below leaves empty.
		if len(item.path) == 2 && item.path[0] == nativehook.HooksKey && slices.Contains(managedHookEvents, item.path[1]) && isEmptyCodexHookList(value) {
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
		if err := expandCodexHookAssignment(editor, path, nativehook.SessionStartEvent); err != nil {
			return "", nil, err
		}
		if err := expandCodexHookAssignment(editor, path, nativehook.UserPromptEvent); err != nil {
			return "", nil, err
		}
	}
	if _, err := applyCodexChimeHook(editor, path, managed.ChimeEnabled); err != nil {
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
	chimeChanged, err := applyCodexChimeHook(editor, path, false)
	if err != nil {
		return "", false, err
	}
	herdRChanged, err := applyCodexHerdRHook(editor, path, "")
	if err != nil {
		return "", false, err
	}
	if !chimeChanged && !herdRChanged {
		return existing, false, nil
	}
	content = editor.Render()
	if err := checkMergedTOML(content); err != nil {
		return "", true, err
	}
	return content, true, nil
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
