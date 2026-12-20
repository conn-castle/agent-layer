package agentdispatch

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/claude"
	"github.com/conn-castle/agent-layer/internal/clients/codex"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/envref"
	"github.com/conn-castle/agent-layer/internal/fsutil"
)

const (
	isolatedExecSubcommand      = "__dispatch-isolated-exec"
	isolatedMCPBridgeSubcommand = "__dispatch-isolated-mcp-bridge"
	isolatedRunDirName          = "isolated"
	isolatedSockDirMarker       = "sockdir.path"
	isolatedBwrapBinary         = "bwrap"
	isolatedBwrapProbeTimeout   = 5 * time.Second
	isolatedMaxSkillBytes       = 64 * 1024
	isolatedMaxTotalSkillBytes  = 256 * 1024
	isolatedAuthMaxBytes        = 2 << 20
	isolatedAuthMinRemaining    = 2 * time.Minute
	sandboxCACertPath           = "/etc/ssl/certs/ca-certificates.crt"
	sandboxRHELCACertPath       = "/etc/pki/tls/certs/ca-bundle.crt"
	isolatedGrokOIDCIssuer      = "https://auth.x.ai"
	isolatedMuseBlockedReason   = "isolated mode for muse is blocked until live authenticated tool-call and continuation verification completes"
	jsonClientInfoKey           = "clientInfo"
	jsonCapabilitiesKey         = "capabilities"
	jsonCWDKey                  = "cwd"
	jsonInputTextType           = "inputText"
	flagStdio                   = "--stdio"
	flagJSON                    = "--json"
	flagSock                    = "--sock"
	bwrapSetenvFlag             = "--setenv"
	bwrapUnshareAllFlag         = "--unshare-all"
	bwrapDieWithParentFlag      = "--die-with-parent"
	bwrapClearenvFlag           = "--clearenv"
	isolatedHostPathEnv         = "PATH=/usr/bin:/bin"
	isolatedHostLangEnv         = "LANG=C.UTF-8"
	sandboxTmpDir               = "/tmp"
	tomlEnabledFalse            = "enabled = false"
	jsonArgsKey                 = "args"
)

// Test seams for isolated sandbox probing, CA discovery, clock, and
// platform/Muse gates. Production keeps isolatedMuseEnabled=false so Muse fails
// closed in isolated mode until live verification succeeds after quota reset.
var (
	isolatedGOOS                = runtime.GOOS
	isolatedMuseEnabled         = false
	probeBwrapFunc              = probeBwrapSupport
	resolveIsolatedCABundleFunc = resolvePublicCABundle
	isolatedNowFunc             = func() time.Time { return time.Now().UTC() }
)

var isolatedPublicCABundleCandidates = []string{
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/ssl/ca-bundle.pem",
	"/etc/ssl/cert.pem",
}

// normalizeSandbox validates and canonicalizes a requested sandbox mode.
// Empty and "host" normalize to SandboxHost; "isolated" normalizes to
// SandboxIsolated. Any other value fails with ExitUsage.
func normalizeSandbox(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	switch trimmed {
	case "", SandboxHost:
		return SandboxHost, nil
	case SandboxIsolated:
		return SandboxIsolated, nil
	default:
		return "", exitError(ExitUsage, fmt.Sprintf("invalid --sandbox %q (supported: %s, %s)", raw, SandboxHost, SandboxIsolated))
	}
}

func isIsolatedSandbox(sandbox string) bool {
	return sandbox == SandboxIsolated
}

// parsePersistedSandbox validates a persisted sandbox value (from a session,
// run record, or worker request). Empty (legacy host) and "host" normalize to
// SandboxHost; "isolated" normalizes to SandboxIsolated; any other value fails
// closed with ExitConfig.
func parsePersistedSandbox(raw string, label string) (string, error) {
	switch raw {
	case "", SandboxHost:
		return SandboxHost, nil
	case SandboxIsolated:
		return SandboxIsolated, nil
	default:
		return "", exitError(ExitConfig, fmt.Sprintf("%s has invalid sandbox mode %q", label, raw))
	}
}

// resolveConsistentSandbox validates both persisted sandbox values and rejects
// mismatches so missing or corrupted sandbox metadata cannot downgrade an
// isolated conversation to host mode.
func resolveConsistentSandbox(sessionSandbox, runSandbox, sessionName, runID string) (string, error) {
	sessMode, err := parsePersistedSandbox(sessionSandbox, fmt.Sprintf("dispatch session %q", sessionName))
	if err != nil {
		return "", err
	}
	runMode, err := parsePersistedSandbox(runSandbox, fmt.Sprintf("dispatch run %q", runID))
	if err != nil {
		return "", err
	}
	if sessMode != runMode {
		return "", exitError(ExitConfig, fmt.Sprintf("dispatch session %q sandbox %q does not match run %s sandbox %q", sessionName, sessMode, runID, runMode))
	}
	return sessMode, nil
}

