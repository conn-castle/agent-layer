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
)

// InstructionSummary is the measurement used for both warnings and sizing.
type InstructionSummary struct {
	Tokens  int
	Subject string
}

// InstructionFallback lets doctor reuse the composed sources or their load error
// when the workspace has no generated AGENTS.md.
type InstructionFallback struct {
	Instructions []config.InstructionFile
	Err          error
}

// CheckInstructionsForWorkspace checks instruction size using workspaceRoot's
// generated AGENTS.md when present, falling back to configRoot's sources.
// When threshold is nil, it returns immediately without reading disk.
func CheckInstructionsForWorkspace(ctx context.Context, configRoot, workspaceRoot string, threshold *int) ([]Warning, error) {
	if threshold == nil {
		return nil, nil
	}
	warns, _, err := CheckInstructionsContext(ctx, configRoot, workspaceRoot, threshold, nil)
	return warns, err
}

// CheckInstructionsContext measures once, even when the warning is disabled.
func CheckInstructionsContext(ctx context.Context, configRoot, workspaceRoot string, threshold *int, fallback *InstructionFallback) ([]Warning, InstructionSummary, error) {
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	content, subject, err := getInstructionPayloadForWorkspace(ctx, configRoot, workspaceRoot, fallback)
	if err != nil {
		return nil, InstructionSummary{}, err
	}
	tokens := EstimateTokens(content)
	summary := InstructionSummary{Tokens: tokens, Subject: subject}
	if threshold == nil || tokens <= *threshold {
		return nil, summary, nil
	}
	return []Warning{{
		Code:              CodeInstructionsTooLarge,
		Subject:           subject,
		Message:           fmt.Sprintf(messages.WarningsInstructionsTooLargeFmt, *threshold, tokens, *threshold),
		Fix:               messages.WarningsInstructionsTooLargeFix,
		Source:            SourceInternal,
		Severity:          SeverityWarning,
		NoiseSuppressible: true,
	}}, summary, nil
}

func getInstructionPayloadForWorkspace(ctx context.Context, configRoot, workspaceRoot string, fallback *InstructionFallback) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}

	// Generated instructions take precedence over the source files.
	agentsPath := filepath.Join(workspaceRoot, "AGENTS.md")
	if _, err := os.Stat(agentsPath); err == nil {
		content, err := os.ReadFile(agentsPath) // #nosec G304 -- path is workspaceRoot/AGENTS.md, joined from caller-resolved workspace root.
		if err != nil {
			return "", "", err
		}
		return string(content), "AGENTS.md", nil
	}

	if fallback != nil {
		if fallback.Err != nil {
			return "", "", fallback.Err
		}
		return joinInstructionContents(fallback.Instructions), "local and imported", nil
	}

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
	project := &config.ProjectConfig{Config: *cfg, Instructions: files}
	if err := config.LoadAndComposeUserConfig(ctx, project, config.UserConfigLoadOptions{
		ReadOnly:      true,
		DisabledByEnv: config.UserConfigDisabledByEnv(),
	}); err != nil {
		return "", "", err
	}
	return joinInstructionContents(project.Instructions), "local and imported", nil
}

func joinInstructionContents(files []config.InstructionFile) string {
	var sb strings.Builder
	for i, file := range files {
		if i > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(file.Content)
	}
	return sb.String()
}
