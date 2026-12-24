package agentoptions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/clients/grok"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/ownedprocess"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

// The test executable doubles as a harness so protocol, environment, working
// directory, and cancellation checks exercise the production process boundary.
func TestMain(m *testing.M) {
	if mode := os.Getenv("AL_TEST_MODEL_HARNESS"); mode != "" {
		runModelHarness(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runModelHarness(mode string) {
	if path := os.Getenv("AL_TEST_GROK_RUNS"); path != "" {
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304,G703 -- test-owned run log.
		if err != nil {
			os.Exit(14)
		}
		_, err = fmt.Fprintf(file, "%q %q\n", os.Getenv(grok.EnvHome), os.Getenv(grok.EnvAuthPath))
		closeErr := file.Close()
		if err != nil || closeErr != nil {
			os.Exit(15)
		}
	}
	if mode == "retained-child" {
		// Publish readiness only once a group SIGINT/SIGTERM can no longer stop it.
		signal.Ignore(syscall.SIGINT, syscall.SIGTERM)
		pidFile := os.Getenv("AL_TEST_CHILD_PID_FILE")
		if os.WriteFile(pidFile+".tmp", []byte(strconv.Itoa(os.Getpid())), 0o600) != nil || os.Rename(pidFile+".tmp", pidFile) != nil { // #nosec G703 -- test-owned PID path.
			os.Exit(12)
		}
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(os.Getenv("AL_TEST_CHILD_RELEASE_FILE")); err == nil { // #nosec G703 -- test-owned release path.
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		return
	}
	if pidFile := os.Getenv("AL_TEST_CHILD_PID_FILE"); pidFile != "" && strings.HasPrefix(mode, "descendant-") {
		path, err := os.Executable()
		if err != nil {
			os.Exit(10)
		}
		child := exec.Command(path) // #nosec G204 -- current test executable.
		child.Env = clients.SetEnv(os.Environ(), "AL_TEST_MODEL_HARNESS", "retained-child")
		child.Stdout = os.Stdout
		if err := child.Start(); err != nil {
			os.Exit(11)
		}
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(pidFile); err == nil { // #nosec G703 -- test-owned PID path.
				break
			}
			if time.Now().After(deadline) {
				os.Exit(13)
			}
		}
		switch mode {
		case "descendant-hang":
			time.Sleep(time.Minute)
			return
		case "descendant-grok":
			fmt.Println("Available models:\n  * future-grok")
			return
		case "descendant-antigravity":
			fmt.Println("future-id\tFuture Display Name")
			return
		}
	}
	if mode == "stdout-silent-exit" {
		return
	}
	if mode == "stdout-exit" {
		fmt.Print(strings.Repeat(" ", maxDiscoveryBytes+1))
		return
	}
	if strings.HasPrefix(mode, "claude-refresh-") {
		runClaudeRefreshHarness(mode)
		return
	}
	if strings.HasPrefix(mode, "copilot") {
		runCopilotHarness(mode)
		return
	}
	if strings.HasPrefix(mode, "codex") {
		// Native Codex refuses to start when its selected CODEX_HOME is absent.
		if home := os.Getenv("CODEX_HOME"); home != "" {
			if info, err := os.Stat(home); err != nil || !info.IsDir() { // #nosec G703 -- test harness checks its own CODEX_HOME.
				os.Exit(4)
			}
		}
	}
	if mode == "environment" {
		cwd, _ := os.Getwd()
		if os.Getenv("GROK_HOME") != filepath.Join(cwd, ".grok-config") || os.Getenv("AL_TEST_PROJECT_VALUE") != "project-value" || os.Getenv("AL_DISPATCH_ACTIVE") != "" {
			os.Exit(3)
		}
		fmt.Println("Available models:\n  * future-model (default)")
		return
	}
	if mode == "grok" {
		if strings.Join(os.Args[1:], " ") != "--no-auto-update models" {
			os.Exit(3)
		}
		fmt.Println("Default model: future-model\n\nAvailable models:\n  * future-model (default)\n  - another-model")
		return
	}
	if mode == "grok-expired-session" {
		// Real Grok prints its stale status, then persists a silent refresh
		// before listing models; only a completed run saves the refresh.
		marker := os.Getenv("AL_TEST_GROK_REFRESHED")
		if _, err := os.Stat(marker); err == nil { // #nosec G703 -- marker path is inside the test-owned temporary directory.
			fmt.Println("You are logged in with grok.com.\n\nAvailable models:\n  * refreshed-model (default)")
			return
		}
		fmt.Println("You are not authenticated.")
		time.Sleep(200 * time.Millisecond)
		if err := os.WriteFile(marker, nil, 0o600); err != nil { // #nosec G703 -- marker path is inside the test-owned temporary directory.
			os.Exit(3)
		}
		fmt.Println("\nAvailable models:\n  * refreshed-model (default)")
		return
	}
	if strings.HasPrefix(mode, "grok-login-") {
		credential := os.Getenv(grok.EnvAuthPath)
		if credential == "" {
			credential = filepath.Join(os.Getenv(grok.EnvHome), "auth.json")
		}
		if err := os.Remove(credential); err != nil && !os.IsNotExist(err) { // #nosec G703 -- test-owned dummy credential.
			os.Exit(3)
		}
		var err error
		switch mode {
		case "grok-login-directory":
			err = os.Mkdir(credential, 0o700) // #nosec G703 -- test-owned credential path.
		case "grok-login-dangling":
			err = os.Symlink("missing-target", credential) // #nosec G703 -- test-owned credential path.
		case "grok-login-stat-error":
			err = os.Symlink(filepath.Base(credential), credential) // #nosec G703 -- test-owned symlink loop.
		}
		if err != nil {
			os.Exit(3)
		}
		fmt.Println("You are not authenticated.")
		return
	}
	if mode == "unauthenticated-empty" {
		fmt.Println("You are not authenticated.")
		return
	}
	if mode == "unauthenticated" {
		fmt.Println("You are not authenticated.\nAvailable models:\n  * fallback")
		return
	}
	if mode == "unauthenticated-exit-error" {
		fmt.Println("You are not authenticated.\nAvailable models:\n  unexpected")
		os.Exit(1)
	}
	if mode == "bad-output" {
		fmt.Println("unexpected output")
		return
	}
	if mode == "exit-error" {
		fmt.Println("Available models:\n  - misleading-model")
		os.Exit(2)
	}
	if mode == "hang" {
		if slices.Contains(os.Args, "--input-format") {
			_, _ = io.Copy(io.Discard, os.Stdin)
			return
		}
		time.Sleep(time.Minute)
		return
	}
	if mode == "oversized" {
		fmt.Print(strings.Repeat("x", maxDiscoveryBytes+1))
		return
	}
	if mode == "antigravity" {
		cwd, _ := os.Getwd()
		if !strings.Contains(strings.Join(os.Args[1:], " "), "--gemini_dir="+filepath.Join(cwd, ".agy")) || os.Getenv("AGY_CLI_DISABLE_AUTO_UPDATE") != "1" || os.Getenv("AL_TEST_PROJECT_VALUE") != "project-value" {
			os.Exit(3)
		}
		fmt.Println("future-id\tFuture Display Name")
		return
	}
	if mode == "antigravity-no-project" {
		if strings.Join(os.Args[1:], " ") != "models" || os.Getenv("AGY_CLI_DISABLE_AUTO_UPDATE") != "1" || !stdinIsNullDevice() {
			os.Exit(3)
		}
		fmt.Print("\nmedium-id\tGemini Flash (Medium)\nhigh-id\tGemini Flash (High)\n")
		return
	}
	if mode == "antigravity-empty" {
		fmt.Println()
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var msg map[string]any
		if json.Unmarshal(scanner.Bytes(), &msg) != nil {
			os.Exit(4)
		}
		if mode == "claude" || mode == "claude-error" {
			request, _ := msg["request"].(map[string]any)
			if msg["type"] != "control_request" || request["subtype"] != "initialize" {
				os.Exit(5)
			}
			subtype := "success"
			if mode == "claude-error" {
				subtype = "error"
			}
			_ = encoder.Encode(map[string]any{"type": "control_response", "response": map[string]any{"request_id": msg["request_id"], "subtype": subtype, "response": map[string]any{"models": []map[string]string{{"value": "future-claude"}}}}})
			continue
		}
		switch msg["method"] {
		case "initialize":
			if mode == "muse-noisy" {
				_ = encoder.Encode(map[string]any{"jsonrpc": copilotJSONRPCVersion, "method": "noise", "params": map[string]any{}})
			}
			_ = encoder.Encode(map[string]any{"id": msg["id"], "result": map[string]string{"userAgent": "fixture"}})
		case "initialized":
		case "model/list":
			params := msg["params"].(map[string]any)
			if mode == "muse" || mode == "muse-noisy" || mode == "muse-empty" || mode == "muse-missing-models" {
				if mode == "muse-missing-models" {
					_ = encoder.Encode(map[string]any{"jsonrpc": copilotJSONRPCVersion, "id": msg["id"], "result": map[string]any{"catalog": []any{}}})
					continue
				}
				models := []map[string]string{}
				if mode == "muse-noisy" {
					_ = encoder.Encode(map[string]any{"jsonrpc": copilotJSONRPCVersion, "method": "noise", "params": map[string]any{}})
				}
				if mode == "muse" || mode == "muse-noisy" {
					models = append(models, map[string]string{"modelId": "future-muse"}, map[string]string{"modelId": "another-muse"})
				}
				_ = encoder.Encode(map[string]any{"jsonrpc": copilotJSONRPCVersion, "id": msg["id"], "result": map[string]any{"models": models}})
				continue
			}
			if mode == "codex-error" {
				_ = encoder.Encode(map[string]any{"id": msg["id"], "error": map[string]any{"code": -32000}})
				continue
			}
			var cursor any = "next-page"
			model := "future-codex"
			if params["cursor"] == "next-page" && mode != "codex-loop" {
				cursor = nil
				model = "another-codex"
			}
			_ = encoder.Encode(map[string]any{"method": "notification"})
			_ = encoder.Encode(map[string]any{"id": msg["id"], "result": map[string]any{"data": []map[string]string{{"model": model}}, "nextCursor": cursor}})
		default:
			os.Exit(6)
		}
	}
}

const claudeRefreshSuccess = "success"

// runClaudeRefreshHarness models a spent refresh token whose replacement is
// saved during graceful shutdown, after the catalog response. The trailing
// output also forces the parent to drain stdout rather than only call Wait.
func runClaudeRefreshHarness(mode string) {
	cwd, _ := os.Getwd()
	credential := filepath.Join(cwd, ".claude-config", ".credentials.json")
	if os.Getenv("CLAUDE_CONFIG_DIR") != filepath.Dir(credential) || os.Getenv("AL_TEST_PROJECT_VALUE") != "project-value" || os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") != "fake-access-token" {
		os.Exit(3)
	}
	content, err := os.ReadFile(credential) // #nosec G304,G703 -- test-owned credential fixture.
	if err != nil || string(content) != "old-refresh-token" {
		os.Exit(3)
	}
	decoder := json.NewDecoder(os.Stdin)
	var request struct {
		ID string `json:"request_id"`
	}
	if decoder.Decode(&request) != nil {
		os.Exit(4)
	}
	if mode == "claude-refresh-early-exit" {
		os.Exit(1)
	}
	if err := os.WriteFile(credential+".spent", nil, 0o600); err != nil { // #nosec G703 -- test-owned marker.
		os.Exit(3)
	}
	switch mode {
	case "claude-refresh-timeout", "claude-refresh-cancel", "claude-refresh-held-timeout", "claude-refresh-held-timeout-exit-error":
		// A deadline/cancellation must close stdin without killing the child.
	case "claude-refresh-malformed":
		fmt.Println("invalid-json")
	case "claude-refresh-oversized":
		fmt.Print(strings.Repeat(" ", maxDiscoveryBytes+1))
	default:
		subtype := claudeRefreshSuccess
		if mode == "claude-refresh-rejected" {
			subtype = "error"
		}
		_, _ = fmt.Fprintf(os.Stdout, `{"type":"control_response","response":{"request_id":%q,"subtype":%q,"response":{"models":[{"value":"account-model"}]}}}`+"\n", request.ID, subtype)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	if strings.Contains(mode, "held") {
		if err := os.WriteFile(credential+".draining", nil, 0o600); err != nil { // #nosec G703 -- test-owned marker.
			os.Exit(3)
		}
		for {
			if _, err := os.Stat(credential + ".release"); err == nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
	} else {
		time.Sleep(200 * time.Millisecond)
	}
	fmt.Print(strings.Repeat(" ", maxDiscoveryBytes+1))
	if err := os.WriteFile(credential, []byte("new-refresh-token"), 0o600); err != nil { // #nosec G304,G703 -- test-owned credential fixture.
		os.Exit(3)
	}
	if strings.HasSuffix(mode, "exit-error") {
		os.Exit(2)
	}
}

// stdinIsNullDevice distinguishes the null device from a pipe, which would also
// reach EOF once closed, then confirms that reading stdin ends immediately.
func stdinIsNullDevice() bool {
	stdin, err := os.Stdin.Stat()
	if err != nil || stdin.Mode()&os.ModeNamedPipe != 0 || stdin.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	if err != nil || !os.SameFile(stdin, null) {
		return false
	}
	input, err := io.ReadAll(os.Stdin)
	return err == nil && len(input) == 0
}

func harnessRequest(t *testing.T, mode string) DiscoveryRequest {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return DiscoveryRequest{Env: []string{"AL_TEST_MODEL_HARNESS=" + mode}, LookPath: func(string) (string, error) { return path, nil }, Timeout: 3 * time.Second}
}

func claudeRefreshRequest(t *testing.T, mode string) (DiscoveryRequest, string) {
	t.Helper()
	req := harnessRequest(t, "claude-refresh-"+mode)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	credential := filepath.Join(root, ".claude-config", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(credential), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credential, []byte("old-refresh-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	localConfigDir := true
	req.Project = &config.ProjectConfig{Root: root, Env: map[string]string{"AL_TEST_PROJECT_VALUE": "project-value", "CLAUDE_CODE_OAUTH_TOKEN": "fake-access-token"}, Config: config.Config{Agents: config.AgentsConfig{Claude: config.ClaudeConfig{LocalConfigDir: &localConfigDir}}}}
	return req, credential
}

func TestDiscoverModelsThroughHarnessProtocols(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent, mode string
		want        []string
	}{
		{"claude", "claude", []string{"future-claude"}},
		{"codex", "codex", []string{"future-codex", "another-codex"}},
		{"grok", "grok", []string{"future-model", "another-model"}},
		{"copilot_cli", "copilot", []string{"future-copilot", "another-copilot"}},
		{"muse", "muse", []string{"future-muse", "another-muse"}},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			t.Parallel()
			got, err := DiscoverModels(tc.agent, harnessRequest(t, tc.mode))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("models=%v want=%v", got, tc.want)
			}
		})
	}
}

func TestGrokDiscoveryReportsSilentlyRefreshedSession(t *testing.T) {
	t.Parallel()
	req := harnessRequest(t, "grok-expired-session")
	home := t.TempDir()
	credential := filepath.Join(home, "auth.json")
	if err := os.WriteFile(credential, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(t.TempDir(), "runs")
	req.Env = append(req.Env, grok.EnvHome+"="+home, "AL_TEST_GROK_RUNS="+runs,
		"AL_TEST_GROK_REFRESHED="+filepath.Join(t.TempDir(), "refreshed"))
	got, err := DiscoverModels("grok", req)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"refreshed-model"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("models=%v want=%v", got, want)
	}
	content, err := os.ReadFile(credential) // #nosec G304 -- test-owned dummy credential.
	if err != nil || string(content) != "{}" {
		t.Fatalf("dummy credential changed: content=%q err=%v", content, err)
	}
	assertGrokHarnessRuns(t, runs, home, "", 2)
}

func assertGrokHarnessRuns(t *testing.T, path, home, authPath string, count int) {
	t.Helper()
	content, err := os.ReadFile(path) // #nosec G304 -- test-owned run log.
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat(strconv.Quote(home)+" "+strconv.Quote(authPath)+"\n", count); string(content) != want {
		t.Fatalf("harness runs/homes=%q want=%q", content, want)
	}
}

func grokFixtureDir(t *testing.T) string {
	t.Helper()
	path, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGrokDiscoveryDistinguishesLoginFileObservations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode, selection, entry, authEnv, outcome string
		permissions                                    os.FileMode
	}{
		{"absent", "unauthenticated-empty", "inherited", "", "", "absent", 0o600},
		{"removed", "grok-login-removed", "inherited", "file", "", "removed", 0o600},
		{"still-present", "unauthenticated-empty", "inherited", "file", "", "present", 0o600},
		{"unreadable", "unauthenticated-empty", "inherited", "file", "", "present", 0o000},
		{"empty-file", "unauthenticated-empty", "inherited", "empty", "", "present", 0o600},
		{"directory", "unauthenticated-empty", "inherited", "directory", "", "generic", 0o700},
		{"dangling-symlink", "unauthenticated-empty", "inherited", "dangling", "", "generic", 0o600},
		{"regular-symlink", "unauthenticated-empty", "inherited", "symlink", "", "present", 0o600},
		{"directory-after-retry", "grok-login-directory", "inherited", "file", "", "generic", 0o600},
		{"dangling-after-retry", "grok-login-dangling", "inherited", "file", "", "generic", 0o600},
		{"stat-error-after-retry", "grok-login-stat-error", "inherited", "file", "", "generic", 0o600},
		{"project-removed", "grok-login-removed", "project", "file", "", "removed", 0o600},
		{"project-absent", "unauthenticated-empty", "project", "", "", "absent", 0o600},
		{"relative-inherited", "grok-login-removed", "relative", "file", "", "removed", 0o600},
		{"default-home", "unauthenticated-empty", "default", "file", "", "present", 0o600},
		{"empty-home-override", "unauthenticated-empty", "empty", "file", "", "present", 0o600},
		{"duplicate-home-override", "grok-login-removed", "duplicate", "file", "", "removed", 0o600},
		{"api-key", "unauthenticated-empty", "inherited", "file", grok.EnvAPIKey + "=dummy-marker", "generic", 0o600},
		{"api-key-alias", "unauthenticated-empty", "inherited", "file", grok.EnvCodeAPIKey + "=dummy-marker", "generic", 0o600},
		{"inline-auth", "unauthenticated-empty", "inherited", "file", grok.EnvAuth + "=dummy-marker", "generic", 0o600},
		{"empty-api-key", "unauthenticated-empty", "inherited", "file", grok.EnvAPIKey + "=", "generic", 0o600},
		{"empty-api-key-alias", "unauthenticated-empty", "inherited", "file", grok.EnvCodeAPIKey + "=", "generic", 0o600},
		{"empty-inline-auth", "unauthenticated-empty", "inherited", "file", grok.EnvAuth + "=", "present", 0o600},
		{"empty-auth-path", "unauthenticated-empty", "inherited", "file", grok.EnvAuthPath + "=", "present", 0o600},
		{"project-api-key", "unauthenticated-empty", "project-key", "file", "", "generic", 0o600},
		{"auth-path", "grok-login-removed", "override", "file", "", "removed", 0o600},
		{"absent-auth-path", "unauthenticated-empty", "override", "", "", "absent", 0o600},
		{"relative-auth-path", "grok-login-removed", "relative-override", "file", "", "removed", 0o600},
		{"project-relative-auth-path", "grok-login-removed", "project-override", "file", "", "removed", 0o600},
		{"api-key-with-auth-path", "unauthenticated-empty", "override", "file", grok.EnvAPIKey + "=dummy-marker", "generic", 0o600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := harnessRequest(t, tc.mode)
			userHome := grokFixtureDir(t)
			home := grokFixtureDir(t)
			childHome := home
			childAuthPath := ""
			req.Env = append(req.Env, "HOME="+userHome)
			switch tc.selection {
			case "project", "project-key", "project-override":
				req.Project = &config.ProjectConfig{Root: grokFixtureDir(t), Env: map[string]string{grok.EnvHome: grokFixtureDir(t)}}
				home = grok.HomeDir(req.Project.Root)
				childHome = home
				// An inherited login must not classify an empty project home.
				inherited := grokFixtureDir(t)
				if err := os.WriteFile(filepath.Join(inherited, "auth.json"), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
				req.Env = append(req.Env, grok.EnvHome+"="+inherited)
				if tc.selection == "project-key" {
					req.Project.Env[grok.EnvAPIKey] = "dummy-marker"
				}
			case "relative":
				cwd, err := os.Getwd()
				if err != nil {
					t.Fatal(err)
				}
				childHome, err = filepath.Rel(cwd, home)
				if err != nil {
					t.Fatal(err)
				}
				req.Env = append(req.Env, grok.EnvHome+"="+childHome)
			case "default", "empty":
				home = filepath.Join(userHome, ".grok")
				childHome = ""
				if tc.selection == "empty" {
					req.Env = append(req.Env, grok.EnvHome+"=")
				}
			case "duplicate":
				// exec passes the last value for duplicate environment keys.
				req.Env = append(req.Env, grok.EnvHome+"="+grokFixtureDir(t), grok.EnvHome+"="+home)
			default:
				req.Env = append(req.Env, grok.EnvHome+"="+home)
			}
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			credential := filepath.Join(home, "auth.json")
			if strings.Contains(tc.selection, "override") {
				// The default file is unrelated when GROK_AUTH_PATH is set.
				if err := os.WriteFile(credential, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
				credential = filepath.Join(grokFixtureDir(t), "login.json")
				childAuthPath = credential
				switch tc.selection {
				case "project-override":
					credential = filepath.Join(req.Project.Root, "login.json")
					childAuthPath = "login.json"
				case "relative-override":
					cwd, err := os.Getwd()
					if err != nil {
						t.Fatal(err)
					}
					childAuthPath, err = filepath.Rel(cwd, credential)
					if err != nil {
						t.Fatal(err)
					}
				}
				req.Env = append(req.Env, grok.EnvAuthPath+"="+childAuthPath)
			}
			switch tc.entry {
			case "file", "empty":
				content := []byte("{}")
				if tc.entry == "empty" {
					content = nil
				}
				if err := os.WriteFile(credential, content, tc.permissions); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(credential, tc.permissions); err != nil {
					t.Fatal(err)
				}
			case "dangling", "symlink":
				target := filepath.Join(grokFixtureDir(t), "target.json")
				if tc.entry == "symlink" {
					if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(target, credential); err != nil {
					t.Fatal(err)
				}
			}
			if tc.authEnv != "" {
				req.Env = append(req.Env, tc.authEnv)
			}
			runs := filepath.Join(t.TempDir(), "runs")
			req.Env = append(req.Env, "AL_TEST_GROK_RUNS="+runs)
			models, err := DiscoverModels(agentGrok, req)
			if models != nil || !errors.Is(err, errGrokUnauthenticated) {
				t.Fatalf("models=%v error=%v, want unauthenticated", models, err)
			}
			want := "grok model discovery: "
			switch tc.outcome {
			case "absent":
				want += fmt.Sprintf("harness is not authenticated; no Grok login file was present at %s before discovery; sign in using al grok", strconv.QuoteToASCII(credential))
			case "removed":
				want += fmt.Sprintf("harness is not authenticated; the Grok login file present at %s before discovery was removed during lookup; sign in again using al grok", strconv.QuoteToASCII(credential))
			case "present":
				want += fmt.Sprintf("harness is not authenticated although a Grok login file was present at %s before discovery; run al grok to let Grok refresh it or sign in again", strconv.QuoteToASCII(credential))
			default:
				want += errGrokUnauthenticated.Error()
			}
			if err.Error() != want {
				t.Fatalf("error=%q want=%q", err, want)
			}
			assertGrokHarnessRuns(t, runs, childHome, childAuthPath, 2)
			info, statErr := os.Lstat(credential)
			if tc.outcome == "removed" || tc.entry == "" {
				if !os.IsNotExist(statErr) {
					t.Fatalf("credential should be absent after discovery: %v", statErr)
				}
			} else if !strings.HasPrefix(tc.mode, "grok-login-") && tc.entry != "symlink" && tc.entry != "dangling" {
				if statErr != nil || info.Mode().Perm() != tc.permissions {
					t.Fatalf("credential metadata changed: info=%v err=%v", info, statErr)
				}
			}
			if childAuthPath != "" {
				info, err := os.Stat(filepath.Join(home, "auth.json"))
				if err != nil || !info.Mode().IsRegular() {
					t.Fatalf("unrelated default login file changed: info=%v err=%v", info, err)
				}
			}
		})
	}
}

func TestGrokDiscoveryUnknownLoginStateKeepsGenericError(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"no-home", "stat-error"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			req := harnessRequest(t, "unauthenticated-empty")
			if state == "stat-error" {
				// Traversing a symlink loop deterministically fails, even as root.
				loop := filepath.Join(t.TempDir(), "loop")
				if err := os.Symlink("loop", loop); err != nil {
					t.Fatal(err)
				}
				req.Env = append(req.Env, grok.EnvHome+"="+loop)
			}
			runs := filepath.Join(t.TempDir(), "runs")
			req.Env = append(req.Env, "AL_TEST_GROK_RUNS="+runs)
			_, err := DiscoverModels(agentGrok, req)
			if !errors.Is(err, errGrokUnauthenticated) || err.Error() != "grok model discovery: "+errGrokUnauthenticated.Error() {
				t.Fatalf("unknown login state error=%v", err)
			}
			childHome, _ := clients.GetEnv(req.Env, grok.EnvHome)
			assertGrokHarnessRuns(t, runs, childHome, "", 2)
		})
	}
}

