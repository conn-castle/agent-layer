package sync

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/herdr"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/sync/nativehook"
	"github.com/conn-castle/agent-layer/internal/versiondispatch"
)

const (
	// HerdR persists session changes with a five-second debounce. Four bounded
	// verification attempts fit below this native-hook timeout without leaving
	// verification detached from the hook that reported the command.
	herdrTimeout            = herdr.HookTimeoutSeconds
	herdrMuseEvent          = "SessionStart"
	herdrMuseFirstTurnEvent = "UserPromptSubmit"
	herdrAgyProvider        = "agy"
	herdrGrokProvider       = "grok"
	herdrEnabledKey         = "enabled"
)

// herdrCommand is materialized during sync, rather than relying on a native
// hook retaining Agent Layer's environment. A development sync records the
// exact absolute source executable and bypass flag; release syncs use the
// normal `al` resolution. This deliberately does not persist any other env.
func herdrCommand(sys system, provider string, arguments ...string) (string, error) {
	return herdrCommandWithDevRoots(sys, provider, arguments, arguments)
}

func herdrCommandForWorkspace(sys system, provider, configRoot, workspaceRoot string) (string, error) {
	return herdrCommandWithDevRoots(sys, provider, []string{configRoot}, []string{configRoot, workspaceRoot})
}

func herdrCommandWithDevRoots(sys system, provider string, arguments []string, devRoots []string) (string, error) {
	argumentsText := ""
	for index, argument := range arguments {
		if canonical, err := sys.EvalSymlinks(argument); index == 0 && err == nil {
			argument = canonical
		}
		argumentsText += " " + shellSingleQuote(argument)
	}
	executable, err := canonicalHerdRDevelopmentExecutable(sys, devRoots...)
	if err != nil {
		return "", err
	}
	if executable != "" {
		quoted := shellSingleQuote(executable)
		return fmt.Sprintf("AL_DEV_BYPASS_VERSION_DISPATCH=1 AL_DEV_EXECUTABLE=%s exec %s hook herdr %s%s # %s", quoted, quoted, provider, argumentsText, nativehook.HerdRMarker), nil
	}
	return fmt.Sprintf("exec al hook herdr %s%s # %s", provider, argumentsText, nativehook.HerdRMarker), nil
}

// canonicalHerdRDevelopmentExecutable validates and canonicalizes root-scoped dev selection.
func canonicalHerdRDevelopmentExecutable(sys system, roots ...string) (string, error) {
	executable := versiondispatch.DevelopmentExecutableForRoots(roots...)
	if executable == "" {
		return "", nil
	}
	if err := versiondispatch.ValidateDevelopmentExecutableForRoots(roots...); err != nil {
		return "", err
	}
	canonical, err := sys.EvalSymlinks(executable)
	if err != nil {
		return "", fmt.Errorf("selected development executable %q is missing or unusable: %w", executable, err)
	}
	return filepath.Clean(canonical), nil
}

func herdrHandler(command string) map[string]any {
	return map[string]any{nativehook.TypeKey: nativehook.CommandType, nativehook.CommandKey: command, nativehook.TimeoutKey: herdrTimeout}
}

func injectClaudeHerdRHookAtRoot(sys system, settings map[string]any, configRoot string, devRoots ...string) error {
	roots := append([]string{configRoot}, devRoots...)
	command, err := herdrCommandWithDevRoots(sys, "claude", []string{configRoot}, roots)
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
	entries, _, err := nativehook.RemoveHerdRHandlers(hooks[event])
	if err != nil {
		return fmt.Errorf("hooks.%s: %w", event, err)
	}
	hooks[event] = append(entries, map[string]any{hooksKey: []any{herdrHandler(command)}})
	return nil
}

// Preserve diagnostics for malformed files bearing the literal marker. Only
// decoded handlers or keys establish ownership for cleanup.
func herdrCleanupDiagnostic(data []byte, err error) error {
	if !bytes.Contains(data, []byte(nativehook.HerdRMarker)) {
		return nil
	}
	return err
}

