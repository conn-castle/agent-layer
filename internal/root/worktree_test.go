package root

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- fixed test helper.
	cmd.Env = append(gitenv.WithoutDiscovery(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initGitRepoWithCommit(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "--quiet", "-m", "init")
}

func writeAgentLayer(t *testing.T, dir string, withConfig bool) {
	t.Helper()
	alDir := filepath.Join(dir, ".agent-layer")
	if err := os.MkdirAll(alDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if withConfig {
		if err := os.WriteFile(filepath.Join(alDir, "config.toml"), []byte("[approvals]\nmode = \"all\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFindProjectRoots_RealGitLinkedWorktreesAllLayouts(t *testing.T) {
	// Poison inherited GIT_* discovery vars to prove detection ignores them completely.
	t.Setenv("GIT_DIR", "/nonexistent/poison-git-dir")
	t.Setenv("GIT_WORK_TREE", "/nonexistent/poison-work-tree")
	t.Setenv("GIT_COMMON_DIR", "/nonexistent/poison-common-dir")

	for _, layout := range []string{"tracked", "gitignored", "partly-tracked"} {
		for _, relativePaths := range []bool{false, true} {
			name := layout
			if relativePaths {
				name += "_relative"
			}
			t.Run(name, func(t *testing.T) {
				base := t.TempDir()
				mainDir := filepath.Join(base, "main")
				initGitRepoWithCommit(t, mainDir)
				writeAgentLayer(t, mainDir, true)
				if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer", "instructions"), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "instructions", "00_rules.md"), []byte("rules\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(mainDir, ".agent-layer", "working"), 0o750); err != nil {
					t.Fatal(err)
				}

				switch layout {
				case "tracked":
					runGit(t, mainDir, "add", ".agent-layer")
					runGit(t, mainDir, "commit", "--quiet", "-m", "track agent-layer")
				case "gitignored":
					if err := os.WriteFile(filepath.Join(mainDir, ".gitignore"), []byte("/.agent-layer/\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					runGit(t, mainDir, "add", ".gitignore")
					runGit(t, mainDir, "commit", "--quiet", "-m", "ignore agent-layer")
				case "partly-tracked":
					if err := os.WriteFile(filepath.Join(mainDir, ".agent-layer", "working", "tracked.txt"), []byte("keep\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					runGit(t, mainDir, "add", ".agent-layer/instructions/00_rules.md", ".agent-layer/working/tracked.txt")
					runGit(t, mainDir, "commit", "--quiet", "-m", "partly track agent-layer")
				}

				if relativePaths {
					runGit(t, mainDir, "config", "worktree.useRelativePaths", "true")
				}

				nestedWT := filepath.Join(mainDir, ".agent-layer", "worktrees", "feat-nested")
				externalWT := filepath.Join(base, "external-wt")
				runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "feat-nested", nestedWT)
				runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "feat-ext", externalWT)

				// Writes to working/ or cache/ inside the worktree must never change resolution.
				if err := os.MkdirAll(filepath.Join(externalWT, ".agent-layer", "cache"), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(externalWT, ".agent-layer", "cache", "tmp.txt"), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}

				wantMain := testutil.PhysicalPath(t, mainDir)
				for _, wt := range []string{nestedWT, externalWT} {
					wantWT := testutil.PhysicalPath(t, wt)
					sub := filepath.Join(wt, "deep", "subdir")
					if err := os.MkdirAll(sub, 0o750); err != nil {
						t.Fatal(err)
					}
					for _, start := range []string{wt, sub} {
						roots, found, err := FindProjectRoots(start)
						if err != nil {
							t.Fatalf("FindProjectRoots(%s) error: %v", start, err)
						}
						if !found || !roots.LinkedWorktree {
							t.Fatalf("FindProjectRoots(%s) = (%+v, %t), want found linked worktree", start, roots, found)
						}
						if roots.ConfigRoot != wantMain {
							t.Fatalf("ConfigRoot = %q, want %q", roots.ConfigRoot, wantMain)
						}
						if roots.WorkspaceRoot != wantWT {
							t.Fatalf("WorkspaceRoot = %q, want %q", roots.WorkspaceRoot, wantWT)
						}
						wantHasConfig := layout == "tracked"
						if roots.HasWorktreeConfig != wantHasConfig {
							t.Fatalf("HasWorktreeConfig = %t, want %t", roots.HasWorktreeConfig, wantHasConfig)
						}
						if roots.WorktreeIdentity.AdminDir == "" {
							t.Fatalf("expected non-empty WorktreeIdentity.AdminDir, got %+v", roots.WorktreeIdentity)
						}
						if !IsLiveLinkedWorktreeRoot(wt) {
							t.Fatalf("IsLiveLinkedWorktreeRoot(%s) = false, want true", wt)
						}
						if IsLiveLinkedWorktreeRoot(sub) {
							t.Fatalf("IsLiveLinkedWorktreeRoot(%s) = true for non-root subdir, want false", sub)
						}
					}
				}

				// Removing worktree makes IsLiveLinkedWorktreeRoot return false.
				runGit(t, mainDir, "worktree", "remove", "--force", externalWT)
				if IsLiveLinkedWorktreeRoot(externalWT) {
					t.Fatalf("IsLiveLinkedWorktreeRoot(%s) = true after removal", externalWT)
				}
			})
		}
	}
}

func TestFindProjectRoots_MonorepoSubdirectory(t *testing.T) {
	base := t.TempDir()
	mainDir := filepath.Join(base, "mono")
	initGitRepoWithCommit(t, mainDir)
	appMain := filepath.Join(mainDir, "packages", "app")
	writeAgentLayer(t, appMain, true)
	if err := os.MkdirAll(filepath.Join(appMain, "src"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appMain, "src", "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, mainDir, "add", "packages/app/src/main.go")
	runGit(t, mainDir, "commit", "--quiet", "-m", "add app")

	wtDir := filepath.Join(base, "mono-wt")
	runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "mono-feat", wtDir)

	appWT := filepath.Join(wtDir, "packages", "app")
	appSrcWT := filepath.Join(appWT, "src")
	wantConfig := testutil.PhysicalPath(t, appMain)
	wantWorkspace := testutil.PhysicalPath(t, appWT)

	for _, start := range []string{appWT, appSrcWT} {
		roots, found, err := FindProjectRoots(start)
		if err != nil {
			t.Fatalf("FindProjectRoots(%s) error: %v", start, err)
		}
		if !found || !roots.LinkedWorktree {
			t.Fatalf("FindProjectRoots(%s) = (%+v, %t), want linked monorepo project", start, roots, found)
		}
		if roots.ConfigRoot != wantConfig || roots.WorkspaceRoot != wantWorkspace {
			t.Fatalf("got ConfigRoot=%q WorkspaceRoot=%q, want %q / %q", roots.ConfigRoot, roots.WorkspaceRoot, wantConfig, wantWorkspace)
		}
	}
	if !IsLiveLinkedWorktreeRoot(appWT) {
		t.Fatalf("IsLiveLinkedWorktreeRoot(%s) = false for monorepo project root in linked worktree", appWT)
	}
	if IsLiveLinkedWorktreeRoot(appSrcWT) {
		t.Fatalf("IsLiveLinkedWorktreeRoot(%s) = true for non-project subdir", appSrcWT)
	}
}

func TestFindProjectRoots_OrdinaryInvarianceAndLogicalSymlinkOrdering(t *testing.T) {
	base := t.TempDir()
	mainDir := filepath.Join(base, "main")
	initGitRepoWithCommit(t, mainDir)
	writeAgentLayer(t, mainDir, true)

	// Nested plain Git clone inside .agent-layer/cache/nested-repo must keep
	// existing unbounded lookup behavior (finding main's .agent-layer).
	nestedClone := filepath.Join(mainDir, ".agent-layer", "cache", "nested-repo")
	initGitRepoWithCommit(t, nestedClone)
	nestedSub := filepath.Join(nestedClone, "sub")
	if err := os.MkdirAll(nestedSub, 0o750); err != nil {
		t.Fatal(err)
	}
	wantMain := testutil.PhysicalPath(t, mainDir)

	roots, found, err := FindProjectRoots(nestedSub)
	if err != nil || !found || roots.LinkedWorktree || roots.ConfigRoot != wantMain || roots.WorkspaceRoot != wantMain {
		t.Fatalf("nested plain clone FindProjectRoots = (%+v, %t, %v), want standalone main %q", roots, found, err, wantMain)
	}
	gotRepoRoot, err := FindRepoRoot(nestedSub)
	if err != nil || gotRepoRoot != wantMain {
		t.Fatalf("FindRepoRoot(nestedSub) = (%q, %v), want %q", gotRepoRoot, err, wantMain)
	}

	// Logical symlink main/shortcut -> external-worktree/subdir MUST detect the
	// linked worktree before walking up to main!
	extWT := filepath.Join(base, "ext-wt")
	runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "sym-wt", extWT)
	wtSub := filepath.Join(extWT, "subdir")
	if err := os.MkdirAll(wtSub, 0o750); err != nil {
		t.Fatal(err)
	}
	shortcut := filepath.Join(mainDir, "shortcut")
	if err := os.Symlink(wtSub, shortcut); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	wantWT := testutil.PhysicalPath(t, extWT)
	roots, found, err = FindProjectRoots(shortcut)
	if err != nil || !found || !roots.LinkedWorktree {
		t.Fatalf("FindProjectRoots(shortcut) = (%+v, %t, %v), want linked worktree", roots, found, err)
	}
	if roots.ConfigRoot != wantMain || roots.WorkspaceRoot != wantWT {
		t.Fatalf("shortcut roots = ConfigRoot=%q WorkspaceRoot=%q, want %q / %q", roots.ConfigRoot, roots.WorkspaceRoot, wantMain, wantWT)
	}
}

func TestFindProjectRoots_SubmodulesAndBareWorktrees(t *testing.T) {
	t.Run("submodules", func(t *testing.T) {
		base := t.TempDir()
		subOrigin := filepath.Join(base, "sub-origin")
		initGitRepoWithCommit(t, subOrigin)

		mainDir := filepath.Join(base, "main")
		initGitRepoWithCommit(t, mainDir)
		writeAgentLayer(t, mainDir, true)
		runGit(t, mainDir, "-c", "protocol.file.allow=always", "submodule", "add", "--quiet", subOrigin, "deps/sub")
		runGit(t, mainDir, "commit", "--quiet", "-m", "add submodule")

		// Submodule with its own .agent-layer acts standalone (not linked worktree).
		subInMain := filepath.Join(mainDir, "deps", "sub")
		writeAgentLayer(t, subInMain, true)
		roots, found, err := FindProjectRoots(subInMain)
		if err != nil || !found || roots.LinkedWorktree || roots.ConfigRoot != testutil.PhysicalPath(t, subInMain) {
			t.Fatalf("initialized submodule with own .agent-layer = (%+v, %t, %v)", roots, found, err)
		}

		// Linked worktree with initialized submodule and broken submodule gitfile.
		wtDir := filepath.Join(base, "wt")
		runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "with-sub", wtDir)
		runGit(t, wtDir, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--quiet")

		subInWT := filepath.Join(wtDir, "deps", "sub")
		writeAgentLayer(t, subInWT, true)
		roots, found, err = FindProjectRoots(subInWT)
		if err != nil || !found || roots.LinkedWorktree || roots.ConfigRoot != testutil.PhysicalPath(t, subInWT) {
			t.Fatalf("initialized submodule in worktree = (%+v, %t, %v)", roots, found, err)
		}

		// Deinitialized submodule (no .git marker) behaves as ordinary subdir of worktree.
		deinitDir := filepath.Join(wtDir, "deps", "deinit")
		if err := os.MkdirAll(deinitDir, 0o750); err != nil {
			t.Fatal(err)
		}
		roots, found, err = FindProjectRoots(deinitDir)
		if err != nil || !found || !roots.LinkedWorktree || roots.ConfigRoot != testutil.PhysicalPath(t, mainDir) {
			t.Fatalf("deinitialized submodule in worktree = (%+v, %t, %v)", roots, found, err)
		}

		// Broken/dangling nested submodule gitfile (gitdir: ../.git/modules/missing)
		// must NOT fail closed or brick the enclosing checkout.
		brokenSub := filepath.Join(mainDir, "deps", "broken-sub")
		if err := os.MkdirAll(brokenSub, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(brokenSub, ".git"), []byte("gitdir: ../../.git/modules/missing\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		roots, found, err = FindProjectRoots(brokenSub)
		if err != nil || !found || roots.LinkedWorktree || roots.ConfigRoot != testutil.PhysicalPath(t, mainDir) {
			t.Fatalf("broken nested submodule gitfile = (%+v, %t, %v), want enclosing main", roots, found, err)
		}
	})

	t.Run("bare_repo_worktrees", func(t *testing.T) {
		for _, bareName := range []string{"repo.git", filepath.Join("hub", ".git")} {
			t.Run(bareName, func(t *testing.T) {
				base := t.TempDir()
				seed := filepath.Join(base, "seed")
				initGitRepoWithCommit(t, seed)

				bareDir := filepath.Join(base, bareName)
				if err := os.MkdirAll(filepath.Dir(bareDir), 0o750); err != nil {
					t.Fatal(err)
				}
				runGit(t, base, "clone", "--quiet", "--bare", seed, bareDir)

				wt := filepath.Join(base, "bare-wt")
				runGit(t, bareDir, "worktree", "add", "--quiet", wt, "HEAD")
				writeAgentLayer(t, wt, true)

				// Even if hub/.agent-layer exists, hub/.git is bare so wt stays standalone.
				if bareName == filepath.Join("hub", ".git") {
					writeAgentLayer(t, filepath.Join(base, "hub"), true)
				}

				roots, found, err := FindProjectRoots(wt)
				if err != nil || !found || roots.LinkedWorktree {
					t.Fatalf("bare-repo worktree (%s) = (%+v, %t, %v), want standalone", bareName, roots, found, err)
				}
				if roots.ConfigRoot != testutil.PhysicalPath(t, wt) || roots.WorkspaceRoot != testutil.PhysicalPath(t, wt) {
					t.Fatalf("bare-repo worktree roots = %+v, want %q", roots, testutil.PhysicalPath(t, wt))
				}
			})
		}

		t.Run("extensions_worktreeConfig_bare_in_config_worktree", func(t *testing.T) {
			base := t.TempDir()
			seed := filepath.Join(base, "seed")
			initGitRepoWithCommit(t, seed)

			bareDir := filepath.Join(base, "repo.git")
			runGit(t, base, "clone", "--quiet", "--bare", seed, bareDir)
			// Move core.bare from common config into common config.worktree using real Git.
			runGit(t, bareDir, "config", "extensions.worktreeConfig", "true")
			runGit(t, bareDir, "config", "--unset", "core.bare")
			runGit(t, bareDir, "config", "--worktree", "core.bare", "true")

			wt := filepath.Join(base, "bare-wt-config")
			runGit(t, bareDir, "worktree", "add", "--quiet", wt, "HEAD")

			// Before initialization, must be classified as standalone (not linked, no ambiguous-main error).
			if _, isLinked, err := DetectLinkedWorktree(wt); err != nil || isLinked {
				t.Fatalf("DetectLinkedWorktree(bare worktreeConfig wt) = (isLinked=%t, err=%v), want (false, nil)", isLinked, err)
			}
			gotRepoRoot, err := FindRepoRoot(wt)
			if err != nil {
				t.Fatalf("FindRepoRoot(bare worktreeConfig wt): %v", err)
			}
			if want := testutil.PhysicalPath(t, wt); gotRepoRoot != want {
				t.Fatalf("FindRepoRoot = %q, want %q", gotRepoRoot, want)
			}

			// After initializing the bare worktree itself, FindProjectRoots resolves standalone.
			writeAgentLayer(t, wt, true)
			roots, found, err := FindProjectRoots(wt)
			if err != nil || !found || roots.LinkedWorktree {
				t.Fatalf("FindProjectRoots(bare worktreeConfig wt) = (%+v, %t, %v), want standalone", roots, found, err)
			}
			if want := testutil.PhysicalPath(t, wt); roots.ConfigRoot != want || roots.WorkspaceRoot != want {
				t.Fatalf("roots = %+v, want %q", roots, want)
			}
		})
	})
}

func TestFindProjectRoots_SeparateGitDirLayouts(t *testing.T) {
	t.Run("separate_git_dir_under_worktrees_parent_is_standalone", func(t *testing.T) {
		base := t.TempDir()
		checkoutDir := filepath.Join(base, "checkout")
		metaDir := filepath.Join(base, "worktrees", "metadata")
		if err := os.MkdirAll(checkoutDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(metaDir), 0o750); err != nil {
			t.Fatal(err)
		}
		runGit(t, checkoutDir, "init", "--quiet", "--separate-git-dir", metaDir)
		if err := os.WriteFile(filepath.Join(checkoutDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, checkoutDir, "add", "README.md")
		runGit(t, checkoutDir, "commit", "--quiet", "-m", "init")

		if _, isLinked, err := DetectLinkedWorktree(checkoutDir); err != nil || isLinked {
			t.Fatalf("DetectLinkedWorktree(separate-git-dir under worktrees/) = (isLinked=%t, err=%v), want (false, nil)", isLinked, err)
		}
		gotRepoRoot, err := FindRepoRoot(checkoutDir)
		if err != nil {
			t.Fatalf("FindRepoRoot(separate-git-dir under worktrees/): %v", err)
		}
		wantCheckout := testutil.PhysicalPath(t, checkoutDir)
		if gotRepoRoot != wantCheckout {
			t.Fatalf("FindRepoRoot = %q, want %q", gotRepoRoot, wantCheckout)
		}

		writeAgentLayer(t, checkoutDir, true)
		roots, found, err := FindProjectRoots(checkoutDir)
		if err != nil || !found || roots.LinkedWorktree {
			t.Fatalf("FindProjectRoots(separate-git-dir under worktrees/) = (%+v, %t, %v), want standalone", roots, found, err)
		}
		if roots.ConfigRoot != wantCheckout || roots.WorkspaceRoot != wantCheckout {
			t.Fatalf("roots = %+v, want %q", roots, wantCheckout)
		}
	})

	t.Run("detached_head_linked_worktree_is_valid", func(t *testing.T) {
		base := t.TempDir()
		mainDir := filepath.Join(base, "main")
		initGitRepoWithCommit(t, mainDir)
		writeAgentLayer(t, mainDir, true)

		wtDir := filepath.Join(base, "wt-detached")
		runGit(t, mainDir, "worktree", "add", "--quiet", "--detach", wtDir, "HEAD")

		roots, found, err := FindProjectRoots(wtDir)
		if err != nil || !found || !roots.LinkedWorktree {
			t.Fatalf("FindProjectRoots(detached wt) = (%+v, %t, %v), want linked worktree", roots, found, err)
		}
		if roots.ConfigRoot != testutil.PhysicalPath(t, mainDir) || roots.WorkspaceRoot != testutil.PhysicalPath(t, wtDir) {
			t.Fatalf("detached wt roots = %+v", roots)
		}
	})
	t.Run("arbitrary_metadata_dir", func(t *testing.T) {
		base := t.TempDir()
		mainDir := filepath.Join(base, "main")
		metaDir := filepath.Join(base, "sep-meta")
		if err := os.MkdirAll(mainDir, 0o750); err != nil {
			t.Fatal(err)
		}
		runGit(t, mainDir, "init", "--quiet", "--separate-git-dir", metaDir)
		if err := os.WriteFile(filepath.Join(mainDir, "README.md"), []byte("sep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, mainDir, "add", "README.md")
		runGit(t, mainDir, "commit", "--quiet", "-m", "init")
		writeAgentLayer(t, mainDir, true)

		wtDir := filepath.Join(base, "wt")
		runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "sep-wt", wtDir)

		// Without core.worktree, sep-meta cannot be safely resolved -> fail closed.
		if _, _, err := FindProjectRoots(wtDir); err == nil {
			t.Fatal("expected fail-closed error for --separate-git-dir without core.worktree")
		}

		// With matching core.worktree -> resolves main cleanly.
		runGit(t, mainDir, "config", "core.worktree", mainDir)
		roots, found, err := FindProjectRoots(wtDir)
		if err != nil || !found || !roots.LinkedWorktree {
			t.Fatalf("separate-git-dir with core.worktree = (%+v, %t, %v)", roots, found, err)
		}
		if roots.ConfigRoot != testutil.PhysicalPath(t, mainDir) || roots.WorkspaceRoot != testutil.PhysicalPath(t, wtDir) {
			t.Fatalf("unexpected roots: %+v", roots)
		}

		// Mismatched core.worktree reverse mapping -> fail closed (both .git dir and .git gitfile).
		wrongMainDir := filepath.Join(base, "wrong-main-dir")
		initGitRepoWithCommit(t, wrongMainDir)
		runGit(t, mainDir, "config", "core.worktree", wrongMainDir)
		if _, _, err := FindProjectRoots(wtDir); err == nil {
			t.Fatal("expected fail-closed error when core.worktree points to another repo (.git dir mismatch)")
		}
		wrongMainGitFile := filepath.Join(base, "wrong-main-gitfile")
		if err := os.MkdirAll(wrongMainGitFile, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wrongMainGitFile, ".git"), []byte("gitdir: "+filepath.Join(wrongMainDir, ".git")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, mainDir, "config", "core.worktree", wrongMainGitFile)
		if _, _, err := FindProjectRoots(wtDir); err == nil {
			t.Fatal("expected fail-closed error when core.worktree .git gitfile points to different common dir")
		}
	})

	t.Run("external_dot_git_metadata_dir", func(t *testing.T) {
		base := t.TempDir()
		mainDir := filepath.Join(base, "real-main")
		holderDir := filepath.Join(base, "holder")
		metaDir := filepath.Join(holderDir, ".git")
		if err := os.MkdirAll(mainDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(holderDir, 0o750); err != nil {
			t.Fatal(err)
		}
		runGit(t, mainDir, "init", "--quiet", "--separate-git-dir", metaDir)
		if err := os.WriteFile(filepath.Join(mainDir, "README.md"), []byte("holder\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, mainDir, "add", "README.md")
		runGit(t, mainDir, "commit", "--quiet", "-m", "init")
		writeAgentLayer(t, mainDir, true)

		wtDir := filepath.Join(base, "wt")
		runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "holder-wt", wtDir)
		writeAgentLayer(t, wtDir, true) // Trap: must never fall back to wtDir!

		// Before setting core.worktree (with holder acting as metadata container
		// without .agent-layer/): must NOT fall back to wtDir's inactive branch copy!
		preRoots, preFound, preErr := FindProjectRoots(wtDir)
		if preErr != nil {
			t.Fatalf("pre-core.worktree FindProjectRoots(%s) unexpected error: %v", wtDir, preErr)
		}
		if preFound {
			t.Fatalf("pre-core.worktree FindProjectRoots(%s) unexpectedly found %+v", wtDir, preRoots)
		}
		if !preRoots.LinkedWorktree {
			t.Fatalf("pre-core.worktree expected LinkedWorktree=true, got %+v", preRoots)
		}

		// With core.worktree = mainDir, even when holderDir also has a trap
		// .agent-layer/, discovery MUST select mainDir (never holderDir or wtDir).
		writeAgentLayer(t, holderDir, true) // Trap: must never resolve to holderDir!
		runGit(t, mainDir, "config", "core.worktree", mainDir)
		roots, found, err := FindProjectRoots(wtDir)
		if err != nil || !found || !roots.LinkedWorktree {
			t.Fatalf("holder/.git with core.worktree = (%+v, %t, %v)", roots, found, err)
		}
		if roots.ConfigRoot != testutil.PhysicalPath(t, mainDir) {
			t.Fatalf("ConfigRoot = %q, want core.worktree %q (not holder %q)", roots.ConfigRoot, testutil.PhysicalPath(t, mainDir), testutil.PhysicalPath(t, holderDir))
		}
	})
}

func TestFindProjectRoots_FailClosedFaultInjection(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T) string
	}{
		{
			name: "empty_gitfile",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, ".git"), []byte(""), 0o600); err != nil {
					t.Fatal(err)
				}
				return dir
			},
		},
		{
			name: "nul_gitfile",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /tmp/foo\x00bar\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return dir
			},
		},
		{
			name: "multiline_gitfile",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /a/worktrees/w\nextra\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return dir
			},
		},
		{
			name: "missing_prefix_gitfile",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("/some/path\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return dir
			},
		},
		{
			name: "dangling_worktree_gitfile",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /nonexistent/repo/.git/worktrees/wt1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return dir
			},
		},
		{
			name: "dangling_git_symlink",
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				if err := os.Symlink("/nonexistent/target", filepath.Join(dir, ".git")); err != nil {
					t.Fatal(err)
				}
				return dir
			},
		},
		{
			name: "missing_commondir",
			setup: func(t *testing.T) string {
				base := t.TempDir()
				mainDir := filepath.Join(base, "main")
				initGitRepoWithCommit(t, mainDir)
				writeAgentLayer(t, mainDir, true)
				wtDir := filepath.Join(base, "wt")
				runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "bad-common", wtDir)
				adminDir := filepath.Join(mainDir, ".git", "worktrees", "wt")
				if err := os.Remove(filepath.Join(adminDir, "commondir")); err != nil {
					t.Fatal(err)
				}
				return wtDir
			},
		},
		{
			name: "dangling_commondir_symlink",
			setup: func(t *testing.T) string {
				base := t.TempDir()
				mainDir := filepath.Join(base, "main")
				initGitRepoWithCommit(t, mainDir)
				writeAgentLayer(t, mainDir, true)
				wtDir := filepath.Join(base, "wt")
				runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "sym-common", wtDir)
				adminDir := filepath.Join(mainDir, ".git", "worktrees", "wt")
				commonFile := filepath.Join(adminDir, "commondir")
				if err := os.Remove(commonFile); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/nonexistent/commondir", commonFile); err != nil {
					t.Fatal(err)
				}
				return wtDir
			},
		},
		{
			name: "mismatched_gitdir_backpointer",
			setup: func(t *testing.T) string {
				base := t.TempDir()
				mainDir := filepath.Join(base, "main")
				initGitRepoWithCommit(t, mainDir)
				writeAgentLayer(t, mainDir, true)
				wtDir := filepath.Join(base, "wt")
				runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "bad-back", wtDir)
				otherDir := filepath.Join(base, "other")
				if err := os.MkdirAll(otherDir, 0o750); err != nil {
					t.Fatal(err)
				}
				adminDir := filepath.Join(mainDir, ".git", "worktrees", "wt")
				if err := os.WriteFile(filepath.Join(adminDir, "gitdir"), []byte(filepath.Join(otherDir, ".git")+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return wtDir
			},
		},
		{
			name: "dangling_common_config_symlink",
			setup: func(t *testing.T) string {
				base := t.TempDir()
				mainDir := filepath.Join(base, "main")
				initGitRepoWithCommit(t, mainDir)
				writeAgentLayer(t, mainDir, true)
				wtDir := filepath.Join(base, "wt")
				runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "bad-cfg", wtDir)
				cfgPath := filepath.Join(mainDir, ".git", "config")
				if err := os.Remove(cfgPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/nonexistent/config", cfgPath); err != nil {
					t.Fatal(err)
				}
				return wtDir
			},
		},
		{
			name: "missing_admin_head",
			setup: func(t *testing.T) string {
				base := t.TempDir()
				mainDir := filepath.Join(base, "main")
				initGitRepoWithCommit(t, mainDir)
				writeAgentLayer(t, mainDir, true)
				wtDir := filepath.Join(base, "wt")
				runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "missing-head", wtDir)
				adminDir := filepath.Join(mainDir, ".git", "worktrees", "wt")
				if err := os.Remove(filepath.Join(adminDir, "HEAD")); err != nil {
					t.Fatal(err)
				}
				return wtDir
			},
		},
		{
			name: "malformed_admin_head",
			setup: func(t *testing.T) string {
				base := t.TempDir()
				mainDir := filepath.Join(base, "main")
				initGitRepoWithCommit(t, mainDir)
				writeAgentLayer(t, mainDir, true)
				wtDir := filepath.Join(base, "wt")
				runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "bad-head", wtDir)
				adminDir := filepath.Join(mainDir, ".git", "worktrees", "wt")
				if err := os.WriteFile(filepath.Join(adminDir, "HEAD"), []byte("ref: not-under-refs\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return wtDir
			},
		},
		{
			name: "removed_admin_dir_under_live_common_dir",
			setup: func(t *testing.T) string {
				base := t.TempDir()
				mainDir := filepath.Join(base, "main")
				initGitRepoWithCommit(t, mainDir)
				writeAgentLayer(t, mainDir, true)
				wtDir := filepath.Join(base, "wt")
				runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "removed-admin", wtDir)
				adminDir := filepath.Join(mainDir, ".git", "worktrees", "wt")
				if err := os.RemoveAll(adminDir); err != nil {
					t.Fatal(err)
				}
				return wtDir
			},
		},
		{
			name: "misdirected_commondir_to_another_repo",
			setup: func(t *testing.T) string {
				base := t.TempDir()
				repo1 := filepath.Join(base, "repo1")
				repo2 := filepath.Join(base, "repo2")
				initGitRepoWithCommit(t, repo1)
				initGitRepoWithCommit(t, repo2)
				writeAgentLayer(t, repo1, true)
				writeAgentLayer(t, repo2, true)
				wtDir := filepath.Join(base, "wt")
				runGit(t, repo1, "worktree", "add", "--quiet", "-b", "misdirect", wtDir)
				// Point repo1's worktree admin commondir at repo2/.git!
				adminDir := filepath.Join(repo1, ".git", "worktrees", "wt")
				if err := os.WriteFile(filepath.Join(adminDir, "commondir"), []byte(filepath.Join(repo2, ".git")+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return wtDir
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := tc.setup(t)
			if roots, found, err := FindProjectRoots(start); err == nil {
				t.Fatalf("expected fail-closed error for %s, got roots=%+v found=%t", tc.name, roots, found)
			}
			if _, isLinked, err := DetectLinkedWorktree(start); err == nil {
				t.Fatalf("expected DetectLinkedWorktree fail-closed error for %s, got isLinked=%t", tc.name, isLinked)
			}
		})
	}

	t.Run("unreadable_gitfile", func(t *testing.T) {
		dir := t.TempDir()
		gitPath := filepath.Join(dir, ".git")
		if err := os.WriteFile(gitPath, []byte("gitdir: /tmp/worktrees/x\n"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(gitPath, 0o600) })
		testutil.SkipIfWritable(t, gitPath)
		if _, _, err := FindProjectRoots(dir); err == nil {
			t.Fatal("expected error for unreadable .git gitfile")
		}
	})

	t.Run("fifo_dot_git", func(t *testing.T) {
		dir := t.TempDir()
		fifo := testutil.MakeFIFO(t, filepath.Join(dir, ".git"), false)
		err := testutil.BoundedFIFO(t, fifo, func() error {
			_, _, ferr := FindProjectRoots(dir)
			return ferr
		})
		if err == nil {
			t.Fatal("expected fail-closed error for FIFO .git")
		}
	})
}

func TestFindProjectRoots_StandaloneBoundariesStopFallbackAndInit(t *testing.T) {
	t.Run("nested_bare_worktree_without_local_config", func(t *testing.T) {
		base := t.TempDir()
		outer := filepath.Join(base, "outer")
		initGitRepoWithCommit(t, outer)
		writeAgentLayer(t, outer, true)

		seed := filepath.Join(base, "bare-seed")
		initGitRepoWithCommit(t, seed)
		bareRepo := filepath.Join(base, "bare.git")
		runGit(t, base, "clone", "--quiet", "--bare", seed, bareRepo)

		nestedBareWT := filepath.Join(outer, "nested-bare-wt")
		runGit(t, bareRepo, "worktree", "add", "--quiet", nestedBareWT, "HEAD")
		nestedSub := filepath.Join(nestedBareWT, "sub")
		if err := os.MkdirAll(nestedSub, 0o750); err != nil {
			t.Fatal(err)
		}

		// Must NOT cross the bare-repo worktree boundary into outer's .agent-layer/.
		if roots, found, err := FindProjectRoots(nestedSub); err != nil || found {
			t.Fatalf("FindProjectRoots(nestedBareWT/sub) = (%+v, %t, %v), want found=false", roots, found, err)
		}
		// FindRepoRoot (for `al init`) must stop at nestedBareWT, NOT outer.
		gotInitRoot, err := FindRepoRoot(nestedSub)
		if err != nil {
			t.Fatalf("FindRepoRoot(nestedBareWT/sub): %v", err)
		}
		if want := testutil.PhysicalPath(t, nestedBareWT); gotInitRoot != want {
			t.Fatalf("FindRepoRoot(nestedBareWT/sub) = %q, want %q (not outer %q)", gotInitRoot, want, testutil.PhysicalPath(t, outer))
		}
	})

	t.Run("initialized_submodule_without_local_config_inherits_enclosing_repo", func(t *testing.T) {
		base := t.TempDir()
		subOrigin := filepath.Join(base, "sub-origin")
		initGitRepoWithCommit(t, subOrigin)

		mainDir := filepath.Join(base, "main")
		initGitRepoWithCommit(t, mainDir)
		writeAgentLayer(t, mainDir, true)
		runGit(t, mainDir, "add", ".agent-layer")
		runGit(t, mainDir, "commit", "--quiet", "-m", "track al")
		runGit(t, mainDir, "-c", "protocol.file.allow=always", "submodule", "add", "--quiet", subOrigin, "deps/sub")
		runGit(t, mainDir, "commit", "--quiet", "-m", "add submodule")

		wtDir := filepath.Join(base, "wt")
		runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "sub-wt", wtDir)
		runGit(t, wtDir, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--quiet")

		wantMain := testutil.PhysicalPath(t, mainDir)
		wantWT := testutil.PhysicalPath(t, wtDir)

		// Ordinary checkout: initialized submodule without its own .agent-layer/
		// preserves existing unbounded lookup to the superproject.
		subInMainNested := filepath.Join(mainDir, "deps", "sub", "pkg")
		if err := os.MkdirAll(subInMainNested, 0o750); err != nil {
			t.Fatal(err)
		}
		roots, found, err := FindProjectRoots(subInMainNested)
		if err != nil || !found || roots.LinkedWorktree || roots.ConfigRoot != wantMain || roots.WorkspaceRoot != wantMain {
			t.Fatalf("FindProjectRoots(main submodule) = (%+v, %t, %v), want ordinary main %q", roots, found, err, wantMain)
		}
		gotInitRoot, err := FindRepoRoot(subInMainNested)
		if err != nil {
			t.Fatalf("FindRepoRoot(main submodule): %v", err)
		}
		if gotInitRoot != wantMain {
			t.Fatalf("FindRepoRoot(main submodule) = %q, want superproject %q", gotInitRoot, wantMain)
		}

		// Linked worktree: initialized submodule without its own .agent-layer/
		// inherits the enclosing linked worktree (ConfigRoot=main, WorkspaceRoot=wt).
		subInWTNested := filepath.Join(wtDir, "deps", "sub", "pkg")
		if err := os.MkdirAll(subInWTNested, 0o750); err != nil {
			t.Fatal(err)
		}
		roots, found, err = FindProjectRoots(subInWTNested)
		if err != nil || !found || !roots.LinkedWorktree || roots.ConfigRoot != wantMain || roots.WorkspaceRoot != wantWT {
			t.Fatalf("FindProjectRoots(wt submodule) = (%+v, %t, %v), want linked (%q, %q)", roots, found, err, wantMain, wantWT)
		}
	})

	t.Run("nested_plain_clone_inside_linked_worktree_maps_to_main", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			tracked bool
			nested  bool
		}{
			{name: "tracked_external", tracked: true, nested: false},
			{name: "gitignored_external", tracked: false, nested: false},
			{name: "gitignored_nested_under_main", tracked: false, nested: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := t.TempDir()
				mainDir := filepath.Join(base, "main")
				initGitRepoWithCommit(t, mainDir)
				writeAgentLayer(t, mainDir, true)
				if tc.tracked {
					runGit(t, mainDir, "add", ".agent-layer")
					runGit(t, mainDir, "commit", "--quiet", "-m", "track al")
				}

				wtDir := filepath.Join(base, "ext-wt")
				if tc.nested {
					wtDir = filepath.Join(mainDir, ".agent-layer", "worktrees", "nested-wt")
				}
				runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "clone-wt", wtDir)

				nestedClone := filepath.Join(wtDir, "vendor", "plain-clone")
				initGitRepoWithCommit(t, nestedClone)
				sub := filepath.Join(nestedClone, "src")
				if err := os.MkdirAll(sub, 0o750); err != nil {
					t.Fatal(err)
				}

				roots, found, err := FindProjectRoots(sub)
				if err != nil || !found || !roots.LinkedWorktree {
					t.Fatalf("FindProjectRoots(nested clone in worktree) = (%+v, %t, %v), want linked worktree", roots, found, err)
				}
				if wantMain := testutil.PhysicalPath(t, mainDir); roots.ConfigRoot != wantMain {
					t.Fatalf("ConfigRoot = %q, want %q", roots.ConfigRoot, wantMain)
				}
				if wantWT := testutil.PhysicalPath(t, wtDir); roots.WorkspaceRoot != wantWT {
					t.Fatalf("WorkspaceRoot = %q, want %q", roots.WorkspaceRoot, wantWT)
				}
			})
		}
	})
}