func TestGrokLoginErrorBoundsAndQuotesPath(t *testing.T) {
	for _, path := range []string{
		strings.Repeat("x", 510) + "\n\x1b" + strings.Repeat("y", 1024),
		strings.Repeat("\n\x00\x1b", 1024),
		strings.Repeat("界", 1024),
		strings.Repeat("界\x1b\n", 1024),
	} {
		for _, state := range []struct{ stored, removed bool }{{}, {true, true}, {true, false}} {
			err := &grokLoginError{grokLoginState: grokLoginState{path: path, stored: state.stored}, removed: state.removed, cause: errGrokUnauthenticated}
			message := err.Error()
			if !utf8.ValidString(message) || strings.ContainsAny(message, "\n\x00\x1b") || !strings.Contains(message, `"...`) || len(message) > 700 {
				t.Fatalf("unbounded or unsanitized diagnostic: %q", message)
			}
			start := strings.IndexByte(message, '"')
			quotedPath, _, truncated := strings.Cut(message[start:], "...")
			prefix, quoteErr := strconv.Unquote(quotedPath)
			if !truncated || quoteErr != nil || !strings.HasPrefix(path, prefix) || len(quotedPath)+len("...") > 512 {
				t.Fatalf("invalid or unbounded quoted prefix %q: %v", quotedPath, quoteErr)
			}
			if !errors.Is(err, errGrokUnauthenticated) {
				t.Fatal("authentication sentinel lost")
			}
		}
	}
}