func cleanClaudeHerdRHook(sys system, root string) error {
	target, exists, err := existingChimeCleanupTarget(sys, root, projection.ClaudeSettingsPath)
	if err != nil || !exists {
		return err
	}
	path := target.path
	data, err := sys.ReadFile(path)
	if err != nil {
		return err
	}
	settings, err := decodeJSONObject(data)
	if err != nil {
		return herdrCleanupDiagnostic(data, fmt.Errorf("invalid Claude settings %s: %w", path, err))
	}
	hooks, ok := settings[hooksKey].(map[string]any)
	if !ok {
		return nil
	}
	entries, changed, err := nativehook.RemoveHerdRHandlers(hooks["SessionStart"])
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
	return writeJSONObjectFile(sys, path, settings, target.mode)
}

func writeAgyHerdRHook(sys system, root string) error {
	path := filepath.Join(root, ".agy", "config", "hooks.json")
	if err := requireContainedPath(sys, root, filepath.Dir(path), rejectLinks); err != nil {
		return err
	}
	document, err := readJSONObjectFile(sys, path, "Antigravity hooks")
	if err != nil {
		return err
	}
	// Shared main-checkout Antigravity hooks stay independent of worktree-rooted
	// development executables so main and sibling worktrees never exec a deleted
	// worktree's dev binary.
	command, err := herdrCommand(sys, herdrAgyProvider, root)
	if err != nil {
		return err
	}
	document[nativehook.HerdRMarker] = map[string]any{herdrEnabledKey: true, "PreInvocation": []any{herdrHandler(command)}}
	if err := sys.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeJSONObjectFile(sys, path, document, 0o600)
}

func cleanAgyHerdRHook(sys system, root string) error {
	path := filepath.Join(root, ".agy", "config", "hooks.json")
	data, err := readCleanupFile(sys, root, path)
	if err != nil || len(data) == 0 {
		return err
	}
	document, err := decodeJSONObject(data)
	if err != nil {
		return herdrCleanupDiagnostic(data, fmt.Errorf("invalid Antigravity hooks %s: %w", path, err))
	}
	if _, ok := document[nativehook.HerdRMarker]; !ok {
		return nil
	}
	delete(document, nativehook.HerdRMarker)
	if len(document) == 0 {
		return sys.Remove(path)
	}
	return writeJSONObjectFile(sys, path, document, 0o600)
}

func providerHerdRHookPath(root, provider string) string {
	if provider == herdrGrokProvider {
		return filepath.Join(root, ".grok", "hooks", "agent-layer-herdr.json")
	}
	return filepath.Join(root, ".github", "hooks", "agent-layer-herdr.json")
}

func writeProviderHerdRHook(sys system, root, provider, command string) error {
	path := providerHerdRHookPath(root, provider)
	if err := requireContainedPath(sys, root, filepath.Dir(path), rejectLinks); err != nil {
		return err
	}
	document, err := readJSONObjectFile(sys, path, provider+" HerdR hooks")
	if err != nil {
		return err
	}
	if err := injectEventHook(document, "SessionStart", command); err != nil {
		return fmt.Errorf("update %s HerdR hooks %s: %w", provider, path, err)
	}
	if err := sys.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeJSONObjectFile(sys, path, document, 0o600)
}

func cleanProviderHerdRHook(sys system, root, provider string) error {
	path := providerHerdRHookPath(root, provider)
	data, err := readCleanupFile(sys, root, path)
	if err != nil || len(data) == 0 {
		return err
	}
	document, err := decodeJSONObject(data)
	if err != nil {
		return herdrCleanupDiagnostic(data, fmt.Errorf("invalid %s HerdR hooks %s: %w", provider, path, err))
	}
	hooks, ok := document[hooksKey].(map[string]any)
	if !ok {
		return herdrCleanupDiagnostic(data, fmt.Errorf("%s HerdR hooks must be an object: %s", provider, path))
	}
	// Scan every event: any of them may hold the handler that establishes ownership.
	var malformed error
	changed := false
	for event, entries := range hooks {
		kept, removed, err := nativehook.RemoveHerdRHandlers(entries)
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
	return writeJSONObjectFile(sys, path, document, 0o600)
}

func injectMuseHerdRHook(sys system, document map[string]any, enabled bool, configRoot string, devRoots ...string) error {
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
		entries, _, err := nativehook.RemoveHerdRHandlers(hooks[event])
		if err != nil {
			return fmt.Errorf("muse hooks.%s: %w", event, err)
		}
		if enabled {
			roots := append([]string{configRoot}, devRoots...)
			command, err := herdrCommandWithDevRoots(sys, "muse", []string{configRoot}, roots)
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
