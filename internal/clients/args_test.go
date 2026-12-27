package clients

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/providerhome"
)

func TestMergeArgs(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		defaults, passed, want []string
	}{
		{"separate", []string{"--model", "default", "--effort", "high"}, []string{"--model", "chosen"}, []string{"--effort", "high", "--model", "chosen"}},
		{"equals", []string{"--model=default"}, []string{"--model=chosen"}, []string{"--model=chosen"}},
		{"short", []string{"--model", "default"}, []string{"-m", "chosen"}, []string{"-m", "chosen"}},
		{"short attached", []string{"--model", "default"}, []string{"-mchosen"}, []string{"-mchosen"}},
		{"short equals", []string{"--model", "default"}, []string{"-m=chosen"}, []string{"-m=chosen"}},
		{"long alias", []string{"--reasoning-effort", "high"}, []string{"--effort=low"}, []string{"--effort=low"}},
		{"boolean", []string{"--yolo"}, []string{"--yolo"}, []string{"--yolo"}},
		{"explicit false", []string{"--yolo"}, []string{"--yolo=false"}, []string{"--yolo=false"}},
		{"terminator", []string{"--model", "default"}, []string{"--", "--model", "literal"}, []string{"--model", "default", "--", "--model", "literal"}},
		{"exact name", []string{"--model", "default"}, []string{"--model-other=chosen"}, []string{"--model", "default", "--model-other=chosen"}},
		{"repeatable", []string{"--disable-mcp-server", "a", "--disable-mcp-server", "b"}, []string{"--disable-mcp-server", "c", "--disable-mcp-server", "d"}, []string{"--disable-mcp-server", "a", "--disable-mcp-server", "b", "--disable-mcp-server", "c", "--disable-mcp-server", "d"}},
		{"same list entry", []string{"--disable-mcp-server", "a", "--disable-mcp-server", "b"}, []string{"--disable-mcp-server=a"}, []string{"--disable-mcp-server", "b", "--disable-mcp-server=a"}},
		{"joined list default", []string{"--disable-mcp-server=a"}, []string{"--disable-mcp-server", "a"}, []string{"--disable-mcp-server", "a"}},
		{"caller repeats preserved", []string{"--disable-mcp-server", "a"}, []string{"--disable-mcp-server", "a", "--disable-mcp-server=a"}, []string{"--disable-mcp-server", "a", "--disable-mcp-server=a"}},
		{"list after terminator", []string{"--disable-mcp-server", "a"}, []string{"--", "--disable-mcp-server=a"}, []string{"--disable-mcp-server", "a", "--", "--disable-mcp-server=a"}},
		{"joined default separate caller", []string{"--model=default"}, []string{"--model", "chosen"}, []string{"--model", "chosen"}},
		{"separate default joined caller", []string{"--model", "default"}, []string{"--model=chosen"}, []string{"--model=chosen"}},
		{"flag-shaped generated value overridden", []string{"--model", "-preview", "--effort", "high"}, []string{"--model", "chosen"}, []string{"--effort", "high", "--model", "chosen"}},
		{"flag-shaped generated value retained", []string{"--model", "-preview", "--reasoning-effort", "high"}, []string{"--effort", "low"}, []string{"--model", "-preview", "--effort", "low"}},
		{"option-shaped generated value overridden", []string{"--model", "--preview", "--effort", "high"}, []string{"--model=chosen"}, []string{"--effort", "high", "--model=chosen"}},
		{"flag-shaped additive value deduplicated", []string{"--disable-mcp-server", "-local"}, []string{"--disable-mcp-server=-local"}, []string{"--disable-mcp-server=-local"}},
		{"empty scalar", []string{"--model", "default"}, []string{"--model="}, []string{"--model="}},
		{"short cluster", []string{"--model", "default"}, []string{"-cm", "chosen"}, []string{"-cm", "chosen"}},
		{"short cluster attached", []string{"--model", "default"}, []string{"-cmchosen"}, []string{"-cmchosen"}},
		{"short value is not a cluster", []string{"--model", "default"}, []string{"-cpmodel"}, []string{"--model", "default", "-cpmodel"}},
		{"joined literal flag", []string{"--yolo"}, []string{"--prompt=--yolo"}, []string{"--yolo", "--prompt=--yolo"}},
		{"prompt", []string{"--model", "default"}, []string{"explain --model"}, []string{"--model", "default", "explain --model"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defaults, passed := slices.Clone(tc.defaults), slices.Clone(tc.passed)
			got := MergeArgs(tc.defaults, tc.passed, map[string]string{"-m": "--model", "--effort": "--reasoning-effort", "-c": ""},
				[]string{"--model", "--effort", "--reasoning-effort", "--disable-mcp-server"}, "--disable-mcp-server")
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if !slices.Equal(defaults, tc.defaults) || !slices.Equal(passed, tc.passed) {
				t.Fatal("input arguments mutated")
			}
		})
	}
}

