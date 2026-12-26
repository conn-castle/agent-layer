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

// InstructionSummary holds instruction token-sizing measurements produced
// alongside threshold evaluation so callers read instructions once.
type InstructionSummary struct {
	Tokens  int
	Subject string
}

// MeasureInstructionsContext sizes the generated AGENTS.md in workspaceRoot
// when present, falling back to the ordered instruction sources in configRoot
// and read-only User Config composition while honoring ctx cancellation.
func MeasureInstructionsContext(ctx context.Context, configRoot, workspaceRoot string) (int, string, error) {
	return measureInstructionsWithSnapshot(ctx, configRoot, workspaceRoot, nil)
}

func measureInstructionsWithSnapshot(ctx context.Context, configRoot, workspaceRoot string, snapshot *config.ProjectConfig) (int, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if workspaceRoot == "" {
		workspaceRoot = configRoot
	}
	content, subject, err := getInstructionPayloadForWorkspace(ctx, configRoot, workspaceRoot, snapshot)
	if err != nil {
		return 0, "", err
	}
	return EstimateTokens(content), subject, nil
}

// CheckInstructionsContext measures instructions once and evaluates threshold
// when non-nil, returning any warnings alongside the measurement summary.
// When workspaceRoot's generated AGENTS.md is absent and snapshot is non-nil,
// it reuses snapshot.Instructions instead of re-reading project instruction
// files and re-acquiring the User Config lock.
func CheckInstructionsContext(ctx context.Context, configRoot, workspaceRoot string, threshold *int, snapshot *config.ProjectConfig) ([]Warning, InstructionSummary, error) {
	tokens, subject, err := measureInstructionsWithSnapshot(ctx, configRoot, workspaceRoot, snapshot)
	if err != nil {
		return nil, InstructionSummary{}, err
	}
	summary := InstructionSummary{Tokens: tokens, Subject: subject}
	return checkInstructionThreshold(tokens, subject, threshold), summary, nil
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

func checkInstructionThreshold(tokens int, subject string, threshold *int) []Warning {
	if threshold == nil || tokens <= *threshold {
		return nil
	}
	return []Warning{{
		Code:              CodeInstructionsTooLarge,
		Subject:           subject,
		Message:           fmt.Sprintf(messages.WarningsInstructionsTooLargeFmt, *threshold, tokens, *threshold),
		Fix:               messages.WarningsInstructionsTooLargeFix,
		Source:            SourceInternal,
		Severity:          SeverityWarning,
		NoiseSuppressible: true,
	}}
}

func getInstructionPayloadForWorkspace(ctx context.Context, configRoot, workspaceRoot string, snapshot *config.ProjectConfig) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}

	// 1. Try AGENTS.md in workspaceRoot.
	agentsPath := filepath.Join(workspaceRoot, "AGENTS.md")
	if _, err := os.Stat(agentsPath); err == nil {
		content, err := os.ReadFile(agentsPath) // #nosec G304 -- path is workspaceRoot/AGENTS.md, joined from caller-resolved workspace root.
		if err != nil {
			return "", "", err
		}
		return string(content), "AGENTS.md", nil
	}

	// 2. Reuse the caller's already-loaded, User-Config-composed snapshot when available.
	if snapshot != nil {
		return joinInstructionContents(snapshot.Instructions), "local and imported", nil
	}

	// 3. Without AGENTS.md or a composed snapshot, size the ordered source snapshot as sync does.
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
	if err := config.LoadAndComposeUserConfig(ctx, project, config.UserConfigLoadOptions{ReadOnly: true}); err != nil {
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
