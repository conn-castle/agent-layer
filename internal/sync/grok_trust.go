package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

const grokTrustedFoldersHeader = `# Seeded by Agent Layer so project hooks, MCP, and LSP load without /hooks-trust.
# Existing folder entries are preserved on later syncs.

`

const grokHomeClaudeCompatHeader = `# Seeded by Agent Layer so Grok loads AGENTS.md and skips .claude/CLAUDE.md.

`

const grokClaudeAgentsCompatSection = `[compat.claude]
agents = false
`

const grokCompatClaudeSection = "compat.claude"
const grokCompatKeyCompat = "compat"
const grokCompatKeyClaude = "claude"
const grokCompatKeyAgents = "agents"

type grokTrustedFoldersFile struct {
	Folders map[string]any `toml:"folders"`
}

// GrokTrustPrerequisite describes a missing or untrusted folder-trust entry in
// the effective Grok home's trusted_folders.toml.
type GrokTrustPrerequisite struct {
	GrokHome, TrustPath, WorkspaceRoot string
	Untrusted, ManagedMainHome         bool
}

// Message returns a concise explanation of the Grok trust prerequisite.
func (p *GrokTrustPrerequisite) Message() string {
	if p == nil {
		return ""
	}
	if p.Untrusted {
		return fmt.Sprintf(messages.WarningsGrokTrustUntrustedFmt, p.TrustPath, p.WorkspaceRoot)
	}
	return fmt.Sprintf(messages.WarningsGrokTrustRequiredFmt, p.TrustPath, p.WorkspaceRoot)
}

// Fix returns remediation instructions naming the exact action or config path.
func (p *GrokTrustPrerequisite) Fix() string {
	if p == nil {
		return ""
	}
	if p.ManagedMainHome {
		return fmt.Sprintf(messages.WarningsGrokTrustManagedMainFixFmt, p.WorkspaceRoot, p.TrustPath)
	}
	return fmt.Sprintf(messages.WarningsGrokTrustRequiredFixFmt, p.WorkspaceRoot)
}

// Error formats the prerequisite as a single actionable error string.
func (p *GrokTrustPrerequisite) Error() string {
	if p == nil {
		return ""
	}
	return p.Message() + " " + p.Fix()
}

// Warning converts the prerequisite into a structured sync/doctor warning.
func (p *GrokTrustPrerequisite) Warning() warnings.Warning {
	return warnings.Warning{
		Code: warnings.CodeGrokTrustRequired, Subject: p.TrustPath,
		Message: p.Message(), Fix: p.Fix(), Source: warnings.SourceInternal, Severity: warnings.SeverityWarning,
	}
}

