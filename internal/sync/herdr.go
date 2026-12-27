package sync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

const (
	agentLayerHerdRMarker = "agent-layer-herdr"
	herdrCommandHookType  = `type = "command"`
	// HerdR persists session changes with a five-second debounce. Four bounded
	// verification attempts fit below this native-hook timeout without leaving
	// verification detached from the hook that reported the command.
	herdrTimeout            = herdr.HookTimeoutSeconds
	herdrMuseEvent          = "SessionStart"
	herdrMuseFirstTurnEvent = "UserPromptSubmit"
	herdrAgyProvider        = "agy"
	herdrGrokProvider       = "grok"
	herdrEnabledKey         = "enabled"
	codexHerdRBeginMarker   = "# BEGIN Agent Layer-managed HerdR recovery hook."
	codexHerdREndMarker     = "# END Agent Layer-managed HerdR recovery hook."
)

// herdrCommand is materialized during sync, rather than relying on a native
// hook retaining Agent Layer's environment. A development sync records the
// exact absolute source executable and bypass flag; release syncs use the
// normal `al` resolution. This deliberately does not persist any other env.
func herdrCommand(provider string, arguments ...string) (string, error) {
	return herdrCommandWithDevRoots(provider, arguments, arguments)
}

func herdrCommandForWorkspace(provider, configRoot, workspaceRoot string) (string, error) {
	return herdrCommandWithDevRoots(provider, []string{configRoot}, []string{configRoot, workspaceRoot})
}

func herdrCommandWithDevRoots(provider string, arguments []string, devRoots []string) (string, error) {
	argumentsText := ""
	for index, argument := range arguments {
		if canonical, err := filepath.EvalSymlinks(argument); index == 0 && err == nil {
			argument = canonical
		}
		argumentsText += " " + shellSingleQuote(argument)
	}
	executable, err := canonicalHerdRDevelopmentExecutable(devRoots...)
	if err != nil {
		return "", err
	}
	if executable != "" {
		quoted := shellSingleQuote(executable)
		return fmt.Sprintf("AL_DEV_BYPASS_VERSION_DISPATCH=1 AL_DEV_EXECUTABLE=%s exec %s hook herdr %s%s # %s", quoted, quoted, provider, argumentsText, agentLayerHerdRMarker), nil
	}
	return fmt.Sprintf("exec al hook herdr %s%s # %s", provider, argumentsText, agentLayerHerdRMarker), nil
}

// canonicalHerdRDevelopmentExecutable validates and canonicalizes root-scoped dev selection.
func canonicalHerdRDevelopmentExecutable(roots ...string) (string, error) {
	if len(roots) == 0 {
		return "", nil
	}
	executable := versiondispatch.DevelopmentExecutableForRoots(roots...)
	if executable == "" {
		return "", nil
	}
	if !filepath.IsAbs(executable) {
		return "", errors.New("development executable must be absolute")
	}
	canonical, err := filepath.EvalSymlinks(executable)
	if err == nil {
		var info os.FileInfo
		info, err = os.Stat(canonical) // #nosec G703 -- explicit development selection; metadata only, never opened or written.
		if err == nil {
			err = fsutil.RequireExecutable(canonical, info)
		}
	}
	if err != nil {
		return "", fmt.Errorf("selected development executable %q is missing or unusable: %w", executable, err)
	}
	return filepath.Clean(canonical), nil
}

func herdrHandler(command string) map[string]any {
	return map[string]any{chimeHandlerTypeKey: chimeHandlerCommandType, chimeHandlerCommandKey: command, chimeHandlerTimeoutKey: herdrTimeout}
}

func isHerdRHandler(value any) bool {
	handler, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if handler[chimeHandlerTypeKey] != chimeHandlerCommandType {
		return false
	}
	command, _ := handler[chimeHandlerCommandKey].(string)
	// Release and development hooks have always emitted this terminal marker.
	// A marker in an argument or filename does not establish hook ownership.
	return strings.HasSuffix(command, " # "+agentLayerHerdRMarker)
}

func injectClaudeHerdRHookAtRoot(settings map[string]any, configRoot string, devRoots ...string) error {
	roots := append([]string{configRoot}, devRoots...)
	command, err := herdrCommandWithDevRoots("claude", []string{configRoot}, roots)
	if err != nil {
		return err
	}
	return injectEventHook(settings, "SessionStart", command)
}

func injectEventHook(settings map[string]any, event, command string) error {
	raw, exists := settings[hooksKey]
	var hooks map[string]any
	if !exists {
		hooks = map[string]any{}
		settings[hooksKey] = hooks
	} else {
		var ok bool
		hooks, ok = raw.(map[string]any)
		if !ok {
			return fmt.Errorf("hooks must be a table")
		}
	}
	entries, _, err := removeManagedHandlers(hooks[event])
	if err != nil {
		return fmt.Errorf("hooks.%s: %w", event, err)
	}
	hooks[event] = append(entries, map[string]any{hooksKey: []any{herdrHandler(command)}})
	return nil
}

