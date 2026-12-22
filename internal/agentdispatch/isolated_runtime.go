package agentdispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/quota"
	"github.com/conn-castle/agent-layer/internal/sync"
)

const (
	// SandboxHost runs the provider directly on the local host (default).
	SandboxHost = "host"
	// SandboxIsolated runs the provider inside a hardened local Docker container.
	SandboxIsolated = "isolated"

	isolatedCredentialMinRemaining = 2 * time.Minute
	isolatedDockerOpTimeout        = 30 * time.Second
	isolatedCancelPollInterval     = 200 * time.Millisecond
	isolatedSessionsDir            = "isolated-sessions"
	isolatedConfigSubdir           = "isolated-config"
	isolatedSkillsSubdir           = "isolated-skills"
	isolatedClaudeMCPFile          = "claude-mcp.json"
	isolatedClaudeSettingsFile     = "claude-settings.json"
	isolatedClaudeSessionSubdir    = ".claude/projects"
	isolatedLabelKey               = "al.isolated"
	isolatedLabelRunID             = "al.run_id"
	isolatedDefaultContainerUID    = 1000
	isolatedDefaultContainerGID    = 1000
	claudeDisableNonEssentialEnv   = "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"
)

// isolatedProviderLaunch carries the container creation arguments, bridge
// handshake, proxy destination, and host session MCP metadata for one isolated
// invocation executed by runner.go.
type isolatedProviderLaunch struct {
	DaemonID   string
	CreateArgs []string
	Handshake  isolatedBridgeHandshake
	StagedMCP  stagedSessionMCP
	HostMCPEnv []string
	RunDir     string
	Proxy      *isolatedConnectProxy
}

func normalizeSandbox(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", SandboxHost:
		return "", nil
	case SandboxIsolated:
		return SandboxIsolated, nil
	default:
		return "", exitError(ExitUsage, fmt.Sprintf("invalid sandbox %q; expected %q or %q", raw, SandboxHost, SandboxIsolated))
	}
}

func validateContinuationSandbox(raw string, session Session) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	requested, err := normalizeSandbox(raw)
	if err != nil {
		return err
	}
	if requested != session.Sandbox {
		return exitError(ExitUsage, fmt.Sprintf("dispatch conversation %q uses sandbox %q and cannot be continued with %q",
			session.Name, cmp.Or(session.Sandbox, SandboxHost), cmp.Or(requested, SandboxHost)))
	}
	return nil
}

func validateIsolatedStart(agent, skill string, allowed *[]string) error {
	if agent != AgentClaude {
		return exitError(ExitUsage, fmt.Sprintf("isolated dispatch is not yet supported for %s", agent))
	}
	if skill = strings.TrimSpace(skill); skill != "" && (allowed == nil || len(*allowed) == 0) {
		return exitError(ExitUsage, fmt.Sprintf("--skill %q in isolated dispatch requires --allow-skill", skill))
	}
	return nil
}

func newIsolatedHomeID(sandbox string) (string, error) {
	if sandbox != SandboxIsolated {
		return "", nil
	}
	id, err := newUUID()
	if err != nil {
		return "", wrapExitError(ExitTargetFailure, "allocate isolated session home ID", err)
	}
	return id, nil
}

func isolatedPinnedProviderVersion(agent string) (string, error) {
	if a, ok := isolatedManifest[isolatedArtifactKey{agent, isolatedArchAMD64}]; ok && a.Version != "" {
		return a.Version, nil
	}
	return "", exitError(ExitUnavailable, fmt.Sprintf("isolated dispatch has no pinned version for %s", agent))
}

func isolatedContainerUser() (int, int) {
	if runtime.GOOS == isolatedOSLinux {
		if uid := os.Getuid(); uid > 0 {
			return uid, os.Getgid()
		}
	}
	return isolatedDefaultContainerUID, isolatedDefaultContainerGID
}

func isolatedTmpfsSpec(target string, sizeMB, uid, gid int) string {
	return fmt.Sprintf("%s:rw,noexec,nosuid,nodev,size=%dm,uid=%d,gid=%d,mode=0700", target, sizeMB, uid, gid)
}

