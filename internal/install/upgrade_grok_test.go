package install

import (
	"bytes"
	"os"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
)

func TestGrokUpgradePreservesRepoLocalHome(t *testing.T) {
	for _, tc := range []struct {
		name, pin, setting string
		want               bool
	}{
		{name: "existing repo keeps local home", pin: "1.13.1", want: true},
		{name: "unknown source keeps local home", want: true},
		{name: "explicit choice is preserved", pin: "1.13.1", setting: "local_config_dir = false\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := writeMigrationConfigForTest(t, root, "[agents.grok]\nenabled = true\n"+tc.setting)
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
			if got := cfg.Agents.Grok.LocalConfigDir; got == nil || *got != tc.want {
				t.Fatalf("local_config_dir = %v, want %v", got, tc.want)
			}
		})
	}
}
