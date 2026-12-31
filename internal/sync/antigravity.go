package sync

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projection"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
)

const antigravityStatuslineKey = "statusLine"

type antigravityMCPConfig struct {
	Servers map[string]antigravityMCPServer `json:"mcpServers"`
}

type antigravityMCPServer struct {
	Command        string            `json:"command,omitempty"`
	Args           []string          `json:"args,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	ServerURL      string            `json:"serverUrl,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	TimeoutSeconds int               `json:"timeoutSeconds,omitempty"`
}

// writeAntigravitySettings patches Agent Layer-managed keys into the user's
// native .agy/antigravity-cli/settings.json, preserving native state and the
// file's existing permissions.
func writeAntigravitySettings(sys system, root string, project *config.ProjectConfig) error {
	path := filepath.Join(root, projection.AntigravitySettingsPath)
	if err := ensureAntigravityPathContained(sys, root, path); err != nil {
		return err
	}
	// Tighten the home before settings processing can abort sync and prevent
	// launch from repairing permissions around existing native state.
	if err := ensureAntigravityHome(root); err != nil {
		return err
	}
	existing, err := readJSONObjectFile(sys, path, "Antigravity settings")
	if err != nil {
		return err
	}
	desired := buildAntigravitySettings(project)
	// Agent Layer owns only a statusLine that runs the shared script. A native
	// entry or agent_specific.statusLine is the user's and takes precedence.
	if isSharedStatusline(existing[antigravityStatuslineKey]) {
		delete(existing, antigravityStatuslineKey)
	}
	_, native := existing[antigravityStatuslineKey]
	_, explicit := desired[antigravityStatuslineKey]
	if !native && !explicit && project.Config.StatuslineEnabled(project.Config.Agents.Antigravity.Statusline) {
		statusline, err := sharedStatusline(sys, root)
		if err != nil {
			return err
		}
		desired[antigravityStatuslineKey] = statusline
	}
	settings, err := mergeAntigravitySettings(existing, desired)
	if err != nil {
		return fmt.Errorf("merge Antigravity settings %s: %w", path, err)
	}
	data, err := json.MarshalIndent(settings, "", "  ")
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
func antigravitySettingsFileMode(sys system, path string) os.FileMode {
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
func (p Policy) writeAntigravityMCPConfig(sys system, root string, project *config.ProjectConfig) error {
	cfg, err := buildAntigravityMCPConfig(project, p.dispatchLauncherOptions())
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf(messages.SyncMarshalAntigravityMCPConfigFailedFmt, err)
	}
	data = append(data, '\n')

	path, err := antigravityMCPConfigWritePath(sys, root)
	if err != nil {
		return err
	}
	if err := ensureAntigravityPathContained(sys, root, path); err != nil {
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

func antigravityMCPConfigWritePath(sys system, root string) (string, error) {
	legacyPath := filepath.Join(root, projection.AntigravityMCPConfigPath)
	migratedPath := filepath.Join(root, projection.AntigravityMigratedMCPConfigPath)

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
		if err := ensureAntigravityPathContained(sys, root, target); err != nil {
			return "", fmt.Errorf("follow Antigravity MCP config symlink %s: %w", legacyPath, err)
		}
		return target, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf(messages.InstallFailedStatFmt, legacyPath, err)
	}
	if migratedInfo, statErr := sys.Stat(migratedPath); statErr == nil && !migratedInfo.IsDir() {
		return migratedPath, nil
	} else if statErr != nil && !os.IsNotExist(statErr) {
		return "", fmt.Errorf(messages.InstallFailedStatFmt, migratedPath, statErr)
	}
	return legacyPath, nil
}

// ensureAntigravityPathContained rejects a path whose parent leaves .agy.
// Links that stay inside .agy are allowed because Antigravity creates them.
func ensureAntigravityPathContained(sys system, root string, path string) error {
	agyRoot := filepath.Join(root, ".agy")
	if info, err := sys.Lstat(agyRoot); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("antigravity data dir must not be a symlink: %s", agyRoot)
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf(messages.InstallFailedStatFmt, agyRoot, err)
	}
	err := requireContainedPath(sys, agyRoot, filepath.Dir(path), allowInternalLinks)
	if errors.Is(err, errPathOutside) {
		return fmt.Errorf("antigravity path resolves outside .agy: %s", path)
	}
	if err != nil {
		return fmt.Errorf("resolve Antigravity path %s: %w", path, err)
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
	wrapRepoRootStdio := project.Root != "" && (project.IsLinkedWorktree() || projectroot.HasLiveLinkedWorktrees(project.Root))
	if wrapRepoRootStdio {
		options.SharedHome = true
	}
	configEnv := project.ConfigPlaceholderEnv()
	resolved, err := projection.EffectiveMCPServersForRoots(
		project.Config,
		configEnv,
		projection.ClientAntigravity,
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
				server.AppliesToClient(projection.ClientAntigravity) &&
				server.Transport == config.TransportStdio &&
				projection.ServerReferencesRepoRoot(server) {
				repoRootStdio[server.ID] = true
			}
		}
	}
	for _, server := range resolved {
		if repoRootStdio[server.ID] {
			wrapped, wrapErr := projection.RootedMCPExecServer(
				projection.ClientAntigravity,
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
			Command:        server.Command,
			Args:           server.Args,
			Env:            server.Env,
			ServerURL:      server.URL,
			Headers:        server.Headers,
			TimeoutSeconds: server.ToolTimeoutSeconds,
		}
		cfg.Servers[server.ID] = entry
	}
	return cfg, nil
}

// cleanAntigravityOutputs removes Agent Layer-managed Antigravity files.
func cleanAntigravityOutputs(sys system, root string) error {
	for _, rel := range []string{
		filepath.FromSlash(projection.AntigravityMCPConfigPath),
		filepath.FromSlash(projection.AntigravityMigratedMCPConfigPath),
	} {
		path := filepath.Join(root, rel)
		if _, statErr := sys.Lstat(path); statErr == nil {
			if err := ensureAntigravityPathContained(sys, root, path); err != nil {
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