func isolatedMountField(key, value string) string {
	field := key + "=" + value
	if !strings.ContainsAny(field, ",\"\r\n") {
		return field
	}
	return `"` + strings.ReplaceAll(field, `"`, `""`) + `"`
}

func isolatedBindMount(src, dst string, readonly bool) string {
	spec := "type=bind," + isolatedMountField("src", src) + "," + isolatedMountField("dst", dst)
	if readonly {
		spec += ",readonly"
	}
	return spec
}

func buildIsolatedCreateArgs(runID string, attempt int, imageID, sessionDir, configDir, skillsDir string) []string {
	uid, gid := isolatedContainerUser()
	name := "al-isolated-" + runID
	if attempt > 1 {
		name = fmt.Sprintf("al-isolated-%s-%d", runID, attempt)
	}
	args := []string{
		"create", "-i",
		"--name", name,
		"--label", isolatedLabelKey + "=true",
		"--label", isolatedLabelRunID + "=" + runID,
		"--network", "none",
		"--read-only",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges=true",
		"--log-driver", "none",
		"--pids-limit", "256",
		"--init",
		"--user", fmt.Sprintf("%d:%d", uid, gid),
		"--workdir", isolatedContainerWorkspaceDir,
	}
	for _, mount := range []struct {
		target string
		sizeMB int
	}{
		{isolatedContainerHomeDir, 64},
		{"/tmp", 64},
		{isolatedContainerWorkspaceDir, 64},
		{"/run/al-isolated", 16},
	} {
		args = append(args, "--tmpfs", isolatedTmpfsSpec(mount.target, mount.sizeMB, uid, gid))
	}
	if sessionDir != "" {
		args = append(args, "--mount", isolatedBindMount(sessionDir, isolatedContainerSessionDir, false))
	}
	if configDir != "" {
		args = append(args, "--mount", isolatedBindMount(configDir, isolatedContainerConfigDir, true))
	}
	if skillsDir != "" {
		args = append(args, "--mount", isolatedBindMount(skillsDir, isolatedContainerWorkspaceDir+"/.claude/skills", true))
	}
	return append(args, imageID, isolatedBridgeBinaryPath, IsolatedBridgeCommand)
}

func isolatedSessionDirPath(root, homeID string) (string, error) {
	if err := parseUUID(homeID); err != nil {
		return "", exitError(ExitConfig, fmt.Sprintf("invalid isolated home identifier %q", homeID))
	}
	return filepath.Join(root, ".agent-layer", "state", isolatedSessionsDir, homeID), nil
}

func ensureIsolatedSessionDir(root, homeID string) (string, error) {
	dir, err := isolatedSessionDirPath(root, homeID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", wrapExitError(ExitConfig, "create isolated session directory", err)
	}
	return prepareIsolatedMount(dir, "session")
}

func prepareIsolatedMount(dir, name string) (string, error) {
	if err := chownForRootLinuxContainer(dir); err != nil {
		return "", wrapExitError(ExitConfig, "prepare isolated "+name+" ownership", err)
	}
	resolved, err := resolvePathThroughExistingAncestors(dir)
	if err != nil {
		return "", wrapExitError(ExitConfig, "resolve isolated "+name+" directory", err)
	}
	return resolved, nil
}

func removeIsolatedSessionDir(root, homeID string) error {
	if strings.TrimSpace(homeID) == "" {
		return nil
	}
	dir, err := isolatedSessionDirPath(root, homeID)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return wrapExitError(ExitConfig, "remove expired isolated session directory", err)
	}
	return nil
}

func chownForRootLinuxContainer(rootPath string) error {
	if runtime.GOOS != isolatedOSLinux || os.Getuid() != 0 {
		return nil
	}
	if err := os.Chown(rootPath, isolatedDefaultContainerUID, isolatedDefaultContainerGID); err != nil {
		return err
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || rel == "." || d.Type()&fs.ModeSymlink != 0 {
			return walkErr
		}
		return root.Lchown(rel, isolatedDefaultContainerUID, isolatedDefaultContainerGID)
	})
}

func isolatedContainerTracked(record RunRecord) bool {
	return record.Sandbox == SandboxIsolated &&
		(record.IsolatedCreateIntent || record.IsolatedContainerID != "" || record.ProviderLaunchIntent || record.PID != 0)
}

