package agentdispatch

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/conn-castle/agent-layer/internal/agentdispatch/connectproxy"
	"github.com/conn-castle/agent-layer/internal/agentdispatch/isolatedbridge"
	"github.com/conn-castle/agent-layer/internal/clients/antigravity"
	"github.com/conn-castle/agent-layer/internal/clients/claude"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/clients/muse"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/projection"
	"github.com/conn-castle/agent-layer/internal/providerauth"
	"github.com/conn-castle/agent-layer/internal/skilltree"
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
	isolatedCheckpointDir          = "isolated-checkpoint"
	isolatedConfigSubdir           = "isolated-config"
	isolatedClaudeMCPFile          = "claude-mcp.json"
	isolatedClaudeSettingsFile     = "claude-settings.json"
	isolatedClaudeSessionSubdir    = ".claude/projects"
	isolatedCodexHome              = ".codex"
	isolatedAgyHome                = ".agy"
	isolatedGrokHome               = ".grok"
	isolatedGrokProfileFile        = "isolated-agent.md"
	isolatedMusePromptFile         = "prompt.txt"
	isolatedMuseDataHome           = "/run/al-isolated/muse-data"
	isolatedMuseDataDir            = isolatedMuseDataHome + "/muse"
	isolatedMuseSessionMountDir    = isolatedMuseDataDir + "/sessions"
	isolatedMuseStateHome          = isolatedbridge.HomeDir + "/.local/state"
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

// Each run allows exactly one HTTPS destination, selected by billing method.
var isolatedProviderHosts = map[string]struct{ subscription, apiKey string }{
	AgentClaude:      {"api.anthropic.com", "api.anthropic.com"},
	AgentCodex:       {"chatgpt.com", "api.openai.com"},
	AgentAntigravity: {"daily-cloudcode-pa.googleapis.com", "generativelanguage.googleapis.com"},
	AgentGrok:        {"cli-chat-proxy.grok.com", "api.x.ai"},
	AgentMuse:        {"api.meta.ai", "api.meta.ai"},
}

func isolatedAllowedHost(agent string, apiKey bool) (string, error) {
	host, ok := isolatedProviderHosts[agent]
	if !ok {
		return "", fmt.Errorf("isolated dispatch has no allowed destination host for provider %q", agent)
	}
	if apiKey {
		return host.apiKey, nil
	}
	return host.subscription, nil
}

// isolatedProviderLaunch carries the container creation arguments, bridge
// handshake, proxy destination, and host session MCP metadata for one isolated
// invocation executed by runner.go.
type isolatedProviderLaunch struct {
	DaemonID   string
	CreateArgs []string
	Handshake  isolatedbridge.Handshake
	StagedMCP  stagedSessionMCP
	HostMCPEnv []string
	RunDir     string
	Proxy      *connectproxy.Proxy
	// RunID, ImageID, SessionDir, and SessionMountTarget let a helper container join the run.
	RunID              string
	ImageID            string
	SessionDir         string
	SessionMountTarget string
	// VerifyMCPHandshake makes host session MCP wrappers publish the startup
	// handshake that ACP readiness checks require.
	VerifyMCPHandshake bool
	CodexInstructions  string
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

func validateSandboxAssertion(raw string, session Session, action string) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	requested, err := normalizeSandbox(raw)
	if err != nil {
		return err
	}
	if requested != session.Sandbox {
		return exitError(ExitUsage, fmt.Sprintf("dispatch conversation %q uses sandbox %q and cannot be %s with %q",
			session.Name, cmp.Or(session.Sandbox, SandboxHost), action, cmp.Or(requested, SandboxHost)))
	}
	return nil
}

