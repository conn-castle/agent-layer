package agentdispatch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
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
	isolatedMuseBlockedReason   = "isolated mode for muse is blocked until live authenticated tool-call and continuation verification completes"
	jsonClientInfoKey           = "clientInfo"
	jsonCapabilitiesKey         = "capabilities"
	jsonCWDKey                  = "cwd"
	jsonInputTextType           = "inputText"
	flagStdio                   = "--stdio"
	flagJSON                    = "--json"
	flagSock                    = "--sock"
	bwrapSetenvFlag             = "--setenv"
	tomlEnabledFalse            = "enabled = false"
	jsonArgsKey                 = "args"
)

// Test seams for isolated sandbox probing and platform/Muse gates. Production
// keeps isolatedMuseEnabled=false so Muse fails closed in isolated mode until
// live verification succeeds after quota reset.
var (
	isolatedGOOS        = runtime.GOOS
	isolatedMuseEnabled = false
	probeBwrapFunc      = probeBwrapSupport
)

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

func effectiveSessionSandbox(sandbox string) string {
	if sandbox == SandboxIsolated {
		return SandboxIsolated
	}
	return SandboxHost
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

func probeBwrapSupport(ctx context.Context, bwrapPath string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, isolatedBwrapProbeTimeout)
	defer cancel()
	args := []string{
		"--unshare-all",
		"--die-with-parent",
		"--clearenv",
		"--ro-bind", "/usr", "/usr",
		"--symlink", "usr/lib", "/lib",
		"--symlink", "usr/bin", "/bin",
	}
	if _, err := os.Lstat("/lib64"); err == nil {
		args = append(args, "--symlink", "usr/lib64", "/lib64")
	}
	args = append(args, "/bin/true")
	cmd := exec.CommandContext(probeCtx, bwrapPath, args...) // #nosec G204 -- bwrapPath resolved from LookPath with fixed probe args.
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
// file(s) required by the selected provider on the host. No credentials are
// copied, modified, or written into evidence; missing credentials fail closed
// with FailureKindAuthRequired.
func resolveIsolatedAuthMounts(agent string, project *config.ProjectConfig, hostEnv []string) ([]isolatedBindMount, error) {
	if project == nil {
		return nil, exitError(ExitConfig, "project configuration is required to resolve isolated provider auth")
	}
	workspaceRoot := project.EffectiveWorkspaceRoot()
	baseEnv := clients.BuildEnv(hostEnv, project.Env, nil)
	userHome := hostHomeDir(baseEnv)

	requireRegular := func(hostPath, sandboxPath, missingMsg string) (isolatedBindMount, error) {
		f, err := fsutil.OpenRegularFile(hostPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return isolatedBindMount{}, withFailureKind(exitError(ExitTargetFailure, missingMsg), FailureKindAuthRequired)
			}
			return isolatedBindMount{}, withFailureKind(wrapExitError(ExitTargetFailure, fmt.Sprintf("read %s auth file %s", agent, hostPath), err), FailureKindAuthRequired)
		}
		_ = f.Close()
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
		m, err := requireRegular(filepath.Join(dir, ".credentials.json"), "/sandbox/home/.claude-config/.credentials.json",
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
		m, err := requireRegular(filepath.Join(dir, "auth.json"), "/sandbox/home/.codex/auth.json",
			"Codex file-based subscription auth (auth.json) is missing; sign in with file credential storage on the host before running isolated dispatch")
		if err != nil {
			return nil, err
		}
		return []isolatedBindMount{m}, nil

	case AgentAntigravity:
		profile := filepath.Join(project.Root, ".agy", "antigravity-cli")
		var mounts []isolatedBindMount
		for _, name := range []string{"antigravity-oauth-token-unified", "antigravity-oauth-token"} {
			candidate := filepath.Join(profile, name)
			if m, err := requireRegular(candidate, "/sandbox/home/.agy/antigravity-cli/"+name, ""); err == nil {
				mounts = append(mounts, m)
			}
		}
		if len(mounts) == 0 {
			return nil, withFailureKind(exitError(ExitTargetFailure,
				"Antigravity subscription OAuth token file is missing under .agy/antigravity-cli; sign in on the host before running isolated dispatch"), FailureKindAuthRequired)
		}
		return mounts, nil

	case AgentGrok:
		gEnv := grok.ConfigureEnvironmentForWorkspace(project.Root, workspaceRoot, baseEnv, project.Config.Agents.Grok, nil)
		dir, _ := clients.GetEnv(gEnv, "GROK_HOME")
		if dir == "" {
			dir = filepath.Join(project.Root, ".grok-config")
		}
		m, err := requireRegular(filepath.Join(dir, "auth.json"), "/sandbox/home/.grok/auth.json",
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
		m, err := requireRegular(filepath.Join(xdg, "muse", "auth.json"), "/sandbox/home/.config/muse/auth.json",
			"Muse subscription credentials file (auth.json) is missing; sign in on the host before running isolated dispatch")
		if err != nil {
			return nil, err
		}
		return []isolatedBindMount{m}, nil

	default:
		return nil, exitError(ExitUsage, fmt.Sprintf("unsupported isolated dispatch provider %q", agent))
	}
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
