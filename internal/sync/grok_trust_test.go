package sync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/providertrust"
	"github.com/conn-castle/agent-layer/internal/testutil"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

func grokTrustPath(root string) string {
	return filepath.Join(root, ".grok-config", "trusted_folders.toml")
}

func grokHomeConfigPath(root string) string {
	return filepath.Join(root, ".grok-config", "config.toml")
}

func requireGrokHomeMode(t *testing.T, root string) {
	t.Helper()
	info, err := os.Lstat(filepath.Join(root, ".grok-config"))
	require.NoError(t, err)
	require.Equal(t, os.ModeDir|0o700, info.Mode())
}

func TestWriteGrokTrustedFolders(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		existing string // <root> stands for the canonical root as a TOML key.
		want     []string
		exact    bool
	}{
		"seeds missing entry":     {want: []string{"[folders.<root>]", "trusted = true"}},
		"preserves existing root": {existing: "[folders.<root>]\ntrusted = false\ndecided_at = 1\n", exact: true},
		"appends to other folders": {
			existing: "[folders.\"/other/repo\"]\ntrusted = true\ndecided_at = 9\n",
			want:     []string{`[folders."/other/repo"]`, "trusted = true", "[folders.<root>]"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			absRoot, err := grokTrustedFolderRoot(RealSystem{}, root)
			require.NoError(t, err)
			expand := func(text string) string {
				return strings.ReplaceAll(text, "<root>", tomlpatch.FormatKey(absRoot))
			}
			if tc.existing != "" {
				writeTestFile(t, grokTrustPath(root), expand(tc.existing))
			}
			require.NoError(t, writeGrokTrustedFolders(RealSystem{}, root))
			got := readTestFile(t, grokTrustPath(root))
			if tc.exact {
				require.Equal(t, expand(tc.existing), got)
			}
			for _, want := range tc.want {
				require.Contains(t, got, expand(want))
			}
			requireGrokHomeMode(t, root)
		})
	}
}

func TestGrokTrustedFolderRootResolvesSymlinks(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	realRoot, linkedRoot := filepath.Join(parent, "real"), filepath.Join(parent, "linked")
	require.NoError(t, os.Mkdir(realRoot, 0o700))
	require.NoError(t, os.Symlink(realRoot, linkedRoot))
	got, err := grokTrustedFolderRoot(RealSystem{}, linkedRoot)
	require.NoError(t, err)
	require.Equal(t, testutil.PhysicalPath(t, realRoot), got)
}

func TestWriteGrokTrustedFoldersFailsLoudly(t *testing.T) {
	require.ErrorContains(t, writeGrokTrustedFolders(RealSystem{}, ""), "repo root required")

	t.Run("malformed existing trust", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, grokTrustPath(root), "[folders\n")
		require.ErrorContains(t, writeGrokTrustedFolders(RealSystem{}, root), "parse")
	})

	t.Run("filesystem failures", func(t *testing.T) {
		injected := errors.New("injected")
		root := t.TempDir()
		writeTestFile(t, grokTrustPath(root), "")
		for _, sys := range []*MockSystem{
			{ReadFileFunc: func(string) ([]byte, error) { return nil, injected }},
			{WriteFileAtomicFunc: func(string, []byte, os.FileMode) error { return injected }},
		} {
			require.ErrorIs(t, writeGrokTrustedFolders(sys, root), injected)
		}
	})

	t.Run("symlinked home", func(t *testing.T) {
		root, outside := t.TempDir(), t.TempDir()
		outsideTrust := filepath.Join(outside, "trusted_folders.toml")
		const existing = "[folders.\"/outside\"]\ntrusted = true\n"
		writeTestFile(t, outsideTrust, existing)
		require.NoError(t, os.Symlink(outside, filepath.Join(root, ".grok-config")))
		require.ErrorContains(t, writeGrokTrustedFolders(RealSystem{}, root), "must be a real directory")
		require.Equal(t, existing, readTestFile(t, outsideTrust))
	})

	t.Run("broad home permissions", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, ".grok-config")
		require.NoError(t, os.Mkdir(home, 0o700))
		require.NoError(t, os.Chmod(home, 0o755)) // #nosec G302 -- fixture starts too open so production can tighten it.
		require.NoError(t, writeGrokTrustedFolders(RealSystem{}, root))
		requireGrokHomeMode(t, root)
		require.FileExists(t, grokTrustPath(root))
	})

	t.Run("home is a file", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, ".grok-config"), "not a directory")
		require.ErrorContains(t, writeGrokTrustedFolders(RealSystem{}, root), "must be a real directory")
	})
}

func TestWriteGrokHomeClaudeCompatRewritesAgentsLine(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, tc := range []struct{ existing, want string }{
		{"# keep me\n[ui]\ncompact_mode = true\n\n[compat.claude]\nskills = true\nagents = true\n",
			"# keep me\n[ui]\ncompact_mode = true\n\n[compat.claude]\nskills = true\nagents = false\n"},
		{"[compat.claude]\n  # agents = true # local policy\n", "[compat.claude]\n  agents = false # local policy\n"},
		{"[compat.\"claude\"]\n# agents = false # example\n  agents = true # active note\n",
			"[compat.\"claude\"]\n# agents = false # example\n  agents = false # active note\n"},
		{"[compat.claude]\nagents = true\n[ui]\nstatus_line = \"custom\"", "[compat.claude]\nagents = false\n[ui]\nstatus_line = \"custom\""},
	} {
		writeTestFile(t, grokHomeConfigPath(root), tc.existing)
		require.NoError(t, writeGrokHomeClaudeCompat(RealSystem{}, root))
		require.Equal(t, tc.want, readTestFile(t, grokHomeConfigPath(root)))
	}
}