// isolatedCapabilities reports isolated lifecycle support from the pinned
// provider release rather than the host CLI.
func isolatedCapabilities(agent string) IsolatedCapabilities {
	version, err := isolatedPinnedProviderVersion(agent)
	if err == nil {
		_, err = providerVersionCompatibility(agent, version)
	}
	if err != nil {
		unavailable := CapabilityOption{Reason: err.Error()}
		return IsolatedCapabilities{Continue: unavailable, Fork: unavailable}
	}
	if agent == AgentCodex {
		return IsolatedCapabilities{
			Continue: CapabilityOption{Reason: "isolated Codex conversations are single-turn; upstream Codex requires an ephemeral isolatedDynamicTools thread to disable built-in tools and does not persist it for continuation"},
			Fork:     CapabilityOption{Reason: "isolated Codex conversations cannot fork; upstream Codex requires an ephemeral isolatedDynamicTools thread to disable built-in tools and does not persist rollouts for forking"},
		}
	}
	return IsolatedCapabilities{Continue: CapabilityOption{Supported: true}, Fork: forkCapability(agent, version)}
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
	// Both architectures pin the same release, which may include a build suffix.
	pinned := isolatedManifest[isolatedArtifactKey{agent, isolatedArchAMD64}].Version
	if pinned == "" {
		return "", exitError(ExitUnavailable, fmt.Sprintf("isolated dispatch has no pinned version for %s", agent))
	}
	version, err := parseProviderVersion(agent, pinned)
	if err != nil {
		return "", wrapExitError(ExitUnavailable, "invalid isolated dispatch pin", err)
	}
	return version, nil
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

// Both the provider and the offline Muse helper use the same isolation
// flags and run label so cancellation and termination proof cover both.
func (launch *isolatedProviderLaunch) containerArgs(name string) []string {
	uid, gid := isolatedContainerUser()
	tmpfs := []struct {
		target string
		sizeMB int
	}{
		// Muse unpacks about 90 MiB of bundled skills and plugins into its data dir.
		{isolatedbridge.HomeDir, 256},
		{"/tmp", 64},
		{isolatedbridge.WorkspaceDir, 64},
		{"/run/al-isolated", 16},
	}
	switch launch.SessionMountTarget {
	case isolatedMuseSessionMountDir:
		// Muse requires sessions/ to be a real directory (not a symlink) to resume
		// forked sessions, while keeping unpacked bundled skills in ephemeral tmpfs.
		tmpfs = append(tmpfs, struct {
			target string
			sizeMB int
		}{isolatedMuseDataDir, 256})
	case isolatedMuseDataDir:
		// The Muse fork helper's data dir is a host bind mount; the unpacked
		// bundled skills and plugins stay in ephemeral tmpfs.
		for _, sub := range []string{"/skills", "/plugins"} {
			tmpfs = append(tmpfs, struct {
				target string
				sizeMB int
			}{isolatedMuseDataDir + sub, 256})
		}
	}
	args := make([]string, 0, 26+2*len(tmpfs)+2*len(isolatedDockerProxyEnv))
	args = append(args,
		"create", "-i",
		"--name", name,
		"--label", isolatedLabelKey+"=true",
		"--label", isolatedLabelRunID+"="+launch.RunID,
		"--network", "none",
		"--read-only",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges=true",
		"--log-driver", "none",
		"--pids-limit", "256",
		"--init",
		"--user", fmt.Sprintf("%d:%d", uid, gid),
		"--workdir", isolatedbridge.WorkspaceDir,
	)
	for _, mount := range tmpfs {
		args = append(args, "--tmpfs", isolatedTmpfsSpec(mount.target, mount.sizeMB, uid, gid))
	}
	for _, name := range isolatedDockerProxyEnv {
		args = append(args, "--env", name+"=")
	}
	if launch.SessionDir != "" {
		target := cmp.Or(launch.SessionMountTarget, isolatedbridge.SessionDir)
		args = append(args, "--mount", isolatedBindMount(launch.SessionDir, target, false))
	}
	return args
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

// openRegularNoFollow opens a regular file below dir. O_NOFOLLOW at every
// component rejects symlinks a container planted in its session mount, and
// O_NONBLOCK rejects a FIFO without waiting for a writer.
func openRegularNoFollow(dir string, parts ...string) (*os.File, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0) // #nosec G304 -- dir is a validated Agent Layer directory.
	for i, part := range parts {
		if err != nil {
			return nil, err
		}
		kind := unix.O_DIRECTORY
		if i == len(parts)-1 {
			kind = unix.O_NONBLOCK
		}
		parent := fd
		fd, err = unix.Openat(parent, part, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|kind, 0)
		_ = unix.Close(parent)
	}
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), filepath.Join(parts...)) //nolint:gosec // fd is a descriptor returned by unix.Openat.
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%q is not a regular file", file.Name())
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if c.ctx != nil {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
	}
	return c.r.Read(p)
}

// copyIsolatedTree copies the directories and regular files of srcDir into the
// existing dstDir without leaving either, failing on anything else or context
// cancellation.
func copyIsolatedTree(ctx context.Context, srcDir, dstDir string) error {
	return copyIsolatedSubtree(ctx, srcDir, dstDir)
}

