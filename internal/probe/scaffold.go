package probe

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/conn-castle/agent-layer/internal/config"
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
