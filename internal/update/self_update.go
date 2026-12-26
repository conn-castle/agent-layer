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
	homebrewCellarDir         = "Cellar"
	installedBinaryName       = "al"
	installedBinDir           = "bin"
	installerCommandName      = "bash"
	unknownCLIVersion         = "unknown"
	updateInstallerMaxBytes   = 1 << 20
	selfUpdateHTTPTimeout     = 30 * time.Second

	installerGracePeriod   = time.Second
	installerStopTimeout   = time.Second
	installerReapWaitDelay = time.Second
	installerReapTimeout   = 2 * time.Second
	installerPollInterval  = 100 * time.Millisecond

	// Keep these consistent with versiondispatch's environment contract. That
	// package imports update, so importing it here would create a cycle.
	envShimActive                       = "AL_SHIM_ACTIVE"
	envDevelopmentSourceRoot            = "AL_DEV_SOURCE_ROOT"
	envDevelopmentBypassVersionDispatch = "AL_DEV_BYPASS_VERSION_DISPATCH" //nolint:gosec // Environment key, not a credential.
)

// SelfUpdateOptions configures an in-place CLI self-update invocation.
type SelfUpdateOptions struct {
	CurrentVersion string
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
}

// SelfUpdater updates the installed Agent Layer CLI using injected
// dependencies. Zero-value fields default to real OS, process, and HTTP
// implementations.
type SelfUpdater struct {
	Executable       func() (string, error)
	EvalSymlinks     func(string) (string, error)
	LookPath         func(string) (string, error)
	CommandOutput    func(ctx context.Context, name string, args ...string) ([]byte, error)
	RunCommand       func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) error
	HTTPClient       *http.Client
	InstalledVersion func(ctx context.Context, executable string) (string, error)
}

// Run updates the installed Agent Layer CLI via Homebrew or the official
// installer script and reports the before and after CLI versions.
func (u SelfUpdater) Run(ctx context.Context, opts SelfUpdateOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = io.Discard
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = io.Discard
	}

	if version.IsDev(opts.CurrentVersion) {
		return errors.New(messages.UpdateDevBuildUnsupported)
	}

	executable, err := u.executable()
	if err != nil {
		return fmt.Errorf(messages.UpdateResolveExecutableErrFmt, err)
	}
	resolvedExecutable, err := u.evalSymlinks(executable)
	if err != nil {
		return fmt.Errorf(messages.UpdateResolveExecutableLinkErrFmt, err)
	}

	homebrew, err := u.detectHomebrewInstallation(ctx, resolvedExecutable)
	if err != nil {
		return err
	}
	versionProbe := executable
	if homebrew != nil {
		// On Linux, os.Executable already resolves to the pre-upgrade keg,
		// which brew upgrade removes or leaves at the old version. The formula
		// prefix is Homebrew's opt link, which the upgrade repoints to the new keg.
		versionProbe = filepath.Join(homebrew.formulaPrefix, installedBinDir, installedBinaryName)
		_, _ = fmt.Fprintln(stdout, messages.UpdateHomebrewStart)
		if err := u.runCommand(ctx, opts.Stdin, stdout, stderr, homebrew.brew, "upgrade", homebrewAgentLayerFormula); err != nil {
			return fmt.Errorf(messages.UpdateHomebrewRunErrFmt, err)
		}
	} else {
		prefix, err := scriptInstallPrefix(resolvedExecutable)
		if err != nil {
			if strings.TrimSpace(os.Getenv(envShimActive)) != "" {
				return errors.New(messages.UpdateDispatchedCLIUnsupported)
			}
			return err
		}
		_, _ = fmt.Fprintf(stdout, messages.UpdateScriptStartFmt, prefix)
		installerPath, cleanup, err := u.downloadUpdateInstaller(ctx)
		if err != nil {
			return err
		}
		defer cleanup()
		if err := u.runCommand(ctx, nil, stdout, stderr, installerCommandName, installerPath, "--prefix", prefix, "--no-completions"); err != nil {
			return fmt.Errorf(messages.UpdateScriptRunErrFmt, err)
		}
	}

	fromVersion := FormatCLIVersion(opts.CurrentVersion)
	toVersion := unknownCLIVersion
	installed, err := u.readUpdatedCLIVersion(ctx, versionProbe)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, messages.UpdateInstalledVersionWarnFmt, err)
	} else {
		toVersion = FormatCLIVersion(installed)
	}
	_, _ = fmt.Fprintf(stdout, messages.UpdateCompleteFmt, fromVersion, toVersion)
	return nil
}

