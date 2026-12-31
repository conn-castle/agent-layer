package updatewarn

import (
	"context"
	"io"
	"os"
	"strings"

	"github.com/fatih/color"

	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/update"
)

// EnvSuppress disables the best-effort update notice for machine-oriented
// execution contexts whose output must stay focused on the requested work.
const EnvSuppress = "AL_SUPPRESS_UPDATE_WARNING"

// CheckFunc compares currentVersion with the latest known release.
type CheckFunc func(ctx context.Context, currentVersion string) (update.CheckResult, error)

// Options configures a live update notice.
type Options struct {
	// Check performs the live release check. Nil means update.Check.
	Check CheckFunc
	// IgnoreSuppress lets init report updates even when EnvSuppress is set.
	IgnoreSuppress bool
}

// WarnCachedIfOutdated reads local release information and starts a bounded,
// silent refresh for the next launch. Cache misses and corruption are silent.
func WarnCachedIfOutdated(ctx context.Context, currentVersion string, stderr io.Writer) {
	warnCached(ctx, currentVersion, stderr, update.CachedCheck, update.StartCacheRefresh)
}

func warnCached(ctx context.Context, currentVersion string, stderr io.Writer, check CheckFunc, refresh func()) {
	if suppressed(false) {
		return
	}
	result, err := check(ctx, currentVersion)
	if err == nil && stderr != nil {
		printNotice(result, stderr)
	}
	refresh()
}

func suppressed(ignoreSuppress bool) bool {
	return (!ignoreSuppress && strings.TrimSpace(os.Getenv(EnvSuppress)) != "") ||
		strings.TrimSpace(os.Getenv(alenv.EnvVersionOverride)) != "" ||
		alenv.NoNetwork()
}

// WarnIfOutdated emits update warnings to stderr when a newer release is available.
// It is a best-effort warning and never returns an error.
func WarnIfOutdated(ctx context.Context, currentVersion string, stderr io.Writer) {
	WarnIfOutdatedWithOptions(ctx, currentVersion, stderr, Options{})
}

// WarnIfOutdatedWithOptions is WarnIfOutdated with an explicit release check
// and suppression policy.
func WarnIfOutdatedWithOptions(ctx context.Context, currentVersion string, stderr io.Writer, opts Options) {
	if suppressed(opts.IgnoreSuppress) {
		return
	}
	if opts.Check == nil {
		opts.Check = update.Check
	}
	result, err := opts.Check(ctx, currentVersion)
	if stderr == nil || update.IsRateLimitError(err) {
		return
	}
	if err != nil {
		_, _ = color.New(color.FgYellow).Fprintf(stderr, messages.InitWarnUpdateCheckFailedFmt, err)
		return
	}
	printNotice(result, stderr)
}

func printNotice(result update.CheckResult, stderr io.Writer) {
	warnColor := color.New(color.FgYellow)
	if result.CurrentIsDev {
		_, _ = warnColor.Fprintf(stderr, messages.InitWarnDevBuildFmt, result.Latest)
		return
	}
	if result.Outdated {
		_, _ = warnColor.Fprintf(stderr, messages.InitWarnUpdateAvailableFmt, result.Latest, result.Current)
	}
}
