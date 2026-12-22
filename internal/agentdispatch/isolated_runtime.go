package agentdispatch

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/quota"
	"github.com/conn-castle/agent-layer/internal/skilltree"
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
	isolatedClaudeMCPFile          = "claude-mcp.json"
	isolatedClaudeSettingsFile     = "claude-settings.json"
	isolatedClaudeSessionSubdir    = ".claude/projects"
	isolatedCodexHome              = ".codex"
	isolatedAgyHome                = ".agy"
	isolatedGrokHome               = ".grok"
	isolatedGrokProfileFile        = "isolated-agent.md"
	isolatedMusePromptFile         = "prompt.txt"
	isolatedMuseSessionSubdir      = ".local/share/muse"
	isolatedMuseDataHome           = isolatedContainerHomeDir + "/.local/share"
	isolatedMuseStateHome          = isolatedContainerHomeDir + "/.local/state"
	isolatedLabelKey               = "al.isolated"
	isolatedLabelRunID             = "al.run_id"
	isolatedDefaultContainerUID    = 1000
	isolatedDefaultContainerGID    = 1000
	claudeDisableNonEssentialEnv   = "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"
)

const (
	isolatedAgyAgentProfile   = "---\nname: isolated\ndescription: Isolated dispatch agent with no built-in tools\ntools: []\n---\n" + isolatedAgentInstructions
	isolatedGrokAgentProfile  = "---\nname: isolated\ndescription: Isolated dispatch profile\ntools: %s\n---\n" + isolatedAgentInstructions
	isolatedAgentInstructions = "You are running in an isolated sandbox without built-in tools or host filesystem access. Use only the tools explicitly provided in this session.\n"
	isolatedGrokConfigTOML    = "disable_web_search = true\n" +
		"[cli]\nauto_update = false\n" +
		"[features]\nbackend_tools = false\ntelemetry = false\nask_user_question = false\n" +
		"[managed_mcps]\nenabled = false\ngateway_tools_enabled = false\n" +
		"[subagents]\nenabled = false\n" +
		"[memory]\nenabled = false\n" +
		"[telemetry]\ntrace_upload = false\notel_enabled = false\n" +
		"[compat.claude]\n" + isolatedGrokCompatOff +
		"[compat.codex]\n" + isolatedGrokCompatOff +
		"[compat.cursor]\n" + isolatedGrokCompatOff
	isolatedGrokCompatOff = "rules = false\nskills = false\nhooks = false\nagents = false\npermissions = false\nmcp = false\n"
)

// isolatedDockerProxyEnv are the variables the Docker client copies into new
// containers from the proxies in its config.json, credentials included. Every
// isolated container sets them empty at creation so those values never enter it.
var isolatedDockerProxyEnv = []string{
	"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "FTP_PROXY", "ftp_proxy",
	"ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy",
}

// isolatedMuseConfigArgs disable Muse features that phone home or reach other
// local sessions, for both `muse exec` and the offline `muse serve` helper.
var isolatedMuseConfigArgs = []string{"-c", "telemetry.enabled=false", "-c", "feature_config.enabled=false", "-c", "local_session_messaging.enabled=false"}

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
	// RunID, ImageID, and SessionDir let a helper container join the run.
	RunID      string
	ImageID    string
	SessionDir string
	// VerifyMCPHandshake makes host session MCP wrappers publish the startup
	// handshake that ACP readiness checks require.
	VerifyMCPHandshake bool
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

