package probe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/envref"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
)

const (
	// MaxOutputBytes is the maximum retained size of each probe run stream.
	MaxOutputBytes = 32 * 1024 * 1024
	// MaxVersionBytes is the maximum retained size of version-detection output.
	MaxVersionBytes = 64 * 1024

	redactedPlaceholder = "[REDACTED]"
	redactChunkBytes    = 32 * 1024
	versionCheckTimeout = 5 * time.Second
)

// Auth carries the selected key and project secrets to redact in probe artifacts.
type Auth struct {
	APIKey     string
	ProjectEnv map[string]string
}

// Environment preserves the provider's native variables in subscription mode.
func (a Auth) Environment(native ...string) (env, secrets []string) {
	extra := make([]string, 1, len(native)+1)
	extra[0] = a.APIKey
	if a.APIKey != "" {
		native = nil
	}
	for _, name := range native {
		extra = append(extra, os.Getenv(name))
	}
	caller := os.Environ()
	return config.WithoutAPIKeyEnvVars(caller, native...), config.CollectAPIKeySecrets(caller, a.ProjectEnv, extra...)
}

// CreateDir creates a unique provider probe directory under tmpRoot, creating
// tmpRoot first when needed. The returned path is absolute.
func CreateDir(tmpRoot string, provider string, probedAt time.Time) (string, error) {
	absTmpRoot, err := filepath.Abs(tmpRoot)
	if err != nil {
		return "", fmt.Errorf("resolve %s probe tmp root: %w", provider, err)
	}
	if err := os.MkdirAll(absTmpRoot, 0o700); err != nil {
		return "", fmt.Errorf("create %s probe tmp root %s: %w", provider, absTmpRoot, err)
	}
	probeDir, err := os.MkdirTemp(absTmpRoot, "probe-"+provider+"-"+probedAt.Format("20060102T150405Z")+"-")
	if err != nil {
		return "", fmt.Errorf("create %s probe dir in %s: %w", provider, absTmpRoot, err)
	}
	return probeDir, nil
}

// CreateStagingDir creates a private temporary execution directory for a
// capability probe strictly outside tmpRoot and its containing repository
// workspace, even when TMPDIR points inside the repository.
func CreateStagingDir(provider string, tmpRoot string) (string, error) {
	// The outermost containing workspace also covers nested worktrees.
	root := providerhome.ResolvePath(tmpRoot)
	if gitRoot, found, err := projectroot.FindGitRoot(root); err != nil {
		return "", err
	} else if found {
		root = gitRoot
	}
	for dir := root; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if filepath.Base(dir) == ".agent-layer" {
			root = filepath.Dir(dir)
		}
	}
	var lastErr error
	for _, parent := range []string{os.TempDir(), "/tmp", "/var/tmp"} {
		parent = providerhome.ResolvePath(parent)
		if projectpaths.Contains(root, parent) {
			continue
		}
		stage, err := os.MkdirTemp(parent, "al-probe-"+provider+"-")
		if err != nil {
			lastErr = err
			continue
		}
		if !projectpaths.Contains(root, providerhome.ResolvePath(stage)) {
			return stage, nil
		}
		_ = os.RemoveAll(stage)
	}
	if lastErr == nil {
		lastErr = errors.New("no temporary directory available outside the repository")
	}
	return "", fmt.Errorf("create %s probe staging directory: %w", provider, lastErr)
}

// WriteOutputs records a provider run's stdout and stderr in probeDir.
func WriteOutputs(probeDir string, provider string, stdout []byte, stderr []byte) error {
	if err := os.WriteFile(filepath.Join(probeDir, "stdout.txt"), stdout, 0o600); err != nil {
		return fmt.Errorf("write %s probe stdout: %w", provider, err)
	}
	if err := os.WriteFile(filepath.Join(probeDir, "stderr.txt"), stderr, 0o600); err != nil {
		return fmt.Errorf("write %s probe stderr: %w", provider, err)
	}
	return nil
}