func (u SelfUpdater) executable() (string, error) {
	if u.Executable != nil {
		return u.Executable()
	}
	return os.Executable()
}

func (u SelfUpdater) evalSymlinks(path string) (string, error) {
	if u.EvalSymlinks != nil {
		return u.EvalSymlinks(path)
	}
	return filepath.EvalSymlinks(path)
}

func (u SelfUpdater) lookPath(file string) (string, error) {
	if u.LookPath != nil {
		return u.LookPath(file)
	}
	return exec.LookPath(file)
}

func (u SelfUpdater) commandOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	if u.CommandOutput != nil {
		return u.CommandOutput(ctx, name, args...)
	}
	return defaultCommandOutput(ctx, name, args...)
}

func (u SelfUpdater) runCommand(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) error {
	if u.RunCommand != nil {
		return u.RunCommand(ctx, stdin, stdout, stderr, name, args...)
	}
	return defaultRunCommand(ctx, stdin, stdout, stderr, name, args...)
}

func (u SelfUpdater) httpClient() *http.Client {
	if u.HTTPClient != nil {
		return u.HTTPClient
	}
	return &http.Client{Timeout: selfUpdateHTTPTimeout}
}

func (u SelfUpdater) installedVersion(ctx context.Context, executable string) (string, error) {
	if u.InstalledVersion != nil {
		return u.InstalledVersion(ctx, executable)
	}
	return readInstalledCLIVersion(ctx, executable)
}

func defaultCommandOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	// Keep Homebrew's stderr progress out of the path, but retain it on failure.
	output, err := exec.CommandContext(ctx, name, args...).Output() //nolint:gosec // Callers supply the resolved Homebrew executable and fixed arguments.
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		err = commandOutputError(err, exitErr.Stderr)
	}
	return output, err
}

func defaultRunCommand(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) error {
	// Only the script installer uses fixed "bash"; resolved Homebrew keeps
	// its original foreground group so terminal prompts can read stdin.
	if name == installerCommandName {
		return runDetachedInstaller(ctx, stdin, stdout, stderr, name, args...)
	}
	command := exec.CommandContext(ctx, name, args...) //nolint:gosec // Callers supply the resolved Homebrew executable and fixed arguments.
	command.Stdin, command.Stdout, command.Stderr = stdin, stdout, stderr
	return command.Run()
}

