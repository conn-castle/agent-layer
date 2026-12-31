// Package dispatchtest provides the fixtures shared by the Agent Dispatch
// package tests.
package dispatchtest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// RepoConfig selects the config values a fixture repository varies.
type RepoConfig struct {
	AntigravityModel             string
	ClaudeModel                  string
	ClaudeReasoningEffort        string
	ClaudeLocalConfigDir         bool
	CodexModel                   string
	CodexReasoningEffort         string
	CodexLocalConfigDir          bool
	DispatchMaxDepth             int
	DispatchSessionRetentionDays int
}

// WriteRepo creates a temporary Agent Layer project and returns its root.
func WriteRepo(t *testing.T, repoConfig RepoConfig) string {
	t.Helper()
	root := t.TempDir()
	paths := config.DefaultPaths(root)
	for _, dir := range []string{paths.InstructionsDir, paths.SkillsDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	localConfigLine := ""
	if repoConfig.ClaudeLocalConfigDir {
		localConfigLine = "local_config_dir = true\n"
	}
	codexLocalConfigLine := ""
	if repoConfig.CodexLocalConfigDir {
		codexLocalConfigLine = "local_config_dir = true\n"
	}
	antigravityModelLine := ""
	if repoConfig.AntigravityModel != "" {
		antigravityModelLine = fmt.Sprintf("model = %q\n", repoConfig.AntigravityModel)
	}
	dispatchBlock := ""
	if repoConfig.DispatchMaxDepth != 0 {
		dispatchBlock = fmt.Sprintf("max_depth = %d\n", repoConfig.DispatchMaxDepth)
	}
	if repoConfig.DispatchSessionRetentionDays != 0 {
		dispatchBlock += fmt.Sprintf("session_retention_days = %d\n", repoConfig.DispatchSessionRetentionDays)
	}
	configToml := fmt.Sprintf(`
[[instructions.local]]
selectors = ["00_rules.md"]
order = 0

[dispatch]
%s

[approvals]
mode = "all"

[agents.antigravity]
enabled = true
%s

[agents.claude]
enabled = true
model = %q
reasoning_effort = %q
%s
[agents.claude_vscode]
enabled = false

[agents.codex]
enabled = true
model = %q
reasoning_effort = %q
%s

[agents.vscode]
enabled = false

[agents.copilot_cli]
enabled = false

[agents.grok]
enabled = false

[agents.muse]
enabled = false

[warnings]
instruction_token_threshold = 50000
mcp_server_threshold = 50
`, dispatchBlock, antigravityModelLine, repoConfig.ClaudeModel, repoConfig.ClaudeReasoningEffort, localConfigLine,
		repoConfig.CodexModel, repoConfig.CodexReasoningEffort, codexLocalConfigLine)
	if err := os.WriteFile(paths.ConfigPath, []byte(configToml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(paths.EnvPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}
	if err := os.WriteFile(filepath.Join(paths.InstructionsDir, "00_rules.md"), []byte("base"), 0o600); err != nil {
		t.Fatalf("write instructions: %v", err)
	}
	skillDir := filepath.Join(paths.SkillsDir, "review-plan")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatalf("mkdir skill: %v", err)
	}
	skill := "---\nname: review-plan\ndescription: Review a plan.\n---\n\nReview it.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skill), 0o600); err != nil {
		t.Fatalf("write skill: %v", err)
	}
	if err := os.WriteFile(paths.CommandsAllow, []byte(""), 0o600); err != nil {
		t.Fatalf("write commands.allow: %v", err)
	}
	block, err := templates.Read("gitignore.block")
	if err != nil {
		t.Fatalf("read gitignore block: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "gitignore.block"), block, 0o600); err != nil {
		t.Fatalf("write gitignore block: %v", err)
	}
	return root
}

// WriteExecutable creates or replaces an executable test fixture.
func WriteExecutable[T string | []byte](t *testing.T, path string, content T) {
	t.Helper()
	// A concurrent fork can inherit the writable descriptor until exec,
	// causing an immediate exec of the fixture to fail with ETXTBSY.
	syscall.ForkLock.RLock()
	err := os.WriteFile(path, []byte(content), 0o700) // #nosec G306,G703 -- test-owned executable fixture.
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
}

// ReapWorker reaps a real detached worker so it cannot outlive the
// test. The worker is a released child of the test binary, so it is reaped
// directly rather than probed, which would report its zombie as alive.
func ReapWorker(t *testing.T, pid int) {
	t.Helper()
	if pid <= 0 {
		t.Errorf("detached worker PID = %d", pid)
		return
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var status syscall.WaitStatus
		reaped, err := syscall.Wait4(pid, &status, syscall.WNOHANG, nil)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case err != nil:
			t.Errorf("wait for detached worker %d: %v", pid, err)
			return
		case reaped == pid:
			return
		case time.Now().After(deadline):
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_, _ = syscall.Wait4(pid, &status, 0, nil)
			t.Errorf("detached worker %d did not exit within 10s", pid)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Isolate clears inherited dispatch settings and hides the named provider CLIs
// installed on PATH, so no test reaches a real provider. Call cleanup after the suite.
func Isolate(providers ...string) (cleanup func() error, err error) {
	for _, key := range []string{clients.EnvDispatchActive, clients.EnvDispatchMaxDepth, config.EnvBenchmarkWorkspace, config.EnvBenchmarkDispatchTargets} {
		_ = os.Unsetenv(key)
	}
	path, shadowRoot, err := hideProviders(os.Getenv("PATH"), providers)
	if err == nil {
		err = os.Setenv("PATH", path)
	}
	return func() error {
		if shadowRoot == "" {
			return nil
		}
		return os.RemoveAll(shadowRoot) // #nosec G703 -- shadowRoot is the temporary directory Isolate created.
	}, err
}

// hideProviders replaces every PATH entry that contains a dispatch provider
// binary with a shadow directory linking everything else in it, so system
// tools that share a directory with a provider stay reachable. Tests install
// stub providers in their own directories instead.
func hideProviders(path string, providers []string) (string, string, error) {
	shadowRoot := ""
	dirs := filepath.SplitList(path)
	for i, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil || !slices.ContainsFunc(entries, func(entry os.DirEntry) bool { return slices.Contains(providers, entry.Name()) }) {
			continue
		}
		if shadowRoot == "" {
			if shadowRoot, err = os.MkdirTemp("", "agentdispatch-path-"); err != nil {
				return "", "", err
			}
		}
		source, err := filepath.Abs(dir)
		if err != nil {
			return "", shadowRoot, err
		}
		shadow := filepath.Join(shadowRoot, strconv.Itoa(i))
		if err := os.Mkdir(shadow, 0o700); err != nil {
			return "", shadowRoot, err
		}
		for _, entry := range entries {
			if !slices.Contains(providers, entry.Name()) {
				if err := os.Symlink(filepath.Join(source, entry.Name()), filepath.Join(shadow, entry.Name())); err != nil {
					return "", shadowRoot, err
				}
			}
		}
		dirs[i] = shadow
	}
	return strings.Join(dirs, string(os.PathListSeparator)), shadowRoot, nil
}