func copyIsolatedSubtree(ctx context.Context, srcDir, dstDir string, subdirs ...string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	src, err := os.OpenRoot(srcDir)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	for _, part := range subdirs {
		info, lstatErr := src.Lstat(part)
		if lstatErr != nil {
			return lstatErr
		}
		if !info.IsDir() {
			return fmt.Errorf("isolated session contains symlink or special file %q", part)
		}
		next, openErr := src.OpenRoot(part)
		if openErr != nil {
			return openErr
		}
		_ = src.Close()
		src = next
	}
	dst, err := os.OpenRoot(dstDir)
	if err != nil {
		return err
	}
	defer func() { _ = dst.Close() }()
	return fs.WalkDir(src.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || rel == "." {
			return walkErr
		}
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if d.IsDir() {
			return dst.Mkdir(rel, 0o700)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("isolated session contains symlink or special file %q", rel)
		}
		parts := append(slices.Clone(subdirs), strings.Split(rel, "/")...)
		in, err := openRegularNoFollow(srcDir, parts...)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		out, err := dst.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, ctxReader{ctx: ctx, r: in})
		return errors.Join(copyErr, out.Close())
	})
}

// saveIsolatedCheckpoint snapshots a completed turn's session history beside
// its invocation, where no container can change it.
func saveIsolatedCheckpoint(runDir, sessionDir string) error {
	stage, err := os.MkdirTemp(runDir, ".isolated-checkpoint-*")
	if err != nil {
		return err
	}
	if err := copyIsolatedTree(context.Background(), sessionDir, stage); err != nil {
		return errors.Join(err, os.RemoveAll(stage))
	}
	if err := os.Rename(stage, filepath.Join(runDir, isolatedCheckpointDir)); err != nil {
		return errors.Join(err, os.RemoveAll(stage))
	}
	return nil
}

