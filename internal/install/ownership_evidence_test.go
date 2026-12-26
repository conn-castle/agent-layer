package install

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/templates"
)

func TestCheckBaselineEvidence_TargetedValidation(t *testing.T) {
	t.Run("corrupt canonical baseline fails loudly", func(t *testing.T) {
		root := t.TempDir()
		statePath := filepath.Join(root, filepath.FromSlash(baselineStateRelPath))
		require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o700))
		require.NoError(t, os.WriteFile(statePath, []byte("{bad-json"), 0o600))

		err := (&installer{root: root, sys: RealSystem{}}).checkBaselineEvidence(".agent-layer/gitignore.block", ownershipComparable{}, false)
		require.ErrorContains(t, err, "decode managed baseline state")
	})

	t.Run("canonical entry short-circuits pin read", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, Run(root, Options{System: RealSystem{}}))
		sys := newFaultSystem(RealSystem{})
		sys.readErrs[filepath.Join(root, ".agent-layer", "al.version")] = errors.New("pin must not be read")

		err := (&installer{root: root, sys: sys}).checkBaselineEvidence(".agent-layer/gitignore.block", ownershipComparable{}, false)
		require.NoError(t, err)
	})

	for _, gate := range []string{"equal pinned key", "different pinned key", "different pinned policy"} {
		t.Run("pinned manifest "+gate+" without scanning other manifests", func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "al.version"), []byte("0.7.0\n"), 0o600))
			manifest, err := loadTemplateManifestByVersion("0.7.0")
			require.NoError(t, err)
			relPath := "docs/agent-layer/BACKLOG.md"
			entry, ok := findManifestFileEntry(manifest.Files, relPath)
			require.True(t, ok)
			comp, err := comparableFromManifestEntry(entry)
			require.NoError(t, err)
			switch gate {
			case "different pinned key":
				comp.ManagedHash = strings.Repeat("f", 64)
			case "different pinned policy":
				comp.PolicyID = ""
			}

			sys := newFaultSystem(RealSystem{})
			failure := errors.New("legacy read denied")
			sys.readErrs[filepath.Join(root, ".agent-layer", "templates", "docs", "BACKLOG.md")] = failure

			origWalk := templates.WalkFunc
			templates.WalkFunc = func(string, fs.WalkDirFunc) error {
				return errors.New("must not scan all manifests")
			}
			t.Cleanup(func() { templates.WalkFunc = origWalk })

			err = (&installer{root: root, sys: sys}).checkBaselineEvidence(relPath, comp, true)
			if gate == "equal pinned key" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, failure)
			}
		})
	}

	t.Run("modified memory header under pinned version fails loudly on malformed legacy snapshot", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "al.version"), []byte("1.0.0\n"), 0o600))
		localPath := filepath.Join(root, "docs", "agent-layer", "BACKLOG.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(localPath), 0o700))
		require.NoError(t, os.WriteFile(localPath, []byte("# BACKLOG\n\nlocally modified header\n\n"+ownershipMarkerEntriesStart+"\n"), 0o600))
		legacyPath := filepath.Join(root, ".agent-layer", "templates", "docs", "BACKLOG.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0o700))
		require.NoError(t, os.WriteFile(legacyPath, []byte("# BACKLOG\n\nmissing marker\n"), 0o600))

		origWalk := templates.WalkFunc
		templates.WalkFunc = func(string, fs.WalkDirFunc) error {
			return errors.New("must not scan all manifests")
		}
		t.Cleanup(func() { templates.WalkFunc = origWalk })

		err := (&installer{root: root, sys: RealSystem{}}).checkTemplateDiffEvidence("docs/agent-layer/BACKLOG.md", "docs/agent-layer/BACKLOG.md")
		require.ErrorContains(t, err, "parse legacy baseline comparable")
	})

	t.Run("invalid pinned manifest fails loudly", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "al.version"), []byte("0.7.0\n"), 0o600))

		origRead := templates.ReadFunc
		templates.ReadFunc = func(name string) ([]byte, error) {
			if name == "manifests/0.7.0.json" {
				return []byte("{bad-manifest"), nil
			}
			return origRead(name)
		}
		t.Cleanup(func() { templates.ReadFunc = origRead })

		err := (&installer{root: root, sys: RealSystem{}}).checkBaselineEvidence(".agent-layer/gitignore.block", ownershipComparable{}, false)
		require.ErrorContains(t, err, "decode template manifest")
	})

	t.Run("missing pinned manifest tolerates unknown version and checks legacy docs", func(t *testing.T) {
		root := t.TempDir()
		pinPath := filepath.Join(root, ".agent-layer", "al.version")
		require.NoError(t, os.MkdirAll(filepath.Dir(pinPath), 0o700))
		require.NoError(t, os.WriteFile(pinPath, []byte("9.9.9\n"), 0o600))

		inst := &installer{root: root, sys: RealSystem{}}
		require.NoError(t, inst.checkBaselineEvidence(".agent-layer/gitignore.block", ownershipComparable{}, false))

		legacyPath := filepath.Join(root, ".agent-layer", "templates", "docs", "BACKLOG.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0o700))
		require.NoError(t, os.WriteFile(legacyPath, []byte("# BACKLOG\n\nmissing marker\n"), 0o600))
		err := inst.checkBaselineEvidence("docs/agent-layer/BACKLOG.md", ownershipComparable{}, false)
		require.ErrorContains(t, err, "parse legacy baseline comparable")
	})

	t.Run("pin read failure fails loudly", func(t *testing.T) {
		root := t.TempDir()
		sys := newFaultSystem(RealSystem{})
		pinPath := filepath.Join(root, ".agent-layer", "al.version")
		sys.readErrs[normalizePath(pinPath)] = errors.New("read boom")

		err := (&installer{root: root, sys: sys}).checkBaselineEvidence(".agent-layer/gitignore.block", ownershipComparable{}, false)
		require.ErrorContains(t, err, "read boom")
	})
}

func TestCheckRemovalEvidence_ReadsAndShortcuts(t *testing.T) {
	root := t.TempDir()
	relPath := ".agent-layer/templates/docs/ROADMAP.md"
	path := filepath.Join(root, filepath.FromSlash(relPath))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("snapshot\n"), 0o600))

	inst := &installer{root: root, sys: RealSystem{}}
	require.NoError(t, inst.checkRemovalEvidence(relPath))
	require.NoError(t, inst.checkRemovalEvidence("docs/agent-layer/absent.md"))

	sys := newFaultSystem(RealSystem{})
	failure := errors.New("snapshot read denied")
	sys.readErrs[path] = failure
	require.ErrorIs(t, (&installer{root: root, sys: sys}).checkRemovalEvidence(relPath), failure)
}