// PublishSanitizedDir copies directories and regular files from srcDir into
// dstDir, redacting occurrences of secrets in memory before writing any file to
// dstDir so raw secret-bearing artifacts never touch dstDir. Symlinks and
// non-regular entries are skipped.
func PublishSanitizedDir(srcDir, dstDir string, secrets []string) error {
	srcRoot, err := os.OpenRoot(srcDir)
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()
	dstRoot, err := os.OpenRoot(dstDir)
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()

	return fs.WalkDir(srcRoot.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || rel == "." || d.Type()&fs.ModeSymlink != 0 {
			return walkErr
		}
		if config.ContainsAnySecret(rel, secrets) {
			return errors.New("probe artifact filename contains a configured API key")
		}
		if d.IsDir() {
			return dstRoot.MkdirAll(rel, 0o700)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		data, err := srcRoot.ReadFile(rel)
		if err != nil {
			return err
		}
		if len(secrets) > 0 {
			data = []byte(config.RedactSecrets(string(data), secrets...))
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode().Perm()
		if mode == 0 {
			mode = 0o600
		}
		return dstRoot.WriteFile(rel, data, mode)
	})
}

// ExitCode maps a Run error to the exit code a probe result reports:
// 124 for cancellation or deadline, the process exit code, or -1 when the
// process never produced one.
func ExitCode(err error) int {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return 124
	}
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// TruncationMarker returns the marker appended to a truncated probe output stream.
func TruncationMarker(providerLabel string) string {
	return "\n[Agent Layer truncated " + providerLabel + " probe output.]\n"
}

// OverflowError returns an error string naming any truncated run streams, or ""
// when neither stream overflowed.
func OverflowError(provider string, limit int, stdoutTruncated, stderrTruncated bool) string {
	var overflowed []string
	if stdoutTruncated {
		overflowed = append(overflowed, "stdout")
	}
	if stderrTruncated {
		overflowed = append(overflowed, "stderr")
	}
	if len(overflowed) == 0 {
		return ""
	}
	return fmt.Sprintf("%s probe output exceeded the %d-byte retention limit: %s", provider, limit, strings.Join(overflowed, ", "))
}

// BoundedOutput captures up to a fixed number of redacted bytes from a probe
// stream while continuing to drain all subsequent writes so the child process
// never blocks on a full pipe.
//
// Redaction runs on the live stream before truncation, so secrets split across
// Write calls or crossing the retention cutoff cannot leak partial prefixes.
// Call Bytes and Truncated after writes complete; both flush any pending
// secret-redaction tail.
type BoundedOutput struct {
	mu              sync.Mutex
	buffer          bytes.Buffer
	limit           int
	marker          string
	truncated       bool
	rawBytes        int
	rawConsumed     int
	prefixBufLen    int
	hasPrefixBufLen bool
	secrets         [][]byte
	secretStarts    [256]bool
	maxSecretLen    int
	pending         []byte
}

// NewBoundedOutput creates a BoundedOutput retaining at most limit bytes.
// When overflow occurs, marker is appended within limit. Any provided secrets
// (and their escaped redaction forms) are replaced with [REDACTED] before
// truncation is applied.
func NewBoundedOutput(limit int, marker string, secrets ...string) (*BoundedOutput, error) {
	if limit < len(marker) {
		return nil, fmt.Errorf("probe output limit %d is smaller than truncation marker (%d bytes)", limit, len(marker))
	}
	out := &BoundedOutput{
		limit:  limit,
		marker: marker,
	}
	forms := collectRedactionForms(secrets)
	if len(forms) > 0 {
		out.secrets = forms
		out.maxSecretLen = len(forms[0])
		for _, form := range forms {
			out.secretStarts[form[0]] = true
		}
	}
	return out, nil
}

func collectRedactionForms(secrets []string) [][]byte {
	if len(secrets) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(secrets))
	for _, key := range secrets {
		if key == "" {
			continue
		}
		for _, form := range envref.RedactionForms(key) {
			if form != "" {
				seen[form] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	forms := make([]string, 0, len(seen))
	for form := range seen {
		forms = append(forms, form)
	}
	sort.Slice(forms, func(i, j int) bool {
		if len(forms[i]) != len(forms[j]) {
			return len(forms[i]) > len(forms[j])
		}
		return forms[i] < forms[j]
	})
	out := make([][]byte, len(forms))
	for i, form := range forms {
		out[i] = []byte(form)
	}
	return out
}

// Write implements io.Writer, redacting configured secrets and retaining at
// most limit bytes while draining all input. Overflow is triggered when either
// raw input bytes or redacted retained bytes exceed limit.
func (w *BoundedOutput) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	written := len(data)
	if w.truncated || written == 0 {
		return written, nil
	}
	if len(w.secrets) == 0 {
		w.appendBoundedLocked(data)
		return written, nil
	}
	for len(data) > 0 && !w.truncated {
		n := min(len(data), redactChunkBytes)
		chunk := data[:n]
		data = data[n:]
		w.rawBytes += n
		w.redactChunkLocked(chunk, false)
		if w.rawBytes > w.limit {
			w.truncateLocked()
		}
	}
	return written, nil
}

func (w *BoundedOutput) redactChunkLocked(chunk []byte, flush bool) {
	if w.truncated {
		return
	}
	var buf []byte
	if len(w.pending) == 0 {
		buf = chunk
	} else {
		buf = make([]byte, len(w.pending)+len(chunk))
		copy(buf, w.pending)
		copy(buf[len(w.pending):], chunk)
	}
	if len(buf) == 0 {
		return
	}

	safeEnd := len(buf)
	if !flush {
		safeEnd = len(buf) - w.maxSecretLen + 1
		if safeEnd <= 0 {
			w.setPendingLocked(buf)
			return
		}
	}
	prefixLimit := w.limit - len(w.marker)
	stopEnd := safeEnd
	if w.rawBytes > w.limit {
		if limitEnd := prefixLimit - w.rawConsumed; limitEnd < stopEnd {
			stopEnd = max(limitEnd, 0)
		}
	}

	i := 0
	for i < stopEnd && !w.truncated {
		rawStart := w.rawConsumed + i
		if !w.hasPrefixBufLen && rawStart >= prefixLimit {
			w.prefixBufLen = w.buffer.Len()
			w.hasPrefixBufLen = true
		}
		if !w.secretStarts[buf[i]] {
			start := i
			i++
			for i < stopEnd && !w.secretStarts[buf[i]] {
				i++
			}
			if !w.hasPrefixBufLen && w.rawConsumed+i > prefixLimit {
				split := prefixLimit - w.rawConsumed
				w.appendBoundedLocked(buf[start:split])
				w.prefixBufLen = w.buffer.Len()
				w.hasPrefixBufLen = true
				w.appendBoundedLocked(buf[split:i])
				continue
			}
			w.appendBoundedLocked(buf[start:i])
			continue
		}
		matched := 0
		for _, form := range w.secrets {
			if bytes.HasPrefix(buf[i:], form) {
				matched = len(form)
				break
			}
		}
		if matched > 0 {
			w.appendBoundedLocked([]byte(redactedPlaceholder))
			i += matched
			if !w.hasPrefixBufLen && w.rawConsumed+i >= prefixLimit {
				w.prefixBufLen = w.buffer.Len()
				w.hasPrefixBufLen = true
			}
			continue
		}
		w.appendBoundedLocked(buf[i : i+1])
		i++
	}
	w.rawConsumed += i

	if w.truncated || flush || i >= len(buf) {
		w.pending = nil
		return
	}
	w.setPendingLocked(buf[i:])
}

func (w *BoundedOutput) truncateLocked() {
	if w.truncated {
		return
	}
	cut := w.limit - len(w.marker)
	if w.hasPrefixBufLen && w.prefixBufLen < cut {
		cut = w.prefixBufLen
	}
	if w.buffer.Len() > cut {
		w.buffer.Truncate(cut)
	}
	_, _ = w.buffer.WriteString(w.marker)
	w.truncated = true
	w.pending = nil
}

func (w *BoundedOutput) setPendingLocked(tail []byte) {
	if len(tail) == 0 {
		w.pending = nil
		return
	}
	// Copy into a right-sized slice so pending never pins a caller or chunk buffer.
	next := make([]byte, len(tail))
	copy(next, tail)
	w.pending = next
}

func (w *BoundedOutput) appendBoundedLocked(data []byte) {
	if w.truncated || len(data) == 0 {
		return
	}
	if len(data) <= w.limit-w.buffer.Len() {
		_, _ = w.buffer.Write(data)
		return
	}

	if w.hasPrefixBufLen {
		w.truncateLocked()
		return
	}
	prefixLimit := w.limit - len(w.marker)
	if w.buffer.Len() > prefixLimit {
		w.buffer.Truncate(prefixLimit)
	}
	if remaining := min(prefixLimit-w.buffer.Len(), len(data)); remaining > 0 {
		_, _ = w.buffer.Write(data[:remaining])
	}
	_, _ = w.buffer.WriteString(w.marker)
	w.truncated = true
	w.pending = nil
}

func (w *BoundedOutput) flushLocked() {
	if w.truncated || len(w.pending) == 0 {
		w.pending = nil
		return
	}
	w.redactChunkLocked(nil, true)
}

// Bytes flushes any pending redaction tail and returns the captured redacted bytes.
func (w *BoundedOutput) Bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushLocked()
	return w.buffer.Bytes()
}

// Truncated flushes any pending redaction tail and reports whether output
// exceeded the retention limit.
func (w *BoundedOutput) Truncated() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushLocked()
	return w.truncated
}

// DetectVersion runs `<binaryPath> --version` with API key env vars stripped,
// capturing at most MaxVersionBytes while draining any excess output.
// It returns "" if the command fails or its output is truncated.
func DetectVersion(ctx context.Context, binaryPath string, secrets ...string) string {
	runCtx, cancel := context.WithTimeout(ctx, versionCheckTimeout)
	defer cancel()
	output, err := NewBoundedOutput(MaxVersionBytes, "", secrets...)
	if err != nil {
		return ""
	}
	// #nosec G204 -- binaryPath is resolved via exec.LookPath for the explicit probe target.
	//nolint:noctx // ownedprocess.Run owns cancellation while retaining the leader until cleanup.
	cmd := exec.Command(binaryPath, "--version")
	cmd.Env = config.WithoutAPIKeyEnvVars(os.Environ())
	cmd.Stdout = output
	cmd.Stderr = output
	if err := ownedprocess.Run(runCtx, cmd); err != nil || output.Truncated() {
		return ""
	}
	return string(bytes.TrimSpace(output.Bytes()))
}
