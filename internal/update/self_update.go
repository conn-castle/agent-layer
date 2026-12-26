package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/version"
)

const (
	agentLayerFormulaName     = "agent-layer"
	homebrewAgentLayerFormula = "conn-castle/tap/agent-layer"
	homebrewBinaryName        = "brew"
	installedBinDir           = "bin"
	unknownCLIVersion         = "unknown"
	updateInstallerMaxBytes   = 1 << 20

	// Keep these consistent with versiondispatch's environment contract. That
	// package imports update, so importing it here would create a cycle.
	envShimActive                       = "AL_SHIM_ACTIVE"
	envDevelopmentSourceRoot            = "AL_DEV_SOURCE_ROOT"
	envDevelopmentBypassVersionDispatch = "AL_DEV_BYPASS_VERSION_DISPATCH" //nolint:gosec // Environment key, not a credential.
)

// SelfUpdater updates the installed CLI. The zero value uses the running
// executable and the official release endpoint with a 30-second timeout.
type SelfUpdater struct {
	Executable func() (string, error)
	HTTPClient *http.Client
}

// Run upgrades through Homebrew or the official installer and reports the result.
func (u SelfUpdater) Run(ctx context.Context, currentVersion string, stdin io.Reader, stdout, stderr io.Writer) error {
	if version.IsDev(currentVersion) {
		return errors.New(messages.UpdateDevBuildUnsupported)
	}

	if u.Executable == nil {
		u.Executable = os.Executable
	}
	executable, err := u.Executable()
	if err != nil {
		return fmt.Errorf(messages.UpdateResolveExecutableErrFmt, err)
	}
	resolvedExecutable, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return fmt.Errorf(messages.UpdateResolveExecutableLinkErrFmt, err)
	}

	homebrew, err := detectHomebrewInstallation(ctx, resolvedExecutable)
	if err != nil {
		return err
	}
	versionProbe := executable
	if homebrew != nil {
		// On Linux, os.Executable already resolves to the pre-upgrade keg,
		// which brew upgrade removes or leaves at the old version. The formula
		// prefix is Homebrew's opt link, which the upgrade repoints to the new keg.
		versionProbe = filepath.Join(homebrew.formulaPrefix, installedBinDir, "al")
		_, _ = fmt.Fprintln(stdout, messages.UpdateHomebrewStart)
		// Keep Homebrew in the foreground group so terminal prompts can read stdin.
		brew := exec.CommandContext(ctx, homebrew.brew, "upgrade", homebrewAgentLayerFormula) //nolint:gosec // Resolved Homebrew path and fixed formula.
		brew.Stdin, brew.Stdout, brew.Stderr = stdin, stdout, stderr
		if err := brew.Run(); err != nil {
			return fmt.Errorf(messages.UpdateHomebrewRunErrFmt, err)
		}
	} else {
		if filepath.Base(resolvedExecutable) != "al" || filepath.Base(filepath.Dir(resolvedExecutable)) != installedBinDir {
			if strings.TrimSpace(os.Getenv(envShimActive)) != "" {
				return errors.New(messages.UpdateDispatchedCLIUnsupported)
			}
			return fmt.Errorf(messages.UpdateScriptLayoutErrFmt, resolvedExecutable)
		}
		prefix := filepath.Dir(filepath.Dir(resolvedExecutable))
		_, _ = fmt.Fprintf(stdout, messages.UpdateScriptStartFmt, prefix)
		installerPath, err := u.downloadUpdateInstaller(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(installerPath) }() // #nosec G703 -- temporary script created by downloadUpdateInstaller.
		if err := runDetachedInstaller(ctx, stdout, stderr, installerPath, "--prefix", prefix, "--no-completions"); err != nil {
			return fmt.Errorf(messages.UpdateScriptRunErrFmt, err)
		}
	}

	fromVersion := FormatCLIVersion(currentVersion)
	toVersion := unknownCLIVersion
	installed, err := readUpdatedCLIVersion(ctx, versionProbe)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, messages.UpdateInstalledVersionWarnFmt, err)
	} else {
		toVersion = FormatCLIVersion(installed)
	}
	_, _ = fmt.Fprintf(stdout, messages.UpdateCompleteFmt, fromVersion, toVersion)
	return nil
}

