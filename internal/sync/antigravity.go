package sync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
	"github.com/conn-castle/agent-layer/internal/warnings"
)

const antigravityClientID = "antigravity"
const antigravityStatuslineKey = "statusLine"

type antigravityMCPConfig struct {
	Servers map[string]antigravityMCPServer `json:"mcpServers"`
}

type antigravityMCPServer struct {
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	ServerURL string            `json:"serverUrl,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
}

// writeAntigravitySettings patches Agent Layer-managed keys into the user's
// native .agy/antigravity-cli/settings.json, preserving native state and the
// file's existing permissions.
func writeAntigravitySettings(sys System, root string, project *config.ProjectConfig) error {
	path := antigravitySettingsPath(root)
	if err := ensureAntigravityPathRealParentContained(root, path); err != nil {
		return err
	}
	// Tighten the home before settings processing can abort sync and prevent
	// launch from repairing permissions around existing native state.
	if err := ensureAntigravityHome(root); err != nil {
		return err
	}
	existing, err := readAntigravitySettings(sys, path)
	if err != nil {
		return err
	}
	desired := buildAntigravitySettings(project)
	current, hasCurrent := existing[antigravityStatuslineKey]
	if isManagedSharedStatusline(current) {
		delete(existing, antigravityStatuslineKey)
		hasCurrent = false
	}
	if _, explicit := desired[antigravityStatuslineKey]; !explicit && !hasCurrent &&
		project.Config.StatuslineEnabled(project.Config.Agents.Antigravity.Statusline) {
		statusline, err := sharedStatuslineSettings(sys, root)
		if err != nil {
			return fmt.Errorf(messages.SyncAntigravityStatuslineFailedFmt, err)
		}
		desired[antigravityStatuslineKey] = statusline
	}
	settings, err := mergeAntigravitySettings(existing, desired)
	if err != nil {
		return fmt.Errorf("merge Antigravity settings %s: %w", path, err)
	}
	return writeAntigravitySettingsFile(sys, path, settings)
}

func antigravitySettingsPath(root string) string {
	return filepath.Join(root, ".agy", "antigravity-cli", "settings.json")
}

func writeAntigravitySettingsFile(sys System, path string, settings map[string]any) error {
	data, err := sys.MarshalIndent(settings, "", "  ")
	if err != nil {
		return fmt.Errorf(messages.SyncMarshalAntigravitySettingsFailedFmt, err)
	}
	data = append(data, '\n')
	if err := sys.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, filepath.Dir(path), err)
	}
	if err := sys.WriteFileAtomic(path, data, antigravitySettingsFileMode(sys, path)); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}
	return nil
}

// readAntigravitySettings loads and validates the user's native Antigravity
// settings.json for merging. A missing, empty, or whitespace-only file yields a
// fresh empty object because there is no native state to preserve. It rejects a
// symlink or non-regular target, malformed or non-object JSON, and trailing
// data so a corrupt native file fails loud before any write, and uses a
// number-preserving decoder so large or high-precision native numbers survive
// the round trip.
func readAntigravitySettings(sys System, path string) (map[string]any, error) {
	info, err := sys.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]any), nil
		}
		return nil, fmt.Errorf(messages.InstallFailedStatFmt, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("antigravity settings must be a regular file, not a symlink or special file: %s", path)
	}
	data, err := sys.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read Antigravity settings %s: %w", path, err)
	}
	return decodeAntigravitySettings(data, path)
}

func decodeAntigravitySettings(data []byte, path string) (map[string]any, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		// An empty or whitespace-only file holds no native state to preserve;
		// treat it like a missing file so a truncated or editor-created empty
		// file does not fail the whole sync.
		return make(map[string]any), nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var settings map[string]any
	if err := decoder.Decode(&settings); err != nil {
		return nil, fmt.Errorf("decode Antigravity settings %s: %w", path, err)
	}
	if settings == nil {
		return nil, fmt.Errorf("decode Antigravity settings %s: top-level JSON value must be an object", path)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("decode Antigravity settings %s: trailing JSON value", path)
		}
		return nil, fmt.Errorf("decode Antigravity settings %s: trailing data: %w", path, err)
	}
	return settings, nil
}

// mergeAntigravitySettings overlays the Agent Layer-managed projection (model,
// permissions.allow, and any agent_specific paths, all produced by
// buildAntigravitySettings) onto the user's native Antigravity settings,
// preserving every native key Agent Layer does not produce. permissions.allow is
// always produced, as [] when nothing is approved. Any other managed key absent
// from desired is left untouched rather than deleted, because
// .agy/antigravity-cli/settings.json is owned by Antigravity and the user: an
// omitted Agent Layer value is not an instruction to erase native state. It
// returns an error only when a managed key Agent Layer must write collides with
// an incompatible native shape (object vs. non-object, including null, such as
// a non-object native permissions); a native path Agent Layer does not target
// is never inspected.
func mergeAntigravitySettings(existing, desired map[string]any) (map[string]any, error) {
	merged, ok := cloneAgentSpecificValue(existing).(map[string]any)
	if !ok {
		return nil, fmt.Errorf("existing Antigravity settings must be a JSON object")
	}
	if err := overlayAntigravityManagedMap(merged, desired, nil); err != nil {
		return nil, err
	}
	return merged, nil
}

// antigravitySettingsFileMode preserves the existing settings.json permission
// bits when the file is already a regular file, falling back to owner-only
// 0o600 for a newly created file so native trust or approval state is never
// written with widened permissions.
func antigravitySettingsFileMode(sys System, path string) os.FileMode {
	if info, err := sys.Lstat(path); err == nil && info.Mode().IsRegular() {
		return info.Mode().Perm()
	}
	return 0o600
}

// overlayAntigravityManagedMap recursively overlays the managed desired map onto
// target, preserving native sibling keys. Nested objects are merged; scalar and
// array values replace the value at their key. It returns an error when a
// desired object would overwrite a native scalar or vice versa, so Agent Layer
// never silently reshapes native state. prefix carries the path walked so far
// for error messages.
func overlayAntigravityManagedMap(target, desired map[string]any, prefix []string) error {
	for key, value := range desired {
		path := append(append([]string{}, prefix...), key)
		if desiredMap, ok := value.(map[string]any); ok {
			current, exists := target[key]
			if !exists {
				current = make(map[string]any)
				target[key] = current
			}
			targetMap, ok := current.(map[string]any)
			if !ok {
				return fmt.Errorf("managed path %s requires an object", strings.Join(path, "."))
			}
			if err := overlayAntigravityManagedMap(targetMap, desiredMap, path); err != nil {
				return err
			}
			continue
		}
		if current, exists := target[key]; exists && antigravityShapeConflict(current, value) {
			return fmt.Errorf("managed path %s has incompatible existing shape", strings.Join(path, "."))
		}
		target[key] = cloneAgentSpecificValue(value)
	}
	return nil
}

// antigravityShapeConflict reports whether current and desired disagree on being
// a JSON object, which the overlay treats as an incompatible managed-path shape.
func antigravityShapeConflict(current, desired any) bool {
	_, currentObject := current.(map[string]any)
	_, desiredObject := desired.(map[string]any)
	return currentObject != desiredObject
}

func buildAntigravitySettings(project *config.ProjectConfig) map[string]any {
	settings := make(map[string]any)
	if model := strings.TrimSpace(project.Config.Agents.Antigravity.Model); model != "" {
		settings["model"] = model
	}
	// Agent Layer owns permissions.allow: an empty approval result is written as
	// [] so grants from an earlier, broader approvals mode do not linger.
	allow := projection.AntigravityAllowRules(
		project.Config,
		project.CommandsAllow,
		projection.EffectiveServerIDs(project.Config, projection.ClientAntigravity),
	)
	if allow == nil {
		allow = []string{}
	}
	settings["permissions"] = map[string]any{"allow": allow}
	mergeAgentSpecificSettings(settings, project.Config.Agents.Antigravity.AgentSpecific)
	return settings
}

// writeAntigravityMCPConfig generates .agy/antigravity-cli/mcp_config.json.
func writeAntigravityMCPConfig(sys System, root string, project *config.ProjectConfig) error {
	cfg, err := buildAntigravityMCPConfig(project, dispatchLauncherOptions(sys))
	if err != nil {
		return err
	}
	data, err := sys.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf(messages.SyncMarshalAntigravityMCPConfigFailedFmt, err)
	}
	data = append(data, '\n')

	path, err := antigravityMCPConfigWritePath(sys, root)
	if err != nil {
		return err
	}
	if err := ensureAntigravityPathRealParentContained(root, path); err != nil {
		return err
	}
	if err := ensureAntigravityHome(root); err != nil {
		return err
	}
	if err := sys.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf(messages.SyncCreateDirFailedFmt, filepath.Dir(path), err)
	}
	if err := sys.WriteFileAtomic(path, data, 0o644); err != nil {
		return fmt.Errorf(messages.SyncWriteFileFailedFmt, path, err)
	}
	return nil
}

// ensureAntigravityHome creates or tightens the repo-local --gemini_dir to
// owner-only permissions before sync creates anything beneath it, because agy
// keeps auth, logs, and conversation state there and MkdirAll never tightens
// an existing directory.
func ensureAntigravityHome(root string) error {
	if err := fsutil.EnsurePrivateDir(filepath.Join(root, ".agy")); err != nil {
		return fmt.Errorf(messages.SyncAntigravityHomeEnsureFailedFmt, err)
	}
	return nil
}

func antigravityMCPConfigWritePath(sys System, root string) (string, error) {
	legacyPath := filepath.Join(root, ".agy", "antigravity-cli", "mcp_config.json")
	migratedPath := filepath.Join(root, ".agy", "config", "mcp_config.json")

	info, err := sys.Lstat(legacyPath)
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		target, readErr := sys.Readlink(legacyPath)
		if readErr != nil {
			return "", fmt.Errorf("read Antigravity MCP config symlink %s: %w", legacyPath, readErr)
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(legacyPath), target)
		}
		target = filepath.Clean(target)
		if !antigravityPathIsUnderAgy(root, target) {
			return "", fmt.Errorf("antigravity MCP config symlink points outside .agy: %s -> %s", legacyPath, target)
		}
		if err := ensureAntigravityPathRealParentContained(root, target); err != nil {
			return "", err
		}
		return target, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf(messages.InstallFailedStatFmt, legacyPath, err)
	}
	if migratedInfo, statErr := sys.Stat(migratedPath); statErr == nil && !migratedInfo.IsDir() {
		if err := ensureAntigravityPathRealParentContained(root, migratedPath); err != nil {
			return "", err
		}
		return migratedPath, nil
	} else if statErr != nil && !os.IsNotExist(statErr) {
		return "", fmt.Errorf(messages.InstallFailedStatFmt, migratedPath, statErr)
	}
	return legacyPath, nil
}

func antigravityPathIsUnderAgy(root string, path string) bool {
	agyRoot := filepath.Clean(filepath.Join(root, ".agy"))
	cleanPath := filepath.Clean(path)
	return cleanPath == agyRoot || strings.HasPrefix(cleanPath, agyRoot+string(os.PathSeparator))
}

func ensureAntigravityPathRealParentContained(root string, path string) error {
	if !antigravityPathIsUnderAgy(root, path) {
		return fmt.Errorf("antigravity path points outside .agy: %s", path)
	}
	agyRoot := filepath.Clean(filepath.Join(root, ".agy"))
	if info, err := os.Lstat(agyRoot); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("antigravity data dir must not be a symlink: %s", agyRoot)
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf(messages.InstallFailedStatFmt, agyRoot, err)
	}
	realAgyRoot, rootErr := filepath.EvalSymlinks(agyRoot)
	if rootErr != nil {
		if os.IsNotExist(rootErr) {
			return nil
		}
		return fmt.Errorf(messages.InstallFailedStatFmt, agyRoot, rootErr)
	}
	parent := filepath.Dir(filepath.Clean(path))
	realParent, parentErr := filepath.EvalSymlinks(parent)
	if parentErr != nil {
		if os.IsNotExist(parentErr) {
			return nil
		}
		return fmt.Errorf(messages.InstallFailedStatFmt, parent, parentErr)
	}
	realAgyRoot = filepath.Clean(realAgyRoot)
	realParent = filepath.Clean(realParent)
	if realParent != realAgyRoot && !strings.HasPrefix(realParent, realAgyRoot+string(os.PathSeparator)) {
		return fmt.Errorf("antigravity path resolves outside .agy: %s", path)
	}
	return nil
}

func buildAntigravityMCPConfig(project *config.ProjectConfig, options projection.DispatchLauncherOptions) (*antigravityMCPConfig, error) {
	cfg := &antigravityMCPConfig{
		Servers: make(map[string]antigravityMCPServer),
	}
	// Antigravity shares .agy/.../mcp_config.json across main and linked
	// worktrees. Resolve against ConfigPlaceholderEnv and keep shared-home
	// launchers independent of worktree-rooted dev executables (dev selection
	// uses project.Root only). Wrap stdio servers referencing ${AL_REPO_ROOT}
	// via `al __mcp-exec` ONLY when running in a linked worktree or when main
	// currently has live linked worktrees, preserving direct projections for
	// ordinary standalone repositories.
	//
	// Antigravity documents no per-server tool-timeout key, so the built-in
	// server is projected with its documented fields only; its server-side
	// guard is the recovery bound here too.
	wrapRepoRootStdio := project.Root != "" && (project.IsLinkedWorktree() || projectroot.HasLiveLinkedWorktrees(project.Root))
	if wrapRepoRootStdio {
		options.SharedHome = true
	}
	configEnv := project.ConfigPlaceholderEnv()
	resolved, err := projection.EffectiveMCPServersForRoots(
		project.Config,
		configEnv,
		antigravityClientID,
		project.Root,
		projection.ClientPlaceholderResolver("${%s}"),
		options,
	)
	if err != nil {
		return nil, err
	}
	repoRootStdio := make(map[string]bool)
	if wrapRepoRootStdio {
		for _, server := range project.Config.MCP.Servers {
			if config.IsAgentEnabled(server.Enabled) &&
				server.AppliesToClient(antigravityClientID) &&
				server.Transport == config.TransportStdio &&
				projection.ServerReferencesRepoRoot(server) {
				repoRootStdio[server.ID] = true
			}
		}
	}
	for _, server := range resolved {
		if repoRootStdio[server.ID] {
			wrapped, wrapErr := projection.RootedMCPExecServer(
				antigravityClientID,
				server.ID,
				project.Root,
				project.Root,
				options,
			)
			if wrapErr != nil {
				return nil, wrapErr
			}
			server = wrapped
		}
		entry := antigravityMCPServer{
			Command:   server.Command,
			Args:      server.Args,
			Env:       server.Env,
			ServerURL: server.URL,
			Headers:   server.Headers,
		}
		cfg.Servers[server.ID] = entry
	}
	return cfg, nil
}

// AntigravityHTTPMCPWorktreeWarnings reports any enabled Antigravity HTTP MCP
// servers that reference ${AL_REPO_ROOT} when running in a linked Git worktree,
// since Antigravity's shared .agy/mcp_config.json cannot vary HTTP URLs or
// headers per worktree.
func AntigravityHTTPMCPWorktreeWarnings(project *config.ProjectConfig) []warnings.Warning {
	if project == nil || !project.IsLinkedWorktree() || !config.IsAgentEnabled(project.Config.Agents.Antigravity.Enabled) {
		return nil
	}
	var out []warnings.Warning
	for _, server := range project.Config.MCP.Servers {
		if !config.IsAgentEnabled(server.Enabled) || !server.AppliesToClient(antigravityClientID) {
			continue
		}
		if server.Transport != config.TransportHTTP || !projection.ServerReferencesRepoRoot(server) {
			continue
		}
		out = append(out, warnings.Warning{
			Code:     warnings.CodeLinkedWorktreeAntigravityHTTPMCP,
			Subject:  server.ID,
			Message:  fmt.Sprintf(messages.WarningsLinkedWorktreeAntigravityHTTPMCPFmt, server.ID),
			Fix:      messages.WarningsLinkedWorktreeAntigravityHTTPMCPFix,
			Source:   warnings.SourceInternal,
			Severity: warnings.SeverityWarning,
		})
	}
	return out
}

// antigravityCleanupDirectory rejects symlinked directories before cleanup
// examines any files under them. Disabled Antigravity may use an unmanaged home.
func antigravityCleanupDirectory(sys System, dir string) (bool, error) {
	info, err := sys.Lstat(dir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf(messages.InstallFailedStatFmt, dir, err)
	}
	return info.IsDir(), nil
}

func cleanAntigravityStatusline(sys System, root string) error {
	path := antigravitySettingsPath(root)
	for _, dir := range []string{filepath.Join(root, ".agy"), filepath.Dir(path)} {
		ok, err := antigravityCleanupDirectory(sys, dir)
		if err != nil || !ok {
			return err
		}
	}
	info, err := sys.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf(messages.InstallFailedStatFmt, path, err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if err := ensureAntigravityPathRealParentContained(root, path); err != nil {
		return err
	}
	data, err := sys.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read Antigravity settings %s: %w", path, err)
	}
	if !bytes.Contains(data, []byte(sharedStatuslineMarker)) {
		return nil
	}
	settings, err := decodeAntigravitySettings(data, path)
	if err != nil {
		return err
	}
	if !isManagedSharedStatusline(settings[antigravityStatuslineKey]) {
		return nil
	}
	delete(settings, antigravityStatuslineKey)
	return writeAntigravitySettingsFile(sys, path, settings)
}

// cleanAntigravityOutputs removes Agent Layer-managed Antigravity files.
func cleanAntigravityOutputs(sys System, root string) error {
	home := filepath.Join(root, ".agy")
	ok, err := antigravityCleanupDirectory(sys, home)
	if err != nil || !ok {
		return err
	}
	for _, name := range []string{"antigravity-cli", "config"} {
		dir := filepath.Join(home, name)
		ok, err := antigravityCleanupDirectory(sys, dir)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		path := filepath.Join(dir, "mcp_config.json")
		if _, statErr := os.Lstat(path); statErr == nil {
			if err := ensureAntigravityPathRealParentContained(root, path); err != nil {
				return err
			}
		} else if !os.IsNotExist(statErr) {
			return fmt.Errorf(messages.InstallFailedStatFmt, path, statErr)
		}
		if err := sys.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf(messages.SyncRemoveFailedFmt, path, err)
		}
	}
	return nil
}
