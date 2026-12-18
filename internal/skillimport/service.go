package skillimport

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitrepo"
	"github.com/conn-castle/agent-layer/internal/projectlock"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
	"github.com/conn-castle/agent-layer/internal/skilllock"
	"github.com/conn-castle/agent-layer/internal/skilltree"
	"github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// Service performs skill import operations for one repository root or User Config directory.
type Service struct {
	root            string
	instructions    bool
	userConfig      bool
	sys             sync.System
	deferProjection bool
	// newRunner is injected so tests can exercise reporting without git. It
	// receives the AL_-filtered `.agent-layer/.env` map every repository
	// reference resolves its `${AL_*}` placeholders from.
	newRunner func(env map[string]string) (*gitrepo.Runner, error)
	// newTransaction lets add/remove tests inject publication failures into a
	// real transaction while retaining its journal and rollback behavior.
	newTransaction func(pathSet, *skilllock.File) *transaction
	// prepared supplies an already fetched catalog source for lock-held
	// conversions, so selector edits import its exact preflighted commit.
	prepared *ConversionSource
}

// New returns a service bound to a repository root.
func New(root string) *Service {
	return &Service{root: root, sys: sync.RealSystem{}, newRunner: gitrepo.NewRunner, newTransaction: newTransaction}
}

// NewSourceOnly commits imports for a caller that owns the final project sync.
func NewSourceOnly(root string) *Service {
	s := New(root)
	s.deferProjection = true
	return s
}

// NewUserConfig returns a skills or instructions service bound to a
// machine-level User Config directory.
func NewUserConfig(dir string, instructions bool) *Service {
	s := New(dir)
	s.userConfig = true
	s.instructions = instructions
	s.deferProjection = true
	return s
}

// blockContext is one import block's resolved source access for an operation.
type blockContext struct {
	Block      config.SkillImport
	Source     *gitrepo.Source
	Resolution gitrepo.Resolution
	Tracking   string
}

// withLockedState runs fn inside the project lock with freshly loaded state.
//
// Any transaction an earlier process left in flight is rolled back first, so
// state is always loaded from a coherent generation of configuration, imported
// trees, and lock file. Orphaned imported directories fail every operation
// before fn runs.
func (s *Service) withLockedState(ctx context.Context, fn func(st *state) error) error {
	root := s.root
	paths := config.DefaultPaths(root)
	lock := projectlock.WithContext
	if s.userConfig {
		resolved, dirExists, err := config.ResolveUserConfigDir(root)
		if err != nil {
			return err
		}
		if !dirExists {
			return fmt.Errorf("user config is not initialized at %s (run 'al init --user-config' first)", config.UserPaths(root).ConfigPath)
		}
		if exists, err := config.UserConfigExists(resolved); err != nil {
			return err
		} else if !exists {
			return fmt.Errorf("user config is not initialized at %s (run 'al init --user-config' first)", config.UserPaths(root).ConfigPath)
		}
		root = resolved
		paths = config.UserPaths(root)
		lock = projectlock.WithDirContext
	}
	return lock(ctx, s.sys, root, func() error {
		if err := skilljournal.RecoverBothInDir(paths.BaseDir); err != nil {
			return err
		}
		if s.instructions {
			if err := config.ValidateInstructionRootsWithPathsFS(os.DirFS(root), root, paths); err != nil {
				return err
			}
		}
		st, err := loadStateForScope(root, s.instructions, s.userConfig, stateView{})
		if err != nil {
			return err
		}
		if err := failOnOrphans(st); err != nil {
			return err
		}
		return fn(st)
	})
}

// withLockedReport runs fn under withLockedState and returns the sorted report
// it filled, alongside any error.
func (s *Service) withLockedReport(ctx context.Context, fn func(st *state, report *Report) error) (*Report, error) {
	report := &Report{instructions: s.instructions}
	err := s.withLockedState(ctx, func(st *state) error {
		return fn(st, report)
	})
	report.Sort()
	return report, err
}

