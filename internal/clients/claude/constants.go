package claude

import "github.com/conn-castle/agent-layer/internal/providerhome"

const (
	executableName = "claude"
	// HomeDirName is the repo-local CLAUDE_CONFIG_DIR under the project root.
	HomeDirName = providerhome.ClaudeDirName
	// EnvConfigDir is Claude Code's configuration directory environment variable.
	EnvConfigDir = providerhome.ClaudeEnv
)
