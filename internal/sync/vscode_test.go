package sync

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/vscodesettings"
)

func vscodeProject(mode string, commands ...string) *config.ProjectConfig {
	return &config.ProjectConfig{
		Config: config.Config{
			Approvals: config.ApprovalsConfig{Mode: mode},
			Agents:    config.AgentsConfig{VSCode: config.EnableOnlyConfig{Enabled: new(true)}},
		},
		CommandsAllow: commands,
	}
}

func writeVSCodeSettingsForTest(t *testing.T, root string, project *config.ProjectConfig) string {
	t.Helper()
	require.NoError(t, writeVSCodeSettings(RealSystem{}, root, project))
	return readTestFile(t, filepath.Join(root, ".vscode", "settings.json"))
}

func seedVSCodeSettings(t *testing.T, root, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".vscode"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".vscode", "settings.json"), []byte(content), 0o600))
}

func TestBuildVSCodeSettings(t *testing.T) {
	t.Parallel()
	settings := buildVSCodeSettings(vscodeProject(config.ApprovalModeCommands, "git status"))
	require.Len(t, settings.ChatToolsTerminalAutoApprove, 1)
	// Only the shared project location stays on, so skills are not listed twice.
	for location, want := range map[string]bool{
		".agents/skills":    true,
		".github/skills":    false,
		".claude/skills":    false,
		"~/.copilot/skills": true,
		"~/.claude/skills":  true,
		"~/.agents/skills":  true,
	} {
		got, present := settings.ChatAgentSkillsLocations[location]
		require.Equal(t, want, got, location)
		require.True(t, present, location)
	}

	settings = buildVSCodeSettings(vscodeProject(config.ApprovalModeCommands, "scripts/dev.sh"))
	require.Contains(t, settings.ChatToolsTerminalAutoApprove, "/^scripts\\/dev\\.sh([ \\t].*)?$/")
}

func TestBuildVSCodeSettingsClaudeVSCodeOnly(t *testing.T) {
	t.Parallel()
	for mode, wantSkip := range map[string]*bool{
		config.ApprovalModeYOLO:     new(true),
		config.ApprovalModeAll:      nil,
		config.ApprovalModeCommands: nil,
	} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			project := vscodeProject(mode)
			project.Config.Agents.VSCode.Enabled = new(false)
			project.Config.Agents.ClaudeVSCode.Enabled = new(true)
			settings := buildVSCodeSettings(project)
			require.Equal(t, wantSkip, settings.ClaudeCodeAllowDangerouslySkipPerms)
			require.Empty(t, settings.ChatAgentSkillsLocations)
		})
	}
}

func TestFormatVSCodeAutoApprovePatternMatchesCommandPrefix(t *testing.T) {
	t.Parallel()
	tests := []struct {
		entry   string
		command string
		want    bool
	}{
		{entry: "git", command: "git", want: true},
		{entry: "git", command: "git log --oneline", want: true},
		{entry: "git", command: "git\tlog --oneline", want: true},
		{entry: "git", command: "git \tlog --oneline", want: true},
		{entry: "git", command: "git\nrm -rf /", want: false},
		{entry: "git", command: "git\r\nrm -rf /", want: false},
		{entry: "git", command: "git\rrm -rf /", want: false},
		{entry: "git", command: "git\frm -rf /", want: false},
		{entry: "git", command: "git\vrm -rf /", want: false},
		{entry: "git", command: "git-filter-repo --force", want: false},
		{entry: "node", command: "node-gyp rebuild", want: false},
		{entry: "make", command: "make.sh", want: false},
		{entry: "git status", command: "git status --short", want: true},
		{entry: "git status", command: "git status-all", want: false},
		{entry: "go test ./...", command: "go test ./... -run TestFoo", want: true},
		{entry: "go test ./...", command: "go test ./...\t-run TestFoo", want: true},
		{entry: "go test ./...", command: "go test ./...\nrm -rf /", want: false},
		{entry: "scripts/dev.sh", command: "scripts/dev.sh --watch", want: true},
	}
	for _, tt := range tests {
		literal := formatVSCodeAutoApprovePattern(tt.entry)
		source := strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(literal, "/"), "/"), "\\/", "/")
		re, err := regexp.Compile(source)
		if err != nil {
			t.Fatalf("compile %q: %v", literal, err)
		}
		if got := re.MatchString(tt.command); got != tt.want {
			t.Errorf("entry %q pattern %q matching %q = %v, want %v", tt.entry, literal, tt.command, got, tt.want)
		}
	}
}