// runDetachedInstaller keeps the group leader unreaped until cancellation
// signaling finishes. Bash gets a SIGTERM grace period to run the installer's
// EXIT trap before SIGKILL escalation.
func runDetachedInstaller(ctx context.Context, stdout, stderr io.Writer, args ...string) (resultErr error) {
	// The detached installer no longer receives the terminal's HUP or QUIT.
	signals := []os.Signal{syscall.SIGQUIT}
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(ctx, signals...)
	defer stop()
	if err := ctx.Err(); err != nil {
		return err
	}
	release, err := ownedprocess.RetainChildProcesses()
	if err != nil {
		return err
	}
	defer func() {
		if err := release(); err != nil {
			resultErr = errors.Join(resultErr, err)
		}
	}()

	command := exec.Command("bash", args...) //nolint:gosec,noctx // Fixed installer command; cancellation owns the unreaped process group below.
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	output := &installerOutputGuard{}
	command.Stdout = output.wrap(stdout)
	command.Stderr = output.wrap(stderr)

	exited := make(chan os.Signal, 1)
	signal.Notify(exited, syscall.SIGCHLD)
	defer signal.Stop(exited)

	if err := command.Start(); err != nil {
		return err
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var shutdownErr error
	failures := 0
	for {
		// Even an exited leader reserves its ID until the entire group stops.
		stopped, err := ownedprocess.GroupStopped(command.Process.Pid)
		exitCh := exited
		if err == nil {
			failures = 0
		} else {
			failures++
			exitCh = nil // Pace observation retries even during a burst of SIGCHLD.
			if failures < 3 {
				err = nil
			}
		}
		if ctx.Err() != nil || err != nil {
			shutdownErr = errors.Join(ctx.Err(), err, ownedprocess.TerminateGroup(command.Process))
			break
		}
		if stopped {
			break
		}
		select {
		case <-ctx.Done():
		case <-exitCh:
		case <-ticker.C:
		}
	}

	// All signaling precedes Wait: no timer can later hit a reused process group.
	// Bound shutdown, but let normal completion drain slow terminal output.
	var timeout <-chan time.Time
	canceled := ctx.Done()
	if shutdownErr != nil {
		command.WaitDelay = time.Second
		timeout = time.After(2 * time.Second)
		canceled = nil
	}

	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	defer output.stopped.Store(true)

	select {
	case err := <-done:
		if shutdownErr == nil {
			return err
		}
		if err != nil {
			// Cancellation stays a CLI error (exit 1), rather than exposing the
			// installer's TERM trap status as the CLI's normal command exit.
			return fmt.Errorf("%w: %v", shutdownErr, err)
		}
		return shutdownErr
	case <-canceled:
		// The group was already stopped before Wait; never signal after reaping.
		return ctx.Err()
	case <-timeout:
		return errors.Join(shutdownErr, errors.New("update command did not finish reaping within shutdown allowance"))
	}
}

type installerOutputGuard struct {
	sync.Mutex
	stopped atomic.Bool
}

type installerOutputWriter struct {
	*installerOutputGuard
	writer io.Writer
}

func (g *installerOutputGuard) wrap(writer io.Writer) io.Writer {
	if writer == nil {
		return nil
	}
	// Terminal writes must come from the foreground parent, even with TOSTOP.
	if file, direct := writer.(*os.File); direct && !term.IsTerminal(int(file.Fd())) { //nolint:gosec // Unix file descriptors are small non-negative ints.
		return writer
	}
	return &installerOutputWriter{g, writer}
}

func (w *installerOutputWriter) Write(data []byte) (int, error) {
	w.Lock()
	defer w.Unlock()
	if w.stopped.Load() {
		return len(data), nil
	}
	// Serialize destination writes, but stopping never waits on this mutex.
	// An arbitrary writer's already-started Write cannot be interrupted.
	return w.writer.Write(data)
}

func readUpdatedCLIVersion(ctx context.Context, executable string) (string, error) {
	installed, err := readInstalledCLIVersion(ctx, executable)
	if err == nil {
		return installed, nil
	}
	resolved, resolveErr := filepath.EvalSymlinks(executable)
	if resolveErr != nil || resolved == "" || resolved == executable {
		return "", err
	}
	installed, resolvedErr := readInstalledCLIVersion(ctx, resolved)
	if resolvedErr != nil {
		return "", err
	}
	return installed, nil
}

func readInstalledCLIVersion(ctx context.Context, executable string) (string, error) {
	command := exec.CommandContext(ctx, executable, "--version") //nolint:gosec // executable is the running CLI's installation path.
	// The version probe must inspect the installed binary itself. A normal
	// `al --version` inside a repository can dispatch to its pinned CLI.
	// Clear inherited source-root scoping so this probe bypasses every repo pin.
	command.Env = append(os.Environ(),
		envDevelopmentSourceRoot+"=",
		envDevelopmentBypassVersionDispatch+"=1",
	)
	output, err := command.Output()
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return "", commandOutputError(err, []byte(fmt.Sprintf("%s\n%s", output, exitErr.Stderr)))
		}
		return "", err
	}
	line := strings.TrimSpace(strings.SplitN(string(output), "\n", 2)[0])
	if line == "" {
		return "", errors.New(messages.UpdateInstalledVersionEmpty)
	}
	token := strings.Fields(line)[0]
	if _, err := version.Normalize(token); err != nil {
		return "", fmt.Errorf(messages.UpdateInstalledVersionInvalidFmt, line, err)
	}
	return line, nil
}

// FormatCLIVersion formats a raw CLI or pin version string for display
// ("vX.Y.Z" for release versions, "dev" for dev builds, "unknown" when empty).
func FormatCLIVersion(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return unknownCLIVersion
	}
	token := trimmed
	if idx := strings.IndexAny(trimmed, " \t("); idx >= 0 {
		token = trimmed[:idx]
	}
	if version.IsDev(token) {
		return token
	}
	normalized, err := version.Normalize(token)
	if err != nil {
		return trimmed
	}
	return "v" + normalized
}

