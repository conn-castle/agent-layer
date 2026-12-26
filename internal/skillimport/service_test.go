package skillimport

import (
	"path/filepath"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitrepo"
	"github.com/conn-castle/agent-layer/internal/skilllock"
)

func TestRetargetRecognizesChangedResolvedRef(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, ref, lockedResolved, resolved string }{
		{"default branch rename", "", "old-default", "new-default"},
		{"ASCII-padded omitted ref", " \t", "old-default", "new-default"},
		// Older locks recorded the Unicode-trimmed sibling of an explicit ref.
		{"literal Unicode ref", " v1", "v1", " v1"},
	} {
		block := config.SkillImport{Ref: tt.ref}
		locked := skilllock.Entry{ConfiguredRef: tt.ref, ResolvedRef: tt.lockedResolved}
		if !isRetarget(block, locked, gitrepo.Resolution{Ref: tt.resolved, Kind: skilllock.RefKindBranch}) {
			t.Fatalf("%s was not a retarget", tt.name)
		}
	}
	block := config.SkillImport{Ref: "v1"}
	locked := skilllock.Entry{ConfiguredRef: "v1", ResolvedRef: "v1"}
	if isRetarget(block, locked, gitrepo.Resolution{Ref: "v1", Kind: skilllock.RefKindTag}) {
		t.Fatal("an unchanged explicit ref was a retarget")
	}
}

func TestInstructionScopeDoesNotAliasSkillPathsOrConfig(t *testing.T) {
	t.Parallel()
	proj := newProject(t)
	proj.AppendConfig(`
[[skills.imports]]
repository = "https://example.test/skills.git"
selectors = ["skills/alpha"]

[[instructions.imports]]
repository = "https://example.test/instructions.git"
selectors = ["instructions/rules.md"]
order = 10
`)

	st, err := loadState(proj.root, true)
	if err != nil {
		t.Fatalf("loadState instructions: %v", err)
	}
	wantPaths := config.DefaultPaths(proj.root)
	if st.paths != wantPaths {
		t.Fatalf("st.paths mutated = %+v, want %+v", st.paths, wantPaths)
	}
	if len(st.cfg.Skills.Imports) != 1 || st.cfg.Skills.Imports[0].Repository != "https://example.test/skills.git" {
		t.Fatalf("st.cfg.Skills.Imports mutated = %+v", st.cfg.Skills.Imports)
	}
	if st.localDir() != wantPaths.InstructionsDir || st.importedDir() != wantPaths.ImportedInstructionsDir || st.lockPath() != wantPaths.InstructionsLockPath {
		t.Fatalf("instruction scope accessors mismatch: local=%s imported=%s lock=%s", st.localDir(), st.importedDir(), st.lockPath())
	}
	if got := st.skill("rules.md").Dir; got != filepath.Join(wantPaths.ImportedInstructionsDir, "rules.md") {
		t.Fatalf("skill dir = %s", got)
	}
	blocks := st.importBlocks()
	if len(blocks) != 1 || !blocks[0].ExactFile || blocks[0].Repository != "https://example.test/instructions.git" {
		t.Fatalf("instruction importBlocks = %+v", blocks)
	}
	targets := pathSetFor(st)
	if targets.LocalSkillsDir != wantPaths.InstructionsDir || targets.ImportedSkillsDir != wantPaths.ImportedInstructionsDir || targets.SkillsLockPath != wantPaths.InstructionsLockPath || !targets.ExactFiles {
		t.Fatalf("targets = %+v", targets)
	}
}