func checkIsolatedHostSupport(ctx context.Context, lookPath func(string) (string, error)) CapabilityOption {
	if isolatedGOOS != "linux" {
		return CapabilityOption{
			Supported: false,
			Reason:    fmt.Sprintf("isolated sandbox requires Linux with Bubblewrap (current OS: %s)", isolatedGOOS),
		}
	}
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	bwrapPath, err := lookPath(isolatedBwrapBinary)
	if err != nil {
		return CapabilityOption{
			Supported: false,
			Reason:    "`bwrap` (Bubblewrap) not found on PATH",
		}
	}
	if err := probeBwrapFunc(ctx, bwrapPath); err != nil {
		return CapabilityOption{
			Supported: false,
			Reason:    fmt.Sprintf("Bubblewrap isolation unavailable: %v", err),
		}
	}
	return CapabilityOption{Supported: true}
}

func isolatedSandboxCapabilityForAgent(agent string, hostSupport CapabilityOption) CapabilityOption {
	if !hostSupport.Supported {
		return hostSupport
	}
	if agent == AgentMuse && !isolatedMuseEnabled {
		return CapabilityOption{Supported: false, Reason: isolatedMuseBlockedReason}
	}
	return CapabilityOption{Supported: true}
}

func validateIsolatedStart(ctx context.Context, agent string, lookPath func(string) (string, error)) error {
	hostCap := checkIsolatedHostSupport(ctx, lookPath)
	agentCap := isolatedSandboxCapabilityForAgent(agent, hostCap)
	if !agentCap.Supported {
		return exitError(ExitUnavailable, agentCap.Reason)
	}
	return nil
}

// appendBwrapRuntimeLibMounts mounts only dynamic-loader and shared library
// directories needed by ELF binaries, avoiding /usr, /usr/local, and /usr/bin.
func appendBwrapRuntimeLibMounts(args []string) []string {
	if info, err := os.Stat("/usr/lib"); err == nil && info.IsDir() {
		args = append(args, "--ro-bind", "/usr/lib", "/usr/lib")
	}
	if info, err := os.Lstat("/lib"); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			args = append(args, "--symlink", "usr/lib", "/lib")
		} else if info.IsDir() {
			args = append(args, "--ro-bind", "/lib", "/lib")
		}
	}
	if info, err := os.Stat("/usr/lib64"); err == nil && info.IsDir() {
		args = append(args, "--ro-bind", "/usr/lib64", "/usr/lib64")
	}
	if info, err := os.Lstat("/lib64"); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			args = append(args, "--symlink", "usr/lib64", "/lib64")
		} else if info.IsDir() {
			args = append(args, "--ro-bind", "/lib64", "/lib64")
		}
	}
	return args
}

// resolvePublicCABundle locates a single regular public CA certificate bundle
// file on the host so Bubblewrap never mounts /etc/ssl or /etc/pki directories.
func resolvePublicCABundle() (string, error) {
	for _, candidate := range isolatedPublicCABundleCandidates {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			continue
		}
		info, err := os.Stat(resolved)
		if err == nil && info.Mode().IsRegular() {
			return resolved, nil
		}
	}
	return "", exitError(ExitUnavailable, "no public CA certificate bundle found on host for isolated mode")
}

func probeBwrapSupport(ctx context.Context, bwrapPath string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, isolatedBwrapProbeTimeout)
	defer cancel()
	trueBin, err := exec.LookPath("true")
	if err != nil {
		return fmt.Errorf("locate `true` for Bubblewrap probe: %w", err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(trueBin); evalErr == nil {
		trueBin = resolved
	}
	args := []string{
		bwrapUnshareAllFlag,
		bwrapDieWithParentFlag,
		bwrapClearenvFlag,
	}
	args = appendBwrapRuntimeLibMounts(args)
	args = append(args, "--ro-bind", trueBin, "/bin/true", "/bin/true")
	cmd := exec.CommandContext(probeCtx, bwrapPath, args...) // #nosec G204 -- bwrapPath resolved from LookPath with fixed probe args.
	cmd.Dir = "/"
	cmd.Env = []string{isolatedHostPathEnv, isolatedHostLangEnv}
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%s (%w)", msg, err)
		}
		return err
	}
	return nil
}