// seedIsolatedSessionDir gives a fork its own copy of the source checkpoint.
// Retention removes the fork checkpoint file before the rest of an invocation,
// so a file that outlives the copy proves the copy is complete.
func seedIsolatedSessionDir(ctx context.Context, root, homeID, sourceRunDir string) error {
	if ctx != nil && ctx.Err() != nil {
		return dispatchRequestEnded(ctx.Err())
	}
	target, err := isolatedSessionDirPath(root, homeID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		return wrapExitError(ExitConfig, "create isolated fork session directory", err)
	}
	copyErr := copyIsolatedTree(ctx, filepath.Join(sourceRunDir, isolatedCheckpointDir), target)
	if ctx != nil && ctx.Err() != nil {
		return dispatchRequestEnded(ctx.Err())
	}
	if _, err := os.Stat(filepath.Join(sourceRunDir, forkCheckpointFile)); err != nil {
		return exitError(ExitUnavailable, fmt.Sprintf("invocation %s expired during the fork", filepath.Base(sourceRunDir)))
	}
	if copyErr != nil {
		return wrapExitError(ExitConfig, "copy isolated fork checkpoint", copyErr)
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

func withIsolatedCancelWatch(root, runID string, fn func(context.Context) error) error {
	if err := dispatchLaunchRefused(root, runID); err != nil {
		return err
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
	return fn(ctx)
}

func provisionIsolatedImage(root, runID, agent, alVersion string, env []string) (isolatedImage, error) {
	if strings.TrimSpace(alVersion) == "" {
		alVersion = "dev"
	}
	var image isolatedImage
	err := withIsolatedCancelWatch(root, runID, func(ctx context.Context) error {
		var err error
		image, err = ensureIsolatedProviderImage(ctx, env, agent, alVersion)
		if err != nil {
			if refused := dispatchLaunchRefused(root, runID); refused != nil {
				return refused
			}
			return wrapExitError(ExitUnavailable, fmt.Sprintf("provision isolated %s image", agent), err)
		}
		return nil
	})
	return image, err
}

func selectIsolatedRunCredential(
	root, runID, agent string,
	project *config.ProjectConfig,
	workDir string,
	env []string,
	model string,
) (providerauth.IsolatedCredential, error) {
	var cred providerauth.IsolatedCredential
	if project != nil && config.UsesAPIKeyAuth(project.Config, agent) {
		return cred, nil // The bridge receives the key directly, without reading a stored login.
	}
	err := withIsolatedCancelWatch(root, runID, func(ctx context.Context) error {
		var err error
		cred, err = providerauth.SelectIsolatedCredential(ctx, providerauth.IsolatedCredentialRequest{
			Agent:        agent,
			Project:      project,
			WorkDir:      workDir,
			Env:          env,
			Model:        model,
			MinRemaining: isolatedCredentialMinRemaining,
		})
		if err != nil {
			if refused := dispatchLaunchRefused(root, runID); refused != nil {
				return refused
			}
			var credErr *providerauth.IsolatedCredentialError
			if errors.As(err, &credErr) && credErr.IsAuthRequired() {
				return withFailureKind(exitError(ExitTargetFailure, err.Error()), FailureKindAuthRequired)
			}
			return exitError(ExitUnavailable, err.Error())
		}
		return nil
	})
	return cred, err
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
) (isolatedImage, providerauth.IsolatedCredential, error) {
	image, err := provisionIsolatedImage(root, runID, agent, alVersion, env)
	if err != nil {
		return isolatedImage{}, providerauth.IsolatedCredential{}, err
	}
	cred, err := selectIsolatedRunCredential(root, runID, agent, project, workDir, env, model)
	if err != nil {
		return isolatedImage{}, providerauth.IsolatedCredential{}, err
	}
	return image, cred, nil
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
	cred providerauth.IsolatedCredential,
) (providerCommand, error) {
	if err := validateProviderCommandInputs(project, target, prompt, overrides, run); err != nil {
		return providerCommand{}, err
	}
	apiKey, err := project.APIKey(target.Name, hostEnv)
	if err != nil {
		return providerCommand{}, exitError(ExitConfig, err.Error())
	}
	useAPIKey := apiKey != ""
	allowedHost, err := isolatedAllowedHost(target.Name, useAPIKey)
	if err != nil {
		return providerCommand{}, exitError(ExitConfig, err.Error())
	}
	skills, err := selectIsolatedSkills(project.Skills, overrides.Skills, run.Record.PreviousRunID != "" || run.Record.Fork != nil)
	if err != nil {
		return providerCommand{}, err
	}
	staged, err := stageSessionMCPSpec(run.Dir, workDir, childEnv, overrides.MCP)
	if err != nil {
		return providerCommand{}, err
	}
	rtDir, err := ensureSessionMCPRuntimeDir(run.Dir)
	if err != nil {
		return providerCommand{}, err
	}
	cfgDir := filepath.Join(rtDir, isolatedConfigSubdir)
	if err := removeOverlayDir(cfgDir); err != nil {
		return providerCommand{}, wrapExitError(ExitConfig, "reset isolated config directory", err)
	}
	home := filepath.Join(cfgDir, isolatedbridge.HomeSeedSubdir)
	if err := os.MkdirAll(home, 0o700); err != nil {
		return providerCommand{}, wrapExitError(ExitConfig, "create isolated config directory", err)
	}

	command := providerCommand{
		Provider: target.Name, RunMode: mode, SessionID: sessionID, UseACP: usesACP(target.Name),
		SessionMCPServers: sessionMCPServerNames(overrides.MCP),
	}
	if mode == dispatchModeFork {
		command.Fork = run.Record.Fork
	}
	launch := &isolatedProviderLaunch{
		DaemonID: image.DaemonID, ImageID: image.ImageID, RunID: run.Record.ID, RunDir: run.Dir,
		Proxy: connectproxy.New(allowedHost), StagedMCP: staged, HostMCPEnv: sessionMCPBaseEnvironment(childEnv),
		VerifyMCPHandshake: command.UseACP,
	}
	h := &launch.Handshake
	h.ProviderPath = "/opt/al/bin/" + target.Name
	if !useAPIKey {
		h.CredentialRelPath, h.CredentialBytes = cred.RelativePath, cred.Bytes()
	}
	h.AllowedMCPServers = command.SessionMCPServers

	agents := project.Config.Agents
	var skillsDir, keyEnv string
	switch target.Name {
	case AgentClaude:
		command, err = claudeSessionCommand(command, project, model, effort, targetPinned, false, mode, sessionID, run.Record.ProviderVersion)
		if err == nil {
			err = stageIsolatedClaudeConfig(cfgDir, h, command.Args, len(skills) > 0)
		}
		keyEnv = claude.EnvAPIKey
		skillsDir = ".claude/skills"
	case AgentCodex:
		if mode != dispatchModeFresh {
			return providerCommand{}, exitError(ExitUnavailable, "isolated Codex conversations are single-turn and cannot be resumed")
		}
		command.Model = resolveSetting(model, agents.Codex.Model, !targetPinned)
		command.Effort = resolveSetting(effort, agents.Codex.ReasoningEffort, !targetPinned)
		launch.CodexInstructions = formatIsolatedSkillsInstructions(skills)
		h.AllowedMCPServers = nil // Dynamic tools run entirely on the host.
		h.ProviderArgs = []string{"app-server", stdioFlag}
		h.ExtraEnv = []string{"CODEX_HOME=" + isolatedbridge.HomeDir + "/" + isolatedCodexHome}
		codexConfig := codexIsolatedConfigTOML
		if useAPIKey {
			codexConfig = "forced_login_method = \"api\"\n" + codexIsolatedConfigTOML
			h.CredentialRelPath = isolatedCodexHome + "/auth.json"
			h.CredentialBytes, err = json.Marshal(map[string]string{
				"auth_mode": "apikey", "OPENAI_API_KEY": apiKey, "last_refresh": time.Now().UTC().Format(time.RFC3339),
			})
			if err != nil {
				return providerCommand{}, wrapExitError(ExitConfig, "encode isolated Codex API key credential", err)
			}
		}
		err = writeIsolatedFile(home, isolatedCodexHome+"/config.toml", []byte(codexConfig))
	case AgentAntigravity:
		// A fork and its continuations keep the source's unset model.
		command.Model, command.Effort, err = resolveAntigravityModelEffort(project, model, effort, run.Record.Fork == nil)
		if err == nil {
			err = stageIsolatedAntigravityConfig(home, h, useAPIKey)
		}
		keyEnv = antigravity.EnvAPIKey
		skillsDir = isolatedAgyHome + "/config/skills"
	case AgentGrok:
		command.Model = resolveSetting(model, agents.Grok.Model, !targetPinned)
		command.Effort = resolveSetting(effort, agents.Grok.ReasoningEffort, !targetPinned)
		err = stageIsolatedGrokConfig(cfgDir, h, command.Model, command.Effort)
		keyEnv = grok.EnvAPIKey
		skillsDir = isolatedGrokHome + "/skills"
	case AgentMuse:
		if err := requireFreshSessionID("Muse", mode, sessionID); err != nil {
			return providerCommand{}, err
		}
		command.Model = resolveSetting(model, agents.Muse.Model, !targetPinned)
		command.Effort = resolveSetting(effort, agents.Muse.ReasoningEffort, !targetPinned)
		command.ObserveMuseApprovals = true
		launch.SessionMountTarget = isolatedMuseSessionMountDir
		err = stageIsolatedMuseConfig(cfgDir, h, command, prompt, formatIsolatedSkillsInstructions(skills))
		keyEnv = muse.EnvAPIKey
	default:
		return providerCommand{}, exitError(ExitUsage, fmt.Sprintf("unsupported isolated dispatch provider %q", target.Name))
	}
	if err != nil {
		return providerCommand{}, err
	}
	if useAPIKey && keyEnv != "" {
		h.ExtraEnv = append(h.ExtraEnv, keyEnv+"="+apiKey)
	}
	if command.UseACP {
		command.ACP = isolatedACPConfig(command.SessionMCPServers, staged.Nonce, target.Name == AgentGrok || useAPIKey)
		command.ACP.APIKeyAuth = useAPIKey
	}
	if skillsDir != "" {
		for _, skill := range skills {
			if err := skilltree.Materialize(skill.Tree, filepath.Join(home, skillsDir, skill.Name)); err != nil {
				return providerCommand{}, wrapExitError(ExitConfig, "stage isolated session skill "+skill.Name, err)
			}
		}
	}
	configDir, err := prepareIsolatedMount(cfgDir, "config")
	if err != nil {
		return providerCommand{}, err
	}
	if h.SessionSubdir != "" || launch.SessionMountTarget != "" {
		launch.SessionDir, err = ensureIsolatedSessionDir(project.Root, run.Record.IsolatedHomeID)
		if err != nil {
			return providerCommand{}, err
		}
	}
	name := "al-isolated-" + launch.RunID
	if run.Record.Attempt > 1 {
		name += fmt.Sprintf("-%d", run.Record.Attempt)
	}
	launch.CreateArgs = append(launch.containerArgs(name), "--mount", isolatedBindMount(configDir, isolatedbridge.ConfigDir, true),
		image.ImageID, isolatedbridge.BinaryPath, isolatedbridge.Command)
	command.Path = "docker"
	command.Args = []string{"start", "-ai"}
	command.Env = hostEnv
	command.WorkDir = cmp.Or(workDir, project.Root)
	command.Isolated = launch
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

func writeIsolatedFile(dir, rel string, data []byte) error {
	path := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return wrapExitError(ExitConfig, "create isolated config directory", err)
	}
	if err := fsutil.WriteFileAtomic(path, data, 0o600); err != nil {
		return wrapExitError(ExitConfig, "write isolated "+rel, err)
	}
	return nil
}

// isolatedMCPBridgeArgs is the in-container stdio command that relays one
// session MCP server's socket to its host wrapper.
func isolatedMCPBridgeArgs(server string) []string {
	return []string{isolatedbridge.Command, isolatedbridge.MCPSocketFlag, isolatedbridge.MCPSocketPath(isolatedbridge.MCPDir, server)}
}

func isolatedACPConfig(servers []string, nonce string, authenticate bool) *acpLaunchConfig {
	specs := make([]acpMCPServerSpec, 0, len(servers))
	for _, name := range servers {
		specs = append(specs, acpMCPServerSpec{Name: name, Command: isolatedbridge.BinaryPath, Args: isolatedMCPBridgeArgs(name), Env: []acpEnvVar{}})
	}
	return &acpLaunchConfig{
		WorkDir: isolatedbridge.WorkspaceDir, Isolated: true, SessionMCPServers: servers,
		MCPServers: specs, HandshakeNonce: nonce, Authenticate: authenticate,
	}
}

func stageIsolatedClaudeConfig(cfgDir string, h *isolatedbridge.Handshake, args []string, hasSkills bool) error {
	servers := h.AllowedMCPServers
	mcpDoc := claudeSessionMCPConfigDoc{MCPServers: make(map[string]claudeSessionMCPEntry, len(servers))}
	for _, name := range servers {
		mcpDoc.MCPServers[name] = claudeSessionMCPEntry{Type: config.TransportStdio, Command: isolatedbridge.BinaryPath, Args: isolatedMCPBridgeArgs(name)}
	}
	if err := writeJSONAtomic(filepath.Join(cfgDir, isolatedClaudeMCPFile), mcpDoc); err != nil {
		return wrapExitError(ExitConfig, "write isolated Claude MCP config", err)
	}
	settingsDoc := map[string]bool{"disableAllHooks": true, "autoMemoryEnabled": false}
	if err := writeJSONAtomic(filepath.Join(cfgDir, isolatedClaudeSettingsFile), settingsDoc); err != nil {
		return wrapExitError(ExitConfig, "write isolated Claude settings", err)
	}
	args = append(args,
		"--tools", "",
		"--strict-mcp-config",
		"--mcp-config", isolatedbridge.ConfigDir+"/"+isolatedClaudeMCPFile,
		"--settings", isolatedbridge.ConfigDir+"/"+isolatedClaudeSettingsFile,
		"--no-chrome",
		"--permission-mode", claudePermissionModeDontAsk,
	)
	for _, rule := range projection.MCPRules(servers, projection.ClaudeMCPRule) {
		args = append(args, "--allowedTools", rule)
	}
	if hasSkills {
		args = append(args, "--setting-sources", "user")
	} else {
		args = append(args, "--setting-sources", "", "--disable-slash-commands")
	}
	h.ProviderArgs, h.SessionSubdir = args, isolatedClaudeSessionSubdir
	h.ExtraEnv = []string{
		claudePrintBackgroundWaitCeilingEnv + "=" + claudePrintBackgroundWaitCeilingValue,
		claudeDisableNonEssentialEnv + "=1",
	}
	return nil
}

// Docker is the sandbox. Antigravity's nested --sandbox needs capabilities
// that are deliberately dropped.
func stageIsolatedAntigravityConfig(home string, h *isolatedbridge.Handshake, useAPIKey bool) error {
	settingsJSON := `{"permissions":{"allow":[]}}` + "\n"
	if useAPIKey {
		settingsJSON = `{"modelProvider":"gemini","permissions":{"allow":[]}}` + "\n"
	}
	for rel, data := range map[string]string{
		"config/agents/isolated.md":     isolatedAgyAgentProfile,
		"config/.migrated":              "",
		"config/" + agyMCPConfigFile:    `{"mcpServers":{}}` + "\n",
		"antigravity-cli/settings.json": settingsJSON,
	} {
		if err := writeIsolatedFile(home, isolatedAgyHome+"/"+rel, []byte(data)); err != nil {
			return err
		}
	}
	h.ProviderArgs = []string{
		"acp", stdioFlag, "--gemini_dir=" + isolatedbridge.HomeDir + "/" + isolatedAgyHome,
		"--agent", "isolated", "--include-default-customizations=false", "--disable-telemetry",
	}
	h.ExtraEnv = []string{"AGY_CLI_DISABLE_AUTO_UPDATE=1"}
	h.SessionSubdir = isolatedAgyHome + "/antigravity-cli/conversations"
	return nil
}

func stageIsolatedGrokConfig(cfgDir string, h *isolatedbridge.Handshake, model, effort string) error {
	// MCP tools need Grok's search_tool and use_tool; nothing else is enabled.
	tools, profileTools := "", "[]"
	if len(h.AllowedMCPServers) > 0 {
		tools, profileTools = "search_tool,use_tool", "[search_tool, use_tool]"
	}
	if err := writeIsolatedFile(cfgDir, isolatedbridge.HomeSeedSubdir+"/"+isolatedGrokHome+"/"+grokConfigFileName, []byte(isolatedGrokConfigTOML)); err != nil {
		return err
	}
	if err := writeIsolatedFile(cfgDir, isolatedGrokProfileFile, fmt.Appendf(nil, isolatedGrokAgentProfile, profileTools)); err != nil {
		return err
	}
	args := []string{
		"--no-auto-update", "--no-memory", "--disable-web-search", "--no-subagents",
		"--permission-mode", "default", "--tools", tools,
		"agent", "--no-leader", "--agent-profile", isolatedbridge.ConfigDir + "/" + isolatedGrokProfileFile,
	}
	args = appendFlag(args, "--model", model)
	args = appendFlag(args, "--reasoning-effort", effort)
	args = append(args, "stdio")
	h.ProviderArgs = args
	h.ExtraEnv = []string{
		"GROK_HOME=" + isolatedbridge.HomeDir + "/" + isolatedGrokHome, grokSandboxEnv + "=off",
		"GROK_MEMORY=0", "GROK_SUBAGENTS=0",
		"GROK_TELEMETRY_ENABLED=0", "GROK_TELEMETRY_TRACE_UPLOAD=0", "GROK_EXTERNAL_OTEL=0",
		"GROK_DISABLE_AUTOUPDATER=1", "GROK_MANAGED_MCPS_ENABLED=0", "GROK_MANAGED_MCP_GATEWAY_TOOLS_ENABLED=0",
		"GROK_BACKEND_SEARCH=0", "GROK_ASK_USER_QUESTION=0", "GROK_CLAUDE_AGENTS_ENABLED=false",
	}
	h.SessionSubdir = isolatedGrokHome + "/sessions"
	return nil
}

func stageIsolatedMuseConfig(cfgDir string, h *isolatedbridge.Handshake, command providerCommand, prompt []byte, skills string) error {
	if err := writeIsolatedFile(cfgDir, isolatedMusePromptFile, prompt); err != nil {
		return err
	}
	// The empty preset has no read_skill tool, so Muse's skill catalog is
	// turned off and the allowlisted skills are inlined as personal rules.
	if skills != "" {
		if err := writeIsolatedFile(cfgDir, isolatedbridge.HomeSeedSubdir+"/.config/muse/AGENTS.md", []byte(skills)); err != nil {
			return err
		}
	}
	args := []string{
		execSubcommand, jsonFlag, promptFileFlag, isolatedbridge.ConfigDir + "/" + isolatedMusePromptFile,
		"--workspace", isolatedbridge.WorkspaceDir, "--preset", "empty", "--session-id", command.SessionID,
		"--disable-web-tools", "--disable-reminders", "--disable-request-user-input",
		"--disable-write", "--disable-shell", "--no-foreign-personal-context",
		"--approval-mode", "untrusted", "--approval-judge", "off",
	}
	args = append(args, isolatedMuseConfigArgs...)
	args = append(args, "-c", `skills.activation.default="off"`)
	args = appendFlag(args, "--model", command.Model)
	args = appendFlag(args, "--reasoning-effort", command.Effort)
	servers := h.AllowedMCPServers
	for _, name := range servers {
		entry, err := museSessionMCPConfigArg(name, isolatedbridge.BinaryPath, isolatedMCPBridgeArgs(name))
		if err != nil {
			return err
		}
		args = append(args, "-c", entry)
	}
	if len(servers) > 0 {
		// The bridge answers Muse's permission hook, approving only these
		// servers' tools. Muse connects run-setting MCP servers only in a
		// trusted workspace; the workspace is empty, so trust loads nothing.
		hook := strings.Join([]string{isolatedbridge.BinaryPath, isolatedbridge.Command, isolatedbridge.MuseMCPAllowFlag, strings.Join(servers, ",")}, " ")
		args = append(args, "-c", fmt.Sprintf(`hooks={"PermissionRequest":[{"matcher":"mcp__.*","hooks":[{"type":"command","command":%q}]}]}`, hook), "--trust-workspace")
	}
	h.ProviderArgs = args
	h.ExtraEnv = isolatedMuseEnv(isolatedbridge.HomeDir + "/.config")
	return nil
}

func isolatedMuseEnv(configHome string) []string {
	return []string{
		"XDG_CONFIG_HOME=" + configHome,
		"XDG_DATA_HOME=" + isolatedMuseDataHome,
		"XDG_STATE_HOME=" + isolatedMuseStateHome,
		"TBH_DISABLE_FEATURE_CONFIG=1",
	}
}

func isolatedMuseServeCreateArgs(launch *isolatedProviderLaunch, name string) []string {
	args := launch.containerArgs(name)
	args = append(args, "--env", "HOME="+isolatedbridge.HomeDir)
	for _, entry := range isolatedMuseEnv("/tmp/muse-serve-config") {
		args = append(args, "--env", entry)
	}
	args = append(args, launch.ImageID, "/opt/al/bin/"+AgentMuse, "serve", "--preset", "empty",
		"--disable-write", "--disable-shell", "--disable-request-user-input")
	return append(args, isolatedMuseConfigArgs...)
}

// prepareIsolatedMuseForkDataDir stages a per-fork Muse data directory in
// runDir holding a copy of sessionDir under sessions/, plus mountpoints for
// ephemeral skills/ and plugins/ tmpfs submounts. Copying avoids cross-device
// renames when runs/ and isolated-sessions/ live on different filesystems and
// keeps sessionDir intact at its canonical path on every failure path.
func prepareIsolatedMuseForkDataDir(ctx context.Context, runDir, sessionDir string) (string, string, error) {
	dir, err := os.MkdirTemp(runDir, ".muse-fork-*")
	if err != nil {
		return "", "", wrapExitError(ExitConfig, "create isolated Muse fork directory", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(dir)
		}
	}()
	for _, sub := range []string{"sessions", "skills", "plugins"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
			return "", "", wrapExitError(ExitConfig, "create isolated Muse fork "+sub+" directory", err)
		}
	}
	if err := copyIsolatedTree(ctx, sessionDir, filepath.Join(dir, "sessions")); err != nil {
		return "", "", wrapExitError(ExitConfig, "copy isolated Muse fork sessions", err)
	}
	mountDir, err := prepareIsolatedMount(dir, "Muse fork data")
	if err != nil {
		return "", "", err
	}
	cleanup = false
	return dir, mountDir, nil
}

// syncIsolatedMuseForkSessions verifies the helper's sessions/ subtree into a
// retention-managed staging directory in runDir before replacing the contents
// of sessionDir. Keeping sessionDir in place avoids cross-filesystem renames
// and never resurrects a directory removed by cleanup.
func syncIsolatedMuseForkSessions(runDir, forkDataDir, sessionDir string) error {
	verified, err := os.MkdirTemp(runDir, ".muse-fork-verified-*")
	if err != nil {
		return wrapExitError(ExitConfig, "create isolated Muse session staging directory", err)
	}
	defer func() { _ = os.RemoveAll(verified) }()
	if err := copyIsolatedSubtree(context.Background(), forkDataDir, verified, "sessions"); err != nil {
		return wrapExitError(ExitConfig, "copy isolated Muse fork result sessions", err)
	}
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return wrapExitError(ExitConfig, "read isolated Muse session directory", err)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(sessionDir, entry.Name())); err != nil {
			return wrapExitError(ExitConfig, "clear isolated Muse session directory", err)
		}
	}
	if err := copyIsolatedTree(context.Background(), verified, sessionDir); err != nil {
		return wrapExitError(ExitConfig, "publish isolated Muse fork sessions", err)
	}
	return nil
}

// The offline Muse helper shares only the session directory. Its private
// config has no login, MCP servers, or proxy. Release removes it after exit.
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
	args := isolatedMuseServeCreateArgs(launch, name)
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
	next := run.Record
	next.IsolatedCreateIntent = true
	next.IsolatedDaemonID = command.Isolated.DaemonID
	if err := writeRunRecord(run.Dir, &next); err != nil {
		return err
	}
	run.Record = next
	return nil
}