func TestWorktreeIdentityStableAcrossRepairAndRejectsRecreate(t *testing.T) {
	base := t.TempDir()
	mainDir := filepath.Join(base, "main")
	initGitRepoWithCommit(t, mainDir)
	writeAgentLayer(t, mainDir, true)

	if HasLiveLinkedWorktrees(mainDir) {
		t.Fatal("expected HasLiveLinkedWorktrees=false before adding any worktree")
	}

	wtDir := filepath.Join(base, "wt")
	runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "repair-wt", wtDir)
	if !HasLiveLinkedWorktrees(mainDir) {
		t.Fatal("expected HasLiveLinkedWorktrees=true after adding linked worktree")
	}

	before, found, err := FindProjectRoots(wtDir)
	if err != nil || !found || !before.LinkedWorktree {
		t.Fatalf("FindProjectRoots before repair = (%+v, %t, %v)", before, found, err)
	}

	// Rewriting .git and admin gitdir via `git worktree repair` (with
	// worktree.useRelativePaths=true) updates file mtimes while keeping the
	// same live worktree instance.
	runGit(t, mainDir, "config", "worktree.useRelativePaths", "true")
	runGit(t, mainDir, "worktree", "repair", wtDir)

	afterRepair, found, err := FindProjectRoots(wtDir)
	if err != nil || !found || !afterRepair.LinkedWorktree {
		t.Fatalf("FindProjectRoots after repair = (%+v, %t, %v)", afterRepair, found, err)
	}
	if !before.WorktreeIdentity.SameInstance(afterRepair.WorktreeIdentity) {
		t.Fatalf("WorktreeIdentity changed across in-place git worktree repair: before=%+v after=%+v", before.WorktreeIdentity, afterRepair.WorktreeIdentity)
	}

	// Force-removing and recreating a brand new worktree at the exact same path
	// MUST NOT match the previous WorktreeIdentity.
	runGit(t, mainDir, "worktree", "remove", "--force", wtDir)
	if HasLiveLinkedWorktrees(mainDir) {
		t.Fatal("expected HasLiveLinkedWorktrees=false after removing only linked worktree")
	}
	runGit(t, mainDir, "worktree", "add", "--quiet", "-b", "recreated-wt", wtDir)
	afterRecreate, found, err := FindProjectRoots(wtDir)
	if err != nil || !found || !afterRecreate.LinkedWorktree {
		t.Fatalf("FindProjectRoots after recreate = (%+v, %t, %v)", afterRecreate, found, err)
	}
	if before.WorktreeIdentity.SameInstance(afterRecreate.WorktreeIdentity) {
		t.Fatalf("WorktreeIdentity falsely matched recreated worktree: before=%+v recreated=%+v", before.WorktreeIdentity, afterRecreate.WorktreeIdentity)
	}
}