// isolatedProviderVersion probes `<resolvedProviderBin> --version` inside
// Bubblewrap with no network, no credentials, no host workspace, and cleared
// environment so isolated starts and continuations never run host PATH
// wrappers outside the sandbox.
func isolatedProviderVersion(parent context.Context, bwrapPath string, resolvedProviderBin string, agent string) (string, error) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, providerVersionTimeout)
	defer cancel()
	sandboxBin := "/opt/bin/" + agent
	args := []string{
		bwrapUnshareAllFlag,
		bwrapDieWithParentFlag,
		bwrapClearenvFlag,
		bwrapSetenvFlag, "PATH", "/opt/bin",
		bwrapSetenvFlag, "HOME", sandboxHomeDir,
		bwrapSetenvFlag, "TMPDIR", sandboxTmpDir,
		bwrapSetenvFlag, "LANG", "C.UTF-8",
	}
	args = appendBwrapRuntimeLibMounts(args)
	args = append(args,
		"--ro-bind", resolvedProviderBin, sandboxBin,
		"--tmpfs", sandboxHomeDir,
		"--tmpfs", sandboxWorkDir,
		"--tmpfs", sandboxTmpDir,
		"--proc", "/proc",
		"--dev", "/dev",
		"--chdir", sandboxWorkDir,
		sandboxBin, "--version",
	)
	cmd := exec.CommandContext(ctx, bwrapPath, args...) // #nosec G204 -- bwrapPath and resolvedProviderBin are validated host executables.
	cmd.Dir = "/"
	cmd.Env = []string{isolatedHostPathEnv, isolatedHostLangEnv}
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return "", fmt.Errorf("read %s version in isolated sandbox: %w", agent, ctx.Err())
	}
	if err != nil {
		return "", fmt.Errorf("read %s version in isolated sandbox: %w", agent, err)
	}
	match := versionPattern.FindStringSubmatch(string(output))
	if len(match) != 2 {
		return "", fmt.Errorf("read %s version in isolated sandbox: no semantic version in %q", agent, strings.TrimSpace(string(output)))
	}
	return match[1], nil
}

// effectiveIsolatedSessionSkills enforces fail-closed skill defaults for
// isolated mode: no repository skills load unless explicitly authorized via
// --allow-skill or --skill. Host mode leaves allowedSkills unchanged.
func effectiveIsolatedSessionSkills(sandbox string, allowedSkills *[]string, requestedSkill string) *[]string {
	if sandbox != SandboxIsolated {
		return allowedSkills
	}
	if allowedSkills != nil {
		return allowedSkills
	}
	if trimmed := strings.TrimSpace(requestedSkill); trimmed != "" {
		single := []string{trimmed}
		return &single
	}
	empty := []string{}
	return &empty
}

type isolatedSkillText struct {
	Name        string
	Description string
	Content     string
}

// resolveIsolatedSkillInstructions validates that every authorized skill in
// isolated mode is instruction text only (a single non-executable UTF-8
// SKILL.md with no scripts or auxiliary files) and returns its contents.
func resolveIsolatedSkillInstructions(project *config.ProjectConfig, allowed *[]string) ([]isolatedSkillText, error) {
	if allowed == nil || len(*allowed) == 0 {
		return nil, nil
	}
	if project == nil {
		return nil, exitError(ExitConfig, "project configuration is required to resolve isolated skills")
	}
	byName := make(map[string]config.Skill, len(project.Skills))
	for _, skill := range project.Skills {
		byName[skill.Name] = skill
	}
	out := make([]isolatedSkillText, 0, len(*allowed))
	totalBytes := 0
	for _, name := range *allowed {
		skill, ok := byName[name]
		if !ok {
			return nil, exitError(ExitUsage, fmt.Sprintf("unknown allowed skill %q (not found in configured repository skills)", name))
		}
		paths := skill.Tree.Paths()
		if len(paths) != 1 || paths[0] != skillEntryFile {
			return nil, exitError(ExitConfig, fmt.Sprintf("isolated skill %q must contain only %s (explicit instruction text only; found %d files)", name, skillEntryFile, len(paths)))
		}
		manifest, ok := skill.Tree.File(skillEntryFile)
		if !ok {
			return nil, exitError(ExitConfig, fmt.Sprintf("isolated skill %q is missing %s", name, skillEntryFile))
		}
		if manifest.Executable {
			return nil, exitError(ExitConfig, fmt.Sprintf("isolated skill %q %s must not be executable", name, skillEntryFile))
		}
		if !utf8.Valid(manifest.Data) {
			return nil, exitError(ExitConfig, fmt.Sprintf("isolated skill %q %s must be valid UTF-8 text", name, skillEntryFile))
		}
		if len(manifest.Data) > isolatedMaxSkillBytes {
			return nil, exitError(ExitConfig, fmt.Sprintf("isolated skill %q exceeds maximum instruction size of %d bytes", name, isolatedMaxSkillBytes))
		}
		totalBytes += len(manifest.Data)
		if totalBytes > isolatedMaxTotalSkillBytes {
			return nil, exitError(ExitConfig, fmt.Sprintf("authorized isolated skills exceed total size limit of %d bytes", isolatedMaxTotalSkillBytes))
		}
		out = append(out, isolatedSkillText{
			Name:        skill.Name,
			Description: skill.Description,
			Content:     string(manifest.Data),
		})
	}
	return out, nil
}

func formatIsolatedSkillsBlock(skills []isolatedSkillText) string {
	if len(skills) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Explicitly Authorized Skills\n\n")
	b.WriteString("Follow only the explicitly authorized skill instructions below.\n")
	for _, skill := range skills {
		b.WriteString("\n### Skill: ")
		b.WriteString(skill.Name)
		b.WriteString("\n\n")
		b.WriteString(strings.TrimSpace(skill.Content))
		b.WriteString("\n")
	}
	return b.String()
}

