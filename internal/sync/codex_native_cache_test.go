package sync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLegacyCleanupPreservesCodexCacheInstalledDuringCleanup(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	skills := filepath.Join(root, ".codex", "skills")
	legacy := filepath.Join("old", "SKILL.md")
	for _, dir := range []string{skills, outside} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "old"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, legacy), []byte("retired"), 0o600))
	}
	dir, err := os.Open(skills) // #nosec G304 -- test-owned temporary directory.
	require.NoError(t, err)
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(-1)
	require.NoError(t, err)

	// After enumeration Codex installs its cache and the path is redirected.
	cache := filepath.Join(".system", "native", "SKILL.md")
	require.NoError(t, os.MkdirAll(filepath.Join(skills, filepath.Dir(cache)), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(skills, cache), []byte("native bytes"), 0o600))
	moved := skills + ".moved"
	require.NoError(t, os.Rename(skills, moved))
	require.NoError(t, os.Symlink(outside, skills))
	require.NoError(t, cleanLegacyChildren(dir, names, []string{".system"}))
	require.NoFileExists(t, filepath.Join(moved, legacy))
	require.Equal(t, "retired", readFileForTest(t, filepath.Join(outside, legacy)))

	require.NoError(t, os.Remove(skills))
	require.NoError(t, os.Rename(moved, skills))
	_, err = cleanLegacySkillOutputs(root)
	require.NoError(t, err)
	require.Equal(t, "native bytes", readFileForTest(t, filepath.Join(skills, cache)))
}

func TestLegacyCodexCleanupDoesNotFollowRootSymlink(t *testing.T) {
	root := t.TempDir()
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "keep"), []byte("owned elsewhere"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".codex", "skills")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := cleanLegacySkillOutputs(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("legacy root link remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "keep")); err != nil {
		t.Fatalf("link target touched: %v", err)
	}
}

func TestLegacyCleanupUsesOpenParent(t *testing.T) {
	parent := filepath.Join(t.TempDir(), ".gemini")
	outside := t.TempDir()
	for _, dir := range []string{parent, outside} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "skills"), 0o700))
	}
	dir, err := os.Open(parent) // #nosec G304 -- test-owned temporary directory.
	require.NoError(t, err)
	defer func() { _ = dir.Close() }()
	require.NoError(t, os.Rename(parent, parent+".moved"))
	require.NoError(t, os.Symlink(outside, parent))
	require.NoError(t, cleanLegacySkillOutput(dir, "skills", nil))
	require.NoDirExists(t, filepath.Join(parent+".moved", "skills"))
	require.DirExists(t, filepath.Join(outside, "skills"))
}