func verifyIsolatedDaemon(ctx context.Context, env []string, record RunRecord) error {
	if record.IsolatedDaemonID == "" {
		return nil
	}
	actualID, err := localDockerDaemonID(ctx, env)
	if err != nil {
		return err
	}
	if actualID != record.IsolatedDaemonID {
		return fmt.Errorf("isolated container for run %s belongs to Docker daemon %s, but active daemon is %s", record.ID, record.IsolatedDaemonID, actualID)
	}
	return nil
}

func createIsolatedContainer(ctx context.Context, env []string, createArgs []string) (string, error) {
	out, err := runDockerEnv(ctx, env, nil, createArgs...)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	if len(fields) != 1 {
		return "", fmt.Errorf("docker create returned unexpected container ID %q", out)
	}
	return fields[0], nil
}

func listIsolatedContainers(ctx context.Context, env []string, runID string) ([]string, error) {
	out, err := runDockerEnv(ctx, env, nil, "ps", "-a", "-q", "--no-trunc", "--filter", "label="+isolatedLabelRunID+"="+runID)
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

// removeIsolatedContainers forcibly removes every container labelled for the
// run after confirming the active Docker daemon matches the one that created it.
// When docker rm fails (e.g. due to a concurrent remover), absence is verified
// strictly through structured docker ps output rather than English stderr text.
func removeIsolatedContainers(ctx context.Context, env []string, record RunRecord) error {
	if strings.TrimSpace(record.ID) == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, isolatedDockerOpTimeout)
	defer cancel()
	if err := verifyIsolatedDaemon(ctx, env, record); err != nil {
		return err
	}
	ids, err := listIsolatedContainers(ctx, env, record.ID)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	args := append([]string{"rm", "-f"}, ids...)
	if _, rmErr := runDockerEnv(ctx, env, nil, args...); rmErr != nil {
		remaining, listErr := listIsolatedContainers(ctx, env, record.ID)
		if listErr == nil && len(remaining) == 0 {
			return nil
		}
		return errors.Join(rmErr, listErr)
	}
	return nil
}

// isolatedContainersAbsentEnv reports whether the originating Docker daemon
// confirms zero containers remain for record. Any Docker or daemon-identity
// error returns false (fail closed).
func isolatedContainersAbsentEnv(env []string, record RunRecord) bool {
	if strings.TrimSpace(record.ID) == "" {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), isolatedDockerOpTimeout)
	defer cancel()
	if err := verifyIsolatedDaemon(ctx, env, record); err != nil {
		return false
	}
	ids, err := listIsolatedContainers(ctx, env, record.ID)
	return err == nil && len(ids) == 0
}

func isolatedContainersAbsent(record RunRecord) bool {
	return isolatedContainersAbsentEnv(nil, record)
}

func ensureIsolatedContainersRemoved(env []string, record RunRecord) error {
	if err := removeIsolatedContainers(context.Background(), env, record); err != nil {
		return err
	}
	if !isolatedContainersAbsentEnv(env, record) {
		return errors.New("isolated container still present after removal")
	}
	return nil
}

