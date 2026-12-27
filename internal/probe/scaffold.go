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
	"slices"
	"strings"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/envref"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/providerhome"
	projectroot "github.com/conn-castle/agent-layer/internal/root"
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

// MaxOutputBytes limits each run stream independently.
const MaxOutputBytes = 32 * 1024 * 1024

// Output captures a probe run's streams until they can be safely published.
type Output struct {
	Stdout, Stderr   boundedOutput
	provider, marker string
}

// NewOutput reserves room for a provider-specific marker on overflow.
func NewOutput(label string, limit int) (*Output, error) {
	marker := "\n[Agent Layer truncated " + label + " probe output.]\n"
	provider := strings.ToLower(label)
	if limit < len(marker) {
		return nil, fmt.Errorf("%s probe output limit is too small for the truncation marker", provider)
	}
	return &Output{
		Stdout:   boundedOutput{limit: limit},
		Stderr:   boundedOutput{limit: limit},
		provider: provider,
		marker:   marker,
	}, nil
}

type boundedOutput struct {
	buffer    bytes.Buffer
	limit     int
	truncated bool
	redacted  bool
}

// Write drains the pipe even after the retained prefix is full.
func (w *boundedOutput) Write(data []byte) (int, error) {
	n := min(len(data), w.limit-w.buffer.Len())
	_, _ = w.buffer.Write(data[:n])
	if n < len(data) {
		w.truncated = true
	}
	return len(data), nil
}

// Truncated reports whether the stream exceeded its retention limit.
func (w *boundedOutput) Truncated() bool {
	return w.truncated
}

// Redacted finalizes and returns the publishable streams after ownedprocess.Run
// has joined both writers. Subsequent calls return the already-redacted buffers.
func (o *Output) Redacted(secrets []string) ([]byte, []byte) {
	return o.Stdout.redact(o.marker, secrets), o.Stderr.redact(o.marker, secrets)
}

func (w *boundedOutput) redact(marker string, secrets []string) []byte {
	if w.redacted {
		return w.buffer.Bytes()
	}
	w.redacted = true
	raw := w.buffer.Bytes()
	cut := len(raw)
	if w.truncated {
		cut -= len(marker)
	}

	// Look past the marker boundary for a whole key. If the raw capture
	// itself ends mid-key, redact the possible prefix conservatively.
	// Expand escaped spellings like config.RedactSecrets without trimming
	// whitespace, and try longer keys first when two share a prefix.
	var candidates [256][][]byte
	hasCandidates := false
	for _, key := range redactionForms(secrets) {
		candidates[key[0]] = append(candidates[key[0]], []byte(key))
		hasCandidates = true
	}
	clean := boundedOutput{limit: w.limit}
	start := 0
	for i := 0; hasCandidates && i < cut && !clean.truncated; i++ {
		for _, key := range candidates[raw[i]] {
			if bytes.HasPrefix(raw[i:], key) || w.truncated && bytes.HasPrefix(key, raw[i:]) {
				_, _ = clean.Write(raw[start:i])
				_, _ = clean.Write([]byte("[REDACTED]"))
				start = min(i+len(key), cut)
				i = start - 1
				break
			}
		}
	}

	// Reuse the raw buffer when nothing matched. Short keys can expand
	// past the limit, so replacements use the same bounded writer.
	if start > 0 {
		_, _ = clean.Write(raw[start:cut])
		w.buffer = clean.buffer
		w.truncated = w.truncated || clean.truncated
	}
	if w.truncated {
		w.buffer.Truncate(min(w.buffer.Len(), w.limit-len(marker)))
		_, _ = w.buffer.WriteString(marker)
	}
	return w.buffer.Bytes()
}

func redactionForms(secrets []string) []string {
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
	forms := make([]string, 0, len(seen))
	for form := range seen {
		forms = append(forms, form)
	}
	slices.SortFunc(forms, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	return forms
}

// ReportOverflow preserves any provider failure alongside the affected streams.
func (o *Output) ReportOverflow(runError *string, evidence *[]string) {
	var streams []string
	if o.Stdout.truncated {
		streams = append(streams, "stdout")
	}
	if o.Stderr.truncated {
		streams = append(streams, "stderr")
	}
	if len(streams) == 0 {
		return
	}
	msg := fmt.Sprintf("%s probe output exceeded the %d-byte retention limit: %s", o.provider, o.Stdout.limit, strings.Join(streams, ", "))
	*evidence = append(*evidence, msg)
	if *runError != "" {
		*runError += "; "
	}
	*runError += msg
}

// DetectVersion returns an empty version on failure or truncation.
func DetectVersion(ctx context.Context, binaryPath string, secrets []string) string {
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	output := &boundedOutput{limit: 64 * 1024}
	// #nosec G204 -- binaryPath is resolved via exec.LookPath for the explicit probe target.
	//nolint:noctx // ownedprocess.Run owns cancellation while retaining the leader until cleanup.
	cmd := exec.Command(binaryPath, "--version")
	cmd.Env = config.WithoutAPIKeyEnvVars(os.Environ())
	// ownedprocess serializes writes to both destinations.
	cmd.Stdout = output
	cmd.Stderr = output
	if err := ownedprocess.Run(runCtx, cmd); err != nil || output.truncated {
		return ""
	}
	version := output.redact("", secrets)
	if output.truncated {
		return ""
	}
	return string(bytes.TrimSpace(version))
}
