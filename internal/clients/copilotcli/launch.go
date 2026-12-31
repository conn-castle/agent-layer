package copilotcli

import (
	"fmt"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/run"
)

const flagYOLO = "--yolo"

const (
	flagModel               = "--model"
	flagAdditionalMCPConfig = "--additional-mcp-config"
	flagDisableMCPServer    = "--disable-mcp-server"
)

// Launch starts the GitHub Copilot CLI with the configured options.
func Launch(cfg *config.ProjectConfig, runInfo *run.Info, env []string, passArgs []string) error {
	return launchWithDeps(cfg, runInfo, env, passArgs, clients.HandoffDeps{})
}

func launchWithDeps(cfg *config.ProjectConfig, _ *run.Info, env []string, passArgs []string, deps clients.HandoffDeps) error {
	args := []string{}
	model := cfg.Config.Agents.CopilotCLI.Model
	if model != "" {
		args = append(args, flagModel, model)
	}
	switch cfg.Config.Approvals.Mode {
	case config.ApprovalModeYOLO:
		args = append(args, flagYOLO)
	case config.ApprovalModeAll:
		args = append(args, "--allow-all-tools")
	}
	// Native Copilot does not discover the generated project config, so load it
	// explicitly for this session.
	args = append(args, flagAdditionalMCPConfig, "@"+filepath.Join(cfg.EffectiveWorkspaceRoot(), projection.CopilotMCPConfigPath))
	// Native Copilot discovers the shared root file independently of its own
	// projection. Exclude only generated IDs not selected for this client.
	for _, id := range projection.RootMCPExclusions(cfg.Config, projection.ClientCopilot) {
		args = append(args, flagDisableMCPServer, id)
	}
	// Native `copilot --help` documents both MCP options as repeatable. New
	// entries augment the generated config/exclusions instead of replacing them.
	args = clients.MergeArgs(args, passArgs, map[string]string{"--allow-all": flagYOLO},
		[]string{flagModel, flagAdditionalMCPConfig, flagDisableMCPServer},
		flagAdditionalMCPConfig, flagDisableMCPServer)

	path, err := deps.LookupExecutable(executableName)
	if err != nil {
		return fmt.Errorf(messages.ClientsExecLookupErrorFmt, executableName, err)
	}

	argv := append([]string{executableName}, args...)
	return deps.Handoff(executableName, path, argv, env, false)
}
