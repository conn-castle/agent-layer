package versiondispatch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/update"
	"github.com/conn-castle/agent-layer/internal/version"
)

var releaseBaseURL = update.ReleasesBaseURL

const (
	defaultMaxDownloadBytes  = int64(100 * 1024 * 1024) // 100 MiB
	maxChecksumResponseBytes = int64(1 << 20)           // 1 MiB — checksums.txt is a few KB at most
	defaultDownloadTimeout   = 30 * time.Second
	defaultDownloadCeiling   = 10 * time.Minute
	downloadRetryCount       = 1
	downloadRetryBackoff     = 250 * time.Millisecond
	cacheLockWorkHeadroom    = 5 * time.Second
)

// EnsureCachedBinaryForPlatform returns the checksum-verified release binary
// for osName/arch from the shared version cache, downloading it when missing.
// It honors AL_CACHE_DIR and AL_NO_NETWORK like same-platform dispatch.
func EnsureCachedBinaryForPlatform(ctx context.Context, versionInput, osName, arch string, progressOut io.Writer) (string, error) {
	normalized, err := version.Normalize(strings.TrimSpace(versionInput))
	if err != nil {
		return "", fmt.Errorf(messages.DispatchInvalidEnvVersionFmt, "version", err)
	}
	if _, _, err := checkPlatform(osName, arch); err != nil {
		return "", err
	}
	cacheRoot, err := CacheRoot()
	if err != nil {
		return "", err
	}
	return ensureCachedPlatformBinary(ctx, RealSystem{StderrWriter: progressOut}, cacheRoot, normalized, osName, arch)
}

func ensureCachedBinaryWithSystem(ctx context.Context, sys System, cacheRoot string, version string) (string, error) {
	osName, arch, err := sys.PlatformStrings()
	if err != nil {
		return "", err
	}
	return ensureCachedPlatformBinary(ctx, sys, cacheRoot, version, osName, arch)
}

func ensureCachedPlatformBinary(ctx context.Context, sys System, cacheRoot, version, osName, arch string) (string, error) {
	asset := assetName(osName, arch)
	binPath := filepath.Join(cacheRoot, "versions", version, osName+"-"+arch, asset)
	if info, err := sys.Stat(binPath); err == nil {
		if err := validateCachedBinary(binPath, info); err != nil {
			return "", err
		}
		return binPath, nil
	} else if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf(messages.DispatchCheckCachedBinaryFmt, binPath, err)
	}

	if strings.TrimSpace(sys.Getenv(alenv.EnvNoNetwork)) != "" {
		return "", fmt.Errorf(messages.DispatchVersionNotCachedFmt, version, binPath, alenv.EnvNoNetwork)
	}

	lockPath := binPath + ".lock"
	if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil { // #nosec G301,G703 -- explicit cache root plus validated version/platform; user-level cache dir (~/.cache/agent-layer/...) must be traversable by the user's shell to invoke the cached 0o755 binary; the lock file is created separately.
		return "", fmt.Errorf(messages.DispatchCreateCacheDirFmt, err)
	}

	// Resolving quiet settings can read project files. Keep that work off
	// the cache-hit path and outside the shared version lock.
	progressOut := sys.Stderr()
	limits := downloadLimitsWithSystem(sys)
	if err := withFileLock(ctx, sys, lockPath, cacheLockWaitTimeoutWithSystem(sys), func() error {
		if info, err := sys.Stat(binPath); err == nil {
			return validateCachedBinary(binPath, info)
		} else if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf(messages.DispatchCheckCachedBinaryFmt, binPath, err)
		}

		if err := writeVerifiedExecutable(sys, binPath, func(tmp *os.File) error {
			_, _ = fmt.Fprintf(progressOut, messages.DispatchDownloadingFmt, version)
			url := fmt.Sprintf("%s/download/v%s/%s", releaseBaseURL, version, asset)
			return downloadToFile(ctx, sys, url, tmp, limits)
		}, func(tmpName string) error {
			expected, err := fetchChecksum(ctx, sys, version, asset, limits)
			if err != nil {
				return err
			}
			return verifyChecksum(tmpName, expected)
		}); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(progressOut, messages.DispatchDownloadedFmt, version)
		return nil
	}); err != nil {
		return "", err
	}

	return binPath, nil
}

