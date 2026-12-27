package clients

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/providerhome"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestClearStaleHomeShorthandDuplicatesAndWorktrees(t *testing.T) {
	root := t.TempDir()
	wt := t.TempDir()
	caller := filepath.Join(root, "caller")
	if err := os.Mkdir(caller, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(caller)
	physicalCaller := testutil.PhysicalPath(t, caller)

	for _, home := range []struct{ key, name string }{
		{"CODEX_HOME", providerhome.CodexDirName},
		{"CLAUDE_CONFIG_DIR", providerhome.ClaudeDirName},
		{"GROK_HOME", providerhome.GrokDirName},
		{"MUSE_SESSIONS_DIR", providerhome.MuseSessionsDirName},
	} {
		// Unset env stays untouched (preserving nil).
		if got := ClearStaleHomeForWorkspace(root, wt, nil, home.key, home.name); got != nil {
			t.Fatalf("%s unset modified nil env: %v", home.key, got)
		}

		// Stale shorthand, main, and linked-worktree homes are cleared along with duplicates.
		stale := []string{
			home.name, home.name + "/", "./" + home.name + "/", ".//" + home.name, home.name + "/.",
			filepath.Join(root, filepath.FromSlash(home.name)),
			filepath.Join(wt, filepath.FromSlash(home.name)),
		}
		for _, value := range stale {
			env := ClearStaleHomeForWorkspace(root, wt, []string{home.key + "=" + value, home.key + "=" + t.TempDir()}, home.key, home.name)
			if got, present := GetEnv(env, home.key); present {
				t.Fatalf("%s stale %q retained as %q", home.key, value, got)
			}
		}

		// Unrelated absolute, relative, and explicit empty values are preserved and deduplicated.
		for _, value := range []string{t.TempDir(), "other-home", ""} {
			env := ClearStaleHome(root, []string{home.key + "=" + value, home.key + "=" + t.TempDir()}, home.key, home.name)
			count := 0
			for _, entry := range env {
				if strings.HasPrefix(entry, home.key+"=") {
					count++
				}
			}
			got, present := GetEnv(env, home.key)
			want := value
			if value == "other-home" {
				want = filepath.Join(physicalCaller, value)
			}
			if !present || count != 1 || got != want {
				t.Fatalf("%s (%q): present=%t entries=%d value=%q, want one %q", home.key, value, present, count, got, want)
			}
		}
	}
}
