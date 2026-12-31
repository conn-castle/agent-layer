package config

import (
	"os"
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

func TestParseEnvFiltersToAgentLayerPrefix(t *testing.T) {
	env, err := ParseEnv([]byte("AL_KEEP=1\nOTHER=2\nAL_EMPTY=\n"))
	if err != nil {
		t.Fatalf("ParseEnv error: %v", err)
	}
	if env["AL_KEEP"] != "1" || env["AL_EMPTY"] != "" || len(env) != 2 {
		t.Fatalf("unexpected filtered env: %#v", env)
	}
	if _, ok := env["OTHER"]; ok {
		t.Fatalf("expected OTHER to be filtered out: %#v", env)
	}
	empty, err := ParseEnv(nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("ParseEnv(nil) = (%#v, %v), want empty non-nil map", empty, err)
	}
}