func TestWriteGrokHomeClaudeCompatDisablesAgents(t *testing.T) {
	t.Parallel()
	const header, ui = "[compat.claude]", "\n[ui]\ncompact_mode = true\n"
	uiKept := []string{"# keep me", "compact_mode = true"}
	for name, tc := range map[string]struct {
		existing   string
		want       []string
		wantHeader bool // A table header must not be appended to an existing compat.claude path.
	}{
		"missing file":  {want: []string{"agents = false"}, wantHeader: true},
		"path missing":  {existing: "# keep me" + ui, want: append([]string{"agents = false"}, uiKept...), wantHeader: true},
		"inline table":  {existing: "# keep me\ncompat = { claude = { agents = true, skills = true } }\n" + ui, want: append([]string{"skills = true"}, uiKept...)},
		"dotted keys":   {existing: "# keep me\ncompat.claude.agents = true\ncompat.claude.skills = true\n" + ui, want: append([]string{"skills = true"}, uiKept...)},
		"dotted no key": {existing: "# keep me\ncompat.claude.skills = true\n" + ui, want: append([]string{"skills = true"}, uiKept...)},
		"inline other":  {existing: "# keep me\ncompat = { other = true }\n" + ui, want: append([]string{"other = true"}, uiKept...)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if tc.existing != "" {
				writeTestFile(t, grokHomeConfigPath(root), tc.existing)
			}
			require.NoError(t, writeGrokHomeClaudeCompat(RealSystem{}, root))
			got := readTestFile(t, grokHomeConfigPath(root))
			for _, want := range tc.want {
				require.Contains(t, got, want)
			}
			require.Equal(t, tc.wantHeader, strings.Contains(got, header), got)
			require.NotContains(t, got, "agents = true")
			disabled, err := grokClaudeAgentsDisabled([]byte(got))
			require.NoError(t, err, got)
			require.True(t, disabled, got)
		})
	}
}

func TestWriteGrokHomeClaudeCompatNoopWhenAlreadyFalse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTestFile(t, grokHomeConfigPath(root), "[compat.claude]\nagents = false\n")
	sys := &MockSystem{WriteFileAtomicFunc: func(string, []byte, os.FileMode) error { return errors.New("unexpected write") }}
	require.NoError(t, writeGrokHomeClaudeCompat(sys, root))
}

func TestWriteGrokHomeClaudeCompatFailsLoudly(t *testing.T) {
	t.Parallel()
	t.Run("malformed existing config", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, grokHomeConfigPath(root), "[compat.claude\n")
		require.ErrorContains(t, writeGrokHomeClaudeCompat(RealSystem{}, root), "parse")
	})

	t.Run("symlink config", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(t.TempDir(), "config.toml")
		writeTestFile(t, target, "[compat.claude]\nagents = true\n")
		require.NoError(t, os.Mkdir(filepath.Join(root, ".grok-config"), 0o700))
		require.NoError(t, os.Symlink(target, grokHomeConfigPath(root)))
		require.ErrorContains(t, writeGrokHomeClaudeCompat(RealSystem{}, root), "regular file")
	})
}

func TestCheckGrokTrust(t *testing.T) {
	t.Parallel()
	folder := func(path string, trusted bool) string {
		return fmt.Sprintf("[folders.%q]\ntrusted = %t\n", path, trusted)
	}
	for name, managed := range map[string]bool{"shared home": false, "managed local home": true} {
		t.Run(name, func(t *testing.T) {
			parent := testutil.PhysicalPath(t, t.TempDir())
			root, home := filepath.Join(parent, "repo"), t.TempDir()
			require.NoError(t, os.Mkdir(root, 0o700))
			env, cfg := []string{"HOME=" + home}, config.GrokConfig{}
			trustPath := filepath.Join(home, ".grok", "trusted_folders.toml")
			if managed {
				env, cfg.LocalConfigDir, trustPath = nil, new(true), grokTrustPath(root)
			}
			for _, tc := range []struct {
				name, content            string
				wantTrusted, wantRefused bool
			}{
				{name: "missing file"}, // Must stay first.
				{name: "malformed", content: "["},
				{name: "trusted ancestor covers child", content: folder(parent, true), wantTrusted: true},
				{name: "trusted ancestor beats refused child", content: folder(parent, true) + folder(root, false), wantTrusted: true},
				{name: "refused ancestor is not a refused child", content: folder(parent, false)},
				{name: "refused child", content: folder(root, false), wantRefused: true},
			} {
				if tc.content != "" {
					writeTestFile(t, trustPath, tc.content)
				}
				before := testutil.SnapshotEvidence(t, parent, home)
				got := providertrust.CheckGrokTrust(root, root, env, nil, cfg)
				require.Equal(t, before, testutil.SnapshotEvidence(t, parent, home), tc.name)
				if tc.wantTrusted {
					require.Nil(t, got, tc.name)
					continue
				}
				require.NotNil(t, got, tc.name)
				require.Equal(t, trustPath, got.TrustPath, tc.name)
				require.Equal(t, tc.wantRefused, got.Untrusted, tc.name)
				require.Equal(t, managed, got.ManagedMainHome, tc.name)
				require.Equal(t, managed, strings.Contains(got.Fix(), "al sync"), tc.name)
			}
		})
	}
}
