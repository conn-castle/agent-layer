package install

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/templates"
)

func TestCheckBaselineEvidence(t *testing.T) {
	root := t.TempDir()
	sys := newFaultSystem(RealSystem{})
	inst := &installer{root: root, sys: sys}
	const path = ".agent-layer/gitignore.block"
	failure := errors.New("pin read denied")
	sys.readErrs[filepath.Join(root, pinVersionRelPath)] = failure
	require.ErrorIs(t, inst.checkBaselineEvidence(path, nil), failure)

	// A canonical entry takes precedence, even when the pin is unreadable.
	require.NoError(t, Run(root, Options{System: RealSystem{}}))
	require.NoError(t, inst.checkBaselineEvidence(path, nil))
	writeTransitionFile(t, root, baselineStateRelPath, []byte("{bad-json"))
	require.ErrorContains(t, inst.checkBaselineEvidence(path, nil), "decode managed baseline state")
}

func TestPinnedMemoryEvidence(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}
	writeTransitionFile(t, root, pinVersionRelPath, []byte("1.0.0\n"))
	writeTransitionFile(t, root, ".agent-layer/templates/docs/BACKLOG.md", []byte("missing marker"))
	header := []byte("# BACKLOG\n\n" + ownershipMarkerEntriesStart + "\n")
	writeTransitionFile(t, root, backlogPath, header)
	entry, err := templateManifestEntry(backlogPath, header, nil)
	require.NoError(t, err)
	manifest := templateManifest{SchemaVersion: 1, Version: "1.0.0", GeneratedAt: "2026-02-09T00:00:00Z", Files: []manifestFileEntry{entry}}
	read, walk := templates.ReadFunc, templates.WalkFunc
	t.Cleanup(func() { templates.ReadFunc, templates.WalkFunc = read, walk })
	templates.WalkFunc = func(string, fs.WalkDirFunc) error { return errors.New("unexpected manifest scan") }
	templates.ReadFunc = func(name string) ([]byte, error) {
		if name == "manifests/1.0.0.json" {
			return json.Marshal(manifest)
		}
		return read(name)
	}
	check := func() error { return inst.checkTemplateDiffEvidence(backlogPath, backlogPath) }
	require.NoError(t, check(), "matching pin skips malformed legacy snapshot")
	writeTransitionFile(t, root, backlogPath, append([]byte("modified\n"), header...))
	require.ErrorContains(t, check(), "parse legacy baseline comparable")

	// The full hash also matches the header, but the policy must match too.
	writeTransitionFile(t, root, backlogPath, header)
	manifest.Files[0].PolicyID, manifest.Files[0].PolicyPayload = "", nil
	require.ErrorContains(t, check(), "parse legacy baseline comparable")
	manifest.Files = nil
	require.ErrorContains(t, check(), "validate template manifest")
	templates.ReadFunc = func(string) ([]byte, error) { return []byte("{bad-manifest"), nil }
	require.ErrorContains(t, inst.checkBaselineEvidence(backlogPath, header), "decode template manifest")
	templates.ReadFunc = read
	writeTransitionFile(t, root, pinVersionRelPath, []byte("9.9.9\n"))
	require.NoError(t, inst.checkBaselineEvidence(".agent-layer/gitignore.block", nil))
	require.ErrorContains(t, check(), "parse legacy baseline comparable")

	// A local memory file without its marker still validates baseline evidence:
	// corrupt legacy snapshots fail loudly, while absent/valid baselines succeed.
	writeTransitionFile(t, root, backlogPath, []byte("# BACKLOG\n\nno marker\n"))
	require.ErrorContains(t, check(), "parse legacy baseline comparable")
	require.NoError(t, os.Remove(filepath.Join(root, ".agent-layer", "templates", "docs", "BACKLOG.md")))
	require.NoError(t, check())
}

func TestCheckRemovalEvidence_ReadsAndShortcuts(t *testing.T) {
	root := t.TempDir()
	const path = ".agent-layer/templates/docs/ROADMAP.md"
	writeTransitionFile(t, root, path, []byte("snapshot\n"))
	sys := newFaultSystem(RealSystem{})
	inst := &installer{root: root, sys: sys}
	require.NoError(t, inst.checkRemovalEvidence(path))
	require.NoError(t, inst.checkRemovalEvidence("docs/agent-layer/absent.md"))
	failure := errors.New("snapshot read denied")
	sys.readErrs[filepath.Join(root, path)] = failure
	require.ErrorIs(t, inst.checkRemovalEvidence(path), failure)
}
