package agentdispatch

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
)

// MaxStdinPromptBytes caps prompt sources (--prompt text and --prompt-file
// contents) so a runaway producer cannot exhaust process memory. 10 MiB is
// well above any realistic agent prompt and below typical container memory
// budgets.
const MaxStdinPromptBytes = 10 * 1024 * 1024

// BuildChildPrompt validates the optional skill and returns exact target-native
// prompt bytes for the selected target.
func BuildChildPrompt(project *config.ProjectConfig, target string, prompt string, skill string) ([]byte, error) {
	normalizedSkill := strings.TrimSpace(skill)
	if strings.TrimSpace(prompt) == "" && normalizedSkill == "" {
		return nil, exitError(ExitUsage, messages.DispatchPromptOrSkillRequired)
	}
	if normalizedSkill == "" {
		return []byte(prompt), nil
	}
	targetInfo, ok := lookupTarget(target)
	if !ok {
		return nil, exitError(ExitUsage, fmt.Sprintf(messages.DispatchUnknownTargetFmt, target))
	}
	if !projectHasSkill(project, normalizedSkill) {
		return nil, exitError(ExitConfig, fmt.Sprintf(messages.DispatchMissingSkillFmt, normalizedSkill))
	}
	reference := targetInfo.SkillPrefix + normalizedSkill
	if prompt == "" {
		return []byte(reference), nil
	}
	return []byte(reference + "\n" + prompt), nil
}

// BuildIsolatedChildPrompt validates the optional skill and builds prompt bytes
// for isolated mode without emitting host slash/dollar skill triggers (authorized
// skill text is delivered directly via isolated provider instructions).
func BuildIsolatedChildPrompt(project *config.ProjectConfig, prompt string, skill string) ([]byte, error) {
	normalizedSkill := strings.TrimSpace(skill)
	if strings.TrimSpace(prompt) == "" && normalizedSkill == "" {
		return nil, exitError(ExitUsage, messages.DispatchPromptOrSkillRequired)
	}
	if normalizedSkill == "" {
		return []byte(prompt), nil
	}
	if !projectHasSkill(project, normalizedSkill) {
		return nil, exitError(ExitConfig, fmt.Sprintf(messages.DispatchMissingSkillFmt, normalizedSkill))
	}
	directive := "Apply authorized skill: " + normalizedSkill
	if prompt == "" {
		return []byte(directive), nil
	}
	return []byte(directive + "\n" + prompt), nil
}

func projectHasSkill(project *config.ProjectConfig, skill string) bool {
	return project != nil && slices.ContainsFunc(project.Skills, func(candidate config.Skill) bool { return candidate.Name == skill })
}

func validateSkillProjection(root string, target targetMeta, skill string) error {
	// Trim before path construction so a templated `--skill " foo "` does
	// not produce a path like ".claude/skills/ foo /SKILL.md" that fails a
	// projection lookup the caller never intended. BuildChildPrompt already
	// trims before its own validation; mirror that here for consistency.
	normalized := strings.TrimSpace(skill)
	if normalized == "" {
		return nil
	}
	path := skillProjectionPath(root, target, normalized)
	// Use Lstat so a symlink does not silently route the projection check
	// elsewhere on disk. Agent Layer sync writes regular files; anything
	// else (symlink, directory, device, ...) means the projection tree has
	// been tampered with or corrupted and dispatch must refuse.
	info, err := os.Lstat(path)
	if err != nil {
		return exitError(ExitConfig, fmt.Sprintf(messages.DispatchMissingSkillProjectionFmt, normalized, target.Name, path))
	}
	if !info.Mode().IsRegular() {
		return exitError(ExitConfig, fmt.Sprintf(messages.DispatchSkillProjectionNotRegularFmt, path, info.Mode().String()))
	}
	return nil
}

func skillProjectionPath(root string, target targetMeta, skill string) string {
	if target.SharedSkillProject {
		return filepath.Join(root, ".agents", "skills", skill, "SKILL.md")
	}
	return filepath.Join(root, ".claude", "skills", skill, "SKILL.md")
}