// CheckGrokTrust verifies that the effective GROK_HOME trusts workspaceRoot (or
// its Git root). When local_config_dir is true and selects main's managed
// .grok-config, sync seeds missing entries, so only an explicit untrusted entry
// is reported; for shared ~/.grok or foreign GROK_HOME, missing entries are
// reported because Agent Layer does not edit external Grok homes.
func CheckGrokTrust(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, cfg config.GrokConfig) *GrokTrustPrerequisite {
	if configRoot == "" || workspaceRoot == "" {
		return nil
	}
	home := effectiveGrokHome(configRoot, workspaceRoot, env, projectEnv, cfg)
	if home == "" {
		return nil
	}
	managedMain := config.GrokLocalConfigDirEnabled(cfg) && providerhome.SamePath(home, filepath.Join(configRoot, providerhome.GrokDirName))
	canonicalWS := cleanTrustPath(workspaceRoot)
	chain := []string{canonicalWS}
	if gitRoot, found, err := projectroot.FindGitRoot(canonicalWS); err == nil && found {
		canonicalGit := cleanTrustPath(gitRoot)
		if canonicalGit != canonicalWS {
			chain = append(chain, canonicalGit)
		}
	}
	trustPath := filepath.Join(home, "trusted_folders.toml")
	prereq := func(untrusted bool) *GrokTrustPrerequisite {
		return &GrokTrustPrerequisite{
			GrokHome: home, TrustPath: trustPath, WorkspaceRoot: chain[0],
			Untrusted: untrusted, ManagedMainHome: managedMain,
		}
	}
	data, err := os.ReadFile(trustPath) // #nosec G304 -- inspects effective GROK_HOME/trusted_folders.toml read-only.
	if err != nil {
		if managedMain {
			return nil
		}
		return prereq(false)
	}
	var parsed grokTrustedFoldersFile
	if err := toml.Unmarshal(data, &parsed); err != nil {
		if managedMain {
			return nil
		}
		return prereq(false)
	}
	byPath := make(map[string]bool, len(parsed.Folders))
	for rawKey, rawVal := range parsed.Folders {
		if entry, ok := rawVal.(map[string]any); ok {
			if trusted, ok := entry["trusted"].(bool); ok {
				byPath[cleanTrustPath(rawKey)] = trusted
			}
		}
	}
	for _, candidate := range chain {
		if trusted, ok := byPath[candidate]; ok {
			if trusted {
				return nil
			}
			return prereq(true)
		}
	}
	if managedMain {
		return nil
	}
	return prereq(false)
}

func effectiveGrokHome(configRoot, workspaceRoot string, env []string, projectEnv map[string]string, cfg config.GrokConfig) string {
	current := lookupEnvWithProject(env, projectEnv, "GROK_HOME")
	selection := providerhome.SelectGrok(configRoot, workspaceRoot, current, current != "", config.GrokLocalConfigDirEnabled(cfg))
	if selection.Export && selection.Home != "" {
		return cleanTrustPath(selection.Home)
	}
	homeDir := lookupEnvWithProject(env, projectEnv, "HOME")
	if strings.TrimSpace(homeDir) == "" {
		var err error
		if homeDir, err = os.UserHomeDir(); err != nil || strings.TrimSpace(homeDir) == "" {
			return ""
		}
	}
	return cleanTrustPath(filepath.Join(homeDir, ".grok"))
}

func writeGrokTrustedFolders(sys System, root string) error {
	return writeGrokTrustedFoldersForWorkspace(sys, root, root)
}

func writeGrokTrustedFoldersForWorkspace(sys System, configRoot, workspaceRoot string) error {
	absRoot, err := grokTrustedFolderRoot(workspaceRoot)
	if err != nil {
		return err
	}

	homeDir := filepath.Join(configRoot, ".grok-config")
	if err := fsutil.EnsurePrivateDir(homeDir); err != nil {
		return fmt.Errorf(messages.SyncGrokHomeEnsureFailedFmt, err)
	}

	path := filepath.Join(homeDir, "trusted_folders.toml")
	existing, err := readRegularFile(sys, path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf(messages.SyncGrokTrustReadFailedFmt, path, err)
	}

	if len(existing) > 0 {
		var parsed grokTrustedFoldersFile
		if err := toml.Unmarshal(existing, &parsed); err != nil {
			return fmt.Errorf(messages.SyncGrokTrustParseFailedFmt, path, err)
		}
		if _, exists := parsed.Folders[absRoot]; exists {
			return nil
		}
		content := strings.TrimRight(string(existing), "\n") + "\n\n" + grokTrustedFolderSection(absRoot, sys.Now().Unix())
		if err := sys.WriteFileAtomic(path, []byte(content), 0o600); err != nil {
			return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
		}
		return nil
	}

	content := grokTrustedFoldersHeader + grokTrustedFolderSection(absRoot, sys.Now().Unix())
	if err := sys.WriteFileAtomic(path, []byte(content), 0o600); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}
	return nil
}

