package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// Repo-relative paths of the editable status line source files.
const (
	claudeStatuslineSourceRelPath = ".agent-layer/claude-statusline.sh"
	codexStatuslineSourceRelPath  = ".agent-layer/codex-statusline.toml"
)

// statuslineSeedOriginTemplate labels seed bytes that came from the embedded
// template (as opposed to a migrated legacy source file).
const statuslineSeedOriginTemplate = "template"

// StatuslineSourceTemplate describes an editable provider status line source.
type StatuslineSourceTemplate struct {
	RelPath       string
	TemplatePath  string
	LegacyRelPath string
	Perm          os.FileMode
}

// StatuslineSourceTemplates returns the canonical editable status line sources.
func StatuslineSourceTemplates() []StatuslineSourceTemplate {
	return []StatuslineSourceTemplate{
		{
			RelPath:       claudeStatuslineSourceRelPath,
			TemplatePath:  claudeStatuslineTemplate,
			LegacyRelPath: ".agent-layer/statusline.sh",
			Perm:          0o755,
		},
		{
			RelPath:      codexStatuslineSourceRelPath,
			TemplatePath: "codex-statusline.toml",
			Perm:         0o644,
		},
	}
}

func (inst *installer) writeStatuslineSources() error {
	cfg, err := config.LoadConfigLenient(filepath.Join(inst.root, ".agent-layer", configFileName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, source := range StatuslineSourceTemplates() {
		if !StatuslineSourceEnabled(cfg, source.RelPath) {
			continue
		}
		if err := inst.writeStatuslineSource(source); err != nil {
			return err
		}
	}
	return nil
}

// StatuslineSourceEnabled reports whether an enabled agent uses the editable
// source. Antigravity and Grok run the Claude script.
func StatuslineSourceEnabled(cfg *config.Config, relPath string) bool {
	agents := cfg.Agents
	uses := func(agentEnabled, statusline *bool) bool {
		return config.IsAgentEnabled(agentEnabled) && cfg.StatuslineEnabled(statusline)
	}
	switch relPath {
	case claudeStatuslineSourceRelPath:
		return uses(agents.Claude.Enabled, agents.Claude.Statusline) ||
			uses(agents.ClaudeVSCode.Enabled, agents.Claude.Statusline) ||
			uses(agents.Antigravity.Enabled, agents.Antigravity.Statusline) ||
			uses(agents.Grok.Enabled, agents.Grok.Statusline)
	case codexStatuslineSourceRelPath:
		return uses(agents.Codex.Enabled, agents.Codex.Statusline)
	default:
		return false
	}
}

func (inst *installer) writeStatuslineSource(source StatuslineSourceTemplate) error {
	path := filepath.Join(inst.root, filepath.FromSlash(source.RelPath))
	info, err := inst.sys.Stat(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf(messages.InstallFailedStatFmt, path, err)
		}
		return inst.seedMissingStatuslineSource(source, path)
	}
	if err := fsutil.RequireRegularFile(info, path); err != nil {
		return err
	}
	matches, err := inst.matchTemplate(path, source.TemplatePath, info)
	if err != nil {
		return err
	}
	if matches {
		return nil
	}
	if inst.policy.NonInteractive {
		if !inst.statuslineSkipAnnounced {
			if _, err := fmt.Fprintln(inst.warnOutput(), messages.UpgradeSkipStatuslineSourceUpdatesInfo); err != nil {
				return err
			}
			inst.statuslineSkipAnnounced = true
		}
		return nil
	}
	overwrite := false
	if inst.prompter.hasStatuslineSource() {
		preview, previewErr := inst.buildStatuslineSourceDiffPreview(source)
		if previewErr != nil {
			return previewErr
		}
		overwrite, err = inst.prompter.statuslineSource(preview)
		if err != nil {
			return err
		}
	}
	if !overwrite {
		return nil
	}
	return inst.copyTemplateFile(path, source.TemplatePath, source.Perm, 0o755)
}

func (inst *installer) seedMissingStatuslineSource(source StatuslineSourceTemplate, path string) error {
	data, _, err := inst.statuslineSourceSeedBytes(source)
	if err != nil {
		return err
	}
	return writeFileWithParents(inst.sys, path, data, source.Perm, 0o755)
}

func (inst *installer) buildStatuslineSourceDiffPreview(source StatuslineSourceTemplate) (DiffPreview, error) {
	path := filepath.Join(inst.root, filepath.FromSlash(source.RelPath))
	localBytes, err := inst.sys.ReadFile(path)
	if err != nil {
		return DiffPreview{}, fmt.Errorf(messages.InstallFailedReadFmt, path, err)
	}
	templateBytes, err := templates.Read(source.TemplatePath)
	if err != nil {
		return DiffPreview{}, fmt.Errorf(messages.InstallFailedReadTemplateFmt, source.TemplatePath, err)
	}
	return inst.renderDiffPreview(
		source.RelPath,
		source.RelPath+" (current)",
		source.RelPath+" (template)",
		normalizeTemplateContent(string(localBytes)),
		normalizeTemplateContent(string(templateBytes)),
	), nil
}

func (inst *installer) writeStatuslineSourcesTargetPaths() []string {
	sources := StatuslineSourceTemplates()
	paths := make([]string, 0, len(sources))
	for _, source := range sources {
		paths = append(paths, filepath.Join(inst.root, filepath.FromSlash(source.RelPath)))
	}
	return paths
}

func (inst *installer) planStatuslineSourceChanges(plan migrationPlan) ([]upgradeChangeWithTemplate, []upgradeChangeWithTemplate, error) {
	cfg, err := config.LoadConfigLenient(filepath.Join(inst.root, ".agent-layer", configFileName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	additions := make([]upgradeChangeWithTemplate, 0)
	updates := make([]upgradeChangeWithTemplate, 0)
	for _, source := range StatuslineSourceTemplates() {
		if !statuslineSourceEnabledAfterMigrations(cfg, source.RelPath, plan) {
			continue
		}
		path := filepath.Join(inst.root, filepath.FromSlash(source.RelPath))
		info, err := inst.sys.Stat(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				additions = append(additions, statuslineSourceUpgradeChange(source))
				continue
			}
			return nil, nil, fmt.Errorf(messages.InstallFailedStatFmt, path, err)
		}
		if info.IsDir() {
			continue
		}
		if err := fsutil.RequireRegularFile(info, path); err != nil {
			return nil, nil, err
		}
		matches, err := inst.matchTemplate(path, source.TemplatePath, info)
		if err != nil {
			return nil, nil, err
		}
		if !matches {
			updates = append(updates, statuslineSourceUpgradeChange(source))
		}
	}
	return additions, updates, nil
}

func statuslineSourceUpgradeChange(source StatuslineSourceTemplate) upgradeChangeWithTemplate {
	return upgradeChangeWithTemplate{
		path:         source.RelPath,
		templatePath: source.TemplatePath,
	}
}

func (inst *installer) readStatuslineSource(path string) ([]byte, error) {
	info, err := inst.sys.Stat(path)
	if err != nil {
		return nil, err
	}
	if err := fsutil.RequireRegularFile(info, path); err != nil {
		return nil, err
	}
	return inst.sys.ReadFile(path)
}

func (inst *installer) statuslineSourceSeedBytes(source StatuslineSourceTemplate) ([]byte, string, error) {
	return statuslineSeedBytes(inst.root, inst.readStatuslineSource, source)
}

// SeedStatuslineSource writes source under root, preferring legacy
// customizations over the template. It replaces an existing file, so callers
// must first confirm the source is absent. The legacy file is read directly
// from disk, not through sys, so that a FIFO there cannot block the read.
func SeedStatuslineSource(root string, source StatuslineSourceTemplate, sys System) error {
	data, _, err := statuslineSeedBytes(root, fsutil.ReadRegularFile, source)
	if err != nil {
		return err
	}
	path := filepath.Join(root, filepath.FromSlash(source.RelPath))
	return writeFileWithParents(sys, path, data, source.Perm, 0o750)
}

// statuslineSeedBytes resolves seed bytes for a status line source, preferring
// the legacy source file (read via readFile) over the embedded template. It
// returns the bytes and a short origin label (legacy rel-path or "template").
func statuslineSeedBytes(root string, readFile func(string) ([]byte, error), source StatuslineSourceTemplate) ([]byte, string, error) {
	if source.LegacyRelPath != "" {
		legacyPath := filepath.Join(root, filepath.FromSlash(source.LegacyRelPath))
		data, err := readFile(legacyPath)
		if err == nil {
			return data, source.LegacyRelPath, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, "", fmt.Errorf(messages.InstallFailedReadFmt, legacyPath, err)
		}
	}
	data, err := templates.Read(source.TemplatePath)
	if err != nil {
		return nil, "", fmt.Errorf(messages.InstallFailedReadTemplateFmt, source.TemplatePath, err)
	}
	return data, statuslineSeedOriginTemplate, nil
}

func statuslineSourceByRelPath(relPath string) (StatuslineSourceTemplate, bool) {
	for _, source := range StatuslineSourceTemplates() {
		if source.RelPath == relPath {
			return source, true
		}
	}
	return StatuslineSourceTemplate{}, false
}

func statuslineSourceEnabledAfterMigrations(cfg *config.Config, relPath string, plan migrationPlan) bool {
	planned := *cfg
	for _, migration := range plan.configMigrations {
		if migration.From != unsetValue {
			continue
		}
		enabled := migration.To == "true"
		switch migration.Key {
		case "agents.claude.statusline":
			if planned.Agents.Claude.Statusline == nil {
				planned.Agents.Claude.Statusline = &enabled
			}
		case codexStatuslineKey:
			if planned.Agents.Codex.Statusline == nil {
				planned.Agents.Codex.Statusline = &enabled
			}
		}
	}
	return StatuslineSourceEnabled(&planned, relPath)
}