func TestClaudeDiscoveryCompletesRefreshBeforeReturning(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{claudeRefreshSuccess, "rejected", "malformed", "oversized", "timeout", "held-cancel-during-shutdown", "cancel", "exit-error"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			req, credential := claudeRefreshRequest(t, mode)
			cancelDuringShutdown := mode == "held-cancel-during-shutdown"
			if mode == "timeout" {
				req.Timeout = 100 * time.Millisecond
			}
			var release <-chan error
			if mode == "cancel" || cancelDuringShutdown {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				req.Context = ctx
				marker := ".spent"
				released := make(chan error, 1)
				if cancelDuringShutdown {
					// The fixture has sent its response and observed stdin close.
					marker = ".draining"
					release = released
				}
				go func() {
					ticker := time.NewTicker(time.Millisecond)
					defer ticker.Stop()
					for {
						if _, err := os.Stat(credential + marker); err == nil {
							cancel()
							if cancelDuringShutdown {
								released <- os.WriteFile(credential+".release", nil, 0o600)
							}
							return
						}
						select {
						case <-ctx.Done():
							return
						case <-ticker.C:
						}
					}
				}()
			}
			models, err := DiscoverModels(agentClaude, req)
			if mode == claudeRefreshSuccess || cancelDuringShutdown {
				if err != nil || !reflect.DeepEqual(models, []string{"account-model"}) {
					t.Fatalf("models=%v error=%v", models, err)
				}
			} else if err == nil || len(models) != 0 {
				t.Fatalf("expected discovery failure, models=%v error=%v", models, err)
			}
			if mode == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected deadline error, got %v", err)
			}
			if mode == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatalf("expected cancellation error, got %v", err)
			}
			content, readErr := os.ReadFile(credential) // #nosec G304 -- test-owned credential fixture.
			if readErr != nil || string(content) != "new-refresh-token" {
				t.Fatalf("refresh was interrupted: credential=%q error=%v", content, readErr)
			}
			if cancelDuringShutdown {
				if err := <-release; err != nil {
					t.Fatalf("release Claude shutdown fixture: %v", err)
				}
			}
		})
	}
}

