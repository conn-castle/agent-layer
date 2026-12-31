package config

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	content := `
# comment
export AL_API_KEY="abc123"
NAME=plain
AL_QUOTED='value with spaces'
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}

	env, err := LoadEnv(path)
	if err != nil {
		t.Fatalf("LoadEnv error: %v", err)
	}

	if env["AL_API_KEY"] != "abc123" {
		t.Fatalf("expected AL_API_KEY to be abc123, got %q", env["AL_API_KEY"])
	}
	if _, ok := env["NAME"]; ok {
		t.Fatalf("expected NAME to be ignored")
	}
	if env["AL_QUOTED"] != "value with spaces" {
		t.Fatalf("unexpected AL_QUOTED value: %q", env["AL_QUOTED"])
	}
}

func TestLoadEnvMissing(t *testing.T) {
	env, err := LoadEnv(filepath.Join(t.TempDir(), ".env"))
	if err != nil {
		t.Fatalf("LoadEnv error: %v", err)
	}
	if len(env) != 0 {
		t.Fatalf("expected empty env, got %#v", env)
	}
}

func TestLoadEnvUnreadable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("mkdir env path: %v", err)
	}

	_, err := LoadEnv(path)
	if err == nil {
		t.Fatal("expected error for unreadable env file")
	}
	if !strings.Contains(err.Error(), "failed to read env file") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadEnvInvalidLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := os.WriteFile(path, []byte("not-an-env-line"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}

	_, err := LoadEnv(path)
	if err == nil {
		t.Fatalf("expected invalid env error")
	}
	if !strings.Contains(err.Error(), "expected KEY=VALUE") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadEnvMissingKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := os.WriteFile(path, []byte("=value"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}

	_, err := LoadEnv(path)
	if err == nil {
		t.Fatalf("expected invalid env error")
	}
	if !strings.Contains(err.Error(), "expected KEY=VALUE") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestFilterAgentLayerEnv_EmptyInputReturnsNonNilMap(t *testing.T) {
	if got := FilterAgentLayerEnv(nil); got == nil || len(got) != 0 {
		t.Fatalf("FilterAgentLayerEnv(nil) = %#v, want non-nil empty map", got)
	}
}

func TestExpandPathHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for value, want := range map[string]string{
		"~":        home,
		"~/a/../b": filepath.Join(home, "b"),
		`~\a`:      filepath.Join(home, `\a`),
		"a/~":      filepath.Join("/repo", "a/~"),
	} {
		if got, err := ExpandPath(value, "/repo"); err != nil || got != want {
			t.Errorf("ExpandPath(%q) = %q, %v; want %q", value, got, err, want)
		}
	}
	if _, err := ExpandPath("~user/a", "/repo"); err == nil {
		t.Error("ExpandPath accepted a user-specific home directory")
	}

	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", "")
	if got, err := ExpandPath("~/a", "/repo"); err != nil || got != filepath.Join(account.HomeDir, "a") {
		t.Errorf("ExpandPath without HOME = %q, %v; want a path under %q", got, err, account.HomeDir)
	}
}