func removeManagedHandlers(value any) ([]any, bool, error) {
	if value == nil {
		return nil, false, nil
	}
	entries, ok := value.([]any)
	if !ok {
		return nil, false, fmt.Errorf("must be an array")
	}
	return filterHookGroupHandlers(entries, isHerdRHandler, nil)
}

// Keep user numbers exact when rewriting a file to remove managed hooks.
func decodeHerdRCleanupDocument(data []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var document map[string]any
	if err := decoder.Decode(&document); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, errors.New("trailing data after JSON value")
	}
	return document, nil
}

// Preserve diagnostics for malformed files bearing the literal marker. Only
// decoded handlers or keys establish ownership for cleanup.
func herdrCleanupDiagnostic(data []byte, err error) error {
	if !bytes.Contains(data, []byte(agentLayerHerdRMarker)) {
		return nil
	}
	return err
}

func cleanClaudeHerdRHook(sys System, root string) error {
	target, exists, err := existingChimeCleanupTarget(sys, root, projection.ClaudeSettingsPath)
	if err != nil || !exists {
		return err
	}
	path := target.path
	data, err := sys.ReadFile(path)
	if err != nil {
		return err
	}
	settings, err := decodeHerdRCleanupDocument(data)
	if err != nil {
		return herdrCleanupDiagnostic(data, fmt.Errorf("invalid Claude settings %s: %w", path, err))
	}
	hooks, ok := settings[hooksKey].(map[string]any)
	if !ok {
		return nil
	}
	entries, changed, err := removeManagedHandlers(hooks["SessionStart"])
	if err != nil {
		return herdrCleanupDiagnostic(data, err)
	}
	if !changed {
		return nil
	}
	if len(entries) == 0 {
		delete(hooks, "SessionStart")
	} else {
		hooks["SessionStart"] = entries
	}
	if len(hooks) == 0 {
		delete(settings, hooksKey)
	}
	if err := target.checkWritable(); err != nil {
		return err
	}
	output, err := sys.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return sys.WriteFileAtomic(path, append(output, '\n'), target.mode)
}

func writeAgyHerdRHook(sys System, root string) error {
	path := filepath.Join(root, ".agy", "config", "hooks.json")
	if err := ensureHerdRHookPathContained(sys, root, path); err != nil {
		return err
	}
	var document map[string]any
	data, err := sys.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf(messages.SyncReadFailedFmt, path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		document = map[string]any{}
	} else if err := json.Unmarshal(data, &document); err != nil || document == nil {
		return fmt.Errorf("invalid Antigravity hooks %s", path)
	}
	// Shared main-checkout Antigravity hooks stay independent of worktree-rooted
	// development executables so main and sibling worktrees never exec a deleted
	// worktree's dev binary.
	command, err := herdrCommand(herdrAgyProvider, root)
	if err != nil {
		return err
	}
	document[agentLayerHerdRMarker] = map[string]any{herdrEnabledKey: true, "PreInvocation": []any{herdrHandler(command)}}
	encoded, err := sys.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	if err := sys.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return sys.WriteFileAtomic(path, append(encoded, '\n'), 0o600)
}

func cleanAgyHerdRHook(sys System, root string) error {
	path := filepath.Join(root, ".agy", "config", "hooks.json")
	if err := ensureHerdRHookPathContained(sys, root, path); err != nil {
		// Never follow, rewrite, or remove a user-managed symlinked path.
		if errors.Is(err, errHerdRHookPathConflict) {
			return nil
		}
		return err
	}
	data, err := sys.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	document, err := decodeHerdRCleanupDocument(data)
	if err != nil {
		return herdrCleanupDiagnostic(data, fmt.Errorf("invalid Antigravity hooks %s: %w", path, err))
	}
	if _, ok := document[agentLayerHerdRMarker]; !ok {
		return nil
	}
	delete(document, agentLayerHerdRMarker)
	if len(document) == 0 {
		return sys.Remove(path)
	}
	encoded, err := sys.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	return sys.WriteFileAtomic(path, append(encoded, '\n'), 0o600)
}

func providerHerdRHookPath(root, provider string) string {
	if provider == herdrGrokProvider {
		return filepath.Join(root, ".grok", "hooks", "agent-layer-herdr.json")
	}
	return filepath.Join(root, ".github", "hooks", "agent-layer-herdr.json")
}

func writeProviderHerdRHook(sys System, root, provider, event, command string) error {
	path := providerHerdRHookPath(root, provider)
	if err := ensureHerdRHookPathContained(sys, root, path); err != nil {
		return err
	}
	document := map[string]any{}
	data, err := sys.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &document); err != nil || document == nil {
			return fmt.Errorf("invalid %s HerdR hooks %s", provider, path)
		}
	}
	if err := injectEventHook(document, event, command); err != nil {
		return fmt.Errorf("update %s HerdR hooks %s: %w", provider, path, err)
	}
	encoded, err := sys.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	if err := sys.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return sys.WriteFileAtomic(path, append(encoded, '\n'), 0o600)
}

