package warnings

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
)

// MeasureInstructions returns the estimated token count of the combined instruction
// payload along with the source subject (e.g. "AGENTS.md" or "local and imported").
// It is the single source for instruction sizing used by both CheckInstructions and the
// doctor size summary. It returns an error only if the payload cannot be read.
func MeasureInstructions(rootDir string) (int, string, error) {
	return MeasureInstructionsForWorkspace(rootDir, rootDir)
}

// MeasureInstructionsForWorkspace sizes the generated AGENTS.md in workspaceRoot
// when present, falling back to the ordered instruction sources in configRoot.
func MeasureInstructionsForWorkspace(configRoot, workspaceRoot string) (int, string, error) {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	content, subject, err := getInstructionPayloadForWorkspace(configRoot, workspaceRoot)
	if err != nil {
		return 0, "", err
	}
	return EstimateTokens(content), subject, nil
}

// CheckInstructions checks if the combined instruction payload exceeds the threshold.
// rootDir is the project root directory; threshold is the max token count (nil disables warnings).
// It returns any warnings and an error if the payload cannot be read.
func CheckInstructions(rootDir string, threshold *int) ([]Warning, error) {
	return CheckInstructionsForWorkspace(rootDir, rootDir, threshold)
}

// CheckInstructionsForWorkspace checks instruction size using workspaceRoot's
// generated AGENTS.md when present, falling back to configRoot's sources.
func CheckInstructionsForWorkspace(configRoot, workspaceRoot string, threshold *int) ([]Warning, error) {
	if threshold == nil {
		return nil, nil
	}
	tokens, subject, err := MeasureInstructionsForWorkspace(configRoot, workspaceRoot)
	if err != nil {
		return nil, err
	}

	if tokens > *threshold {
		return []Warning{{
			Code:              CodeInstructionsTooLarge,
			Subject:           subject,
			Message:           fmt.Sprintf(messages.WarningsInstructionsTooLargeFmt, *threshold, tokens, *threshold),
			Fix:               messages.WarningsInstructionsTooLargeFix,
			Source:            SourceInternal,
			Severity:          SeverityWarning,
			NoiseSuppressible: true,
		}}, nil
	}

	return nil, nil
}

// getInstructionPayload returns the combined instruction content and the source subject.
func getInstructionPayload(rootDir string) (string, string, error) {
	return getInstructionPayloadForWorkspace(rootDir, rootDir)
}

func getInstructionPayloadForWorkspace(configRoot, workspaceRoot string) (string, string, error) {
	// 1. Try AGENTS.md in workspaceRoot.
	agentsPath := filepath.Join(workspaceRoot, "AGENTS.md")
	if _, err := os.Stat(agentsPath); err == nil {
		content, err := os.ReadFile(agentsPath) // #nosec G304 -- path is workspaceRoot/AGENTS.md, joined from caller-resolved workspace root.
		if err != nil {
			return "", "", err
		}
		return string(content), "AGENTS.md", nil
	}

	// Without a generated artifact, size the same ordered source snapshot as sync from configRoot.
	cfg, err := config.LoadConfigLenient(config.DefaultPaths(configRoot).ConfigPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	if cfg == nil {
		cfg = &config.Config{}
	}
	files, err := config.LoadOrderedInstructionsFS(os.DirFS(configRoot), configRoot, cfg.Instructions)
	if err != nil {
		return "", "", err
	}
	if !config.UserConfigDisabledByEnv() && config.UserConfigEnabled(*cfg) {
		if userDir, dirErr := config.UserConfigDir(); dirErr == nil {
			resolvedDir, dirExists, resolveErr := config.ResolveUserConfigDir(userDir)
			if resolveErr != nil {
				return "", "", resolveErr
			}
			if dirExists {
				exists, existsErr := config.UserConfigExists(resolvedDir)
				if existsErr != nil {
					return "", "", existsErr
				}
				if exists {
					var userCfg *config.LoadedUserConfig
					if lockErr := projectlock.WithDirContext(context.Background(), projectlock.RealSystem{}, resolvedDir, func() error {
						pending, stagingErr := skilljournal.HasPendingStagingInDir(resolvedDir)
						if stagingErr != nil {
							return stagingErr
						}
						if pending != "" {
							return fmt.Errorf("unfinished User Config import transaction at %s; run an 'al skills' or 'al instructions' command with '--user-config' to recover", pending)
						}
						stillExists, stillErr := config.UserConfigExists(resolvedDir)
						if stillErr != nil || !stillExists {
							return stillErr
						}
						var loadErr error
						userCfg, loadErr = config.LoadUserConfig(resolvedDir)
						return loadErr
					}); lockErr != nil {
						return "", "", lockErr
					}
					if userCfg != nil {
						project := &config.ProjectConfig{Config: *cfg, Instructions: files}
						config.ComposeUserConfig(project, userCfg, userDir, false)
						files = project.Instructions
					}
				}
			}
		}
	}
	var sb strings.Builder
	for i, file := range files {
		if i > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(file.Content)
	}
	return sb.String(), "local and imported", nil
}
