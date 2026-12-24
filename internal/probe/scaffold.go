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
	disallowed := stagingDisallowedRoots(tmpRoot)
	candidates := []string{os.TempDir(), "/tmp", "/var/tmp"}
	seen := make(map[string]bool, len(candidates))
	var lastErr error
	for _, parent := range candidates {
		if parent == "" {
			continue
		}
		resolvedParent := providerhome.ResolvePath(parent)
		if resolvedParent == "" || seen[resolvedParent] {
			continue
		}
		seen[resolvedParent] = true
		if pathWithinAny(resolvedParent, disallowed) {
			continue
		}
		stageDir, err := os.MkdirTemp(resolvedParent, "al-probe-"+provider+"-")
		if err != nil {
			lastErr = err
			continue
		}
		resolvedStage := providerhome.ResolvePath(stageDir)
		if pathWithinAny(resolvedStage, disallowed) {
			_ = os.RemoveAll(stageDir)
			continue
		}
		return stageDir, nil
	}
	if lastErr != nil {
		return "", fmt.Errorf("create %s probe staging dir outside repository: %w", provider, lastErr)
	}
	return "", fmt.Errorf("create %s probe staging dir: no temporary directory is available outside the repository", provider)
}

func stagingDisallowedRoots(tmpRoot string) []string {
	absTmp, err := filepath.Abs(tmpRoot)
	if err != nil {
		return nil
	}
	resolved := providerhome.ResolvePath(absTmp)
	if resolved == "" {
		return nil
	}
	roots := []string{resolved}
	for cur := resolved; ; {
		if filepath.Base(cur) == ".agent-layer" {
			if parent := filepath.Dir(cur); parent != cur {
				roots = append(roots, parent)
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if gitRoot, found, err := projectroot.FindGitRoot(resolved); err == nil && found {
		if resolvedGit := providerhome.ResolvePath(gitRoot); resolvedGit != "" {
			roots = append(roots, resolvedGit)
		}
	}
	return roots
}

func pathWithinAny(candidate string, disallowed []string) bool {
	for _, root := range disallowed {
		if root != "" && projectpaths.Contains(root, candidate) {
			return true
		}
	}
	return false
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
		if len(secrets) > 0 && config.ContainsAnySecret(string(data), secrets) {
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