// runDetachedInstaller keeps the group leader unreaped until cancellation
// signaling finishes. Bash gets a SIGTERM grace period to run the installer's
// EXIT trap before SIGKILL escalation.
func runDetachedInstaller(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) (resultErr error) {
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

	command := exec.Command(name, args...) //nolint:gosec,noctx // Fixed installer command; cancellation owns the unreaped process group below.
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	output := &installerOutputGuard{}
	command.Stdin = stdin
	command.Stdout = output.wrap(stdout)
	command.Stderr = output.wrap(stderr)

	exited := make(chan os.Signal, 1)
	signal.Notify(exited, syscall.SIGCHLD)
	defer signal.Stop(exited)

	if err := command.Start(); err != nil {
		return err
	}
	pid := command.Process.Pid

	ticker := time.NewTicker(installerPollInterval)
	defer ticker.Stop()

	var shutdownErr error
	observationFailures := 0
	for {
		// Even an exited leader reserves its ID until the entire group stops.
		stopped, err := installerGroupStopped(pid)
		if err != nil {
			observationFailures++
			if observationFailures < 3 {
				err = nil
			}
		} else {
			observationFailures = 0
		}
		if ctx.Err() != nil || err != nil {
			shutdownErr = errors.Join(ctx.Err(), err, terminateInstallerGroup(command.Process, pid))
			break
		}
		if stopped {
			break
		}
		var exitCh <-chan os.Signal
		if observationFailures == 0 {
			exitCh = exited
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
	var canceled <-chan struct{}
	if shutdownErr != nil {
		command.WaitDelay = installerReapWaitDelay
		timer := time.NewTimer(installerReapTimeout)
		defer timer.Stop()
		timeout = timer.C
	} else {
		canceled = ctx.Done()
	}

	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	defer output.stopped.Store(true)

	select {
	case err := <-done:
		if shutdownErr != nil && err != nil {
			// Cancellation stays a CLI error (exit 1), rather than exposing the
			// installer's TERM trap status as the CLI's normal command exit.
			return fmt.Errorf("%w: %v", shutdownErr, err)
		}
		return errors.Join(shutdownErr, err)
	case <-canceled:
		// The group was already stopped before Wait; never signal after reaping.
		return ctx.Err()
	case <-timeout:
		return errors.Join(shutdownErr, errors.New("update command did not finish reaping within shutdown allowance"))
	}
}

func installerGroupStopped(pid int) (bool, error) {
	leaderLive, err := ownedprocess.PIDLive(pid)
	if err != nil {
		return false, err
	}
	if leaderLive {
		return false, nil
	}
	return ownedprocess.GroupStopped(pid)
}

func terminateInstallerGroup(leader *os.Process, pid int) error {
	// No Wait has run, so even an exited leader still reserves this ID.
	termErr := ownedprocess.SignalGroup(pid, syscall.SIGTERM)
	if awaitInstallerGroupStopped(pid, installerGracePeriod) == nil {
		return nil
	}
	// Also stop the owned leader if it moved out of its original group.
	killErr := leader.Kill()
	if errors.Is(killErr, os.ErrProcessDone) {
		killErr = nil
	}
	signalErr := errors.Join(killErr, ownedprocess.SignalGroup(pid, syscall.SIGKILL))
	if cleanupErr := ownedprocess.AwaitGroupStopped(pid, installerStopTimeout); cleanupErr != nil {
		return errors.Join(termErr, signalErr, cleanupErr)
	}
	return nil
}

func awaitInstallerGroupStopped(pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		stopped, err := ownedprocess.GroupStopped(pid)
		if err == nil && stopped {
			return nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return err
			}
			return errors.New("installer process group remained running")
		}
		time.Sleep(10 * time.Millisecond)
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

func (u SelfUpdater) readUpdatedCLIVersion(ctx context.Context, executable string) (string, error) {
	installed, err := u.installedVersion(ctx, executable)
	if err == nil {
		return installed, nil
	}
	resolved, resolveErr := u.evalSymlinks(executable)
	if resolveErr != nil || resolved == "" || resolved == executable {
		return "", err
	}
	installed, resolvedErr := u.installedVersion(ctx, resolved)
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
func (u SelfUpdater) detectHomebrewInstallation(ctx context.Context, executable string) (*homebrewInstallation, error) {
	brew, associatedBrew := homebrewExecutableFor(executable)
	if !associatedBrew {
		var err error
		brew, err = u.lookPath(homebrewBinaryName)
		if err != nil {
			if looksHomebrewManaged(executable) {
				return nil, fmt.Errorf(messages.UpdateHomebrewPrefixErrFmt, err)
			}
			return nil, nil
		}
	}
	formulaPrefix, err := u.homebrewFormulaPrefix(ctx, brew)
	if err != nil {
		if looksHomebrewManaged(executable) {
			return nil, fmt.Errorf(messages.UpdateHomebrewPrefixErrFmt, err)
		}
		return nil, nil
	}
	resolvedFormulaPrefix, err := u.evalSymlinks(formulaPrefix)
	if err != nil {
		if looksHomebrewManaged(executable) {
			return nil, fmt.Errorf(messages.UpdateHomebrewPrefixErrFmt, err)
		}
		return nil, nil
	}
	if !pathWithin(executable, resolvedFormulaPrefix) {
		if looksHomebrewManaged(executable) {
			return nil, errors.New(messages.UpdateHomebrewOwnershipMismatch)
		}
		return nil, nil
	}
	return &homebrewInstallation{brew: brew, formulaPrefix: formulaPrefix}, nil
}

func (u SelfUpdater) homebrewFormulaPrefix(ctx context.Context, brew string) (string, error) {
	output, err := u.commandOutput(ctx, brew, "--prefix", homebrewAgentLayerFormula)
	if err != nil {
		// commandOutput already includes Homebrew's stderr in err.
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

func homebrewExecutableFor(executable string) (string, bool) {
	for directory := filepath.Dir(filepath.Clean(executable)); ; directory = filepath.Dir(directory) {
		parent := filepath.Dir(directory)
		if filepath.Base(directory) == agentLayerFormulaName && filepath.Base(parent) == homebrewCellarDir {
			return filepath.Join(filepath.Dir(parent), installedBinDir, homebrewBinaryName), true
		}
		if parent == directory {
			break
		}
	}

	cellar := strings.TrimSpace(os.Getenv("HOMEBREW_CELLAR"))
	prefix := strings.TrimSpace(os.Getenv("HOMEBREW_PREFIX"))
	if cellar != "" && prefix != "" && pathWithin(executable, filepath.Join(cellar, agentLayerFormulaName)) {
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

func scriptInstallPrefix(executable string) (string, error) {
	if filepath.Base(executable) != installedBinaryName || filepath.Base(filepath.Dir(executable)) != installedBinDir {
		return "", fmt.Errorf(messages.UpdateScriptLayoutErrFmt, executable)
	}
	return filepath.Dir(filepath.Dir(executable)), nil
}

func looksHomebrewManaged(path string) bool {
	if cellar := strings.TrimSpace(os.Getenv("HOMEBREW_CELLAR")); cellar != "" && pathWithin(path, filepath.Join(cellar, agentLayerFormulaName)) {
		return true
	}
	parts := strings.Split(filepath.Clean(path), string(filepath.Separator))
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == homebrewCellarDir && parts[i+1] == agentLayerFormulaName {
			return true
		}
	}
	return false
}

func pathWithin(path, root string) bool {
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	return relative != ".." && relative != "." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func (u SelfUpdater) downloadUpdateInstaller(ctx context.Context) (string, func(), error) {
	url := ReleasesBaseURL + "/latest/download/al-install.sh"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", func() {}, fmt.Errorf(messages.UpdateInstallerRequestErrFmt, err)
	}
	request.Header.Set("User-Agent", "agent-layer")
	response, err := u.httpClient().Do(request) //nolint:gosec // The URL is the fixed official Agent Layer release endpoint.
	if err != nil {
		return "", func() {}, fmt.Errorf(messages.UpdateInstallerDownloadErrFmt, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", func() {}, fmt.Errorf(messages.UpdateInstallerStatusErrFmt, response.Status)
	}

	temporary, err := os.CreateTemp("", "agent-layer-update-*.sh")
	if err != nil {
		return "", func() {}, fmt.Errorf(messages.UpdateInstallerTempErrFmt, err)
	}
	path := temporary.Name()
	cleanup := func() { _ = os.Remove(path) } // #nosec G703 -- CreateTemp-generated path owned by this update run.
	written, err := io.Copy(temporary, io.LimitReader(response.Body, updateInstallerMaxBytes+1))
	if err != nil {
		_ = temporary.Close()
		cleanup()
		return "", func() {}, fmt.Errorf(messages.UpdateInstallerWriteErrFmt, err)
	}
	if written > updateInstallerMaxBytes {
		_ = temporary.Close()
		cleanup()
		return "", func() {}, errors.New(messages.UpdateInstallerTooLarge)
	}
	if err := temporary.Close(); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf(messages.UpdateInstallerCloseErrFmt, err)
	}
	return path, cleanup, nil
}
