package sync

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
)

const codexStatuslineSourceName = "codex-statusline.toml"

func codexAgentSpecificForOutput(sys System, root string, cfg *config.Config, includeCLISettings bool) (map[string]any, bool, error) {
	codex := cfg.Agents.Codex
	var agentSpecific map[string]any
	if len(codex.AgentSpecific) > 0 {
		agentSpecific = cloneAgentSpecificValue(codex.AgentSpecific).(map[string]any)
	}
	if !includeCLISettings {
		removeCodexStatusLine(agentSpecific)
		return agentSpecific, false, nil
	}
	if !cfg.StatuslineEnabled(codex.Statusline) {
		return agentSpecific, false, nil
	}
	if codexAgentSpecificDefinesStatusLine(codex.AgentSpecific) {
		return agentSpecific, false, nil
	}

	statusLine, err := readCodexStatuslineSource(sys, root)
	if err != nil {
		return nil, false, err
	}
	if agentSpecific == nil {
		agentSpecific = make(map[string]any)
	}
	if err := injectCodexStatusLine(agentSpecific, statusLine); err != nil {
		return nil, false, err
	}
	return agentSpecific, true, nil
}

// removeCodexStatusLine removes only the terminal-only status line while
// preserving unrelated user-provided tui settings in a shared IDE projection.
func removeCodexStatusLine(agentSpecific map[string]any) {
	tui, ok := agentSpecific[codexTUIKey].(map[string]any)
	if !ok {
		return
	}
	delete(tui, codexStatusLineKey)
	if len(tui) == 0 {
		delete(agentSpecific, codexTUIKey)
	}
}

func codexAgentSpecificDefinesStatusLine(agentSpecific map[string]any) bool {
	tui, ok := agentSpecific[codexTUIKey].(map[string]any)
	if !ok {
		return false
	}
	_, ok = tui[codexStatusLineKey]
	return ok
}

func injectCodexStatusLine(agentSpecific map[string]any, statusLine []string) error {
	tui := make(map[string]any)
	if existing, ok := agentSpecific[codexTUIKey]; ok {
		existingTUI, ok := existing.(map[string]any)
		if !ok {
			return fmt.Errorf(messages.SyncCodexStatuslineTUITableConflict)
		}
		tui = existingTUI
	}
	tui[codexStatusLineKey] = statusLine
	agentSpecific[codexTUIKey] = tui
	return nil
}

func readCodexStatuslineSource(sys System, root string) ([]string, error) {
	src := filepath.Join(root, ".agent-layer", codexStatuslineSourceName)
	data, err := readRegularFile(sys, src)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf(messages.SyncReadFailedFmt, src, err)
		}
		return nil, fmt.Errorf(messages.SyncCodexStatuslineSourceMissingFmt, src)
	}
	return parseCodexStatuslineSource(data, src)
}

func parseCodexStatuslineSource(data []byte, source string) ([]string, error) {
	var raw map[string]any
	if err := toml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf(messages.SyncCodexStatuslineInvalidTOMLFmt, source, err)
	}
	tuiValue, ok := raw[codexTUIKey]
	if !ok {
		return nil, fmt.Errorf(messages.SyncCodexStatuslineStatusLineMissingFmt, source)
	}
	if len(raw) != 1 {
		return nil, fmt.Errorf(messages.SyncCodexStatuslineOnlyStatusLineFmt, source)
	}

	tui, ok := tuiValue.(map[string]any)
	if !ok {
		return nil, fmt.Errorf(messages.SyncCodexStatuslineOnlyStatusLineFmt, source)
	}
	statusLineValue, ok := tui[codexStatusLineKey]
	if !ok {
		return nil, fmt.Errorf(messages.SyncCodexStatuslineStatusLineMissingFmt, source)
	}
	if len(tui) != 1 {
		return nil, fmt.Errorf(messages.SyncCodexStatuslineOnlyStatusLineFmt, source)
	}

	switch statusLine := statusLineValue.(type) {
	case []any:
		out := make([]string, 0, len(statusLine))
		for _, item := range statusLine {
			itemString, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf(messages.SyncCodexStatuslineStatusLineTypeFmt, source)
			}
			out = append(out, itemString)
		}
		return out, nil
	default:
		return nil, fmt.Errorf(messages.SyncCodexStatuslineStatusLineTypeFmt, source)
	}
}
