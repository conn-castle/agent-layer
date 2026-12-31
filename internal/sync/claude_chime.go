package sync

import (
	"fmt"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/sync/chime"
	"github.com/conn-castle/agent-layer/internal/sync/nativehook"
)

func injectClaudeChimeHook(settings map[string]any) error {
	existingHooks, present := settings[hooksKey]
	var hooks map[string]any
	if !present {
		hooks = make(map[string]any)
		settings[hooksKey] = hooks
	} else {
		var ok bool
		hooks, ok = existingHooks.(map[string]any)
		if !ok {
			return fmt.Errorf(messages.SyncChimeKeyTableConflictFmt, "agents.claude.agent_specific.hooks")
		}
	}
	switch hooks[nativehook.StopEvent].(type) {
	case nil, []any:
	default:
		return fmt.Errorf(messages.SyncChimeListConflictFmt, "agents.claude.agent_specific.hooks.Stop")
	}
	hooks[nativehook.StopEvent] = appendClaudeChimeStopHook(hooks[nativehook.StopEvent])
	return nil
}

func appendClaudeChimeStopHook(existing any) []any {
	values, _ := existing.([]any)
	managedCommands := chime.CommandVariants(chime.ClaudeHookCommand)
	out, _, _ := nativehook.FilterGroupHandlers(values, func(handler any) bool {
		return chime.MatchesAny(handler, managedCommands)
	}, nil)
	return append(out, map[string]any{
		hooksKey: []any{chime.Handler(chime.ClaudeHookCommand)},
	})
}

// cleanClaudeChimeHook removes only Agent Layer's generated chime handler from
// .claude/settings.json. It is used when both Claude surfaces are disabled, so
// the normal settings regeneration path will not run. A symlinked settings
// path is left alone unless it holds the hook, which fails instead of
// rewriting a file outside the repository.
func cleanClaudeChimeHook(sys system, root string) error {
	target, exists, err := existingChimeCleanupTarget(sys, root, projection.ClaudeSettingsPath)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	path := target.path
	data, err := sys.ReadFile(path)
	if err != nil {
		return fmt.Errorf(messages.SyncReadFailedFmt, path, err)
	}
	if !chime.ContainsCommandText(string(data), chime.ClaudeHookCommand) {
		return nil
	}
	settings, err := decodeJSONObject(data)
	if err != nil {
		return fmt.Errorf("invalid Claude settings %s: %w", path, err)
	}
	changed, err := removeClaudeChimeHook(settings)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	if err := target.checkWritable(); err != nil {
		return err
	}
	out, err := marshalJSONFile(settings)
	if err != nil {
		return fmt.Errorf(messages.SyncMarshalClaudeSettingsFailedFmt, err)
	}
	return writeGeneratedJSON(sys, path, out, target.mode)
}

func removeClaudeChimeHook(settings map[string]any) (bool, error) {
	hooksValue, ok := settings[hooksKey]
	if !ok {
		return false, nil
	}
	hooks, ok := hooksValue.(map[string]any)
	if !ok {
		return false, fmt.Errorf(messages.SyncChimeKeyTableConflictFmt, ".claude/settings.json hooks")
	}
	stopValue, ok := hooks[nativehook.StopEvent]
	if !ok {
		return false, nil
	}
	stopEntries, ok := stopValue.([]any)
	if !ok {
		return false, fmt.Errorf(messages.SyncChimeListConflictFmt, ".claude/settings.json hooks.Stop")
	}

	commands := chime.CommandVariants(chime.ClaudeHookCommand)
	filteredStop, changed, err := nativehook.FilterGroupHandlers(stopEntries, func(handler any) bool {
		return chime.MatchesAny(handler, commands)
	}, fmt.Errorf(messages.SyncChimeListConflictFmt, ".claude/settings.json hooks.Stop.hooks"))
	if err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	if len(filteredStop) == 0 {
		delete(hooks, nativehook.StopEvent)
	} else {
		hooks[nativehook.StopEvent] = filteredStop
	}
	if len(hooks) == 0 {
		delete(settings, hooksKey)
	}
	return true, nil
}