// writeVerifiedExecutable installs path through a synced temporary file in the
// same directory, checked by verify before an atomic rename, so readers see
// either nothing or a complete executable.
func writeVerifiedExecutable(sys System, path string, write func(tmp *os.File) error, verify func(tmpName string) error) error {
	tmp, err := sys.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf(messages.DispatchCreateTempFileFmt, err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName) // #nosec G703 -- CreateTemp-generated name within the caller's cache directory.
		}
	}()
	if err := write(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := sys.FileSync(tmp); err != nil {
		_ = tmp.Close()
		return fmt.Errorf(messages.DispatchSyncTempFileFmt, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf(messages.DispatchCloseTempFileFmt, err)
	}
	if err := verify(tmpName); err != nil {
		return err
	}
	if err := sys.Chmod(tmpName, 0o755); err != nil {
		return fmt.Errorf(messages.DispatchChmodCachedBinaryFmt, err)
	}
	if err := sys.Rename(tmpName, path); err != nil {
		return fmt.Errorf(messages.DispatchMoveCachedBinaryFmt, err)
	}
	committed = true
	return nil
}

// validateCachedBinary checks the Stat target, allowing symlinks to usable files.
func validateCachedBinary(path string, info os.FileInfo) error {
	err := fsutil.RequireExecutable(path, info)
	if errors.Is(err, fsutil.ErrNotRegularFile) {
		return fmt.Errorf(messages.DispatchCachedBinaryNotRegularFmt, path)
	}
	if err != nil {
		return fmt.Errorf(messages.DispatchCachedBinaryNotExecutableFmt, path)
	}
	return nil
}

func checkPlatform(osName, arch string) (string, string, error) {
	switch osName {
	case osDarwin, osLinux:
	default:
		return "", "", fmt.Errorf(messages.DispatchUnsupportedOSFmt, osName)
	}

	switch arch {
	case archAMD64, archARM64:
	default:
		return "", "", fmt.Errorf(messages.DispatchUnsupportedArchFmt, arch)
	}

	return osName, arch, nil
}

// assetName returns the release asset filename for the OS/arch pair.
func assetName(osName string, arch string) string {
	return fmt.Sprintf("al-%s-%s", osName, arch)
}

// getWithRetry GETs url under the dispatch retry policy and passes each 200
// response body to read. read reports a body read failure as readErr, which is
// classified with readFailedFmt and may be retried; any other error is final.
func getWithRetry(ctx context.Context, sys System, url string, limits downloadLimits, readFailedFmt string, read func(body io.Reader) (readErr error, err error)) error {
	opCtx, cancel := context.WithTimeout(ctx, limits.ceiling)
	defer cancel()
	client := downloadHTTPClientWithSystem(sys)
	for attempt := 0; attempt <= downloadRetryCount; attempt++ {
		if ctx.Err() != nil || opCtx.Err() != nil {
			_, err := classifyAttemptFailure(ctx, opCtx, opCtx, attempt, opCtx.Err(), url, messages.DispatchDownloadFailedFmt)
			return err
		}
		retry, err := func() (bool, error) {
			attemptCtx, watchdog, stop := startDownloadAttempt(opCtx, limits.stall)
			defer stop()
			req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, url, nil) // #nosec G704 -- callers build URLs from the fixed release base plus validated version/platform.
			if err != nil {
				return false, fmt.Errorf(messages.DispatchDownloadFailedFmt, url, err)
			}
			resp, err := client.Do(req) // #nosec G704 -- callers construct URLs from the fixed release base URL, validated semantic versions, and release asset names.
			if err != nil {
				return classifyAttemptFailure(ctx, opCtx, attemptCtx, attempt, err, url, messages.DispatchDownloadFailedFmt)
			}
			watchdog.reset()
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode == http.StatusNotFound {
				return false, fmt.Errorf(messages.DispatchDownload404Fmt, url, releaseBaseURL)
			}
			if resp.StatusCode != http.StatusOK {
				if shouldRetryDownload(opCtx, attempt, nil, resp.StatusCode) {
					return true, nil
				}
				return false, fmt.Errorf(messages.DispatchDownloadUnexpectedStatusFmt, url, resp.Status)
			}

			readErr, err := read(stallReader{r: resp.Body, w: watchdog})
			if readErr != nil {
				return classifyAttemptFailure(ctx, opCtx, attemptCtx, attempt, readErr, url, readFailedFmt)
			}
			return false, err
		}()
		if !retry {
			return err
		}
		sys.Sleep(downloadRetryBackoff)
	}
	return fmt.Errorf(messages.DispatchDownloadFailedFmt, url, errors.New("retry budget exhausted"))
}