// gitWorkspace creates the Git runner and a temporary working root for one
// networked operation. The caller must invoke cleanup once the root is no
// longer needed.
func (s *Service) gitWorkspace(st *state, op string) (runner *gitrepo.Runner, workRoot string, cleanup func(), err error) {
	runner, err = s.newRunner(st.env)
	if err != nil {
		return nil, "", nil, err
	}
	workRoot, err = os.MkdirTemp("", "al-skill-"+op+"-")
	if err != nil {
		return nil, "", nil, fmt.Errorf("failed to create a git working directory: %w", err)
	}
	return runner, workRoot, func() { _ = os.RemoveAll(workRoot) }, nil
}

// project regenerates all outputs from the committed source state. The caller
// must already hold the project lock. A projection failure is reported without
// discarding valid source state.
func (s *Service) project(report *Report) {
	if s.deferProjection {
		return
	}
	if _, err := sync.ProjectLocked(s.sys, s.root); err != nil {
		report.ProjectionErr = err
	}
}

// openBlock prepares one block's source access for a networked operation.
//
// It resolves the configured ref (or the repository's actual default branch)
// and proves the tracking mode against the resolved ref kind. Callers decide
// each existing entry's advance or retarget behavior from its own lock evidence.
func (s *Service) openBlock(ctx context.Context, runner *gitrepo.Runner, workRoot string, index int, block config.SkillImport) (*blockContext, error) {
	workDir := filepath.Join(workRoot, fmt.Sprintf("block-%d", index))
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create git working directory %s: %w", workDir, err)
	}
	// The configured reference becomes a usable URL only here, at the Git access
	// boundary. Everything recorded or reported keeps the placeholder text.
	repository, err := runner.Secrets().Resolve(config.NormalizeSkillRepository(block.Repository))
	if err != nil {
		return nil, err
	}
	source, err := gitrepo.OpenSource(ctx, runner, workDir, repository)
	if err != nil {
		return nil, err
	}
	resolution, err := source.Resolve(ctx, block.Ref)
	if err != nil {
		return nil, err
	}
	tracking, err := ensureTrackedRefKind(block, resolution)
	if err != nil {
		return nil, err
	}

	return &blockContext{
		Block:      block,
		Source:     source,
		Resolution: resolution,
		Tracking:   tracking,
	}, nil
}

// isRetarget reports whether the configured selection moved to a different
// version, which is reconciled rather than treated as a removal plus addition.
func isRetarget(block config.SkillImport, locked skilllock.Entry, resolution gitrepo.Resolution) bool {
	if locked.ConfiguredRef != block.Ref {
		return true
	}
	// An omitted ref re-resolves the default branch on every pull, so a renamed
	// default branch is a retarget. An explicit ref always resolves to the same
	// name, unless the lock was written when Unicode padding was trimmed away
	// and recorded a sibling ref; selecting the literal ref retargets that too.
	return locked.ResolvedRef != resolution.Ref
}

// targetCommitForEntry chooses one existing skill's target independently. A
// pinned skill stays at its own commit unless its configured selection was
// explicitly retargeted; tracked skills and retargeted pins use the operation's
// freshly resolved target.
func targetCommitForEntry(blockCtx *blockContext, entry skilllock.Entry) string {
	if !isRetarget(blockCtx.Block, entry, blockCtx.Resolution) && blockCtx.Tracking == config.SkillTrackingPinned {
		return entry.Commit
	}
	return blockCtx.Resolution.Commit
}

// lockEntryFor builds the lock entry recorded for a resolved skill.
func lockEntryFor(skill desiredSkill, blockCtx *blockContext, commit string, tree skilltree.Tree) skilllock.Entry {
	return skilllock.Entry{
		Name:          skill.Name,
		Repository:    config.NormalizeSkillRepository(skill.Block.Repository),
		Selector:      config.NormalizeSkillSelector(skill.Selector),
		SelectedPath:  skill.SelectedPath,
		ConfiguredRef: skill.Block.Ref,
		ResolvedRef:   blockCtx.Resolution.Ref,
		RefKind:       blockCtx.Resolution.Kind,
		Tracking:      blockCtx.Tracking,
		Commit:        commit,
		TreeHash:      tree.Hash(),
	}
}