func TestClaudeFailedDiscoveryDoesNotRepeatErrorDuringCleanup(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"early-exit", "rejected", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			req, _ := claudeRefreshRequest(t, mode)
			var cleanup DiscoveryCleanup
			req.Cleanup = &cleanup
			defer func() { _ = cleanup.Close() }()
			if _, err := DiscoverModels(agentClaude, req); err == nil {
				t.Fatal("failed initialization reported success")
			}
			if err := cleanup.Close(); err != nil {
				t.Fatalf("lookup failure reported again as shutdown failure: %v", err)
			}
		})
	}
}

func TestCancelledCleanupWaitRetainsShutdownError(t *testing.T) {
	var cleanup DiscoveryCleanup
	finish, err := cleanup.begin()
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("native shutdown failed")
	finish(failure)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := cleanup.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter consumed shutdown error: %v", err)
	}
	if err := cleanup.Close(); !errors.Is(err, failure) {
		t.Fatalf("owner lost shutdown error: %v", err)
	}
}

func TestClaudeCleanupStopsDrainingAfterNativeExit(t *testing.T) {
	t.Parallel()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	// Keep the parent's write end open, simulating a descendant that inherited
	// stdout. The child also fills the pipe, requiring a concurrent drain.
	cmd := exec.Command(path) // #nosec G204 -- the hermetic test executable.
	cmd.Env = []string{"AL_TEST_MODEL_HARNESS=stdout-exit"}
	cmd.Stdout = writer
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		drainErr, waitErr := waitForClaudeExit(cmd.Wait, reader)
		done <- errors.Join(drainErr, waitErr)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		_ = writer.Close()
		<-done
		t.Fatal("cleanup waited for inherited stdout after native exit")
	}
}

