package sync

import (
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/sync/codexmerge"
)

// Pin the wire format independently of the merge implementation.
const (
	codexPartialHeader    = codexmerge.Header
	codexChimeBeginMarker = "# BEGIN Agent Layer-managed chime hook. Source: .agent-layer/config.toml [notifications].chime."
	codexChimeEndMarker   = "# END Agent Layer-managed chime hook."
	codexHerdRBeginMarker = "# BEGIN Agent Layer-managed HerdR recovery hook."
	codexHerdREndMarker   = "# END Agent Layer-managed HerdR recovery hook."
	codexSessionStartKey  = "SessionStart"
	codexUserPromptKey    = "UserPromptSubmit"
	codexStopKey          = "Stop"
)

func writeCodexConfigWithCLISettings(sys system, root string, project *config.ProjectConfig, includeCLISettings bool) error {
	_, err := PolicyForEnv(nil).writeCodexConfigAtTarget(sys, root, root, root, project, project.PlaceholderEnv(), includeCLISettings)
	return err
}

func buildCodexManagedConfigWithSystem(sys system, root string, project *config.ProjectConfig, includeCLISettings bool) (codexmerge.Managed, error) {
	return PolicyForEnv(nil).buildCodexManagedConfigAtTarget(sys, root, root, root, project, project.PlaceholderEnv(), includeCLISettings)
}

// writeCodexConfig patches Agent Layer-owned entries in .codex/config.toml.
func writeCodexConfig(sys system, root string, project *config.ProjectConfig) error {
	return writeCodexConfigWithCLISettings(sys, root, project, true)
}

func buildCodexConfigWithSystem(sys system, root string, project *config.ProjectConfig) (string, error) {
	managed, err := buildCodexManagedConfigWithSystem(sys, root, project, true)
	if err != nil {
		return "", err
	}
	return managed.Content, nil
}