func isELFFile(path string) bool {
	f, err := os.Open(path) // #nosec G304,G703 -- resolved provider executable path.
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var magic [4]byte
	if _, err := f.Read(magic[:]); err != nil {
		return false
	}
	return bytes.Equal(magic[:], []byte{0x7f, 'E', 'L', 'F'})
}

// resolveIsolatedProviderBinary resolves the underlying standalone executable
// for a provider so Bubblewrap can bind-mount it without exposing host runtime
// managers (Node/nvm/shell auto-updaters).
func resolveIsolatedProviderBinary(agent string, path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", wrapExitError(ExitUnavailable, fmt.Sprintf("resolve %s binary %q", agent, path), err)
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() {
		return "", exitError(ExitUnavailable, fmt.Sprintf("resolved %s binary %q is not an executable file", agent, resolved))
	}
	if isELFFile(resolved) {
		return resolved, nil
	}
	switch agent {
	case AgentCodex:
		if unwrapped, ok := resolveCodexVendorBinary(resolved); ok {
			return unwrapped, nil
		}
	case AgentMuse:
		if unwrapped, ok := resolveMuseActiveBinary(resolved); ok {
			return unwrapped, nil
		}
	}
	// Non-ELF scripts (such as /bin/sh test fixtures) remain usable inside
	// Bubblewrap when their interpreter lives under /usr/bin.
	return resolved, nil
}

func resolveCodexVendorBinary(wrapperPath string) (string, bool) {
	var pkgName, triple string
	switch runtime.GOARCH {
	case "amd64":
		pkgName = "codex-linux-x64"
		triple = "x86_64-unknown-linux-musl"
	case "arm64":
		pkgName = "codex-linux-arm64"
		triple = "aarch64-unknown-linux-musl"
	default:
		return "", false
	}
	// Wrapper typically lives at <pkg>/bin/codex.js; sibling platform package
	// lives either nested under <pkg>/node_modules/@openai/<pkgName> or at
	// <pkg>/../<pkgName>.
	pkgRoot := filepath.Dir(filepath.Dir(wrapperPath))
	candidates := []string{
		filepath.Join(pkgRoot, "node_modules", "@openai", pkgName, "vendor", triple, "bin", "codex"),
		filepath.Join(filepath.Dir(pkgRoot), pkgName, "vendor", triple, "bin", "codex"),
	}
	for _, candidate := range candidates {
		if realCandidate, err := filepath.EvalSymlinks(candidate); err == nil && isELFFile(realCandidate) {
			return realCandidate, true
		}
	}
	return "", false
}

func resolveMuseActiveBinary(launcherPath string) (string, bool) {
	dir := filepath.Dir(launcherPath)
	raw, err := os.ReadFile(filepath.Join(dir, ".muse-version")) // #nosec G304 -- sibling version marker next to installed muse launcher.
	if err != nil {
		return "", false
	}
	ver := strings.TrimSpace(string(raw))
	if ver == "" || strings.ContainsAny(ver, "/\\\x00") || strings.Contains(ver, "..") {
		return "", false
	}
	candidate := filepath.Join(dir, "muse-bin-"+ver)
	if realCandidate, err := filepath.EvalSymlinks(candidate); err == nil && isELFFile(realCandidate) {
		return realCandidate, true
	}
	return "", false
}

type isolatedBindMount struct {
	HostPath    string
	SandboxPath string
	ReadOnly    bool
}