// provisionIsolatedRun ensures the pinned provider image exists first, and
// selects the stripped subscription credential only after image provisioning
// finishes so token freshness is never stale at container launch.
func provisionIsolatedRun(
	root, runID, agent, alVersion string,
	project *config.ProjectConfig,
	workDir string,
	env []string,
	model string,
) (isolatedImage, quota.IsolatedCredential, error) {
	if err := dispatchLaunchRefused(root, runID); err != nil {
		return isolatedImage{}, quota.IsolatedCredential{}, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		ticker := time.NewTicker(isolatedCancelPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if dispatchLaunchRefused(root, runID) != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		<-watchDone
	}()

	if strings.TrimSpace(alVersion) == "" {
		alVersion = "dev"
	}
	image, err := ensureIsolatedProviderImage(ctx, env, agent, alVersion)
	if err != nil {
		if refused := dispatchLaunchRefused(root, runID); refused != nil {
			return isolatedImage{}, quota.IsolatedCredential{}, refused
		}
		return isolatedImage{}, quota.IsolatedCredential{}, wrapExitError(ExitUnavailable, fmt.Sprintf("provision isolated %s image", agent), err)
	}
	if err := dispatchLaunchRefused(root, runID); err != nil {
		return isolatedImage{}, quota.IsolatedCredential{}, err
	}
	cred, err := quota.SelectIsolatedCredential(ctx, quota.IsolatedCredentialRequest{
		Agent:        agent,
		Project:      project,
		WorkDir:      workDir,
		Env:          env,
		Model:        model,
		MinRemaining: isolatedCredentialMinRemaining,
	})
	if err != nil {
		if refused := dispatchLaunchRefused(root, runID); refused != nil {
			return isolatedImage{}, quota.IsolatedCredential{}, refused
		}
		var credErr *quota.IsolatedCredentialError
		if errors.As(err, &credErr) && credErr.IsAuthRequired() {
			return isolatedImage{}, quota.IsolatedCredential{}, withFailureKind(exitError(ExitTargetFailure, err.Error()), FailureKindAuthRequired)
		}
		return isolatedImage{}, quota.IsolatedCredential{}, exitError(ExitUnavailable, err.Error())
	}
	return image, cred, nil
}

func buildIsolatedClaudeCommand(
	target targetMeta,
	project *config.ProjectConfig,
	workDir string,
	hostEnv []string,
	childEnv []string,
	prompt []byte,
	model, effort string,
	targetPinned bool,
	mode, sessionID string,
	overrides sessionOverrides,
	run *dispatchRun,
	image isolatedImage,
	cred quota.IsolatedCredential,
) (providerCommand, error) {
	if err := validateProviderCommandInputs(project, target, prompt, overrides, run); err != nil {
		return providerCommand{}, err
	}
	command, err := claudeSessionCommand(providerCommand{Provider: AgentClaude, RunMode: mode}, project, model, effort, targetPinned, false, mode, sessionID, run.Record.ProviderVersion)
	if err != nil {
		return providerCommand{}, err
	}
	allowedHost, err := isolatedAllowedHost(AgentClaude)
	if err != nil {
		return providerCommand{}, exitError(ExitConfig, err.Error())
	}

	var staged stagedSessionMCP
	if len(overrides.MCP) > 0 {
		staged, err = stageSessionMCPSpec(run.Dir, workDir, childEnv, overrides.MCP)
		if err != nil {
			return providerCommand{}, err
		}
	}
	configDir, err := stageIsolatedClaudeConfig(run.Dir, overrides.MCP)
	if err != nil {
		return providerCommand{}, err
	}
	skillsDir, err := stageIsolatedClaudeSkills(run.Dir, project.Skills, overrides.Skills)
	if err != nil {
		return providerCommand{}, err
	}
	var sessionDir, sessionSubdir string
	if run.Record.IsolatedHomeID != "" {
		sessionSubdir = isolatedClaudeSessionSubdir
		sessionDir, err = ensureIsolatedSessionDir(project.Root, run.Record.IsolatedHomeID)
		if err != nil {
			return providerCommand{}, err
		}
	}

	claudeArgs := command.Args
	claudeArgs = append(claudeArgs,
		"--tools", "",
		"--strict-mcp-config",
		"--mcp-config", isolatedContainerConfigDir+"/"+isolatedClaudeMCPFile,
		"--settings", isolatedContainerConfigDir+"/"+isolatedClaudeSettingsFile,
		"--no-chrome",
		"--permission-mode", claudePermissionModeDontAsk,
	)
	mcpNames := sessionMCPServerNames(overrides.MCP)
	for _, rule := range projection.MCPRules(mcpNames, projection.ClaudeMCPRule) {
		claudeArgs = append(claudeArgs, "--allowedTools", rule)
	}
	if skillsDir == "" {
		claudeArgs = append(claudeArgs, "--setting-sources", "", "--disable-slash-commands")
	} else {
		claudeArgs = append(claudeArgs, "--setting-sources", "project")
	}

	createArgs := buildIsolatedCreateArgs(run.Record.ID, run.Record.Attempt, image.ImageID, sessionDir, configDir, skillsDir)
	command.Path = "docker"
	command.Args = []string{"start", "-ai"}
	command.Env = hostEnv
	command.WorkDir = project.Root
	command.SessionMCPServers = mcpNames
	command.Isolated = &isolatedProviderLaunch{
		DaemonID:   image.DaemonID,
		CreateArgs: createArgs,
		Handshake: isolatedBridgeHandshake{
			CredentialRelPath: cred.RelativePath,
			CredentialBytes:   cred.Bytes(),
			SessionSubdir:     sessionSubdir,
			ProviderPath:      "/opt/al/bin/" + AgentClaude,
			ProviderArgs:      claudeArgs,
			ExtraEnv: []string{
				claudePrintBackgroundWaitCeilingEnv + "=" + claudePrintBackgroundWaitCeilingValue,
				claudeDisableNonEssentialEnv + "=1",
			},
			AllowedMCPServers: mcpNames,
		},
		Proxy:      newIsolatedConnectProxy(allowedHost),
		StagedMCP:  staged,
		HostMCPEnv: childEnv,
		RunDir:     run.Dir,
	}
	return command, nil
}

func stageIsolatedClaudeConfig(runDir string, servers []SessionMCPServer) (string, error) {
	rtDir, err := ensureSessionMCPRuntimeDir(runDir)
	if err != nil {
		return "", err
	}
	cfgDir := filepath.Join(rtDir, isolatedConfigSubdir)
	if err := removeOverlayDir(cfgDir); err != nil {
		return "", wrapExitError(ExitConfig, "reset isolated Claude config directory", err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		return "", wrapExitError(ExitConfig, "create isolated Claude config directory", err)
	}

	mcpDoc := claudeSessionMCPConfigDoc{
		MCPServers: make(map[string]claudeSessionMCPEntry, len(servers)),
	}
	for _, server := range normalizeSessionMCPServers(servers) {
		mcpDoc.MCPServers[server.Name] = claudeSessionMCPEntry{
			Type:    config.TransportStdio,
			Command: isolatedBridgeBinaryPath,
			Args:    []string{IsolatedBridgeCommand, "--mcp-socket", isolatedMCPSocketPath(isolatedContainerMCPDir, server.Name)},
		}
	}
	if err := writeJSONAtomic(filepath.Join(cfgDir, isolatedClaudeMCPFile), mcpDoc); err != nil {
		return "", wrapExitError(ExitConfig, "write isolated Claude MCP config", err)
	}
	settingsDoc := map[string]bool{"disableAllHooks": true, "autoMemoryEnabled": false}
	if err := writeJSONAtomic(filepath.Join(cfgDir, isolatedClaudeSettingsFile), settingsDoc); err != nil {
		return "", wrapExitError(ExitConfig, "write isolated Claude settings", err)
	}
	return prepareIsolatedMount(cfgDir, "Claude config")
}

func stageIsolatedClaudeSkills(runDir string, configured []config.Skill, allowed *[]string) (string, error) {
	if allowed == nil || len(*allowed) == 0 {
		return "", nil
	}
	selected := make([]config.Skill, 0, len(*allowed))
	for _, name := range *allowed {
		idx := slices.IndexFunc(configured, func(s config.Skill) bool { return s.Name == name })
		if idx < 0 {
			return "", exitError(ExitUsage, fmt.Sprintf("unknown allowed skill %q (not found in configured repository skills)", name))
		}
		selected = append(selected, configured[idx])
	}
	rtDir, err := ensureSessionMCPRuntimeDir(runDir)
	if err != nil {
		return "", err
	}
	stageRoot := filepath.Join(rtDir, isolatedSkillsSubdir)
	if err := removeOverlayDir(stageRoot); err != nil {
		return "", wrapExitError(ExitConfig, "reset isolated Claude skills directory", err)
	}
	if err := fsutil.EnsurePrivateDir(stageRoot); err != nil {
		return "", wrapExitError(ExitConfig, "create isolated Claude skills directory", err)
	}
	if err := sync.WriteClaudeSkills(sync.RealSystem{}, stageRoot, selected); err != nil {
		return "", syncRunExitError(err)
	}
	return prepareIsolatedMount(filepath.Join(stageRoot, ".claude", "skills"), "Claude skills")
}
