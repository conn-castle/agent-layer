package chime

import (
	"encoding/json"
	"strings"

	"github.com/conn-castle/agent-layer/internal/sync/nativehook"
)

const (
	// HookMarker ends every managed chime command.
	HookMarker = "agent-layer-chime"

	// ClaudeHookCommand is the Stop hook command Agent Layer projects for Claude.
	ClaudeHookCommand = `al hook chime claude || { echo 'agent-layer chime handler unavailable' >&2; true; } # agent-layer-chime`
	// CodexHookCommand is the Stop hook command Agent Layer projects for Codex.
	CodexHookCommand = `al hook chime codex || { printf 'agent-layer chime handler unavailable\n' >&2; printf '{}\n'; } # agent-layer-chime`
	// AntigravityHookCommand is the Stop hook command Agent Layer projects for Antigravity.
	AntigravityHookCommand = `al hook chime antigravity || { printf 'agent-layer chime handler unavailable\n' >&2; printf '{"decision":"allow"}\n'; } # agent-layer-chime`

	// LegacyClaudeHookCommand is the direct sound command earlier syncs wrote for Claude.
	LegacyClaudeHookCommand = "/usr/bin/afplay /System/Library/Sounds/Blow.aiff >/dev/null 2>&1 & # agent-layer-chime"
	// LegacyCodexHookCommand is the direct sound command earlier syncs wrote for Codex.
	LegacyCodexHookCommand = `/usr/bin/afplay /System/Library/Sounds/Blow.aiff >/dev/null 2>&1 & printf '{"continue":true}\n' # agent-layer-chime`
	// LegacyAntigravityHookCommand is the direct sound command earlier syncs wrote for Antigravity.
	LegacyAntigravityHookCommand = `/usr/bin/afplay /System/Library/Sounds/Blow.aiff >/dev/null 2>&1 & printf '{"decision":"allow"}\n' # agent-layer-chime`
)

func legacyCommandVariants(command string) map[string]struct{} {
	variants := map[string]struct{}{command: {}}
	if unmarked, ok := strings.CutSuffix(command, " # "+HookMarker); ok {
		variants[unmarked] = struct{}{}
	}
	return variants
}

// CommandVariants returns every spelling of command that Agent Layer has
// written, including its legacy command and unmarked forms.
func CommandVariants(command string) map[string]struct{} {
	commands := []string{command}
	switch command {
	case ClaudeHookCommand:
		commands = append(commands, LegacyClaudeHookCommand)
	case CodexHookCommand:
		commands = append(commands, LegacyCodexHookCommand)
	case AntigravityHookCommand:
		commands = append(commands, LegacyAntigravityHookCommand)
	}
	variants := make(map[string]struct{}, len(commands)*2)
	for _, candidate := range commands {
		for variant := range legacyCommandVariants(candidate) {
			variants[variant] = struct{}{}
		}
	}
	return variants
}

// ContainsCommand reports whether value holds a command field, at any depth,
// that exactly matches one of commands.
func ContainsCommand(value any, commands map[string]struct{}) bool {
	switch typed := value.(type) {
	case map[string]any:
		for key, nested := range typed {
			if key == nativehook.CommandKey {
				if command, ok := nested.(string); ok {
					if _, match := commands[command]; match {
						return true
					}
				}
			}
			if ContainsCommand(nested, commands) {
				return true
			}
		}
	case []any:
		for _, nested := range typed {
			if ContainsCommand(nested, commands) {
				return true
			}
		}
	}
	return false
}

// ContainsCommandText reports whether JSON content mentions a managed
// chime command, either raw or with any valid JSON string escaping.
// It remains a pre-check; structural matching decides which hooks to remove.
func ContainsCommandText(content string, command string) bool {
	variants := CommandVariants(command)
	for variant := range variants {
		if strings.Contains(content, variant) {
			return true
		}
		escaped, err := json.Marshal(variant)
		if err == nil && strings.Contains(content, strings.Trim(string(escaped), `"`)) {
			return true
		}
	}
	decoder := json.NewDecoder(strings.NewReader(content))
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		if value, ok := token.(string); ok {
			for variant := range variants {
				if strings.Contains(value, variant) {
					return true
				}
			}
		}
	}
}

// Handler returns the managed hook handler that runs command.
func Handler(command string) map[string]any {
	return map[string]any{
		nativehook.TypeKey:    nativehook.CommandType,
		nativehook.CommandKey: command,
		nativehook.TimeoutKey: HookTimeoutSeconds,
	}
}

// MatchesAny reports whether value is exactly a managed handler for one of commands.
func MatchesAny(value any, commands map[string]struct{}) bool {
	handler, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if len(handler) != 3 {
		return false
	}
	command, ok := handler[nativehook.CommandKey].(string)
	if !ok {
		return false
	}
	if handler[nativehook.TypeKey] != nativehook.CommandType {
		return false
	}
	if _, ok := commands[command]; !ok {
		return false
	}
	return numericEquals(handler[nativehook.TimeoutKey], HookTimeoutSeconds)
}

func numericEquals(value any, want int) bool {
	switch typed := value.(type) {
	case int:
		return typed == want
	case int64:
		return typed == int64(want)
	case float64:
		return typed == float64(want)
	case json.Number:
		timeout, err := typed.Float64()
		return err == nil && timeout == float64(want)
	default:
		return false
	}
}