// resolveIsolatedAuthMounts locates ONLY the existing read-only credential
// file(s) required by the selected provider on the host and verifies that the
// host access token is valid and not expired or near expiry. No credentials are
// copied, modified, or written into evidence; missing, invalid, or expiring
// credentials fail closed with FailureKindAuthRequired so sandboxed runs never
// attempt token refresh against read-only host login files.
func resolveIsolatedAuthMounts(agent string, project *config.ProjectConfig, hostEnv []string) ([]isolatedBindMount, error) {
	if project == nil {
		return nil, exitError(ExitConfig, "project configuration is required to resolve isolated provider auth")
	}
	workspaceRoot := project.EffectiveWorkspaceRoot()
	baseEnv := clients.BuildEnv(hostEnv, project.Env, nil)
	userHome := hostHomeDir(baseEnv)
	now := isolatedNowFunc()

	requireFreshRegular := func(hostPath, sandboxPath, missingMsg string) (isolatedBindMount, error) {
		f, err := fsutil.OpenRegularFile(hostPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return isolatedBindMount{}, withFailureKind(exitError(ExitTargetFailure, missingMsg), FailureKindAuthRequired)
			}
			return isolatedBindMount{}, withFailureKind(wrapExitError(ExitTargetFailure, fmt.Sprintf("read %s auth file %s", agent, hostPath), err), FailureKindAuthRequired)
		}
		raw, readErr := io.ReadAll(io.LimitReader(f, isolatedAuthMaxBytes+1))
		_ = f.Close()
		if readErr != nil || len(raw) > isolatedAuthMaxBytes {
			return isolatedBindMount{}, withFailureKind(exitError(ExitTargetFailure, fmt.Sprintf("%s auth file is unreadable or exceeds size limit", agent)), FailureKindAuthRequired)
		}
		if err := validateIsolatedAuthBytes(agent, raw, now); err != nil {
			return isolatedBindMount{}, err
		}
		resolved, err := filepath.EvalSymlinks(hostPath)
		if err != nil {
			return isolatedBindMount{}, wrapExitError(ExitTargetFailure, fmt.Sprintf("resolve %s auth file", agent), err)
		}
		return isolatedBindMount{HostPath: resolved, SandboxPath: sandboxPath, ReadOnly: true}, nil
	}

	switch agent {
	case AgentClaude:
		cEnv := claude.ConfigureEnvironmentForWorkspace(project.Root, workspaceRoot, baseEnv, project.Config.Agents.Claude, nil)
		dir, _ := clients.GetEnv(cEnv, "CLAUDE_CONFIG_DIR")
		if dir == "" {
			if userHome == "" {
				return nil, withFailureKind(exitError(ExitTargetFailure, "Claude login file could not be located (HOME is unset)"), FailureKindAuthRequired)
			}
			dir = filepath.Join(userHome, ".claude")
		}
		m, err := requireFreshRegular(filepath.Join(dir, ".credentials.json"), "/sandbox/home/.claude-config/.credentials.json",
			"Claude subscription credentials file (.credentials.json) is missing; sign in on the host before running isolated dispatch")
		if err != nil {
			return nil, err
		}
		return []isolatedBindMount{m}, nil

	case AgentCodex:
		cEnv := codex.ConfigureEnvironmentForWorkspace(project.Root, workspaceRoot, baseEnv, project.Config.Agents.Codex, nil)
		dir, _ := clients.GetEnv(cEnv, "CODEX_HOME")
		if dir == "" {
			if userHome == "" {
				return nil, withFailureKind(exitError(ExitTargetFailure, "Codex login file could not be located (HOME is unset)"), FailureKindAuthRequired)
			}
			dir = filepath.Join(userHome, ".codex")
		}
		m, err := requireFreshRegular(filepath.Join(dir, "auth.json"), "/sandbox/home/.codex/auth.json",
			"Codex file-based subscription auth (auth.json) is missing; sign in with file credential storage on the host before running isolated dispatch")
		if err != nil {
			return nil, err
		}
		return []isolatedBindMount{m}, nil

	case AgentAntigravity:
		profile := filepath.Join(project.Root, ".agy", "antigravity-cli")
		// Check the unified token file first, falling back to the legacy file
		// only when the unified file does not exist (matching Antigravity CLI).
		for _, name := range []string{"antigravity-oauth-token-unified", "antigravity-oauth-token"} {
			candidate := filepath.Join(profile, name)
			if _, statErr := os.Lstat(candidate); errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			m, err := requireFreshRegular(candidate, "/sandbox/home/.agy/antigravity-cli/"+name,
				"Antigravity subscription OAuth token file is missing under .agy/antigravity-cli; sign in on the host before running isolated dispatch")
			if err != nil {
				return nil, err
			}
			return []isolatedBindMount{m}, nil
		}
		return nil, withFailureKind(exitError(ExitTargetFailure,
			"Antigravity subscription OAuth token file is missing under .agy/antigravity-cli; sign in on the host before running isolated dispatch"), FailureKindAuthRequired)

	case AgentGrok:
		gEnv := grok.ConfigureEnvironmentForWorkspace(project.Root, workspaceRoot, baseEnv, project.Config.Agents.Grok, nil)
		dir, _ := clients.GetEnv(gEnv, "GROK_HOME")
		if dir == "" {
			dir = filepath.Join(project.Root, ".grok-config")
		}
		m, err := requireFreshRegular(filepath.Join(dir, "auth.json"), "/sandbox/home/.grok/auth.json",
			"Grok subscription credentials file (auth.json) is missing; sign in on the host before running isolated dispatch")
		if err != nil {
			return nil, err
		}
		return []isolatedBindMount{m}, nil

	case AgentMuse:
		xdg, _ := clients.GetEnv(baseEnv, config.EnvXDGConfigHome)
		if xdg == "" {
			if userHome == "" {
				return nil, withFailureKind(exitError(ExitTargetFailure, "Muse login file could not be located (HOME is unset)"), FailureKindAuthRequired)
			}
			xdg = filepath.Join(userHome, ".config")
		}
		m, err := requireFreshRegular(filepath.Join(xdg, "muse", "auth.json"), "/sandbox/home/.config/muse/auth.json",
			"Muse subscription credentials file (auth.json) is missing; sign in on the host before running isolated dispatch")
		if err != nil {
			return nil, err
		}
		return []isolatedBindMount{m}, nil

	default:
		return nil, exitError(ExitUsage, fmt.Sprintf("unsupported isolated dispatch provider %q", agent))
	}
}