func TestClaudeCancellationReleasesInheritedStdoutBeforeReply(t *testing.T) {
	t.Parallel()
	req := harnessRequest(t, "stdout-silent-exit")
	path, err := req.LookPath(agentClaude)
	if err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	cmd := exec.Command(path) // #nosec G204 -- the hermetic test executable.
	cmd.Env = req.Env
	cmd.Stdout = writer
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	wait := claudeProcessWait(ctx, cmd, reader)
	defer func() { _ = wait() }()
	done := make(chan error, 1)
	go func() {
		var reply any
		done <- json.NewDecoder(reader).Decode(&reply)
	}()
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("parser was not released by cancellation after native exit: %v", err)
		}
	case <-time.After(3 * time.Second):
		_ = writer.Close()
		<-done
		t.Fatal("parser waited for inherited stdout beyond cancellation")
	}
}

func TestClaudeDiscoveryReturnsCatalogWhileOwnedCleanupFinishes(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"held", "held-exit-error", "held-timeout", "held-timeout-exit-error"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			req, credential := claudeRefreshRequest(t, mode)
			var cleanup DiscoveryCleanup
			req.Cleanup = &cleanup
			defer func() {
				_ = os.WriteFile(credential+".release", nil, 0o600)
				_ = cleanup.Close()
			}()
			if strings.Contains(mode, "timeout") {
				req.Timeout = 100 * time.Millisecond
			}
			models, err := DiscoverModels(agentClaude, req)
			if strings.Contains(mode, "timeout") {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected deadline error, got %v", err)
				}
			} else if err != nil || !slices.Equal(models, []string{"account-model"}) {
				t.Fatalf("catalog was not available during cleanup: models=%v error=%v", models, err)
			}
			content, err := os.ReadFile(credential) // #nosec G304 -- test-owned credential fixture.
			if err != nil || string(content) != "old-refresh-token" {
				t.Fatalf("catalog waited for refresh: credential=%q error=%v", content, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			if err := cleanup.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("launch barrier did not wait for cleanup: %v", err)
			}
			if err := os.WriteFile(credential+".release", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			err = cleanup.Close()
			if strings.HasSuffix(mode, "exit-error") {
				if err == nil || !strings.Contains(err.Error(), "exit status 2") {
					t.Fatalf("lost background shutdown error: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			content, err = os.ReadFile(credential) // #nosec G304 -- test-owned credential fixture.
			if err != nil || string(content) != "new-refresh-token" {
				t.Fatalf("cleanup interrupted refresh: credential=%q error=%v", content, err)
			}
			if _, err := DiscoverModels(agentClaude, req); err == nil {
				t.Fatal("discovery started after owner shutdown")
			}
		})
	}
}

func TestDiscoveryUsesProjectLaunchContextWithoutSync(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{"grok", "antigravity"} {
		t.Run(agent, func(t *testing.T) {
			t.Parallel()
			mode := agent
			if agent == "grok" {
				mode = "environment"
			}
			req := harnessRequest(t, mode)
			req.Env = append(req.Env, "AL_DISPATCH_ACTIVE=1")
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			req.Project = &config.ProjectConfig{Root: root, Env: map[string]string{"AL_TEST_PROJECT_VALUE": "project-value"}}
			// No config.toml or sync inputs exist. Discovery must still work from
			// the supplied snapshot using normal provider launch preparation.
			if _, err := DiscoverModels(agent, req); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(req.Project.Root, ".agent-layer")); !os.IsNotExist(err) {
				t.Fatalf("discovery created sync/run state: %v", err)
			}
		})
	}
}

func TestCodexDiscoveryPreparesSelectedLocalHomeWithoutSync(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	localConfigDir := true
	project := &config.ProjectConfig{Root: root, Config: config.Config{Agents: config.AgentsConfig{Codex: config.CodexConfig{LocalConfigDir: &localConfigDir}}}}
	home := filepath.Join(root, ".codex")

	missing := DiscoveryRequest{Env: []string{}, Project: project, LookPath: func(string) (string, error) { return "", os.ErrNotExist }}
	if _, err := DiscoverModels("codex", missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing binary error=%v", err)
	}
	if _, err := os.Lstat(home); !os.IsNotExist(err) {
		t.Fatalf("missing binary created Codex home: %v", err)
	}

	req := harnessRequest(t, "codex")
	req.Project = project
	got, err := DiscoverModels("codex", req)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"future-codex", "another-codex"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("models=%v want=%v", got, want)
	}
	info, err := os.Lstat(home)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("Codex home=%v err=%v, want 0700 directory", info, err)
	}
	for _, path := range []string{filepath.Join(home, "config.toml"), filepath.Join(root, ".agent-layer")} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("discovery created sync state %s: %v", path, err)
		}
	}
}

func TestDiscoveryFailuresRemainExplicit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent, mode, wantError string
	}{
		{"copilot_cli", "copilot-error", "-32603: Failed to list models"},
		{"copilot_cli", "copilot-empty", ""}, {"copilot_cli", "copilot-malformed", ""}, {"copilot_cli", "copilot-oversized", ""},
		{"claude", "claude-error", ""}, {"codex", "codex-error", ""}, {"codex", "codex-loop", ""},
		{"grok", "unauthenticated", "no Grok login file was present"}, {"grok", "unauthenticated-exit-error", "no Grok login file was present"}, {"grok", "bad-output", ""}, {"grok", "exit-error", ""},
		{"antigravity", "bad-output", "invalid model row"}, {"antigravity", "exit-error", "exit status 2"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			req := harnessRequest(t, tc.mode)
			req.Env = append(req.Env, "HOME="+t.TempDir())
			req.Live = true
			option := Resolve(config.Config{}, tc.agent, KindModel, req)
			if option.DiscoveryError == "" || option.Source != "unavailable" || len(option.Suggestions) != 0 {
				t.Fatalf("false discovery success: %+v", option)
			}
			if tc.wantError != "" && !strings.Contains(option.DiscoveryError, tc.wantError) {
				t.Fatalf("discovery error %q missing %q", option.DiscoveryError, tc.wantError)
			}
		})
	}
}