func TestWriteVSCodeSettings(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := vscodeProject(config.ApprovalModeCommands, "git status")
	first := writeVSCodeSettingsForTest(t, root, project)
	for _, want := range []string{
		`"chat.agentSkillsLocations"`,
		`".agents/skills": true`,
		`".github/skills": false`,
		`".claude/skills": false`,
		`"~/.agents/skills": true`,
		`"~/.claude/skills": true`,
		`"~/.copilot/skills": true`,
	} {
		require.Contains(t, first, want)
	}
	require.Equal(t, first, writeVSCodeSettingsForTest(t, root, project), "re-sync must be idempotent")
}

func TestVSCodeSettingsYOLO(t *testing.T) {
	t.Parallel()
	project := vscodeProject(config.ApprovalModeYOLO, "git status")
	require.Len(t, buildVSCodeSettings(project).ChatToolsTerminalAutoApprove, 1)
	require.NotContains(t, writeVSCodeSettingsForTest(t, t.TempDir(), project), "chat.tools.global.autoApprove", "deprecated setting")
}

func TestWriteVSCodeSettingsMergesExistingContent(t *testing.T) {
	t.Parallel()
	const oldBlock = `  // >>> agent-layer
  // Managed by Agent Layer. To customize, edit .agent-layer/config.toml
  // and .agent-layer/commands.allow, then re-run ` + "`al sync`" + `.
  //
  "chat.tools.terminal.autoApprove": {
    "/^old(\\b.*)?$/": true
  },
  // <<< agent-layer
`
	const newEntry = `"/^git status([ \\t].*)?$/"`
	const endWithComma, endWithoutComma = "},\n  // <<< agent-layer", "}\n  // <<< agent-layer"
	for _, tc := range []struct {
		name, existing string
		want, absent   []string
	}{
		{
			name:     "preserves user content",
			existing: "{\n  // user setting\n  \"editor.formatOnSave\": true\n}\n",
			want: []string{
				"// >>> agent-layer", "Managed by Agent Layer", `"chat.tools.terminal.autoApprove"`, endWithComma,
				`"editor.formatOnSave": true`, "// user setting",
			},
		},
		{
			name:     "replaces managed block",
			existing: "{\n" + oldBlock + "  \"editor.tabSize\": 2\n}\n",
			want:     []string{newEntry, endWithComma, `"editor.tabSize": 2`},
			absent:   []string{"/^old("},
		},
		{
			name:     "omits trailing comma when managed block is last",
			existing: "{\n" + oldBlock + "}\n",
			want:     []string{endWithoutComma},
			absent:   []string{endWithComma},
		},
		{
			name:     "inserts managed block before existing fields",
			existing: "{\n  \"files.eol\": \"\\\\n\",\n  \"editor.tabSize\": 2\n}\n",
			want:     []string{endWithComma + "\n  \"files.eol\": \"\\\\n\",\n  \"editor.tabSize\": 2"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			seedVSCodeSettings(t, root, tc.existing)
			updated := writeVSCodeSettingsForTest(t, root, vscodeProject(config.ApprovalModeCommands, "git status"))
			for _, want := range tc.want {
				require.Contains(t, updated, want)
			}
			for _, absent := range tc.absent {
				require.NotContains(t, updated, absent)
			}
		})
	}
}

func TestWriteVSCodeSettingsInvalidJSONC(t *testing.T) {
	t.Parallel()
	for name, existing := range map[string]string{
		"unterminated root":                 "{\n  \"editor.tabSize\": 2,\n",
		"missing nested property value":     "{\n  // >>> agent-layer\n  \"a\": {\"b\": }\n  // <<< agent-layer\n}\n",
		"missing value inside nested array": "{\n  // >>> agent-layer\n  \"a\": [{\"b\": }]\n  // <<< agent-layer\n}\n",
		"unmatched brace before root":       "}\n{\n  \"editor.tabSize\": 2\n}\n",
		"unmatched brace after root":        "{\n  \"editor.tabSize\": 2\n}\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			seedVSCodeSettings(t, root, existing)
			require.ErrorIs(t, writeVSCodeSettings(RealSystem{}, root, vscodeProject(config.ApprovalModeNone)), vscodesettings.ErrInvalidSettings)
			require.Equal(t, existing, readTestFile(t, filepath.Join(root, ".vscode", "settings.json")))
		})
	}
}
