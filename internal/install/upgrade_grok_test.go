package install

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
)

func TestGrokUpgradePreservesRepoLocalHome(t *testing.T) {
	const section = "[agents.grok]\n"
	const setting = "local_config_dir = true"
	// The marker locates the only bytes the upgrade should insert.
	for _, tc := range []struct {
		name, pin, input, insert string
		want                     any
	}{
		{"existing repo keeps local home", "1.13.1", "# custom\nz = '''first\n[agents.grok]\n\nlast'''\na = 2\n\n\n" + section + "|enabled = true # keep\n", setting + "\n", true},
		{"disabled Grok keeps local home", "1.13.1", section + "|enabled = false\n", setting + "\n", true},
		{"unknown source keeps local home", "", section + "|enabled = true\n", setting + "\n", true},
		{"dotted", "1.13.1", "agents.grok.enabled = true # keep\n|[other]\n", "agents.grok." + setting + "\n", true},
		{"array element", "1.13.1", "agents.grok.enabled = true\n|values = [\n ['agents']\n]\n", "agents.grok." + setting + "\n", true},
		{"inline", "1.13.1", "agents = { grok = { |model='''first\nlast''', enabled=true } } # keep\n", setting + ", ", true},
		{"CRLF section", "1.13.1", "[agents.grok]\r\n|enabled = true\r\n", setting + "\r\n", true},
		{"CRLF inline", "1.13.1", "[agents]\r\ngrok = {|} # keep\r\n", setting, true},
		{"explicit choice is preserved", "1.13.1", section + "enabled = true\nlocal_config_dir=false # keep", "", false},
		{"new repo keeps shared default", "1.14.0", section + "enabled = true\n", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := writeMigrationConfigForTest(t, root, strings.Replace(tc.input, "|", "", 1))
			if tc.pin != "" {
				writePinForTest(t, root, tc.pin)
			}
			inst := &installer{root: root, pinVersion: "1.14.0", sys: RealSystem{}, warnWriter: &bytes.Buffer{}}
			if err := inst.prepareUpgradeMigrations(); err != nil {
				t.Fatal(err)
			}
			if err := inst.runMigrations(); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path) // #nosec G304 -- test-controlled configuration path.
			if err != nil {
				t.Fatal(err)
			}
			if want := strings.Replace(tc.input, "|", tc.insert, 1); string(data) != want {
				t.Fatalf("config = %q, want %q", data, want)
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