func TestDiscoveryDeadlineAndOffline(t *testing.T) {
	t.Parallel()
	req := harnessRequest(t, "hang")
	req.Timeout = 50 * time.Millisecond
	for _, agent := range []string{"claude", "codex", "grok", "antigravity", "copilot_cli"} {
		start := time.Now()
		if _, err := DiscoverModels(agent, req); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s timeout error=%v", agent, err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("%s timeout did not stop the child", agent)
		}
	}
	req.Env = append(req.Env, "AL_NO_NETWORK=1")
	req.LookPath = func(string) (string, error) { t.Fatal("offline discovery launched a harness"); return "", nil }
	if _, err := DiscoverModels("codex", req); err == nil {
		t.Fatal("offline discovery claimed success")
	}
	req.Env = []string{}
	req.Project = &config.ProjectConfig{Env: map[string]string{"AL_NO_NETWORK": "1"}}
	if _, err := DiscoverModels("codex", req); err == nil {
		t.Fatal("project-level offline discovery claimed success")
	}
	req = harnessRequest(t, "hang")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req.Context = ctx
	for _, agent := range []string{"codex", "grok", "antigravity"} {
		if _, err := DiscoverModels(agent, req); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s cancelled discovery error=%v", agent, err)
		}
	}
}

func TestDiscoveryOwnsDescendants(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, agent, mode string
		want              []string
	}{
		{"codex-cancel", "codex", "descendant-hang", nil},
		{"codex-success", "codex", "descendant-codex", []string{"future-codex", "another-codex"}},
		{"grok-exit", "grok", "descendant-grok", []string{"future-grok"}},
		{"antigravity-exit", "antigravity", "descendant-antigravity", []string{"future-id"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			pidFile, release := filepath.Join(dir, "child"), filepath.Join(dir, "release")
			t.Cleanup(func() {
				if err := os.WriteFile(release, nil, 0o600); err != nil {
					t.Error(err)
				}
				deadline := time.Now().Add(3 * time.Second)
				for {
					pid, err := modelFixturePID(pidFile)
					if err != nil || modelFixtureStopped(pid) {
						return
					}
					if time.Now().After(deadline) {
						t.Error("retained child did not stop after release")
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			})
			req := harnessRequest(t, tc.mode)
			req.Env = append(req.Env, "AL_TEST_CHILD_PID_FILE="+pidFile, "AL_TEST_CHILD_RELEASE_FILE="+release)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req.Context = ctx
			type cancellation struct {
				at  time.Time
				err error
			}
			cancelled := make(chan cancellation, 1)
			if tc.want == nil {
				go func() {
					deadline := time.Now().Add(3 * time.Second)
					for {
						_, err := modelFixturePID(pidFile)
						if err == nil || time.Now().After(deadline) {
							at := time.Now()
							cancel()
							cancelled <- cancellation{at, err}
							return
						}
						time.Sleep(5 * time.Millisecond)
					}
				}()
			}
			got, err := DiscoverModels(tc.agent, req)
			returned := time.Now()
			pid, pidErr := modelFixturePID(pidFile)
			if pidErr != nil {
				t.Fatal(pidErr)
			}
			if !modelFixtureStopped(pid) {
				t.Errorf("child %d still running when discovery returned", pid)
			}
			if tc.want == nil {
				result := <-cancelled
				if result.err != nil {
					t.Fatalf("child readiness: %v", result.err)
				}
				if !errors.Is(err, context.Canceled) || returned.Sub(result.at) > 2*time.Second {
					t.Fatalf("cancellation outcome: models=%v err=%v elapsed=%v", got, err, returned.Sub(result.at))
				}
			} else if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("models=%v want=%v err=%v", got, tc.want, err)
			}
		})
	}
}

func modelFixturePID(path string) (int, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- test-owned PID path.
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("invalid fixture PID %q", data)
	}
	return pid, nil
}

// modelFixtureStopped accepts vanished, zombie and dead fixture processes.
func modelFixtureStopped(pid int) bool {
	state, err := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		var exit *exec.ExitError
		return errors.As(err, &exit) && exit.ExitCode() == 1
	}
	stat := strings.TrimSpace(string(state))
	return stat == "" || strings.ContainsAny(stat[:1], "ZXx")
}

func TestDiscoveryReportsCleanupFailure(t *testing.T) {
	for _, tc := range []struct {
		name, agent, mode string
		cancel            bool
		cleanupStart      int
	}{
		{"codex-success", "codex", "codex", false, 1},
		{"grok-unauthenticated", "grok", "unauthenticated-empty", false, 1},
		{"grok-retry-unauthenticated", "grok", "unauthenticated-empty", false, 2},
		{"antigravity-success", "antigravity", "antigravity-no-project", false, 1},
		{"codex-cancel", "codex", "hang", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			realStart := startOwnedProcess
			t.Cleanup(func() { startOwnedProcess = realStart })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			startOwnedProcess = func(ctx context.Context, cmd *exec.Cmd) (func() error, error) {
				calls++
				wait, err := realStart(ctx, cmd)
				if err != nil {
					return nil, err
				}
				if calls != tc.cleanupStart {
					return wait, nil
				}
				if tc.cancel {
					cancel()
				}
				return func() error {
					return errors.Join(wait(), &ownedprocess.CleanupError{Err: errors.New("injected")})
				}, nil
			}
			req := harnessRequest(t, tc.mode)
			req.Context = ctx
			if tc.cleanupStart == 2 {
				home := grokFixtureDir(t)
				if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
				req.Env = append(req.Env, grok.EnvHome+"="+home)
			}
			models, err := DiscoverModels(tc.agent, req)
			var cleanupErr *ownedprocess.CleanupError
			if models != nil || !errors.As(err, &cleanupErr) || !strings.Contains(err.Error(), "injected") {
				t.Fatalf("cleanup failure lost: models=%v err=%v", models, err)
			}
			// Discovery's own cancellation of a replied server is not reported.
			if errors.Is(err, context.Canceled) != tc.cancel {
				t.Fatalf("cancellation reported=%v want=%v: %v", !tc.cancel, tc.cancel, err)
			}
			if tc.agent == "grok" && !errors.Is(err, errGrokUnauthenticated) {
				t.Fatalf("authentication error lost: %v", err)
			}
			if calls != tc.cleanupStart {
				t.Fatalf("harness started %d times, want %d", calls, tc.cleanupStart)
			}
			if tc.cleanupStart == 2 {
				calls = 0
				req.Live = true
				option := Resolve(config.Config{}, agentGrok, KindModel, req)
				if calls != 2 || option.Source != "unavailable" || !strings.Contains(option.DiscoveryError, "injected") || !strings.Contains(option.DiscoveryError, errGrokUnauthenticated.Error()) {
					t.Fatalf("retry cleanup diagnostic lost: calls=%d option=%+v", calls, option)
				}
			}
		})
	}
}

func TestDiscoveryClosesPipesBeforeLaunch(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("fd counts require /proc/self/fd")
	}
	for _, mode := range []string{"cancelled", "launch-error"} {
		t.Run(mode, func(t *testing.T) {
			req := harnessRequest(t, "codex")
			if mode == "cancelled" {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				req.Context = ctx
			} else {
				path := filepath.Join(t.TempDir(), "not-executable")
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				req.LookPath = func(string) (string, error) { return path, nil }
			}
			before := openPipes(t)
			if _, err := DiscoverModels("codex", req); err == nil {
				t.Fatal("discovery unexpectedly succeeded")
			}
			if after := openPipes(t); after != before {
				t.Fatalf("open pipe fds: before=%d after=%d", before, after)
			}
		})
	}
}

// openPipes counts pipe descriptors only, so unrelated runtime fds cannot flake.
func openPipes(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	pipes := 0
	for _, entry := range entries {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name())); err == nil && strings.HasPrefix(target, "pipe:") {
			pipes++
		}
	}
	return pipes
}