func validateIsolatedAuthBytes(agent string, raw []byte, now time.Time) error {
	switch agent {
	case AgentClaude:
		return validateIsolatedClaudeAuth(raw, now)
	case AgentCodex:
		return validateIsolatedCodexAuth(raw, now)
	case AgentAntigravity:
		return validateIsolatedAntigravityAuth(raw, now)
	case AgentGrok:
		return validateIsolatedGrokAuth(raw, now)
	case AgentMuse:
		return validateIsolatedMuseAuth(raw, now)
	default:
		return exitError(ExitUsage, fmt.Sprintf("unsupported isolated dispatch provider %q", agent))
	}
}

func isolatedAuthExpiredError(agent string) error {
	return withFailureKind(exitError(ExitTargetFailure, fmt.Sprintf("%s subscription access token is expired or expiring soon; refresh or sign in on the host before running isolated dispatch", agent)), FailureKindAuthRequired)
}

func isolatedAuthInvalidError(agent string) error {
	return withFailureKind(exitError(ExitTargetFailure, fmt.Sprintf("%s subscription credentials file does not contain a valid subscription access token; sign in on the host before running isolated dispatch", agent)), FailureKindAuthRequired)
}

func checkIsolatedTokenFresh(agent string, exp *time.Time, now time.Time) error {
	if exp == nil {
		return isolatedAuthInvalidError(agent)
	}
	if !exp.After(now.Add(isolatedAuthMinRemaining)) {
		return isolatedAuthExpiredError(agent)
	}
	return nil
}

func hasJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func isEmptyJSONValue(raw json.RawMessage) bool {
	if !hasJSONValue(raw) {
		return true
	}
	var s string
	return json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) == ""
}

// resolveIsolatedTokenExpiry extracts an expiry from a provider timestamp field
// (failing when the field is present but malformed) or falls back to a JWT exp
// claim when the timestamp field is omitted.
func resolveIsolatedTokenExpiry(raw json.RawMessage, token string) (*time.Time, bool) {
	if hasJSONValue(raw) {
		exp := parseIsolatedTimestamp(raw)
		return exp, exp != nil
	}
	return parseIsolatedJWTExpiry(token), true
}

func validateIsolatedClaudeAuth(raw []byte, now time.Time) error {
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil {
		return isolatedAuthInvalidError(AgentClaude)
	}
	// The entire .credentials.json file is mounted read-only; reject unexpected
	// top-level keys or third-party MCP OAuth tokens so unrelated secrets never
	// enter the sandbox.
	for key := range top {
		if key != "claudeAiOauth" && key != "mcpOAuth" {
			return withFailureKind(exitError(ExitTargetFailure,
				fmt.Sprintf("Claude credentials file contains unexpected non-subscription entry %q; use a subscription-only CLAUDE_CONFIG_DIR before running isolated dispatch", key)), FailureKindAuthRequired)
		}
	}
	if mcpRaw, ok := top["mcpOAuth"]; ok && hasJSONValue(mcpRaw) {
		if err := validateIsolatedClaudeMCPOAuthEmpty(mcpRaw); err != nil {
			return err
		}
	}
	oauthRaw, ok := top["claudeAiOauth"]
	if !ok {
		return isolatedAuthInvalidError(AgentClaude)
	}
	var oauth struct {
		Access  string          `json:"accessToken"`
		Expires json.RawMessage `json:"expiresAt"`
	}
	if json.Unmarshal(oauthRaw, &oauth) != nil || strings.TrimSpace(oauth.Access) == "" {
		return isolatedAuthInvalidError(AgentClaude)
	}
	exp, ok := resolveIsolatedTokenExpiry(oauth.Expires, oauth.Access)
	if !ok {
		return isolatedAuthInvalidError(AgentClaude)
	}
	return checkIsolatedTokenFresh(AgentClaude, exp, now)
}

func validateIsolatedClaudeMCPOAuthEmpty(raw json.RawMessage) error {
	var entries map[string]map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return isolatedAuthInvalidError(AgentClaude)
	}
	for _, entry := range entries {
		for field, val := range entry {
			switch field {
			case "serverName", "clientId", "scope", "expiresAt":
				continue
			case "serverUrl", "issuer", "redirectUri", "discoveryState":
				if isolatedDiscoveryValueHasCredentials(val) {
					return withFailureKind(exitError(ExitTargetFailure,
						"Claude credentials file contains credential-bearing MCP discovery URLs; use a subscription-only CLAUDE_CONFIG_DIR or remove credential-bearing MCP entries before running isolated dispatch"), FailureKindAuthRequired)
				}
			default:
				if !isEmptyJSONValue(val) {
					return withFailureKind(exitError(ExitTargetFailure,
						"Claude credentials file contains third-party MCP OAuth credentials; use a subscription-only CLAUDE_CONFIG_DIR or sign out of MCP OAuth servers before running isolated dispatch"), FailureKindAuthRequired)
				}
			}
		}
	}
	return nil
}