func grokTrustedFolderRoot(root string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("%s", messages.SyncGrokTrustRootRequired)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf(messages.SyncGrokTrustRootResolveFailedFmt, root, err)
	}
	canonicalRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf(messages.SyncGrokTrustRootResolveFailedFmt, absRoot, err)
	}
	return canonicalRoot, nil
}

func grokTrustedFolderSection(absRoot string, decidedAt int64) string {
	return fmt.Sprintf("[folders.%s]\ntrusted = true\ndecided_at = %d\n", tomlpatch.FormatKey(absRoot), decidedAt)
}

type grokHomeCompatFile struct {
	Compat struct {
		Claude struct {
			Agents *bool `toml:"agents"`
		} `toml:"claude"`
	} `toml:"compat"`
}

// writeGrokHomeClaudeCompat sets [compat.claude] agents = false in repo-local
// GROK_HOME config so Grok does not load .claude/CLAUDE.md alongside AGENTS.md.
func writeGrokHomeClaudeCompat(sys System, root string) error {
	homeDir := filepath.Join(root, ".grok-config")
	if err := fsutil.EnsurePrivateDir(homeDir); err != nil {
		return fmt.Errorf(messages.SyncGrokHomeEnsureFailedFmt, err)
	}

	path := filepath.Join(homeDir, "config.toml")
	exists, err := validateGrokConfigFile(sys, path)
	if err != nil {
		return err
	}
	if !exists {
		content := grokHomeClaudeCompatHeader + grokClaudeAgentsCompatSection
		if err := sys.WriteFileAtomic(path, []byte(content), 0o600); err != nil {
			return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
		}
		return nil
	}

	existing, err := sys.ReadFile(path)
	if err != nil {
		return fmt.Errorf(messages.SyncGrokHomeConfigReadFailedFmt, path, err)
	}
	disabled, err := grokClaudeAgentsDisabled(existing)
	if err != nil {
		return fmt.Errorf(messages.SyncGrokHomeConfigParseFailedFmt, path, err)
	}
	if disabled {
		return nil
	}

	updated, err := applyGrokClaudeAgentsCompat(string(existing))
	if err != nil {
		return fmt.Errorf(messages.SyncGrokHomeConfigParseFailedFmt, path, err)
	}
	if err := grokClaudeAgentsCompatApplied([]byte(updated)); err != nil {
		return fmt.Errorf(messages.SyncGrokHomeConfigCompatFmt, path, err)
	}
	if err := sys.WriteFileAtomic(path, []byte(updated), 0o600); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}
	return nil
}

func grokClaudeAgentsDisabled(data []byte) (bool, error) {
	var parsed grokHomeCompatFile
	if err := toml.Unmarshal(data, &parsed); err != nil {
		return false, err
	}
	return parsed.Compat.Claude.Agents != nil && !*parsed.Compat.Claude.Agents, nil
}

func grokClaudeAgentsCompatApplied(data []byte) error {
	disabled, err := grokClaudeAgentsDisabled(data)
	if err != nil {
		return err
	}
	if !disabled {
		return fmt.Errorf("%s", messages.SyncGrokHomeConfigCompatUnapplied)
	}
	return nil
}

func applyGrokClaudeAgentsCompat(content string) (string, error) {
	if strings.TrimSpace(content) == "" {
		return grokHomeClaudeCompatHeader + grokClaudeAgentsCompatSection, nil
	}

	doc := tomlpatch.ParseDocument(content)
	if block, ok := doc.Sections[grokCompatClaudeSection]; ok {
		return applyGrokClaudeAgentsSection(content, block)
	}

	updated, handled, err := applyGrokClaudeAgentsParsed(content)
	if err != nil {
		return "", err
	}
	if handled {
		return updated, nil
	}

	trimmed := strings.TrimRight(content, "\n")
	return trimmed + "\n\n" + grokClaudeAgentsCompatSection, nil
}