func validateIsolatedStart(skill string, allowed *[]string) error {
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

// isolatedContainerFlags returns the identity, hardening, and tmpfs flags of
// every container of a run. The shared run label lets cancellation and
// termination proof cover the provider container and any helper container.
func isolatedContainerFlags(name, runID string) []string {
	uid, gid := isolatedContainerUser()
	tmpfs := []struct {
		target string
		sizeMB int
	}{
		{isolatedContainerHomeDir, 64},
		{"/tmp", 64},
		{isolatedContainerWorkspaceDir, 64},
		{"/run/al-isolated", 16},
	}
	args := make([]string, 0, 23+2*len(tmpfs)+2*len(isolatedDockerProxyEnv))
	args = append(args,
		"-i",
		"--name", name,
		"--label", isolatedLabelKey+"=true",
		"--label", isolatedLabelRunID+"="+runID,
		"--network", "none",
		"--read-only",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges=true",
		"--log-driver", "none",
		"--pids-limit", "256",
		"--init",
		"--user", fmt.Sprintf("%d:%d", uid, gid),
		"--workdir", isolatedContainerWorkspaceDir,
	)
	for _, mount := range tmpfs {
		args = append(args, "--tmpfs", isolatedTmpfsSpec(mount.target, mount.sizeMB, uid, gid))
	}
	for _, name := range isolatedDockerProxyEnv {
		args = append(args, "--env", name+"=")
	}
	return args
}

func buildIsolatedCreateArgs(runID string, attempt int, imageID, sessionDir, configDir string) []string {
	name := "al-isolated-" + runID
	if attempt > 1 {
		name = fmt.Sprintf("al-isolated-%s-%d", runID, attempt)
	}
	args := append([]string{"create"}, isolatedContainerFlags(name, runID)...)
	if sessionDir != "" {
		args = append(args, "--mount", isolatedBindMount(sessionDir, isolatedContainerSessionDir, false))
	}
	args = append(args, "--mount", isolatedBindMount(configDir, isolatedContainerConfigDir, true))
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
	out, err := runDocker(ctx, env, nil, createArgs...)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	if len(fields) != 1 {
		return "", fmt.Errorf("docker create returned unexpected container ID %q", out)
	}
	return fields[0], nil
}

func listIsolatedContainers(ctx context.Context, env []string, filter string) ([]string, error) {
	out, err := runDocker(ctx, env, nil, "ps", "-a", "-q", "--no-trunc", "--filter", filter)
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

func isolatedRunFilter(runID string) string {
	return "label=" + isolatedLabelRunID + "=" + runID
}

// removeIsolatedContainers forcibly removes every container labelled for the
// run after confirming the active Docker daemon matches the one that created it.
func removeIsolatedContainers(ctx context.Context, env []string, record RunRecord) error {
	if strings.TrimSpace(record.ID) == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, isolatedDockerOpTimeout)
	defer cancel()
	if err := verifyIsolatedDaemon(ctx, env, record); err != nil {
		return err
	}
	return removeMatchingIsolatedContainers(ctx, env, isolatedRunFilter(record.ID))
}

// removeMatchingIsolatedContainers forcibly removes the containers matching
// filter. When docker rm fails (e.g. due to a concurrent remover), absence is
// verified strictly through structured docker ps output rather than English
// stderr text.
func removeMatchingIsolatedContainers(ctx context.Context, env []string, filter string) error {
	ids, err := listIsolatedContainers(ctx, env, filter)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	args := append([]string{"rm", "-f"}, ids...)
	if _, rmErr := runDocker(ctx, env, nil, args...); rmErr != nil {
		remaining, listErr := listIsolatedContainers(ctx, env, filter)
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
	ids, err := listIsolatedContainers(ctx, env, isolatedRunFilter(record.ID))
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

// isolatedStage accumulates one provider's container launch while its builder
// stages files under the run's private config directory.
type isolatedStage struct {
	project       *config.ProjectConfig
	run           *dispatchRun
	cfgDir        string
	prompt        []byte
	model, effort string
	targetPinned  bool
	mode          string
	sessionID     string
	skills        []config.Skill
	nonce         string

	command       providerCommand
	args, env     []string
	sessionSubdir string
	// hostMCP serves attached servers from the host instead of bridging them
	// into the container.
	hostMCP bool
}

func buildIsolatedProviderCommand(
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
	allowedHost, err := isolatedAllowedHost(target.Name)
	if err != nil {
		return providerCommand{}, exitError(ExitConfig, err.Error())
	}
	skills, err := selectIsolatedSkills(project.Skills, overrides.Skills, run.Record.PreviousRunID != "")
	if err != nil {
		return providerCommand{}, err
	}
	var staged stagedSessionMCP
	if len(overrides.MCP) > 0 {
		staged, err = stageSessionMCPSpec(run.Dir, workDir, childEnv, overrides.MCP)
		if err != nil {
			return providerCommand{}, err
		}
	}
	rtDir, err := ensureSessionMCPRuntimeDir(run.Dir)
	if err != nil {
		return providerCommand{}, err
	}
	stage := &isolatedStage{
		project: project, run: run, cfgDir: filepath.Join(rtDir, isolatedConfigSubdir), prompt: prompt,
		model: model, effort: effort, targetPinned: targetPinned, mode: mode, sessionID: sessionID,
		skills: skills, nonce: staged.Nonce,
		command: providerCommand{
			Provider: target.Name, RunMode: mode, SessionID: sessionID, UseACP: usesACP(target.Name),
			SessionMCPServers: sessionMCPServerNames(overrides.MCP),
		},
	}
	if err := removeOverlayDir(stage.cfgDir); err != nil {
		return providerCommand{}, wrapExitError(ExitConfig, "reset isolated config directory", err)
	}
	// The bridge refuses to start without a home seed, even an empty one.
	if err := os.MkdirAll(filepath.Join(stage.cfgDir, isolatedHomeSeedSubdir), 0o700); err != nil {
		return providerCommand{}, wrapExitError(ExitConfig, "create isolated config directory", err)
	}
	switch target.Name {
	case AgentClaude:
		err = stage.claude()
	case AgentCodex:
		err = stage.codex()
	case AgentAntigravity:
		err = stage.antigravity()
	case AgentGrok:
		err = stage.grok()
	case AgentMuse:
		err = stage.muse()
	default:
		err = exitError(ExitUsage, fmt.Sprintf("unsupported isolated dispatch provider %q", target.Name))
	}
	if err != nil {
		return providerCommand{}, err
	}
	configDir, err := prepareIsolatedMount(stage.cfgDir, "config")
	if err != nil {
		return providerCommand{}, err
	}
	var sessionDir string
	if stage.sessionSubdir != "" {
		sessionDir, err = ensureIsolatedSessionDir(project.Root, run.Record.IsolatedHomeID)
		if err != nil {
			return providerCommand{}, err
		}
	}

	command := stage.command
	containerMCP := command.SessionMCPServers
	if stage.hostMCP {
		containerMCP = nil
	}
	command.Path = "docker"
	command.Args = []string{"start", "-ai"}
	command.Env = hostEnv
	command.WorkDir = project.Root
	command.Isolated = &isolatedProviderLaunch{
		DaemonID:   image.DaemonID,
		ImageID:    image.ImageID,
		RunID:      run.Record.ID,
		SessionDir: sessionDir,
		CreateArgs: buildIsolatedCreateArgs(run.Record.ID, run.Record.Attempt, image.ImageID, sessionDir, configDir),
		Handshake: isolatedBridgeHandshake{
			CredentialRelPath: cred.RelativePath,
			CredentialBytes:   cred.Bytes(),
			SessionSubdir:     stage.sessionSubdir,
			ProviderPath:      "/opt/al/bin/" + target.Name,
			ProviderArgs:      stage.args,
			ExtraEnv:          stage.env,
			AllowedMCPServers: containerMCP,
		},
		Proxy:              newIsolatedConnectProxy(allowedHost),
		StagedMCP:          staged,
		HostMCPEnv:         childEnv,
		RunDir:             run.Dir,
		VerifyMCPHandshake: command.UseACP,
	}
	return command, nil
}

// selectIsolatedSkills returns the explicitly allowlisted repository skills;
// an isolated session exposes no others. As on the host, a continuation keeps
// its persisted scope and omits a skill removed from the repository since.
func selectIsolatedSkills(configured []config.Skill, allowed *[]string, continuation bool) ([]config.Skill, error) {
	if allowed == nil {
		return nil, nil
	}
	selected := make([]config.Skill, 0, len(*allowed))
	for _, name := range *allowed {
		idx := slices.IndexFunc(configured, func(s config.Skill) bool { return s.Name == name })
		switch {
		case idx >= 0:
			selected = append(selected, configured[idx])
		case !continuation:
			return nil, exitError(ExitUsage, fmt.Sprintf("unknown allowed skill %q (not found in configured repository skills)", name))
		}
	}
	return selected, nil
}

// write stages one private file under the config directory.
func (s *isolatedStage) write(rel string, data []byte) error {
	path := filepath.Join(s.cfgDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return wrapExitError(ExitConfig, "create isolated "+s.command.Provider+" config directory", err)
	}
	if err := fsutil.WriteFileAtomic(path, data, 0o600); err != nil {
		return wrapExitError(ExitConfig, "write isolated "+s.command.Provider+" "+filepath.Base(path), err)
	}
	return nil
}

// writeHome stages one file that the bridge copies into the container home.
func (s *isolatedStage) writeHome(rel string, data []byte) error {
	return s.write(isolatedHomeSeedSubdir+"/"+rel, data)
}

// writeSkills stages the allowlisted skills as regular files under rel.
func (s *isolatedStage) writeSkills(rel string) error {
	for _, skill := range s.skills {
		dir := filepath.Join(s.cfgDir, filepath.FromSlash(rel), skill.Name)
		err := os.MkdirAll(dir, 0o700)
		if err == nil {
			err = skilltree.Materialize(skill.Tree, dir)
		}
		if err != nil {
			return wrapExitError(ExitConfig, "stage isolated session skill "+skill.Name, err)
		}
	}
	return nil
}

// isolatedMCPBridgeArgs is the in-container stdio command that relays one
// session MCP server's socket to its host wrapper.
func isolatedMCPBridgeArgs(server string) []string {
	return []string{IsolatedBridgeCommand, "--mcp-socket", isolatedMCPSocketPath(isolatedContainerMCPDir, server)}
}

// useACP configures the strict isolated ACP session: only the attached session
// MCP servers exist, each verified through its host wrapper's handshake.
func (s *isolatedStage) useACP(authenticate bool) {
	specs := make([]acpMCPServerSpec, 0, len(s.command.SessionMCPServers))
	for _, name := range s.command.SessionMCPServers {
		specs = append(specs, acpMCPServerSpec{Name: name, Command: isolatedBridgeBinaryPath, Args: isolatedMCPBridgeArgs(name), Env: []acpEnvVar{}})
	}
	s.command.ACP = &acpLaunchConfig{
		WorkDir: isolatedContainerWorkspaceDir, Isolated: true, SessionMCPServers: s.command.SessionMCPServers,
		MCPServers: specs, HandshakeNonce: s.nonce, Authenticate: authenticate,
	}
}

func (s *isolatedStage) claude() error {
	command, err := claudeSessionCommand(s.command, s.project, s.model, s.effort, s.targetPinned, false, s.mode, s.sessionID, s.run.Record.ProviderVersion)
	if err != nil {
		return err
	}
	mcpDoc := claudeSessionMCPConfigDoc{MCPServers: make(map[string]claudeSessionMCPEntry, len(command.SessionMCPServers))}
	for _, name := range command.SessionMCPServers {
		mcpDoc.MCPServers[name] = claudeSessionMCPEntry{Type: config.TransportStdio, Command: isolatedBridgeBinaryPath, Args: isolatedMCPBridgeArgs(name)}
	}
	if err := writeJSONAtomic(filepath.Join(s.cfgDir, isolatedClaudeMCPFile), mcpDoc); err != nil {
		return wrapExitError(ExitConfig, "write isolated Claude MCP config", err)
	}
	settingsDoc := map[string]bool{"disableAllHooks": true, "autoMemoryEnabled": false}
	if err := writeJSONAtomic(filepath.Join(s.cfgDir, isolatedClaudeSettingsFile), settingsDoc); err != nil {
		return wrapExitError(ExitConfig, "write isolated Claude settings", err)
	}
	args := append(slices.Clone(command.Args),
		"--tools", "",
		"--strict-mcp-config",
		"--mcp-config", isolatedContainerConfigDir+"/"+isolatedClaudeMCPFile,
		"--settings", isolatedContainerConfigDir+"/"+isolatedClaudeSettingsFile,
		"--no-chrome",
		"--permission-mode", claudePermissionModeDontAsk,
	)
	for _, rule := range projection.MCPRules(command.SessionMCPServers, projection.ClaudeMCPRule) {
		args = append(args, "--allowedTools", rule)
	}
	if len(s.skills) == 0 {
		args = append(args, "--setting-sources", "", "--disable-slash-commands")
	} else {
		// Skills load from the seeded home, so /workspace stays empty.
		if err := sync.WriteClaudeSkills(sync.RealSystem{}, filepath.Join(s.cfgDir, isolatedHomeSeedSubdir), s.skills); err != nil {
			return syncRunExitError(err)
		}
		args = append(args, "--setting-sources", "user")
	}
	s.command, s.args, s.sessionSubdir = command, args, isolatedClaudeSessionSubdir
	s.env = []string{
		claudePrintBackgroundWaitCeilingEnv + "=" + claudePrintBackgroundWaitCeilingValue,
		claudeDisableNonEssentialEnv + "=1",
	}
	return nil
}

// codex runs `codex app-server --stdio` for one ephemeral thread. Attached
// session MCP servers stay on the host as dynamic tools, skills are inlined
// into the developer instructions, and no session state is mounted.
func (s *isolatedStage) codex() error {
	if s.mode == dispatchModeResume {
		return exitError(ExitUnavailable, "isolated Codex conversations are single-turn and cannot be resumed")
	}
	if err := s.writeHome(isolatedCodexHome+"/config.toml", []byte(codexIsolatedConfigTOML)); err != nil {
		return err
	}
	s.command.Model = resolveSetting(s.model, s.project.Config.Agents.Codex.Model, !s.targetPinned)
	s.command.Effort = resolveSetting(s.effort, s.project.Config.Agents.Codex.ReasoningEffort, !s.targetPinned)
	s.command.CodexIsolated = &codexIsolatedConfig{DeveloperInstructions: formatCodexIsolatedSkillsInstructions(s.skills)}
	s.args = []string{"app-server", stdioFlag}
	s.env = []string{"CODEX_HOME=" + isolatedContainerHomeDir + "/" + isolatedCodexHome}
	s.hostMCP = true
	return nil
}

// antigravity omits --sandbox: Docker is the sandbox, and the nested
// user-namespace sandbox cannot start with every capability dropped.
func (s *isolatedStage) antigravity() error {
	var err error
	s.command.Model, s.command.Effort, err = resolveAntigravityModelEffort(s.project, s.model, s.effort, true)
	if err != nil {
		return err
	}
	for rel, data := range map[string]string{
		"config/agents/isolated.md":     isolatedAgyAgentProfile,
		"config/.migrated":              "",
		"config/" + agyMCPConfigFile:    `{"mcpServers":{}}` + "\n",
		"antigravity-cli/settings.json": `{"permissions":{"allow":[]}}` + "\n",
	} {
		if err := s.writeHome(isolatedAgyHome+"/"+rel, []byte(data)); err != nil {
			return err
		}
	}
	if err := s.writeSkills(isolatedHomeSeedSubdir + "/" + isolatedAgyHome + "/config/skills"); err != nil {
		return err
	}
	s.args = []string{
		"acp", stdioFlag, "--gemini_dir=" + isolatedContainerHomeDir + "/" + isolatedAgyHome,
		"--agent", "isolated", "--include-default-customizations=false", "--disable-telemetry",
	}
	s.env = []string{"AGY_CLI_DISABLE_AUTO_UPDATE=1"}
	s.sessionSubdir = isolatedAgyHome + "/antigravity-cli/conversations"
	s.useACP(false)
	return nil
}

func (s *isolatedStage) grok() error {
	s.command.Model = resolveSetting(s.model, s.project.Config.Agents.Grok.Model, !s.targetPinned)
	s.command.Effort = resolveSetting(s.effort, s.project.Config.Agents.Grok.ReasoningEffort, !s.targetPinned)
	// MCP tools need Grok's search_tool and use_tool; nothing else is enabled.
	tools, profileTools := "", "[]"
	if len(s.command.SessionMCPServers) > 0 {
		tools, profileTools = "search_tool,use_tool", "[search_tool, use_tool]"
	}
	if err := s.writeHome(isolatedGrokHome+"/"+grokConfigFileName, []byte(isolatedGrokConfigTOML)); err != nil {
		return err
	}
	if err := s.write(isolatedGrokProfileFile, fmt.Appendf(nil, isolatedGrokAgentProfile, profileTools)); err != nil {
		return err
	}
	if err := s.writeSkills(isolatedHomeSeedSubdir + "/" + isolatedGrokHome + "/skills"); err != nil {
		return err
	}
	args := []string{
		"--no-auto-update", "--no-memory", "--disable-web-search", "--no-subagents",
		"--permission-mode", "default", "--tools", tools,
		"agent", "--no-leader", "--agent-profile", isolatedContainerConfigDir + "/" + isolatedGrokProfileFile,
	}
	args = appendFlag(args, "--model", s.command.Model)
	args = appendFlag(args, "--reasoning-effort", s.command.Effort)
	args = append(args, "stdio")
	s.args = args
	s.env = []string{
		"GROK_HOME=" + isolatedContainerHomeDir + "/" + isolatedGrokHome, grokSandboxEnv + "=off",
		"GROK_MEMORY=0", "GROK_SUBAGENTS=0",
		"GROK_TELEMETRY_ENABLED=0", "GROK_TELEMETRY_TRACE_UPLOAD=0", "GROK_EXTERNAL_OTEL=0",
		"GROK_DISABLE_AUTOUPDATER=1", "GROK_MANAGED_MCPS_ENABLED=0", "GROK_MANAGED_MCP_GATEWAY_TOOLS_ENABLED=0",
		"GROK_BACKEND_SEARCH=0", "GROK_ASK_USER_QUESTION=0", "GROK_CLAUDE_AGENTS_ENABLED=false",
	}
	s.sessionSubdir = isolatedGrokHome + "/sessions"
	s.useACP(true)
	return nil
}

func (s *isolatedStage) muse() error {
	if err := requireFreshSessionID("Muse", s.mode, s.sessionID); err != nil {
		return err
	}
	if err := s.write(isolatedMusePromptFile, s.prompt); err != nil {
		return err
	}
	s.command.Model = resolveSetting(s.model, s.project.Config.Agents.Muse.Model, !s.targetPinned)
	s.command.Effort = resolveSetting(s.effort, s.project.Config.Agents.Muse.ReasoningEffort, !s.targetPinned)
	s.command.ObserveMuseApprovals = true
	args := []string{
		execSubcommand, jsonFlag, promptFileFlag, isolatedContainerConfigDir + "/" + isolatedMusePromptFile,
		"--workspace", isolatedContainerWorkspaceDir, "--preset", "empty", "--session-id", s.sessionID,
		"--disable-web-tools", "--disable-reminders", "--disable-request-user-input",
		"--disable-write", "--disable-shell", "--no-foreign-personal-context",
		"--approval-mode", "untrusted", "--approval-judge", "off",
	}
	args = append(args, isolatedMuseConfigArgs...)
	args = appendFlag(args, "--model", s.command.Model)
	args = appendFlag(args, "--reasoning-effort", s.command.Effort)
	servers := s.command.SessionMCPServers
	for _, name := range servers {
		entry, err := json.Marshal(map[string]any{"command": isolatedBridgeBinaryPath, "args": isolatedMCPBridgeArgs(name), "mode": "required"})
		if err != nil {
			return wrapExitError(ExitConfig, "encode isolated Muse session MCP config", err)
		}
		args = append(args, "-c", "mcpServers."+name+"="+string(entry))
	}
	if len(servers) > 0 {
		// The bridge answers Muse's permission hook, approving only these
		// servers' tools. Muse connects run-setting MCP servers only in a
		// trusted workspace; the workspace is empty, so trust loads nothing.
		hook := strings.Join([]string{isolatedBridgeBinaryPath, IsolatedBridgeCommand, isolatedBridgeMuseMCPAllowFlag, strings.Join(servers, ",")}, " ")
		args = append(args, "-c", fmt.Sprintf(`hooks={"PermissionRequest":[{"matcher":"mcp__.*","hooks":[{"type":"command","command":%q}]}]}`, hook), "--trust-workspace")
	}
	// The hook is a run setting and skills are user-scope, so nothing is
	// placed in the workspace.
	if err := s.writeSkills(isolatedHomeSeedSubdir + "/.config/" + AgentMuse + "/skills"); err != nil {
		return err
	}
	s.args = args
	s.env = []string{
		"XDG_CONFIG_HOME=" + isolatedContainerHomeDir + "/.config",
		"XDG_DATA_HOME=" + isolatedMuseDataHome,
		"XDG_STATE_HOME=" + isolatedMuseStateHome,
		"TBH_DISABLE_FEATURE_CONFIG=1",
	}
	s.sessionSubdir = isolatedMuseSessionSubdir
	return nil
}

// isolatedMuseServeCommand creates an offline helper container for `muse serve`
// and returns the unstarted command that attaches to it. The container shares
// only the conversation's session directory with the provider container: no
// network, proxy, credential, or MCP server. It carries the run label, so
// cancellation and termination proof cover it. The returned release removes
// the container after the command exits or is killed.
func isolatedMuseServeCommand(ctx context.Context, command providerCommand, root string) (*exec.Cmd, func() error, error) {
	launch := command.Isolated
	if err := checkLocalDockerHostEnv(command.Env); err != nil {
		return nil, nil, err
	}
	suffix, err := newUUID()
	if err != nil {
		return nil, nil, err
	}
	name := "al-isolated-" + launch.RunID + "-muse-serve-" + suffix[:8]
	args := append([]string{"create"}, isolatedContainerFlags(name, launch.RunID)...)
	args = append(args, "--mount", isolatedBindMount(launch.SessionDir, isolatedContainerSessionDir, false))
	for _, entry := range []string{
		"HOME=" + isolatedContainerHomeDir,
		// The provider's auth.json never reaches this container.
		"XDG_CONFIG_HOME=/tmp/muse-serve-config",
		"XDG_DATA_HOME=" + isolatedMuseDataHome,
		"XDG_STATE_HOME=" + isolatedMuseStateHome,
		"TBH_DISABLE_FEATURE_CONFIG=1",
	} {
		args = append(args, "--env", entry)
	}
	// The bridge links the session directory in the provider container; this
	// container has no bridge, so a shell creates the same link.
	args = append(args, launch.ImageID, "/bin/sh", "-c",
		`mkdir -p "$(dirname "$1")" && ln -s "$2" "$1" && shift 2 && exec "$@"`, "sh",
		isolatedContainerHomeDir+"/"+isolatedMuseSessionSubdir, isolatedContainerSessionDir,
		"/opt/al/bin/"+AgentMuse, "serve", "--preset", "empty",
		"--disable-write", "--disable-shell", "--disable-request-user-input")
	args = append(args, isolatedMuseConfigArgs...)
	release := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), isolatedDockerOpTimeout)
		defer cancel()
		return removeMatchingIsolatedContainers(ctx, command.Env, "name=^/"+name+"$")
	}
	// Create under the run lock with the launch fence checked inside it, as
	// the provider launch does: cancellation either fences first and prevents
	// this container, or finds it by its run label.
	var containerID string
	err = withRunLock(launch.RunDir, func() error {
		current, err := loadRunRecord(root, launch.RunID)
		if err != nil {
			return err
		}
		if err := startFencedProviderError(current, nil); err != nil {
			return err
		}
		if terminalDispatchState(current.State) {
			return exitError(ExitUnavailable, fmt.Sprintf("dispatch run %s is already %s", current.ID, current.State))
		}
		createCtx, cancel := context.WithTimeout(context.Background(), isolatedDockerOpTimeout)
		defer cancel()
		containerID, err = createIsolatedContainer(createCtx, command.Env, args)
		return err
	})
	if err != nil {
		// Even a failed create can leave a labelled container.
		return nil, nil, errors.Join(fmt.Errorf("create isolated muse serve container: %w", err), release())
	}
	cmd := exec.CommandContext(ctx, "docker", "start", "-ai", containerID) // #nosec G204 -- fixed Docker command with a Docker-issued container ID.
	cmd.Env = command.Env
	return cmd, release, nil
}

// recordIsolatedHelperIntent persists container tracking before isolated
// Muse's serve helper containers start ahead of the fenced provider launch, so
// cancellation and termination proof sweep the run's containers from then on.
func recordIsolatedHelperIntent(root string, run *dispatchRun, command providerCommand) error {
	if command.Provider != AgentMuse || command.Isolated == nil {
		return nil
	}
	if err := dispatchLaunchRefused(root, run.Record.ID); err != nil {
		return err
	}
	run.Record.IsolatedCreateIntent = true
	run.Record.IsolatedDaemonID = command.Isolated.DaemonID
	return writeRunRecord(run.Dir, &run.Record)
}
