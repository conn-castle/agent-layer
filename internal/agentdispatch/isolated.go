package agentdispatch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/quota"
)

const (
	isolatedExecSubcommand        = "__dispatch-isolated-exec"
	isolatedMCPBridgeSubcommand   = "__dispatch-isolated-mcp-bridge"
	isolatedRunDirName            = "isolated"
	isolatedSockDirMarker         = "sockdir.path"
	isolatedBwrapBinary           = "bwrap"
	isolatedBwrapProbeTimeout     = 5 * time.Second
	isolatedMaxSkillBytes         = 64 * 1024
	isolatedMaxTotalSkillBytes    = 256 * 1024
	isolatedAuthProjectedMaxBytes = 32 * 1024
	isolatedAuthMinRemaining      = 2 * time.Minute
	sandboxCACertPath             = "/etc/ssl/certs/ca-certificates.crt"
	sandboxRHELCACertPath         = "/etc/pki/tls/certs/ca-bundle.crt"
	isolatedMuseBlockedReason     = "isolated mode for muse is blocked until live authenticated tool-call and continuation verification completes"
	jsonClientInfoKey             = "clientInfo"
	jsonCapabilitiesKey           = "capabilities"
	jsonCWDKey                    = "cwd"
	jsonInputTextType             = "inputText"
	flagStdio                     = "--stdio"
	flagJSON                      = "--json"
	flagSock                      = "--sock"
	bwrapSetenvFlag               = "--setenv"
	bwrapUnshareAllFlag           = "--unshare-all"
	bwrapDieWithParentFlag        = "--die-with-parent"
	bwrapClearenvFlag             = "--clearenv"
	isolatedHostPathEnv           = "PATH=/usr/bin:/bin"
	isolatedHostLangEnv           = "LANG=C.UTF-8"
	sandboxBinDir                 = "/opt/bin"
	sandboxTmpDir                 = "/tmp"
	sandboxLangValue              = "C.UTF-8"
	envPath                       = "PATH"
	envLang                       = "LANG"
	envTmpDir                     = "TMPDIR"
	tomlEnabledFalse              = "enabled = false"
	jsonArgsKey                   = "args"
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
	probeFD, err := newIsolatedDataPipe([]byte("{}"))
	if err != nil {
		return fmt.Errorf("prepare Bubblewrap --ro-bind-data probe pipe: %w", err)
	}
	defer func() { _ = probeFD.Close() }()
	args := []string{
		bwrapUnshareAllFlag,
		bwrapDieWithParentFlag,
		bwrapClearenvFlag,
	}
	args = appendBwrapRuntimeLibMounts(args)
	args = append(args,
		"--tmpfs", sandboxTmpDir,
		"--ro-bind-data", "3", sandboxTmpDir+"/probe",
		"--ro-bind", trueBin, "/bin/true",
		"/bin/true",
	)
	cmd := exec.CommandContext(probeCtx, bwrapPath, args...) // #nosec G204 -- bwrapPath resolved from LookPath with fixed probe args.
	cmd.Dir = "/"
	cmd.Env = []string{isolatedHostPathEnv, isolatedHostLangEnv}
	cmd.ExtraFiles = []*os.File{probeFD}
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

// newIsolatedDataPipe returns an in-memory OS pipe read-end containing data
// suitable for Bubblewrap --ro-bind-data. No bytes are ever written to disk.
func newIsolatedDataPipe(data []byte) (*os.File, error) {
	if len(data) > isolatedAuthProjectedMaxBytes {
		return nil, exitError(ExitConfig, fmt.Sprintf("projected isolated credential exceeds %d bytes", isolatedAuthProjectedMaxBytes))
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, wrapExitError(ExitConfig, "create isolated credential pipe", err)
	}
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		_ = r.Close()
		return nil, wrapExitError(ExitConfig, "write isolated credential pipe", err)
	}
	if err := w.Close(); err != nil {
		_ = r.Close()
		return nil, wrapExitError(ExitConfig, "close isolated credential pipe writer", err)
	}
	return r, nil
}

// closeFiles closes each non-nil file handle, ignoring close errors.
func closeFiles(files []*os.File) {
	for _, f := range files {
		if f != nil {
			_ = f.Close()
		}
	}
}

// buildIsolatedMuseServeArgs builds Bubblewrap arguments for running local
// `muse serve` recovery queries inside the isolated session home with zero
// network and zero credentials.
func buildIsolatedMuseServeArgs(providerBin, homeDir string) []string {
	sandboxBin := sandboxBinDir + "/" + AgentMuse
	args := []string{
		bwrapUnshareAllFlag,
		bwrapDieWithParentFlag,
		bwrapClearenvFlag,
		bwrapSetenvFlag, envPath, sandboxBinDir,
		bwrapSetenvFlag, envHome, sandboxHomeDir,
		bwrapSetenvFlag, "XDG_CONFIG_HOME", sandboxHomeDir + "/.config",
		bwrapSetenvFlag, "XDG_DATA_HOME", sandboxHomeDir + "/.local/share",
		bwrapSetenvFlag, "XDG_STATE_HOME", sandboxHomeDir + "/.local/state",
		bwrapSetenvFlag, "XDG_CACHE_HOME", sandboxHomeDir + "/.cache",
		bwrapSetenvFlag, envTmpDir, sandboxTmpDir,
		bwrapSetenvFlag, envLang, sandboxLangValue,
		bwrapSetenvFlag, "MUSE_NO_AUTO_UPDATE", "1",
	}
	args = appendBwrapRuntimeLibMounts(args)
	args = append(args,
		"--ro-bind", providerBin, sandboxBin,
		"--bind", homeDir, sandboxHomeDir,
		"--tmpfs", sandboxWorkDir,
		"--tmpfs", sandboxTmpDir,
		"--proc", "/proc",
		"--dev", "/dev",
		"--chdir", sandboxWorkDir,
		sandboxBin, "serve",
	)
	return args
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
	sandboxBin := sandboxBinDir + "/" + agent
	args := []string{
		bwrapUnshareAllFlag,
		bwrapDieWithParentFlag,
		bwrapClearenvFlag,
		bwrapSetenvFlag, envPath, sandboxBinDir,
		bwrapSetenvFlag, envHome, sandboxHomeDir,
		bwrapSetenvFlag, envTmpDir, sandboxTmpDir,
		bwrapSetenvFlag, envLang, sandboxLangValue,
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

// resolveIsolatedAuthProjection projects ONLY the selected provider's existing
// subscription access credential into memory for Bubblewrap --ro-bind-data.
// Unrelated host secrets, third-party MCP OAuth entries, API keys, and refresh
// tokens are excluded by construction; missing, invalid, or expiring
// credentials fail closed with FailureKindAuthRequired.
func resolveIsolatedAuthProjection(agent string, project *config.ProjectConfig, hostEnv []string) (quota.IsolatedAuthProjection, error) {
	if project == nil {
		return quota.IsolatedAuthProjection{}, exitError(ExitConfig, "project configuration is required to resolve isolated provider auth")
	}
	proj, err := quota.ProjectIsolatedSubscriptionAuth(agent, project, hostEnv, isolatedAuthMinRemaining, isolatedNowFunc())
	if err != nil {
		return quota.IsolatedAuthProjection{}, withFailureKind(exitError(ExitTargetFailure, err.Error()), FailureKindAuthRequired)
	}
	return proj, nil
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
