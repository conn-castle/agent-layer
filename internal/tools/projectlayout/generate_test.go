//go:build tools

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateUpdatesFilesWhenTemplateDoesNotYetMatch(t *testing.T) {
	root := t.TempDir()
	stubs := []struct{ path, body string }{
		{"internal/benchmark/assets/pier_agent_layer.py", "header\n# BEGIN GENERATED PATHS\nold\n# END GENERATED PATHS\n"},
		{"site/docs/reference.mdx", "header\n{/* BEGIN GENERATED PATHS */}\nold\n{/* END GENERATED PATHS */}\n"},
		{".agent-layer/instructions/04_conventions.md", "header\n<!-- BEGIN GENERATED PATHS -->\nold\n<!-- END GENERATED PATHS -->\n"},
	}
	for _, stub := range stubs {
		path := filepath.Join(root, stub.path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(stub.body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{
		filepath.Join(root, "internal/projectpaths"),
		filepath.Join(root, "internal/templates"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	gitignore := filepath.Join(root, "internal/templates/agent-layer.gitignore")
	const stale = "# not yet updated\n"
	if err := os.WriteFile(gitignore, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := generate(root, false); err != nil {
		t.Fatalf("generate with a stale template: %v", err)
	}
	for _, stub := range stubs {
		data, err := os.ReadFile(filepath.Join(root, stub.path)) // #nosec G304 -- path is constructed from test-controlled inputs.
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "\nold\n") {
			t.Fatalf("%s was not refreshed:\n%s", stub.path, data)
		}
	}
	env, err := os.ReadFile(filepath.Join(root, "internal/projectpaths/layout.env")) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(env), "AL_PROJECT_RUNS=") {
		t.Fatalf("layout.env was not written:\n%s", env)
	}
	got, err := os.ReadFile(gitignore) // #nosec G304 -- path is constructed from test-controlled inputs.
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != stale {
		t.Fatalf("generate rewrote the hand-maintained template:\n%s", got)
	}

	err = generate(root, true)
	if err == nil || !strings.Contains(err.Error(), "agent-layer.gitignore") {
		t.Fatalf("check = %v, want the stale template to fail", err)
	}
}