func applyGrokClaudeAgentsSection(content string, block *tomlpatch.Block) (string, error) {
	oldSection := strings.Join(block.Lines, "\n")
	tomlpatch.SetKeyValue(block, nil, "agents", "false", "")
	newSection := strings.Join(block.Lines, "\n")
	if oldSection == newSection {
		return content, nil
	}
	if !strings.Contains(content, oldSection) {
		return "", fmt.Errorf("%s", messages.SyncGrokHomeConfigCompatUnapplied)
	}
	return strings.Replace(content, oldSection, newSection, 1), nil
}

// applyGrokClaudeAgentsParsed updates inline-table or dotted compat.claude
// assignments. Appending [compat.claude] would redefine those paths.
func applyGrokClaudeAgentsParsed(content string) (string, bool, error) {
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(content), &parsed); err != nil {
		return "", false, err
	}
	_, claudeExists := valueAtPath(parsed, []string{grokCompatKeyCompat, grokCompatKeyClaude})
	compatVal, compatExists := valueAtPath(parsed, []string{grokCompatKeyCompat})
	_, compatIsTable := compatVal.(map[string]any)
	editor := newCodexTomlEditor(content)
	compatInline := compatExists && compatIsTable && editor.rootInlineTableExists(grokCompatKeyCompat)
	if !claudeExists && !compatInline {
		return "", false, nil
	}

	path := []string{grokCompatKeyCompat, grokCompatKeyClaude, grokCompatKeyAgents}
	if !mutateGrokInlineTablePrefix(editor, path, "false") {
		if ranges := editor.rangesForExactPath(path); len(ranges) > 0 {
			editor.replaceAssignmentValue(ranges, "false")
		} else if !insertGrokClaudeAgentsAssignment(editor) {
			return "", false, fmt.Errorf("%s", messages.SyncGrokHomeConfigCompatUnapplied)
		}
	}
	return renderUpdatedTOML(editor.lines), true, nil
}

func mutateGrokInlineTablePrefix(editor *codexTomlEditor, path []string, literal string) bool {
	var target assignmentInfo
	found := false
	editor.walkAssignments(func(info assignmentInfo) {
		if len(info.fullPath) == 0 || len(info.fullPath) >= len(path) {
			return
		}
		if !pathHasPrefix(path, info.fullPath) {
			return
		}
		if found && len(info.fullPath) <= len(target.fullPath) {
			return
		}
		target = info
		found = true
	})
	if !found {
		return false
	}
	return rewriteGrokInlineTableAssignment(editor, target, path[len(target.fullPath):], literal)
}

func rewriteGrokInlineTableAssignment(editor *codexTomlEditor, target assignmentInfo, rest []string, literal string) bool {
	assignment := strings.Join(editor.lines[target.start:target.end+1], "\n")
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(assignment), &parsed); err != nil {
		return false
	}
	value, ok := valueAtPath(parsed, target.keyPath)
	if !ok {
		return false
	}
	table, ok := value.(map[string]any)
	if !ok {
		return false
	}
	setNestedValue(table, rest, literalValue{literal: literal})

	editor.rewriteAssignment(target.start, target.end, formatInlineValue(table))
	return true
}

func insertGrokClaudeAgentsAssignment(editor *codexTomlEditor) bool {
	full := []string{grokCompatKeyCompat, grokCompatKeyClaude, grokCompatKeyAgents}
	var last assignmentInfo
	found := false
	editor.walkAssignments(func(info assignmentInfo) {
		if pathHasPrefix(info.fullPath, []string{grokCompatKeyCompat}) {
			last = info
			found = true
		}
	})
	if !found || !pathHasPrefix(full, last.tablePath) {
		return false
	}
	newLine := tomlpatch.FormatDottedKeyPath(full[len(last.tablePath):]) + " = false"
	insertAt := last.end + 1
	editor.lines = append(editor.lines[:insertAt], append([]string{newLine}, editor.lines[insertAt:]...)...)
	return true
}

func renderUpdatedTOML(lines []string) string {
	out := strings.Join(lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out
}
