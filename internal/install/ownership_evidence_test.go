package install

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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

		err := (&installer{root: root, sys: RealSystem{}}).checkBaselineEvidence(".agent-layer/gitignore.block")
		require.ErrorContains(t, err, "decode managed baseline state")
	})

	t.Run("canonical entry short-circuits pin read", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, Run(root, Options{System: RealSystem{}}))
		sys := newFaultSystem(RealSystem{})
		sys.readErrs[filepath.Join(root, ".agent-layer", "al.version")] = errors.New("pin must not be read")

		err := (&installer{root: root, sys: sys}).checkBaselineEvidence(".agent-layer/gitignore.block")
		require.NoError(t, err)
	})

	t.Run("pinned manifest entry short-circuits legacy docs without scanning other manifests", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".agent-layer"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(root, ".agent-layer", "al.version"), []byte("0.7.0\n"), 0o600))
		sys := newFaultSystem(RealSystem{})
		sys.readErrs[filepath.Join(root, ".agent-layer", "templates", "docs", "BACKLOG.md")] = errors.New("legacy must not be read")

		origWalk := templates.WalkFunc
		templates.WalkFunc = func(string, fs.WalkDirFunc) error {
			return errors.New("must not scan all manifests")
		}
		t.Cleanup(func() { templates.WalkFunc = origWalk })

		err := (&installer{root: root, sys: sys}).checkBaselineEvidence("docs/agent-layer/BACKLOG.md")
		require.NoError(t, err)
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

		err := (&installer{root: root, sys: RealSystem{}}).checkBaselineEvidence(".agent-layer/gitignore.block")
		require.ErrorContains(t, err, "decode template manifest")
	})

	t.Run("missing pinned manifest tolerates unknown version and checks legacy docs", func(t *testing.T) {
		root := t.TempDir()
		pinPath := filepath.Join(root, ".agent-layer", "al.version")
		require.NoError(t, os.MkdirAll(filepath.Dir(pinPath), 0o700))
		require.NoError(t, os.WriteFile(pinPath, []byte("9.9.9\n"), 0o600))

		inst := &installer{root: root, sys: RealSystem{}}
		require.NoError(t, inst.checkBaselineEvidence(".agent-layer/gitignore.block"))

		legacyPath := filepath.Join(root, ".agent-layer", "templates", "docs", "BACKLOG.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0o700))
		require.NoError(t, os.WriteFile(legacyPath, []byte("# BACKLOG\n\nmissing marker\n"), 0o600))
		err := inst.checkBaselineEvidence("docs/agent-layer/BACKLOG.md")
		require.ErrorContains(t, err, "parse legacy baseline comparable")
	})

	t.Run("pin read failure fails loudly", func(t *testing.T) {
		root := t.TempDir()
		sys := newFaultSystem(RealSystem{})
		pinPath := filepath.Join(root, ".agent-layer", "al.version")
		sys.readErrs[normalizePath(pinPath)] = errors.New("read boom")

		err := (&installer{root: root, sys: sys}).checkBaselineEvidence(".agent-layer/gitignore.block")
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
