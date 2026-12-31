package sync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/vscodesettings"
)

// writeVSCodeSettings generates .vscode/settings.json.
func writeVSCodeSettings(sys system, root string, project *config.ProjectConfig) error {
	settings := buildVSCodeSettings(project)

	path := filepath.Join(root, projection.VSCodeSettingsPath)
	if _, err := ensureRealDirectory(sys, filepath.Dir(path)); err != nil {
		return fmt.Errorf("prepare VS Code settings directory: %w", err)
	}

	existing, err := readRegularFile(sys, path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf(messages.SyncReadFailedFmt, path, err)
	}

	// Follow links as the read does, so private linked settings stay private
	// when the merged file replaces the link.
	mode := os.FileMode(0o644)
	if err == nil {
		info, err := sys.Stat(path)
		if err != nil {
			return fmt.Errorf(messages.InstallFailedStatFmt, path, err)
		}
		mode = info.Mode().Perm()
	}

	updated, err := vscodesettings.Merge(string(existing), settings)
	if err != nil {
		if errors.Is(err, vscodesettings.ErrInvalidSettings) {
			return fmt.Errorf(messages.SyncInvalidVSCodeSettingsFmt, path, err)
		}
		return err
	}

	if err := sys.WriteFileAtomic(path, []byte(updated), mode); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}

	return nil
}

func buildVSCodeSettings(project *config.ProjectConfig) vscodesettings.Settings {
	approvals := projection.BuildApprovals(project.Config, project.CommandsAllow)
	var settings vscodesettings.Settings

	vscodeEnabled := config.IsAgentEnabled(project.Config.Agents.VSCode.Enabled)
	claudeVSCodeEnabled := config.IsAgentEnabled(project.Config.Agents.ClaudeVSCode.Enabled)
	isYOLO := project.Config.Approvals.Mode == config.ApprovalModeYOLO

	// Copilot settings: only when agents.vscode is enabled.
	if vscodeEnabled {
		settings.ChatAgentSkillsLocations = buildVSCodeAgentSkillsLocations()

		if approvals.AllowCommands {
			autoApprove := make(map[string]bool)
			for _, cmd := range approvals.Commands {
				pattern := formatVSCodeAutoApprovePattern(cmd)
				autoApprove[pattern] = true
			}
			if len(autoApprove) > 0 {
				settings.ChatToolsTerminalAutoApprove = autoApprove
			}
		}
	}

	// Claude extension settings: only when agents.claude_vscode is enabled.
	if claudeVSCodeEnabled && isYOLO {
		trueVal := true
		settings.ClaudeCodeAllowDangerouslySkipPerms = &trueVal
	}

	return settings
}

func buildVSCodeAgentSkillsLocations() map[string]bool {
	return map[string]bool{
		projection.SharedSkillsDir: true,
		githubSkillsDir:            false,
		projection.ClaudeSkillsDir: false,
		"~/.copilot/skills":        true,
		"~/.claude/skills":         true,
		"~/.agents/skills":         true,
	}
}

// formatVSCodeAutoApprovePattern builds a VS Code regex literal string for a command.
// The pattern matches the command alone or followed by a space or tab and arguments,
// so `git` does not approve `git-filter-repo` and `go test ./...` still approves added flags.
// Args: cmd is the allowed command string.
// Returns: a regex literal string like `/^<escaped>([ \t].*)?$/` safe for JSONC.
func formatVSCodeAutoApprovePattern(cmd string) string {
	escaped := regexp.QuoteMeta(cmd)
	escaped = strings.ReplaceAll(escaped, "/", "\\/")
	return fmt.Sprintf("/^%s([ \\t].*)?$/", escaped)
}