// preservePublication carries destination history across source pulls and
// resets while the skill still owns the same destination path. Source state and
// publication state are independent merge bases.
func preservePublication(next skilllock.Entry, previous skilllock.Entry) skilllock.Entry {
	if next.SelectedPath == previous.SelectedPath {
		next.Publication = previous.Publication
	}
	return next
}

// retire applies the single retirement rule shared by selector removal,
// exclusion, and upstream disappearance.
//
// A clean imported directory is deleted with its lock entry. A modified one is
// preserved and fails with instructions. An already-absent directory has its
// lock entry pruned and the removal reported.
func retire(st *state, txn *transaction, entry skilllock.Entry, report *Report) {
	observed := effectiveLocal(st, txn, entry.Name)
	result := SkillResult{Name: entry.Name, Repository: entry.Repository, SelectedPath: entry.SelectedPath}
	switch {
	case !observed.Present:
		txn.RemoveLockEntry(entry.Name)
		result.Outcome = OutcomePruned
		result.Detail = "imported directory was already absent"
	case observed.Err == nil && observed.Tree.Hash() == entry.TreeHash:
		txn.DeleteSkill(entry.Name)
		txn.RemoveLockEntry(entry.Name)
		result.Outcome = OutcomeRetired
	default:
		result.Outcome = OutcomeFailed
		if st.instructions || templates.IsRetiredSkill(entry.Name) {
			result.Err = fmt.Errorf("%s has local modifications blocking removal; use %s %s and explicitly %s %s before %s %s %s", st.displayPath(observed.Dir), st.commandHint("diff"), entry.Name, st.commandHint("reset"), entry.Name, st.commandHint("remove"), entry.Repository, entry.Selector)
		} else {
			result.Err = fmt.Errorf("%s is no longer selected but has local changes; move it into %s to adopt it as user-managed, or delete it explicitly", st.displayPath(observed.Dir), st.displayPath(st.paths.SkillsDir))
		}

	}
	report.Add(result)
}

// effectiveLocal returns a skill's local state as the current operation has
// built it so far: content this operation already staged wins over the state it
// started from, and a staged removal reads as absent.
func effectiveLocal(st *state, txn *transaction, name string) localSkill {
	observed := st.skill(name)
	if tree, staged := txn.PendingTree(name); staged {
		return localSkill{Name: name, Dir: observed.Dir, Present: true, Tree: tree}
	}
	if txn.PendingDelete(name) {
		return localSkill{Name: name, Dir: observed.Dir}
	}
	return observed
}

// displayPath formats path for diagnostics and conflict guidance: full path in
// user-config mode (since commands run from any cwd) and root-relative in projects.
func (st *state) displayPath(path string) string {
	if st.userConfig {
		return filepath.Clean(path)
	}
	return relativeTo(st.paths.Root, path)
}

// relativeTo renders a path relative to the repository root for messages.
func relativeTo(root string, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return rel
}

// blockedByUserSkill reports the user-managed directory that blocks importing a
// name, if any.
func blockedByUserSkill(st *state, name string) (string, bool) {
	dir, ok := st.userSkills[collisionName(name)]
	return dir, ok
}

// NewInstructions uses the same lifecycle with regular Markdown file nodes.
func NewInstructions(root string) *Service { s := New(root); s.instructions = true; return s }

// NewInstructionsSourceOnly leaves final projection to the caller.
func NewInstructionsSourceOnly(root string) *Service {
	s := NewInstructions(root)
	s.deferProjection = true
	return s
}

func importKind(instructions bool) string {
	if instructions {
		return "instructions"
	}
	return "skills"
}
