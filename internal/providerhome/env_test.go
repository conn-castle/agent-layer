package providerhome

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestClearStaleHomeShorthandAndDuplicates(t *testing.T) {
	root := t.TempDir()
	caller := filepath.Join(root, "caller")
	if err := os.Mkdir(caller, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(caller)
	physicalCaller := testutil.PhysicalPath(t, caller)
	wt := t.TempDir()
	for _, home := range []struct{ key, name string }{
		{"CODEX_HOME", ".codex"}, {"CLAUDE_CONFIG_DIR", ".claude-config"},
		{"GROK_HOME", ".grok-config"}, {"MUSE_SESSIONS_DIR", ".muse-data/muse/sessions"},
	} {
		require.Nil(t, ClearStaleHomeForWorkspace(root, wt, nil, home.key, home.name))
		for _, value := range []string{
			filepath.Join(root, home.name), filepath.Join(wt, home.name),
			home.name, home.name + "/", "./" + home.name + "/", ".//" + home.name, home.name + "/.",
		} {
			env := ClearStaleHomeForWorkspace(root, wt, []string{home.key + "=" + value, home.key + "=" + t.TempDir()}, home.key, home.name)
			if value, present := alenv.GetEnv(env, home.key); present {
				t.Fatalf("%s stale shorthand retained as %q", home.key, value)
			}
		}
		for _, value := range []string{t.TempDir(), "other-home", ""} {
			env := ClearStaleHomeForWorkspace(root, wt, []string{home.key + "=" + value, home.key + "=" + t.TempDir()}, home.key, home.name)
			count := 0
			for _, entry := range env {
				if strings.HasPrefix(entry, home.key+"=") {
					count++
				}
			}
			got, _ := alenv.GetEnv(env, home.key)
			want := value
			if value == "other-home" {
				want = filepath.Join(physicalCaller, value)
			}
			if count != 1 || got != want {
				t.Fatalf("%s: entries=%d value=%q, want one %q", home.key, count, got, want)
			}
		}
	}
}