func TestMergeJSONSettingsArgKeepsFilesOutOfArgv(t *testing.T) {
	repo := t.TempDir()
	working := filepath.Join(repo, ".agent-layer", "working")
	if err := os.MkdirAll(working, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "working-link")
	if err := os.Symlink(working, alias); err != nil {
		t.Fatal(err)
	}
	args, cleanup, err := MergeJSONSettingsArg([]string{"--settings", `{"theme":"dark"}`}, map[string]any{"modelProvider": "gemini"}, repo)
	if err != nil {
		t.Fatal(err)
	}
	if cleanup != nil {
		t.Fatal("inline settings unexpectedly created a temp file")
	}
	if len(args) != 2 || args[0] != "--settings" || !strings.Contains(args[1], `"theme":"dark"`) || !strings.Contains(args[1], `"modelProvider":"gemini"`) {
		t.Fatalf("inline args = %q", args)
	}

	src := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(src, []byte(`{"env":{"FILE_SECRET":"keep-private"},"modelProvider":"antigravity"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// The first root is a worktree nested in repo; Git discovery fails for the second.
	nested, broken := filepath.Join(repo, ".agent-layer", "worktrees", "task"), t.TempDir()
	if err := errors.Join(
		os.MkdirAll(nested, 0o700),
		os.WriteFile(filepath.Join(nested, ".git"), []byte("gitdir: elsewhere\n"), 0o600),
		os.Symlink("missing", filepath.Join(broken, ".git")),
	); err != nil {
		t.Fatal(err)
	}
	for _, tmp := range []string{working, repo, alias, broken} {
		t.Setenv("TMPDIR", tmp)
		args, cleanup, err = MergeJSONSettingsArg([]string{"--settings", src, "--debug"}, map[string]any{"modelProvider": "gemini"}, nested, broken)
		if err != nil {
			t.Fatalf("TMPDIR=%q: %v", tmp, err)
		}
		if cleanup == nil {
			t.Fatalf("TMPDIR=%q: expected cleanup for file-backed settings", tmp)
		}
		if len(args) != 3 || args[0] != "--settings" || args[2] != "--debug" || strings.Contains(args[1], "keep-private") || strings.HasPrefix(args[1], "{") {
			cleanup()
			t.Fatalf("file-backed args = %q", args)
		}
		for _, root := range []string{repo, broken} {
			if projectpaths.Contains(providerhome.ResolvePath(root), providerhome.ResolvePath(args[1])) {
				cleanup()
				t.Fatalf("merged settings %q stayed inside %q when TMPDIR=%q", args[1], root, tmp)
			}
		}
		info, err := os.Stat(args[1])
		if err != nil || info.Mode().Perm() != 0o600 {
			cleanup()
			t.Fatalf("merged settings stat=%v err=%v", info, err)
		}
		data, err := os.ReadFile(args[1])
		if err != nil || !strings.Contains(string(data), `"FILE_SECRET":"keep-private"`) || !strings.Contains(string(data), `"modelProvider":"gemini"`) {
			cleanup()
			t.Fatalf("merged settings data=%q err=%v", data, err)
		}
		cleanup()
		if _, err := os.Stat(filepath.Dir(args[1])); !os.IsNotExist(err) {
			t.Fatalf("cleanup did not remove the directory of %s: %v", args[1], err)
		}
	}
}