func TestAntigravityDiscoveryWithoutProject(t *testing.T) {
	t.Parallel()
	got, err := DiscoverModels("antigravity", harnessRequest(t, "antigravity-no-project"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"medium-id", "high-id"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("models=%v want=%v", got, want)
	}
}

func TestAntigravityConfigurationDiscoveryUsesDisplayNames(t *testing.T) {
	t.Parallel()
	req := harnessRequest(t, "antigravity-no-project")
	req.ConfigValues = true
	got, err := DiscoverModels("antigravity", req)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Gemini Flash (Medium)", "Gemini Flash (High)"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("configuration models=%v want=%v", got, want)
	}
}

func TestAntigravityMissingBinaryCreatesNoHome(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	req := DiscoveryRequest{Project: &config.ProjectConfig{Root: root}, LookPath: func(string) (string, error) { return "", os.ErrNotExist }}
	if _, err := DiscoverModels("antigravity", req); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing binary error=%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".agy")); !os.IsNotExist(err) {
		t.Fatalf("missing binary created Antigravity home: %v", err)
	}
}

func TestParseAntigravityModelRows(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		want         []string
	}{
		{"current", "slug\tDisplay Name\nsecond\tOther Model\n", []string{"slug", "second"}},
		{"unstructured output", "\nAuthentication failed\n", nil},
		{"missing label", "slug\t\n", nil},
		{"missing slug", "\tDisplay Name\n", nil},
		{"extra column", "slug\tDisplay\textra\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			models, err := ParseModelCommandOutput("antigravity", []byte(tc.output))
			if tc.want == nil {
				if err == nil {
					t.Fatalf("invalid output accepted: %v", models)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(models, tc.want) {
				t.Fatalf("models=%v err=%v", models, err)
			}
		})
	}
}

func TestAntigravityLiveDiagnostics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ mode, want string }{
		{"oversized", "antigravity model discovery: agy models output exceeded size limit"},
		{"antigravity-empty", "antigravity model discovery: agy models returned no model options"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			if _, err := DiscoverModels("antigravity", harnessRequest(t, tc.mode)); err == nil || err.Error() != tc.want {
				t.Fatalf("error=%v want %q", err, tc.want)
			}
		})
	}
}

// BenchmarkLiveModelDiscovery exercises exactly the project-aware no-sync Go
// discovery used by Wizard, Doctor, and Dispatch. Explicit opt-in keeps normal
// tests hermetic. Each iteration starts a fresh harness; upstream caches remain.
func BenchmarkLiveModelDiscovery(b *testing.B) {
	root := os.Getenv("AL_MODEL_DISCOVERY_BENCHMARK_ROOT")
	if root == "" {
		b.Skip("set AL_MODEL_DISCOVERY_BENCHMARK_ROOT to an initialized project")
	}
	project, err := config.LoadProjectConfig(root)
	if err != nil {
		b.Fatal(err)
	}
	for _, agent := range []string{"claude", "codex", "grok", "antigravity", "copilot_cli"} {
		b.Run(agent, func(b *testing.B) {
			req := DefaultDiscoveryRequest()
			req.Project = project
			b.ResetTimer()
			for range b.N {
				started := time.Now()
				models, err := DiscoverModels(agent, req)
				if err != nil {
					b.Fatalf("discovery failed after %s: %v", time.Since(started), err)
				}
				b.ReportMetric(float64(len(models)), "models")
			}
		})
	}
}

