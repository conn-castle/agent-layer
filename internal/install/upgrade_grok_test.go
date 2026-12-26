package install

import (
	"bytes"
	"os"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
)

func TestGrokUpgradePreservesRepoLocalHome(t *testing.T) {
	for _, tc := range []struct {
		name, pin, grok string
		want            any
	}{
		{name: "existing repo keeps local home", pin: "1.13.1", grok: "enabled = true\n", want: true},
		{name: "disabled Grok keeps local home", pin: "1.13.1", grok: "enabled = false\n", want: true},
		{name: "unknown source keeps local home", grok: "enabled = true\n", want: true},
		{name: "explicit choice is preserved", pin: "1.13.1", grok: "enabled = true\nlocal_config_dir = false\n", want: false},
		{name: "new repo keeps shared default", pin: "1.14.0", grok: "enabled = true\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := writeMigrationConfigForTest(t, root, "[agents.grok]\n"+tc.grok)
			if tc.pin != "" {
				writePinForTest(t, root, tc.pin)
			}
			inst := &installer{root: root, pinVersion: "1.14.0", sys: RealSystem{}, warnWriter: &bytes.Buffer{}}
			if err := inst.runMigrations(); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path) // #nosec G304 -- test-controlled configuration path.
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := config.ParseConfigLenient(data, path)
			if err != nil {
				t.Fatal(err)
			}
			var got any
			if value := cfg.Agents.Grok.LocalConfigDir; value != nil {
				got = *value
			}
			if got != tc.want {
				t.Fatalf("local_config_dir = %v, want %v", got, tc.want)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("config mode = %o, want 600", info.Mode().Perm())
			}
		})
	}
}