func cleanProviderHerdRHook(sys System, root, provider string) error {
	path := providerHerdRHookPath(root, provider)
	if err := ensureHerdRHookPathContained(sys, root, path); err != nil {
		// Never follow, rewrite, or remove a user-managed symlinked path.
		if errors.Is(err, errHerdRHookPathConflict) {
			return nil
		}
		return err
	}
	data, err := sys.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	document, err := decodeHerdRCleanupDocument(data)
	if err != nil || document == nil {
		return herdrCleanupDiagnostic(data, fmt.Errorf("invalid %s HerdR hooks %s", provider, path))
	}
	hooks, ok := document[hooksKey].(map[string]any)
	if !ok {
		return herdrCleanupDiagnostic(data, fmt.Errorf("%s HerdR hooks must be an object: %s", provider, path))
	}
	// Scan every event: any of them may hold the handler that establishes ownership.
	var malformed error
	changed := false
	for event, entries := range hooks {
		kept, removed, err := removeManagedHandlers(entries)
		if err != nil {
			malformed = fmt.Errorf("clean %s hooks.%s: %w", provider, event, err)
			continue
		}
		if !removed {
			continue
		}
		changed = true
		if len(kept) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = kept
		}
	}
	if !changed {
		return herdrCleanupDiagnostic(data, malformed)
	}
	if malformed != nil {
		return malformed
	}
	if len(hooks) == 0 {
		onlyManaged := true
		for key := range document {
			if key != hooksKey {
				onlyManaged = false
			}
		}
		if onlyManaged {
			return sys.Remove(path)
		}
	}
	encoded, err := sys.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	return sys.WriteFileAtomic(path, append(encoded, '\n'), 0o600)
}

var errHerdRHookPathConflict = errors.New("HerdR hook path conflict")

// ensureHerdRHookPathContained rejects a hook path outside root, or one reached
// through a symlinked or non-directory parent, or whose existing final entry is
// a symlink or non-regular file, so writes and cleanup never follow user links.
func ensureHerdRHookPathContained(sys System, root, path string) error {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if !strings.HasPrefix(path, root+string(os.PathSeparator)) {
		return fmt.Errorf("HerdR hook path is outside the project: %s", path)
	}
	for directory := filepath.Dir(path); directory != root; directory = filepath.Dir(directory) {
		info, err := sys.Lstat(directory)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf(messages.InstallFailedStatFmt, directory, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("%w: %s", errHerdRHookPathConflict, directory)
		}
	}
	info, err := sys.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf(messages.InstallFailedStatFmt, path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", errHerdRHookPathConflict, path)
	}
	return nil
}

func injectMuseHerdRHook(document map[string]any, enabled bool, configRoot string, devRoots ...string) error {
	raw, exists := document[hooksKey]
	hooks := map[string]any{}
	if exists {
		var ok bool
		hooks, ok = raw.(map[string]any)
		if !ok {
			return errors.New("muse hooks must be an object")
		}
	}
	for _, event := range []string{herdrMuseEvent, herdrMuseFirstTurnEvent} {
		entries, _, err := removeManagedHandlers(hooks[event])
		if err != nil {
			return fmt.Errorf("muse hooks.%s: %w", event, err)
		}
		if enabled {
			roots := append([]string{configRoot}, devRoots...)
			command, err := herdrCommandWithDevRoots("muse", []string{configRoot}, roots)
			if err != nil {
				return err
			}
			entries = append(entries, map[string]any{hooksKey: []any{herdrHandler(command)}})
		}
		if len(entries) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = entries
		}
	}
	if len(hooks) == 0 {
		delete(document, hooksKey)
	} else {
		document[hooksKey] = hooks
	}
	return nil
}

func applyCodexHerdRHook(editor *tomlpatch.Editor, path string, enabled bool, roots ...string) (bool, error) {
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
	changed := false
	var preserved []string
	if start >= 0 {
		preserved = preserveCodexNativeHookState(editor.Lines[start+1 : end])
		editor.Lines = slices.Delete(editor.Lines, start, end+1)
		changed = true
	}
	if !enabled {
		if len(preserved) > 0 {
			editor.AppendBlock(preserved)
		}
		return changed, nil
	}
	if editor.HasRootAssignment(hooksKey) {
		return false, fmt.Errorf(messages.SyncCodexExistingConfigShapeConflictFmt, path, hooksKey)
	}
	var args []string
	if len(roots) > 0 && roots[0] != "" {
		args = []string{roots[0]}
	}
	command, err := herdrCommandWithDevRoots("codex", args, roots)
	if err != nil {
		return false, err
	}
	editor.AppendBlock([]string{codexHerdRBeginMarker,
		"[[hooks.SessionStart]]", "[[hooks.SessionStart.hooks]]", herdrCommandHookType, fmt.Sprintf("command = %q", command), fmt.Sprintf("timeout = %d", herdrTimeout),
		"[[hooks.UserPromptSubmit]]", "[[hooks.UserPromptSubmit.hooks]]", herdrCommandHookType, fmt.Sprintf("command = %q", command), fmt.Sprintf("timeout = %d", herdrTimeout),
		codexHerdREndMarker})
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
