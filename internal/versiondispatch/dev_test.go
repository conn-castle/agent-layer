package versiondispatch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/alenv"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
)

func TestExplicitDevelopmentEnvironmentPreservesProvenance(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".agent-layer"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv(alenv.EnvDevelopmentSourceRoot, root)
	t.Setenv(alenv.EnvDevelopmentBypassVersionDispatch, "1")
	t.Setenv(alenv.EnvDevelopmentExecutable, "")
	original := os.Getenv("PATH")
	t.Setenv("PATH", original)
	if err := ConfigureDevelopmentEnvironment(RealSystem{}); err != nil {
		t.Fatal(err)
	}
	if os.Getenv(alenv.EnvDevelopmentExecutable) != "" || os.Getenv("PATH") != original {
		t.Fatal("bypass alone invented executable provenance")
	}
	source := filepath.Join(t.TempDir(), "source with spaces", "al")
	t.Setenv(alenv.EnvDevelopmentExecutable, source)
	if err := ConfigureDevelopmentEnvironment(RealSystem{}); err != nil {
		t.Fatal(err)
	}
	if os.Getenv(alenv.EnvDevelopmentExecutable) != source || !strings.HasPrefix(os.Getenv("PATH"), filepath.Dir(source)+string(os.PathListSeparator)) {
		t.Fatal("explicit selection did not reach descendants")
	}
	once := os.Getenv("PATH")
	if err := ConfigureDevelopmentEnvironment(RealSystem{}); err != nil || os.Getenv("PATH") != once {
		t.Fatal("development PATH prepending is not idempotent")
	}
	t.Setenv(alenv.EnvDevelopmentExecutable, "relative/al")
	if err := ConfigureDevelopmentEnvironment(RealSystem{}); err == nil {
		t.Fatal("relative executable must not be projected")
	}
}

func TestDevelopmentSelectionIsScopedToExplicitRoot(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	source := filepath.Join(a, projectpaths.Cache, "dev-bin", "al")
	t.Setenv(alenv.EnvDevelopmentExecutable, source)
	t.Setenv(alenv.EnvDevelopmentBypassVersionDispatch, "1")
	t.Setenv(alenv.EnvDevelopmentSourceRoot, a)
	t.Setenv(alenv.EnvVersionOverride, "")
	if got := DevelopmentExecutableForRoots(b); got != "" {
		t.Fatalf("inherited source leaked into B: %s", got)
	}
	if DevelopmentExecutableForRoots(a) != source {
		t.Fatal("matching root lost source selection")
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(a, alias); err != nil {
		t.Fatal(err)
	}
	if DevelopmentExecutableForRoots(alias) != source {
		t.Fatal("same-root symlink lost provenance")
	}
	t.Setenv(alenv.EnvDevelopmentSourceRoot, "")
	if DevelopmentExecutableForRoots(a) != "" {
		t.Fatal("unscoped environment inferred a project")
	}
	// Deliberate scratch-project testing requires an explicit matching opt-in.
	t.Setenv(alenv.EnvDevelopmentSourceRoot, b)
	if DevelopmentExecutableForRoots(b) != source || DevelopmentExecutableForRoots(a) != "" {
		t.Fatal("explicit scratch root did not scope selection")
	}
}

func TestForeignDevelopmentEnvironmentDoesNotChangePath(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".agent-layer"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv(alenv.EnvDevelopmentBypassVersionDispatch, "1")
	t.Setenv(alenv.EnvDevelopmentSourceRoot, t.TempDir())
	t.Setenv(alenv.EnvDevelopmentExecutable, filepath.Join(t.TempDir(), "al"))
	before := os.Getenv("PATH")
	if err := ConfigureDevelopmentEnvironment(RealSystem{}); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("PATH") != before {
		t.Fatal("foreign source changed PATH")
	}
}