func isolatedDiscoveryValueHasCredentials(raw json.RawMessage) bool {
	if !hasJSONValue(raw) {
		return false
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return isolatedURLHasCredentials(s)
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) == nil {
		for _, val := range obj {
			if isolatedDiscoveryValueHasCredentials(val) {
				return true
			}
		}
		return false
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) == nil {
		for _, item := range list {
			if isolatedDiscoveryValueHasCredentials(item) {
				return true
			}
		}
	}
	return false
}

func isolatedURLHasCredentials(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	if hasIsolatedURLUserinfo(trimmed) {
		return true
	}
	if _, found := envref.LiteralSecretQueryKey(trimmed); found {
		return true
	}
	if _, frag, hasFrag := strings.Cut(trimmed, "#"); hasFrag && strings.Contains(frag, "=") {
		if _, found := envref.LiteralSecretQueryKey("https://example.invalid/?" + frag); found {
			return true
		}
	}
	return false
}

func hasIsolatedURLUserinfo(rawURL string) bool {
	rest, ok := strings.CutPrefix(rawURL, "//")
	if !ok {
		_, rest, ok = strings.Cut(rawURL, "://")
		if !ok {
			return false
		}
	}
	authority := rest
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		authority = rest[:end]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return false
	}
	return strings.TrimSpace(authority[:at]) != ""
}

