package providerhome

import (
	"os"
	"path/filepath"
	"testing"
)

func evalPath(t *testing.T, path string) string {
	t.Helper()
	got, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestSelectMatrix(t *testing.T) {
	base := t.TempDir()
	mainDir := filepath.Join(base, "main")
	wtDir := filepath.Join(base, "wt")
	outsideDir := filepath.Join(base, "outside")
	mainSub := filepath.Join(mainDir, "sub")
	wtSub := filepath.Join(wtDir, "sub")
	for _, d := range []string{mainSub, wtSub, filepath.Join(outsideDir, "child")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mainAlias := filepath.Join(base, "main-alias")
	wtAlias := filepath.Join(base, "wt-alias")
	for _, link := range [][2]string{
		{mainDir, mainAlias},
		{wtDir, wtAlias},
		{filepath.Join(outsideDir, "child"), filepath.Join(wtDir, "link")},
	} {
		if err := os.Symlink(link[0], link[1]); err != nil {
			t.Fatal(err)
		}
	}
	physOutside := evalPath(t, outsideDir)
	physMainSub := evalPath(t, mainSub)
	physWT := evalPath(t, wtDir)

	providers := []struct {
		name string
		dir  string
		fn   func(configRoot, workspaceRoot, current string, set, local bool) Selection
	}{
		{"codex", CodexDirName, SelectCodex},
		{"claude", ClaudeDirName, SelectClaude},
		{"grok", GrokDirName, SelectGrok},
		{"muse", MuseSessionsDirName, SelectMuse},
	}

	for _, p := range providers {
		t.Run(p.name, func(t *testing.T) {
			nativeDir := filepath.FromSlash(p.dir)
			mainHome := filepath.Join(mainDir, nativeDir)
			mainAliasHome := filepath.Join(mainAlias, nativeDir)
			wtHome := filepath.Join(wtDir, nativeDir)
			wtAliasHome := filepath.Join(wtAlias, nativeDir)
			outsideHome := filepath.Join(outsideDir, "custom-home")

			// Create a disposable worktree home so shorthand at wt root still targets main.
			if err := os.MkdirAll(wtHome, 0o700); err != nil {
				t.Fatal(err)
			}

			cases := []struct {
				name  string
				cwd   string
				ws    string
				cur   string
				set   bool
				local bool
				want  Selection
			}{
				{"unset/off", wtDir, wtDir, "", false, false, Selection{}},
				{"unset/on", wtDir, wtDir, "", false, true, Selection{Home: mainHome, Export: true}},
				{"empty/off", wtDir, wtDir, "", true, false, Selection{Home: "", Export: true}},
				{"empty/on", wtDir, wtDir, "", true, true, Selection{Home: mainHome, Export: true}},
				{"empty workspace defaults to configRoot", mainDir, "", "", false, true, Selection{Home: mainHome, Export: true}},
				{"main path/off", wtDir, wtDir, mainHome, true, false, Selection{}},
				{"main path/on", wtDir, wtDir, mainHome, true, true, Selection{Home: mainHome, Export: true}},
				{"main symlink alias/off", wtDir, wtDir, mainAliasHome, true, false, Selection{}},
				{"main symlink alias/on", wtDir, wtDir, mainAliasHome, true, true, Selection{Home: mainAliasHome, Export: true}},
				{"main alias workspace not worktree", mainDir, mainAlias, mainAliasHome, true, true, Selection{Home: mainAliasHome, Export: true}},
				{"worktree path/off", wtDir, wtDir, wtHome, true, false, Selection{}},
				{"worktree path/on redirects", wtDir, wtDir, wtHome, true, true, Selection{Home: mainHome, Export: true, WorktreeRedirect: true}},
				{"worktree symlink alias/off", wtDir, wtDir, wtAliasHome, true, false, Selection{}},
				{"worktree symlink alias/on redirects", wtDir, wtDir, wtAliasHome, true, true, Selection{Home: mainHome, Export: true, WorktreeRedirect: true}},
				{"worktree non-shorthand relative redirects", wtDir, wtDir, "sub/../" + p.dir, true, true, Selection{Home: mainHome, Export: true, WorktreeRedirect: true}},
				{"worktree shorthand/off clears", wtDir, wtDir, p.dir, true, false, Selection{}},
				{"worktree shorthand/on selects main without redirect", wtDir, wtDir, "./" + p.dir + "/.", true, true, Selection{Home: mainHome, Export: true}},
				{"subfolder absent shorthand/off clears", mainSub, mainDir, "./" + p.dir, true, false, Selection{}},
				{"subfolder absent shorthand/on selects main", mainSub, mainDir, p.dir + "/", true, true, Selection{Home: mainHome, Export: true}},
				{"unresolved traversal not cleaned", mainSub, mainDir, "missing/../" + p.dir, true, true, Selection{Home: physMainSub + "/missing/../" + p.dir, Export: true, Foreign: true}},
				{"symlink before parent traversal", wtDir, wtDir, "link/../other-home", true, true, Selection{Home: filepath.Join(physOutside, "other-home"), Export: true, Foreign: true}},
				{"unrelated absolute/off", wtDir, wtDir, outsideHome, true, false, Selection{Home: outsideHome, Export: true}},
				{"unrelated absolute/on", wtDir, wtDir, outsideHome, true, true, Selection{Home: outsideHome, Export: true, Foreign: true}},
				{"unrelated relative/off", wtDir, wtDir, "elsewhere", true, false, Selection{Home: filepath.Join(physWT, "elsewhere"), Export: true}},
				{"unrelated relative/on", wtDir, wtDir, "elsewhere", true, true, Selection{Home: filepath.Join(physWT, "elsewhere"), Export: true, Foreign: true}},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					t.Chdir(tc.cwd)
					got := p.fn(mainDir, tc.ws, tc.cur, tc.set, tc.local)
					if got != tc.want {
						t.Fatalf("got %+v, want %+v", got, tc.want)
					}
				})
			}

			// Relative shorthand targeting an aliased configRoot keeps configRoot's spelling.
			t.Chdir(mainDir)
			if got, want := p.fn(mainAlias, mainAlias, "./"+p.dir, true, true), (Selection{Home: mainAliasHome, Export: true}); got != want {
				t.Fatalf("aliased configRoot shorthand got %+v, want %+v", got, want)
			}

			// Existing caller-local entry in a subfolder stays caller-local rather than falling back.
			localCaller := filepath.Join(t.TempDir(), "sub")
			localEntry := filepath.Join(localCaller, nativeDir)
			if err := os.MkdirAll(localEntry, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Chdir(localCaller)
			physLocalEntry := evalPath(t, localEntry)
			if got, want := p.fn(mainDir, mainDir, p.dir, true, true), (Selection{Home: physLocalEntry, Export: true, Foreign: true}); got != want {
				t.Fatalf("existing caller shorthand on got %+v, want %+v", got, want)
			}
			if got, want := p.fn(mainDir, mainDir, p.dir, true, false), (Selection{Home: physLocalEntry, Export: true}); got != want {
				t.Fatalf("existing caller shorthand off got %+v, want %+v", got, want)
			}
		})
	}
}

func TestSamePathAndCanonical(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, CodexDirName)

	// Missing leaves under symlink aliases and trailing dot suffixes match symmetrically.
	for _, parent := range []string{root, alias} {
		for _, suffix := range []string{"", "/.", "//././"} {
			candidate := filepath.Join(parent, CodexDirName) + suffix
			if !SamePath(candidate, home) || !SamePath(home, candidate) {
				t.Fatalf("SamePath(%q, %q) = false, want true", candidate, home)
			}
		}
	}
	for _, other := range []string{
		"",
		filepath.Join(t.TempDir(), CodexDirName),
		home + "/../.codex/.",
		filepath.Join(root, ".Codex") + "/.",
		filepath.Join(root, "other") + "/.",
	} {
		if SamePath(other, home) || SamePath(home, other) {
			t.Fatalf("SamePath(%q, %q) = true, want false", other, home)
		}
	}

	// Case-alias parent identity follows the underlying filesystem.
	parent := filepath.Join(root, "parent")
	caseParent := filepath.Join(root, "PARENT")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(caseParent)
	sameCase := err == nil
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if got := SamePath(filepath.Join(parent, CodexDirName), filepath.Join(caseParent, CodexDirName)); got != sameCase {
		t.Fatalf("case-alias parent match = %t, want %t", got, sameCase)
	}

	// Canonical resolves symlinked ancestors for missing leaves and preserves empty.
	if Canonical("") != "" {
		t.Fatalf("Canonical(\"\") = %q, want empty", Canonical(""))
	}
	if got, want := Canonical(filepath.Join(alias, CodexDirName)), filepath.Join(evalPath(t, root), CodexDirName); got != want {
		t.Fatalf("Canonical = %q, want %q", got, want)
	}
}