type homebrewInstallation struct {
	brew          string
	formulaPrefix string
}

// detectHomebrewInstallation returns nil when executable does not belong to the
// active agent-layer keg.
func detectHomebrewInstallation(ctx context.Context, executable string) (*homebrewInstallation, error) {
	brew, managed := homebrewExecutableFor(executable)
	var err error
	if brew == "" {
		brew, err = exec.LookPath(homebrewBinaryName)
	}
	var prefix, resolved string
	if err == nil {
		prefix, err = homebrewFormulaPrefix(ctx, brew)
	}
	if err == nil {
		resolved, err = filepath.EvalSymlinks(prefix)
	}
	if err != nil {
		if managed {
			return nil, fmt.Errorf(messages.UpdateHomebrewPrefixErrFmt, err)
		}
		return nil, nil
	}
	if pathWithin(executable, resolved) {
		return &homebrewInstallation{brew: brew, formulaPrefix: prefix}, nil
	}
	if managed {
		return nil, errors.New(messages.UpdateHomebrewOwnershipMismatch)
	}
	return nil, nil
}

func homebrewFormulaPrefix(ctx context.Context, brew string) (string, error) {
	// Keep Homebrew's stderr progress out of the path, but retain it on failure.
	output, err := exec.CommandContext(ctx, brew, "--prefix", homebrewAgentLayerFormula).Output() //nolint:gosec // Resolved Homebrew path and fixed formula.
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return "", commandOutputError(err, exitErr.Stderr)
	}
	if err != nil {
		return "", err
	}
	// Homebrew may print API download progress, including carriage-return
	// redraws, or notices around the path on stdout.
	lines := strings.FieldsFunc(string(output), func(r rune) bool { return r == '\n' || r == '\r' })
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); filepath.IsAbs(line) {
			return line, nil
		}
	}
	// Empty output is malformed too, so a Cellar binary never falls through
	// to the script installer.
	return "", fmt.Errorf(messages.UpdateHomebrewPrefixMalformedFmt, strings.TrimSpace(string(output)))
}

// A custom cellar is managed even when HOMEBREW_PREFIX is unset and brew
// must be located on PATH.
func homebrewExecutableFor(executable string) (brew string, managed bool) {
	for directory := filepath.Dir(filepath.Clean(executable)); ; directory = filepath.Dir(directory) {
		parent := filepath.Dir(directory)
		if filepath.Base(directory) == agentLayerFormulaName && filepath.Base(parent) == "Cellar" {
			return filepath.Join(filepath.Dir(parent), installedBinDir, homebrewBinaryName), true
		}
		if parent == directory {
			break
		}
	}

	cellar := strings.TrimSpace(os.Getenv("HOMEBREW_CELLAR"))
	prefix := strings.TrimSpace(os.Getenv("HOMEBREW_PREFIX"))
	if cellar != "" && pathWithin(executable, filepath.Join(cellar, agentLayerFormulaName)) {
		if prefix == "" {
			return "", true
		}
		return filepath.Join(prefix, installedBinDir, homebrewBinaryName), true
	}
	return "", false
}

func commandOutputError(err error, output []byte) error {
	detail := strings.TrimSpace(string(output))
	if detail == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, detail)
}

func pathWithin(path, root string) bool {
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	return relative != ".." && relative != "." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func (u SelfUpdater) downloadUpdateInstaller(ctx context.Context) (string, error) {
	url := ReleasesBaseURL + "/latest/download/al-install.sh"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf(messages.UpdateInstallerRequestErrFmt, err)
	}
	request.Header.Set("User-Agent", "agent-layer")
	if u.HTTPClient == nil {
		u.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	response, err := u.HTTPClient.Do(request) //nolint:gosec // The URL is the fixed official Agent Layer release endpoint.
	if err != nil {
		return "", fmt.Errorf(messages.UpdateInstallerDownloadErrFmt, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf(messages.UpdateInstallerStatusErrFmt, response.Status)
	}

	temporary, err := os.CreateTemp("", "agent-layer-update-*.sh")
	if err != nil {
		return "", fmt.Errorf(messages.UpdateInstallerTempErrFmt, err)
	}
	written, copyErr := io.Copy(temporary, io.LimitReader(response.Body, updateInstallerMaxBytes+1))
	closeErr := temporary.Close()
	switch {
	case copyErr != nil:
		err = fmt.Errorf(messages.UpdateInstallerWriteErrFmt, copyErr)
	case written > updateInstallerMaxBytes:
		err = errors.New(messages.UpdateInstallerTooLarge)
	case closeErr != nil:
		err = fmt.Errorf(messages.UpdateInstallerCloseErrFmt, closeErr)
	default:
		return temporary.Name(), nil
	}
	_ = os.Remove(temporary.Name()) // #nosec G703 -- CreateTemp-generated path.
	return "", err
}