// downloadToFile fetches url and writes it to dest, resetting dest on each attempt.
func downloadToFile(ctx context.Context, sys System, url string, dest *os.File, limits downloadLimits) error {
	maxBytes := maxDownloadBytesWithSystem(sys)
	return getWithRetry(ctx, sys, url, limits, messages.DispatchDownloadFailedFmt, func(body io.Reader) (error, error) {
		if err := dest.Truncate(0); err != nil {
			return nil, fmt.Errorf(messages.DispatchTruncateTempFileFmt, err)
		}
		if _, err := dest.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf(messages.DispatchResetTempFileOffsetFmt, err)
		}

		n, copyErr := io.Copy(dest, io.LimitReader(body, maxBytes+1))
		if copyErr != nil {
			return copyErr, nil
		}
		if n > maxBytes {
			return nil, fmt.Errorf(messages.DispatchDownloadTooLargeFmt, url, n, maxBytes)
		}
		return nil, nil
	})
}

// fetchChecksum retrieves the expected checksum for the asset from checksums.txt.
func fetchChecksum(ctx context.Context, sys System, version string, asset string, limits downloadLimits) (string, error) {
	url := fmt.Sprintf("%s/download/v%s/checksums.txt", releaseBaseURL, version)
	var checksum string
	err := getWithRetry(ctx, sys, url, limits, messages.DispatchReadFailedFmt, func(body io.Reader) (error, error) {
		scanner := bufio.NewScanner(io.LimitReader(body, maxChecksumResponseBytes))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			path := strings.TrimPrefix(fields[1], "./")
			path = strings.TrimPrefix(path, "*")
			if path == asset {
				checksum = fields[0]
				return nil, nil
			}
		}
		if err := scanner.Err(); err != nil {
			return err, nil
		}
		return nil, fmt.Errorf(messages.DispatchChecksumNotFoundFmt, asset, url)
	})
	if err != nil {
		return "", err
	}
	return checksum, nil
}

var errDownloadStalled = errors.New("download stalled")

type downloadLimits struct {
	stall, ceiling time.Duration
}

func downloadLimitsWithSystem(sys System) downloadLimits {
	stall := downloadTimeoutWithSystem(sys)
	attemptBudget := saturatingDurationMul(stall, downloadRetryCount+1)
	backoffBudget := saturatingDurationMul(downloadRetryBackoff, downloadRetryCount)
	ceiling := max(defaultDownloadCeiling, saturatingDurationAdd(attemptBudget, backoffBudget))
	return downloadLimits{stall: stall, ceiling: ceiling}
}

// saturatingDurationMul multiplies a nonnegative duration by a nonnegative factor,
// capping the result at the largest representable time.Duration.
func saturatingDurationMul(d time.Duration, factor int) time.Duration {
	if factor > 0 && d > time.Duration(math.MaxInt64)/time.Duration(factor) {
		return time.Duration(math.MaxInt64)
	}
	return d * time.Duration(factor)
}

// saturatingDurationAdd adds nonnegative durations, capping the result at the
// largest representable time.Duration.
func saturatingDurationAdd(a, b time.Duration) time.Duration {
	if a > time.Duration(math.MaxInt64)-b {
		return time.Duration(math.MaxInt64)
	}
	return a + b
}