func validateIsolatedCodexAuth(raw []byte, now time.Time) error {
	var data struct {
		Mode   string `json:"auth_mode"`
		APIKey string `json:"OPENAI_API_KEY"`
		Tokens struct {
			Access string `json:"access_token"`
		} `json:"tokens"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return isolatedAuthInvalidError(AgentCodex)
	}
	// Reject any auth.json carrying an API key (including legacy mixed files
	// with omitted auth_mode) so isolated subscription jobs never mount an
	// unrelated API key into the sandbox.
	if strings.TrimSpace(data.APIKey) != "" {
		return isolatedAuthInvalidError(AgentCodex)
	}
	switch data.Mode {
	case "", "chatgpt", "chatgptAuthTokens", "chatgpt_auth_tokens":
	default:
		return isolatedAuthInvalidError(AgentCodex)
	}
	if strings.TrimSpace(data.Tokens.Access) == "" {
		return isolatedAuthInvalidError(AgentCodex)
	}
	return checkIsolatedTokenFresh(AgentCodex, parseIsolatedJWTExpiry(data.Tokens.Access), now)
}

func validateIsolatedAntigravityAuth(raw []byte, now time.Time) error {
	var data struct {
		Method string `json:"auth_method"`
		Token  struct {
			Access  string          `json:"access_token"`
			Expires json.RawMessage `json:"expiry"`
		} `json:"token"`
	}
	if json.Unmarshal(raw, &data) != nil || data.Method != "consumer" || strings.TrimSpace(data.Token.Access) == "" {
		return isolatedAuthInvalidError(AgentAntigravity)
	}
	exp, ok := resolveIsolatedTokenExpiry(data.Token.Expires, data.Token.Access)
	if !ok {
		return isolatedAuthInvalidError(AgentAntigravity)
	}
	return checkIsolatedTokenFresh(AgentAntigravity, exp, now)
}

func validateIsolatedGrokAuth(raw []byte, now time.Time) error {
	type grokEntry struct {
		Key      string          `json:"key"`
		Mode     string          `json:"auth_mode"`
		Issuer   string          `json:"oidc_issuer"`
		ClientID string          `json:"oidc_client_id"`
		Expires  json.RawMessage `json:"expires_at"`
	}
	var entries map[string]grokEntry
	// The entire auth.json file is mounted read-only, so require exactly one
	// unambiguous, internally consistent first-party OIDC subscription slot and
	// reject files carrying additional API keys, issuers, or accounts.
	if json.Unmarshal(raw, &entries) != nil || len(entries) != 1 {
		return isolatedAuthInvalidError(AgentGrok)
	}
	for slot, entry := range entries {
		issuer, clientID, ok := strings.Cut(slot, "::")
		if !ok || issuer != isolatedGrokOIDCIssuer || clientID == "" {
			return isolatedAuthInvalidError(AgentGrok)
		}
		if entry.Mode != "oidc" || strings.TrimSpace(entry.Key) == "" {
			return isolatedAuthInvalidError(AgentGrok)
		}
		if entry.Issuer != "" && strings.TrimRight(entry.Issuer, "/") != isolatedGrokOIDCIssuer {
			return isolatedAuthInvalidError(AgentGrok)
		}
		if entry.ClientID != "" && entry.ClientID != clientID {
			return isolatedAuthInvalidError(AgentGrok)
		}
		exp, ok := resolveIsolatedTokenExpiry(entry.Expires, entry.Key)
		if !ok {
			return isolatedAuthInvalidError(AgentGrok)
		}
		return checkIsolatedTokenFresh(AgentGrok, exp, now)
	}
	return isolatedAuthInvalidError(AgentGrok)
}

func validateIsolatedMuseAuth(raw []byte, now time.Time) error {
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil {
		return isolatedAuthInvalidError(AgentMuse)
	}
	for key := range top {
		if key != "providers" && key != "schema_version" {
			return withFailureKind(exitError(ExitTargetFailure,
				fmt.Sprintf("Muse credentials file contains unexpected non-subscription entry %q; isolate only the Meta subscription login before running isolated dispatch", key)), FailureKindAuthRequired)
		}
	}
	var providers map[string]json.RawMessage
	if json.Unmarshal(top["providers"], &providers) != nil || len(providers) != 1 {
		return withFailureKind(exitError(ExitTargetFailure,
			"Muse credentials file must contain only the providers.meta subscription login before running isolated dispatch"), FailureKindAuthRequired)
	}
	metaRaw, ok := providers["meta"]
	if !ok {
		return withFailureKind(exitError(ExitTargetFailure,
			"Muse credentials file must contain only the providers.meta subscription login before running isolated dispatch"), FailureKindAuthRequired)
	}
	var meta struct {
		Access    string          `json:"access_token"`
		Refresh   string          `json:"refresh_token"`
		Mechanism string          `json:"mechanism"`
		Storage   string          `json:"storage"`
		Expires   json.RawMessage `json:"expires_at"`
	}
	if json.Unmarshal(metaRaw, &meta) != nil {
		return isolatedAuthInvalidError(AgentMuse)
	}
	if meta.Mechanism != "oauth" || meta.Storage == "keychain" || strings.TrimSpace(meta.Access) == "" {
		return isolatedAuthInvalidError(AgentMuse)
	}
	exp, ok := resolveIsolatedTokenExpiry(meta.Expires, meta.Access)
	if !ok {
		return isolatedAuthInvalidError(AgentMuse)
	}
	// Native file-backed Muse OAuth logins without a refresh_token store an
	// opaque bearer token with no local expires_at and cannot rotate a host
	// refresh token. Refreshable logins or files supplying expires_at still
	// require verifiable freshness.
	if exp == nil && strings.TrimSpace(meta.Refresh) == "" {
		return nil
	}
	return checkIsolatedTokenFresh(AgentMuse, exp, now)
}

func parseIsolatedJWTExpiry(token string) *time.Time {
	_, rest, ok := strings.Cut(token, ".")
	payload, _, end := strings.Cut(rest, ".")
	if !ok || !end {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Exp <= 0 {
		return nil
	}
	t := time.Unix(claims.Exp, 0).UTC()
	return &t
}

func parseIsolatedTimestamp(raw json.RawMessage) *time.Time {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var text string
	if json.Unmarshal(trimmed, &text) == nil {
		text = strings.TrimSpace(text)
		if text == "" {
			return nil
		}
		if t, err := time.Parse(time.RFC3339Nano, text); err == nil {
			u := t.UTC()
			return &u
		}
		return nil
	}
	var num float64
	if json.Unmarshal(trimmed, &num) == nil && !math.IsNaN(num) && !math.IsInf(num, 0) && num > 0 {
		if num >= 1e12 {
			t := time.UnixMilli(int64(num)).UTC()
			return &t
		}
		t := time.Unix(int64(num), 0).UTC()
		return &t
	}
	return nil
}

func hostHomeDir(env []string) string {
	if h, ok := clients.GetEnv(env, envHome); ok && strings.TrimSpace(h) != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

func isolatedSessionDir(root, name string) (string, error) {
	if !validDispatchName(name) {
		return "", exitError(ExitUsage, fmt.Sprintf("invalid dispatch name %q", name))
	}
	return filepath.Join(dispatchStatePath(root), name+".isolated"), nil
}

func removeIsolatedSessionState(root, name string) error {
	if name == "" || !validDispatchName(name) {
		return nil
	}
	dir, err := isolatedSessionDir(root, name)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return wrapExitError(ExitConfig, "remove isolated dispatch session state", err)
	}
	return nil
}

func removeIsolatedRunRuntime(runDir string) error {
	if strings.TrimSpace(runDir) == "" {
		return nil
	}
	dir := filepath.Join(runDir, isolatedRunDirName)
	var errs []error
	markerPath := filepath.Join(dir, isolatedSockDirMarker)
	if raw, err := os.ReadFile(markerPath); err == nil { // #nosec G304 -- marker is inside Agent Layer-owned run directory.
		sockDir := filepath.Clean(strings.TrimSpace(string(raw)))
		if sockDir != "" && filepath.Dir(sockDir) == filepath.Clean(os.TempDir()) && strings.HasPrefix(filepath.Base(sockDir), "al-iso-") {
			if rmErr := os.RemoveAll(sockDir); rmErr != nil { // #nosec G703 -- constrained to os.TempDir()/al-iso-* created by Agent Layer.
				errs = append(errs, wrapExitError(ExitConfig, "remove isolated dispatch socket directory", rmErr))
			}
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		errs = append(errs, wrapExitError(ExitConfig, "remove isolated dispatch runtime directory", err))
	}
	return errors.Join(errs...)
}
