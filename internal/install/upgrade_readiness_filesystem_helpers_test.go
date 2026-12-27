package install

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/projection"
)

func TestListGeneratedFilesWithSuffix_ErrorBranches(t *testing.T) {
	root := t.TempDir()
	promptRoot := filepath.Join(root, ".vscode", "prompts")
	if err := os.MkdirAll(promptRoot, 0o700); err != nil {
		t.Fatalf("mkdir prompts root: %v", err)
	}
	promptPath := filepath.Join(promptRoot, "alpha.prompt.md")
	if err := os.WriteFile(promptPath, []byte("<!--\n  "+projection.GeneratedFileMarker+"\n-->\n"), 0o600); err != nil {
		t.Fatalf("write prompt: %v", err)
	}

	t.Run("read error", func(t *testing.T) {
		sys := newFaultSystem(RealSystem{})
		sys.readErrs[normalizePath(promptPath)] = errors.New("read boom")
		inst := &installer{root: root, sys: sys}

		_, _, err := listReadinessFilesWithSuffix(inst, promptRoot, ".prompt.md", true)
		if err == nil || !strings.Contains(err.Error(), "read boom") {
			t.Fatalf("expected read error, got %v", err)
		}
	})

	t.Run("stat error", func(t *testing.T) {
		sys := newFaultSystem(RealSystem{})
		sys.statErrs[normalizePath(promptPath)] = errors.New("stat boom")
		inst := &installer{root: root, sys: sys}

		_, _, err := listReadinessFilesWithSuffix(inst, promptRoot, ".prompt.md", true)
		if err == nil || !strings.Contains(err.Error(), "stat boom") {
			t.Fatalf("expected stat error, got %v", err)
		}
	})

	t.Run("walk error", func(t *testing.T) {
		sys := newFaultSystem(RealSystem{})
		sys.walkErrs[normalizePath(promptRoot)] = errors.New("walk boom")
		inst := &installer{root: root, sys: sys}

		_, _, err := listReadinessFilesWithSuffix(inst, promptRoot, ".prompt.md", true)
		if err == nil || !strings.Contains(err.Error(), "walk boom") {
			t.Fatalf("expected walk error, got %v", err)
		}
	})

	t.Run("missing root", func(t *testing.T) {
		inst := &installer{root: root, sys: RealSystem{}}
		paths, latest, err := listReadinessFilesWithSuffix(inst, filepath.Join(root, ".vscode", "missing-prompts"), ".prompt.md", true)
		if err != nil {
			t.Fatalf("listGeneratedFilesWithSuffix: %v", err)
		}
		if len(paths) != 0 {
			t.Fatalf("expected no paths for missing root, got %#v", paths)
		}
		if !latest.IsZero() {
			t.Fatalf("expected zero latest time for missing root, got %s", latest)
		}
	})

	t.Run("root stat error", func(t *testing.T) {
		sys := newFaultSystem(RealSystem{})
		sys.lstatErrs[normalizePath(promptRoot)] = errors.New("stat boom")
		inst := &installer{root: root, sys: sys}
		_, _, err := listReadinessFilesWithSuffix(inst, promptRoot, ".prompt.md", true)
		if err == nil || !strings.Contains(err.Error(), "stat boom") {
			t.Fatalf("expected root stat error, got %v", err)
		}
	})

	t.Run("ignores non-generated files", func(t *testing.T) {
		manualPromptPath := filepath.Join(promptRoot, "manual.prompt.md")
		otherPath := filepath.Join(promptRoot, "notes.txt")
		if err := os.WriteFile(manualPromptPath, []byte("manual\n"), 0o600); err != nil {
			t.Fatalf("write manual prompt: %v", err)
		}
		if err := os.WriteFile(otherPath, []byte("notes\n"), 0o600); err != nil {
			t.Fatalf("write notes: %v", err)
		}

		if err := os.Remove(promptPath); err != nil {
			t.Fatalf("remove generated prompt: %v", err)
		}

		inst := &installer{root: root, sys: RealSystem{}}
		paths, latest, err := listReadinessFilesWithSuffix(inst, promptRoot, ".prompt.md", true)
		if err != nil {
			t.Fatalf("listGeneratedFilesWithSuffix: %v", err)
		}
		if len(paths) != 0 {
			t.Fatalf("expected no generated prompt paths, got %#v", paths)
		}
		if !latest.IsZero() {
			t.Fatalf("expected zero latest time for non-generated prompts, got %s", latest)
		}
	})
}