type downloadWatchdog struct {
	timer *time.Timer
	stall time.Duration
}

func startDownloadAttempt(ctx context.Context, stall time.Duration) (context.Context, *downloadWatchdog, context.CancelFunc) {
	attemptCtx, cancel := context.WithCancelCause(ctx)
	watchdog := &downloadWatchdog{
		timer: time.AfterFunc(stall, func() { cancel(errDownloadStalled) }),
		stall: stall,
	}
	return attemptCtx, watchdog, func() {
		watchdog.timer.Stop()
		cancel(nil)
	}
}

func (w *downloadWatchdog) reset() {
	w.timer.Reset(w.stall)
}

type stallReader struct {
	r io.Reader
	w *downloadWatchdog
}

func (r stallReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.w.reset()
	}
	return n, err
}

func classifyAttemptFailure(ctx, opCtx, attemptCtx context.Context, attempt int, err error, url, genericFmt string) (bool, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if ctxErr == context.DeadlineExceeded {
			return false, fmt.Errorf("%s: %w", fmt.Sprintf(messages.DispatchDownloadTimeoutFmt, url), ctxErr)
		}
		if !errors.Is(err, ctxErr) {
			err = ctxErr
		}
		return false, fmt.Errorf(genericFmt, url, err)
	}
	if opCtx.Err() != nil {
		return false, fmt.Errorf(messages.DispatchDownloadTimeoutFmt, url)
	}
	if errors.Is(context.Cause(attemptCtx), errDownloadStalled) || isTimeoutError(err) {
		if attempt < downloadRetryCount {
			return true, nil
		}
		return false, fmt.Errorf(messages.DispatchDownloadTimeoutFmt, url)
	}
	if shouldRetryDownload(opCtx, attempt, err, 0) {
		return true, nil
	}
	return false, fmt.Errorf(genericFmt, url, err)
}

// isTimeoutError reports whether err is a network timeout.
func isTimeoutError(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}

func shouldRetryDownload(ctx context.Context, attempt int, err error, statusCode int) bool {
	// A canceled request surfaces as a *url.Error, which is a net.Error, so
	// check the context itself rather than the error type.
	if attempt >= downloadRetryCount || ctx.Err() != nil {
		return false
	}
	if err != nil {
		var netErr net.Error
		return errors.As(err, &netErr)
	}
	return statusCode >= 500 && statusCode <= 599
}

func maxDownloadBytesWithSystem(sys System) int64 {
	raw := strings.TrimSpace(sys.Getenv("AL_MAX_DOWNLOAD_BYTES"))
	if raw == "" {
		return defaultMaxDownloadBytes
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return defaultMaxDownloadBytes
	}
	return v
}

func downloadTimeoutWithSystem(sys System) time.Duration {
	raw := strings.TrimSpace(sys.Getenv("AL_DOWNLOAD_TIMEOUT"))
	if raw == "" {
		return defaultDownloadTimeout
	}
	timeout, err := time.ParseDuration(raw)
	if err != nil || timeout <= 0 {
		return defaultDownloadTimeout
	}
	return timeout
}

// cacheLockWaitTimeoutWithSystem covers the holder's binary and checksum
// operation ceilings, plus local-work and polling headroom for the waiter.
func cacheLockWaitTimeoutWithSystem(sys System) time.Duration {
	wait := saturatingDurationMul(downloadLimitsWithSystem(sys).ceiling, 2)
	return saturatingDurationAdd(wait, cacheLockWorkHeadroom)
}

func downloadHTTPClientWithSystem(sys System) *http.Client {
	client := sys.HTTPClient()
	if client == nil {
		client = defaultHTTPClient
	}
	if client.Timeout == 0 {
		return client
	}
	clientCopy := *client
	clientCopy.Timeout = 0
	return &clientCopy
}

// verifyChecksum computes the SHA-256 of path and compares it to expected.
func verifyChecksum(path string, expected string) error {
	actual, err := fileSHA256(path)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf(messages.DispatchChecksumMismatchFmt, path, expected, actual)
	}
	return nil
}