// Decode requests independently with MIME headers to check the actual wire
// contract, including startup flags and the absence of session/inference calls.
func runCopilotHarness(mode string) {
	if strings.Join(os.Args[1:], " ") != "--headless --stdio --no-auto-update" {
		os.Exit(7)
	}
	reader := bufio.NewReader(os.Stdin)
	headers := textproto.NewReader(reader)
	for _, method := range []string{"connect", "models.list"} {
		header, err := headers.ReadMIMEHeader()
		if err != nil {
			os.Exit(8)
		}
		length, err := strconv.Atoi(header.Get("Content-Length"))
		if err != nil || length <= 0 || length > 4096 {
			os.Exit(9)
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(reader, body); err != nil {
			os.Exit(10)
		}
		var request struct {
			ID      int    `json:"id"`
			Method  string `json:"method"`
			JSONRPC string `json:"jsonrpc"`
		}
		if json.Unmarshal(body, &request) != nil || request.Method != method || request.JSONRPC != copilotJSONRPCVersion {
			os.Exit(11)
		}
		result := any(map[string]any{"protocolVersion": 3})
		if method == "models.list" {
			switch mode {
			case "copilot-malformed":
				fmt.Print("Content-Length: nope\r\n\r\n")
				return
			case "copilot-oversized":
				fmt.Printf("Content-Length: %d\r\n\r\n", maxDiscoveryBytes+1)
				return
			case "copilot-empty":
				result = map[string]any{"models": []any{}}
			default:
				result = map[string]any{"models": []map[string]string{{"id": "future-copilot", "name": "Future Copilot"}, {"id": "another-copilot"}, {"id": "future-copilot"}}}
			}
		}
		response := map[string]any{"jsonrpc": copilotJSONRPCVersion, "id": request.ID, "result": result}
		if method == "models.list" && mode == "copilot-error" {
			delete(response, "result")
			response["error"] = map[string]any{"code": -32603, "message": "Failed to list models"}
		}
		body, _ = json.Marshal(response)
		fmt.Printf("Content-Length: %d\r\n\r\n%s", len(body), body)
	}
	// The discovery caller must cancel/reap an otherwise long-lived server.
	time.Sleep(time.Minute)
}

func TestMuseDiscoveryExplainsEmptyNativeCatalog(t *testing.T) {
	t.Parallel()
	_, err := DiscoverModels(agentMuse, harnessRequest(t, "muse-empty"))
	if err == nil || !strings.Contains(err.Error(), "empty catalog") {
		t.Fatalf("error = %v, want empty catalog explanation", err)
	}
}

func TestMuseDiscoveryRejectsMissingModelsMember(t *testing.T) {
	t.Parallel()
	_, err := DiscoverModels(agentMuse, harnessRequest(t, "muse-missing-models"))
	if err == nil || !strings.Contains(err.Error(), "omitted result.models") {
		t.Fatalf("error = %v, want malformed response failure", err)
	}
}

func TestMuseDiscoverySkipsUnrelatedMessages(t *testing.T) {
	t.Parallel()
	got, err := DiscoverModels(agentMuse, harnessRequest(t, "muse-noisy"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"future-muse", "another-muse"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("models=%v want=%v", got, want)
	}
}

func TestMuseDiscoveryPreservesNativeEnvironment(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := []string{"HOME=/native/home", "XDG_CONFIG_HOME=/native/config", "XDG_DATA_HOME=/native/data"}
	cmd, _, err := discoveryCommand(agentMuse, DiscoveryRequest{Context: context.Background(), Project: &config.ProjectConfig{Root: root}, Env: env, LookPath: func(string) (string, error) { return "/fixture/muse", nil }})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range env {
		if !slices.Contains(cmd.Env, entry) {
			t.Fatalf("lost environment %s: %v", entry, cmd.Env)
		}
	}
	for _, name := range []string{".muse-config", ".muse-data"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("created isolated root: %s", name)
		}
	}
}

func TestDiscoveryNormalizesHomesAndClearsDisabledCodexHome(t *testing.T) {
	root := t.TempDir()
	physicalRoot := testutil.PhysicalPath(t, root)
	t.Setenv("HOME", t.TempDir())
	t.Chdir(root)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{filepath.Join(root, ".codex"), ".codex", filepath.Join(alias, ".codex"), "elsewhere"} {
		req := harnessRequest(t, "codex")
		req.Env = []string{"CODEX_HOME=" + value}
		req.Project = &config.ProjectConfig{Root: root}
		cmd, _, err := discoveryCommand(agentCodex, req)
		if err != nil {
			t.Fatal(err)
		}
		got, present := clients.GetEnv(cmd.Env, "CODEX_HOME")
		if value == "elsewhere" {
			if got != filepath.Join(physicalRoot, value) {
				t.Fatalf("discovery home=%q", got)
			}
		} else if present {
			t.Fatalf("discovery retained stale home %q", got)
		}
		if _, err := os.Stat(filepath.Join(root, ".codex")); !os.IsNotExist(err) {
			t.Fatalf("disabled discovery created home: %v", err)
		}
	}
}

func TestDiscoveryAPIKeyAuth(t *testing.T) {
	const secret = "sk-discovery-secret-555"
	root := t.TempDir()
	cases := []struct {
		agent, alVar, nativeVar string
		wantArgs                []string
		setAuth                 func(*config.Config)
	}{
		{agentClaude, config.EnvClaudeAPIKey, "ANTHROPIC_API_KEY", nil, func(c *config.Config) { c.Agents.Claude.AuthMethod = config.AuthMethodAPIKey }},
		{agentCodex, config.EnvCodexAPIKey, "", []string{`cli_auth_credentials_store="ephemeral"`, `forced_login_method="api"`}, func(c *config.Config) { c.Agents.Codex.AuthMethod = config.AuthMethodAPIKey }},
		{agentAntigravity, config.EnvAntigravityAPIKey, "GEMINI_API_KEY", []string{`{"modelProvider":"gemini"}`}, func(c *config.Config) { c.Agents.Antigravity.AuthMethod = config.AuthMethodAPIKey }},
		{agentGrok, config.EnvGrokAPIKey, "XAI_API_KEY", nil, func(c *config.Config) { c.Agents.Grok.AuthMethod = config.AuthMethodAPIKey }},
		{agentMuse, config.EnvMuseAPIKey, "META_API_KEY", nil, func(c *config.Config) { c.Agents.Muse.AuthMethod = config.AuthMethodAPIKey }},
	}
	for _, tc := range cases {
		t.Run(tc.agent, func(t *testing.T) {
			project := &config.ProjectConfig{Root: root}
			tc.setAuth(&project.Config)
			// Missing key fails before spawning the harness.
			_, err := DiscoverModels(tc.agent, DiscoveryRequest{
				Project:  project,
				Env:      []string{},
				LookPath: func(string) (string, error) { t.Fatalf("%s spawned despite missing key", tc.agent); return "", nil },
			})
			if err == nil || !strings.Contains(err.Error(), tc.alVar) {
				t.Fatalf("%s missing key error = %v", tc.agent, err)
			}
			cmd, gotKey, err := discoveryCommand(tc.agent, DiscoveryRequest{
				Context:  context.Background(),
				Project:  project,
				Env:      []string{tc.alVar + "=" + secret, "CODEX_API_KEY=stale", "OPENAI_API_KEY=stale"},
				LookPath: func(string) (string, error) { return "/fixture/" + tc.agent, nil },
			})
			if err != nil {
				t.Fatalf("%s discoveryCommand: %v", tc.agent, err)
			}
			if gotKey != secret {
				t.Fatalf("%s resolved apiKey = %q, want %q", tc.agent, gotKey, secret)
			}
			if strings.Contains(strings.Join(cmd.Args, " "), secret) {
				t.Fatalf("%s leaked key in argv: %v", tc.agent, cmd.Args)
			}
			if tc.nativeVar != "" {
				if got, ok := clients.GetEnv(cmd.Env, tc.nativeVar); !ok || got != secret {
					t.Fatalf("%s %s = %q (%v)", tc.agent, tc.nativeVar, got, ok)
				}
			} else {
				for _, cleared := range []string{"CODEX_API_KEY", "OPENAI_API_KEY"} {
					if _, present := clients.GetEnv(cmd.Env, cleared); present {
						t.Fatalf("%s left %s in app-server env", tc.agent, cleared)
					}
				}
			}
			for _, wantArg := range tc.wantArgs {
				if !slices.Contains(cmd.Args, wantArg) {
					t.Fatalf("%s args %v missing %q", tc.agent, cmd.Args, wantArg)
				}
			}
		})
	}

	// Codex app-server API-key discovery authenticates in memory via account/login/start.
	var sent bytes.Buffer
	replies := `{"id":1,"result":{}}` + "\n" +
		`{"id":2,"result":{"type":"apiKey"}}` + "\n" +
		`{"id":3,"result":{"data":[{"model":"gpt-5.3-codex"}],"nextCursor":null}}` + "\n"
	gotModels, err := readCodexModels(json.NewDecoder(strings.NewReader(replies)), json.NewEncoder(&sent), secret)
	if err != nil || !slices.Equal(gotModels, []string{"gpt-5.3-codex"}) {
		t.Fatalf("readCodexModels apiKey = (%v, %v)", gotModels, err)
	}
	if !strings.Contains(sent.String(), `"method":"account/login/start"`) || !strings.Contains(sent.String(), `"apiKey":"`+secret+`"`) {
		t.Fatalf("codex discovery did not send account/login/start: %s", sent.String())
	}

	// Secret-bearing model suggestions must be rejected for both Claude and protocol agents.
	for _, tc := range []struct {
		agent, script string
	}{
		{agentClaude, fmt.Sprintf("#!/bin/sh\nread -r _\nprintf '%%s\\n' '{\"type\":\"control_response\",\"response\":{\"request_id\":\"models\",\"subtype\":\"success\",\"response\":{\"models\":[{\"value\":\"leak-%s\"}]}}}'\n", secret)},
		{agentCodex, fmt.Sprintf("#!/bin/sh\nread -r _\nprintf '%%s\\n' '{\"id\":1,\"result\":{}}'\nread -r _\nread -r _\nprintf '%%s\\n' '{\"id\":2,\"result\":{\"data\":[{\"model\":\"leak-%s\"}],\"nextCursor\":null}}'\n", secret)},
	} {
		stub := filepath.Join(t.TempDir(), tc.agent)
		if writeErr := os.WriteFile(stub, []byte(tc.script), 0o700); writeErr != nil { // #nosec G306 -- test fixture script.
			t.Fatal(writeErr)
		}
		_, discErr := DiscoverModels(tc.agent, DiscoveryRequest{
			Project:  &config.ProjectConfig{Root: root},
			Env:      []string{"PATH=" + os.Getenv("PATH"), config.EnvClaudeAPIKey + "=" + secret},
			LookPath: func(string) (string, error) { return stub, nil },
		})
		if discErr == nil || strings.Contains(discErr.Error(), secret) {
			t.Fatalf("%s secret-bearing model discovery error = %v", tc.agent, discErr)
		}
	}

	// Grok API-key unauthenticated error must not suggest signing in via `al grok`.
	grokReq := harnessRequest(t, "unauthenticated")
	grokReq.Env = append(grokReq.Env, config.EnvGrokAPIKey+"="+secret)
	grokReq.Project = &config.ProjectConfig{Root: root, Config: config.Config{Agents: config.AgentsConfig{Grok: config.GrokConfig{AuthMethod: config.AuthMethodAPIKey}}}}
	_, err = DiscoverModels(agentGrok, grokReq)
	if err == nil || strings.Contains(err.Error(), "sign in using al grok") || !strings.Contains(err.Error(), config.EnvGrokAPIKey) || strings.Contains(err.Error(), secret) {
		t.Fatalf("grok api_key discovery error = %v", err)
	}
}
