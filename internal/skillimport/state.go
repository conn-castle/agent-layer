package skillimport

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/fsutil"
	"github.com/conn-castle/agent-layer/internal/skilllock"
	"github.com/conn-castle/agent-layer/internal/skilltree"
)

// Condition classifies one imported skill's local directory against its
// recorded upstream state.
type Condition string

const (
	// ConditionClean means the local tree still matches the locked upstream hash.
	ConditionClean Condition = "clean"
	// ConditionModified means the local tree diverged from the locked hash.
	ConditionModified Condition = "modified"
	// ConditionMissing means the imported directory is absent.
	ConditionMissing Condition = "missing"
	// ConditionInvalid means the directory exists but is not a readable, valid
	// Agent Skill.
	ConditionInvalid Condition = "invalid"
	// ConditionCollided means a user-managed skill owns the same name.
	ConditionCollided Condition = "collided"
	// ConditionConflicted means an active Git conflict workspace still matches
	// the recorded lock and configuration.
	ConditionConflicted Condition = "conflicted"
)

// localSkill is one imported directory's observed state.
type localSkill struct {
	Name    string
	Dir     string
	Present bool
	Tree    skilltree.Tree
	// Err records why the directory could not be read or validated. It never
	// aborts the whole operation: an invalid import fails only its own skill.
	Err error
}

// importScope identifies which asset tier (skills vs instructions) and config
// root (project vs machine-level User Config) an import operation targets.
type importScope struct {
	instructions bool
	userConfig   bool
}

func (sc importScope) kind() string {
	if sc.instructions {
		return "instructions"
	}
	return "skills"
}

func (sc importScope) paths(root string) config.Paths {
	if sc.userConfig {
		return config.UserPaths(root)
	}
	return config.DefaultPaths(root)
}

func (sc importScope) localDir(paths config.Paths) string {
	if sc.instructions {
		return paths.InstructionsDir
	}
	return paths.SkillsDir
}

func (sc importScope) importedDir(paths config.Paths) string {
	if sc.instructions {
		return paths.ImportedInstructionsDir
	}
	return paths.ImportedSkillsDir
}

func (sc importScope) lockPath(paths config.Paths) string {
	if sc.instructions {
		return paths.InstructionsLockPath
	}
	return paths.SkillsLockPath
}

func (sc importScope) targets(paths config.Paths) pathSet {
	return pathSet{
		ConfigPath:        paths.ConfigPath,
		SkillsLockPath:    sc.lockPath(paths),
		ImportedSkillsDir: sc.importedDir(paths),
		LocalSkillsDir:    sc.localDir(paths),
		ExactFiles:        sc.instructions,
	}
}

func (sc importScope) importBlocks(cfg *config.Config) []config.SkillImport {
	if cfg == nil {
		return nil
	}
	if !sc.instructions {
		return cfg.Skills.Imports
	}
	blocks := make([]config.SkillImport, 0, len(cfg.Instructions.Imports))
	for _, imp := range cfg.Instructions.Imports {
		block := imp.SkillImport
		block.ExactFile = true
		blocks = append(blocks, block)
	}
	return blocks
}

func (sc importScope) parseConfig(raw []byte, path string) (*config.Config, error) {
	if !sc.userConfig {
		return config.ParseConfig(raw, path)
	}
	userCfg, err := config.ParseUserConfig(raw, path)
	if err != nil {
		return nil, err
	}
	return &config.Config{
		Instructions: userCfg.Instructions,
		Skills:       userCfg.Skills,
	}, nil
}

// loadLock reads the lockfile. A missing file yields an empty document because
// a project with no imports has no lock; a malformed file fails loudly so no
// operation invents a merge base.
func (sc importScope) loadLock(paths config.Paths) (*skilllock.File, bool, error) {
	loader := skilllock.Load
	empty := skilllock.New
	if sc.instructions {
		loader = skilllock.LoadInstructions
		empty = skilllock.NewInstructions
	}
	file, err := loader(sc.lockPath(paths))
	if err == nil {
		return file, true, nil
	}
	if errors.Is(err, skilllock.ErrMissing) {
		return empty(), false, nil
	}
	return nil, false, err
}

func (sc importScope) commandHint(sub string) string {
	cmd := "al " + sc.kind() + " " + sub
	if sc.userConfig {
		cmd += " --user-config"
	}
	return cmd
}

// state is the immutable observation an operation is planned against.
type state struct {
	scope importScope
	paths config.Paths
	// configRaw is the exact configuration file content, preserved so a
	// selector edit rewrites nothing else.
	configRaw string
	cfg       *config.Config
	lock      *skilllock.File
	// lockPresent distinguishes "no imports yet" from a lockfile that failed to
	// load, which is fatal.
	lockPresent bool
	// local maps skill name to its observed imported directory state.
	local map[string]localSkill
	// userSkills holds normalized user-managed skill names, which block an
	// import of the same name.
	userSkills map[string]string
	// env is the AL_-filtered `.agent-layer/.env` map that repository
	// references resolve their `${AL_*}` placeholders from.
	env map[string]string
}

func (s *state) localDir() string                   { return s.scope.localDir(s.paths) }
func (s *state) importedDir() string                { return s.scope.importedDir(s.paths) }
func (s *state) lockPath() string                   { return s.scope.lockPath(s.paths) }
func (s *state) importBlocks() []config.SkillImport { return s.scope.importBlocks(s.cfg) }
func (s *state) targets() pathSet                   { return s.scope.targets(s.paths) }
func (s *state) commandHint(sub string) string      { return s.scope.commandHint(sub) }

// loadState reads configuration, lock state, and every imported directory.
// Callers must already hold the project lock.
func loadState(root string, instructions bool) (*state, error) {
	return loadStateAs(root, instructions, stateView{})
}

// stateView describes the project a conversion preflight plans against: the
// state the commit sees after the upgrade's earlier writes in its step.
type stateView struct {
	// removed names local sources deleted first (leftover shipped copies).
	removed map[string]bool
	// seedConfig is read when config.toml is missing; the step seeds it.
	seedConfig []byte
}

// loadStateAs reads state as view describes it.
func loadStateAs(root string, instructions bool, view stateView) (*state, error) {
	return loadStateForScope(root, importScope{instructions: instructions}, view)
}

func loadStateForScope(root string, scope importScope, view stateView) (*state, error) {
	paths := scope.paths(root)

	raw, err := fsutil.ReadRegularFile(paths.ConfigPath)
	if errors.Is(err, os.ErrNotExist) && view.seedConfig != nil {
		raw, err = view.seedConfig, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", paths.ConfigPath, err)
	}
	cfg, err := scope.parseConfig(raw, paths.ConfigPath)
	if err != nil {
		return nil, err
	}

	lock, present, err := scope.loadLock(paths)
	if err != nil {
		return nil, err
	}

	local, err := readImportedSkills(scope.importedDir(paths), scope.instructions)
	if err != nil {
		return nil, err
	}

	userSkills, err := readUserSkillNames(scope.localDir(paths), scope.instructions)
	if err != nil {
		return nil, err
	}
	for name := range view.removed {
		delete(userSkills, collisionName(name))
	}

	if scope.instructions {
		configured := map[string]bool{}
		for _, file := range cfg.Instructions.Local {
			name := file.Selectors[0]
			configured[collisionName(name)] = true
			if _, err := skilltree.ReadFileNode(skilltree.OSFS{}, filepath.Join(scope.localDir(paths), name), name); err != nil {
				return nil, err
			}
		}
		for name, source := range userSkills {
			if !configured[name] {
				return nil, config.UnconfiguredLocalInstruction(source)
			}
		}
	}

	// Secret values are read here but never enter configuration identity, lock
	// state, or any report; they are handed to the Git access boundary alone.
	env, err := config.LoadEnv(paths.EnvPath)
	if err != nil {
		return nil, err
	}

	return &state{
		scope:       scope,
		paths:       paths,
		configRaw:   string(raw),
		cfg:         cfg,
		lock:        lock,
		lockPresent: present,
		local:       local,
		userSkills:  userSkills,
		env:         env,
	}, nil
}

// readImportedSkills observes every directory in the imported tier without
// failing the operation for an individual unreadable or invalid skill.
func readImportedSkills(dir string, instructions bool) (map[string]localSkill, error) {
	entries, err := readTierEntries(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]localSkill{}, nil
		}
		return nil, fmt.Errorf("failed to read %s: %w", dir, err)
	}
	return observeImportedSkills(dir, entries, instructions)
}

func observeImportedSkills(dir string, entries []os.DirEntry, instructions bool) (map[string]localSkill, error) {
	local := make(map[string]localSkill, len(entries))
	normalizedNames := map[string]os.DirEntry{}
	for _, entry := range entries {
		// Hidden entries are Agent Layer's own transaction staging area.
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		normalized := collisionName(entry.Name())
		if previous, exists := normalizedNames[normalized]; exists && (instructions || !previous.Type().IsRegular() || !entry.Type().IsRegular()) {
			return nil, fmt.Errorf("imported nodes %s and %s normalize to the same name", previous.Name(), entry.Name())
		}
		// Unrelated plain files may coexist. Retain every exact node below so
		// requested names and their case variants still refuse reconciliation.
		normalizedNames[normalized] = entry
		name := entry.Name()
		skillDir := filepath.Join(dir, name)
		observed := localSkill{Name: name, Dir: skillDir, Present: true}
		if instructions {
			observed.Tree, observed.Err = skilltree.ReadFileNode(skilltree.OSFS{}, skillDir, name)
			if observed.Err == nil {
				observed.Err = skilllock.ValidateInstructionName(name)
			}
			local[name] = observed
			continue
		}
		if err := validateSkillDirectory(skillDir); err != nil {
			observed.Err = err
			local[name] = observed
			continue
		}
		tree, readErr := skilltree.Read(skilltree.OSFS{}, skillDir)
		if readErr != nil {
			observed.Err = readErr
			local[name] = observed
			continue
		}
		observed.Tree = tree
		if _, validateErr := skilltree.ValidateSkill(tree, name); validateErr != nil {
			observed.Err = validateErr
		}
		local[name] = observed
	}
	return local, nil
}

// readUserSkillNames lists user-managed skill directory names by normalized
// name so a same-name import can be blocked without loading skill content.
func readUserSkillNames(dir string, instructions bool) (map[string]string, error) {
	entries, err := readTierEntries(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("failed to read %s: %w", dir, err)
	}
	return observeUserSkillNames(dir, entries, instructions)
}

func observeUserSkillNames(dir string, entries []os.DirEntry, instructions bool) (map[string]string, error) {
	names := make(map[string]string, len(entries))
	regularNames := map[string]bool{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || (instructions && !config.LocalInstructionEntry(entry)) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		normalized := collisionName(entry.Name())
		if existing, duplicate := names[normalized]; duplicate {
			if !instructions && regularNames[normalized] && entry.Type().IsRegular() {
				// The representative continues to block this requested name;
				// unrelated regular variants do not poison other operations.
				continue
			}
			return nil, fmt.Errorf("user-managed skill directories %s and %s normalize to the same name %q; rename one directory before retrying",
				existing, path, normalized)
		}
		names[normalized] = path
		regularNames[normalized] = entry.Type().IsRegular()
	}
	return names, nil
}

// skill returns the observed local state for a name.
func (s *state) skill(name string) localSkill {
	if observed, ok := s.local[name]; ok {
		return observed
	}
	return localSkill{Name: name, Dir: filepath.Join(s.importedDir(), name)}
}

// classify returns the condition of a locked skill.
func (s *state) classify(entry skilllock.Entry) Condition {
	if _, collides := s.userSkills[collisionName(entry.Name)]; collides {
		if s.skill(entry.Name).Present {
			return ConditionCollided
		}
	}
	observed := s.skill(entry.Name)
	switch {
	case !observed.Present:
		return ConditionMissing
	case observed.Err != nil:
		return ConditionInvalid
	}
	if _, ok := matchingConflictWorkspace(s, entry); ok {
		return ConditionConflicted
	}
	if observed.Tree.Hash() == entry.TreeHash {
		return ConditionClean
	}
	return ConditionModified
}

// orphanDirectories lists imported directories with no lock entry, sorted.
func (s *state) orphanDirectories() []string {
	locked := make(map[string]struct{}, len(s.lock.Skills))
	for _, entry := range s.lock.Skills {
		locked[entry.Name] = struct{}{}
	}
	var orphans []string
	for name, observed := range s.local {
		// Regular files remain collision evidence, but are not orphan skill directories.
		if info, err := os.Lstat(observed.Dir); err == nil && info.Mode().IsRegular() && !s.scope.instructions {
			continue
		}
		if _, ok := locked[name]; !ok {
			orphans = append(orphans, name)
		}
	}
	sort.Strings(orphans)
	return orphans
}

// entriesForBlock returns the independent lock entries in skills currently
// selected by a configured block. Callers pass the loaded lock's entries, or a
// pending transaction's so a later stage sees membership reconciliation
// results. Matching the recorded path as well as the recorded selector lets a
// manual selector rewrite keep ownership of an already-selected path without
// inventing a block identifier or shared block state.
func (s *state) entriesForBlock(skills []skilllock.Entry, block config.SkillImport) []skilllock.Entry {
	blocks := s.importBlocks()
	var entries []skilllock.Entry
	for _, entry := range skills {
		if entryBelongsToBlock(blocks, block, entry) {
			entries = append(entries, entry)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries
}

// entryBelongsToBlock maps an independent entry back to configuration without
// persisted block identity. Its recorded repository-and-selector pair remains
// authoritative while configured. If the selector was manually replaced, the
// entry follows its recorded path only when exactly one current block in that
// repository selects it; ambiguous ownership is left for desired-set
// validation instead of being guessed.
func entryBelongsToBlock(blocks []config.SkillImport, block config.SkillImport, entry skilllock.Entry) bool {
	if config.NormalizeSkillRepository(entry.Repository) != config.NormalizeSkillRepository(block.Repository) {
		return false
	}
	recorded := config.NormalizeSkillSelector(entry.Selector)
	for _, selector := range block.PositiveSelectors() {
		if config.NormalizeSkillSelector(selector) == recorded {
			return true
		}
	}
	if _, _, configured := blockForSelectorIn(blocks, entry.Repository, entry.Selector); configured {
		return false
	}
	var owner *config.SkillImport
	for i := range blocks {
		candidate := &blocks[i]
		if config.NormalizeSkillRepository(candidate.Repository) != config.NormalizeSkillRepository(entry.Repository) {
			continue
		}
		if _, selected := selectingPositiveSelector(*candidate, entry.SelectedPath); !selected {
			continue
		}
		if owner != nil {
			return false
		}
		owner = candidate
	}
	return owner != nil && owner.Identity() == block.Identity()
}

// blockForSelectorIn finds the configured block in blocks that owns a
// repository and selector pair.
func blockForSelectorIn(blocks []config.SkillImport, repository string, selector string) (config.SkillImport, int, bool) {
	normalizedRepository := config.NormalizeSkillRepository(repository)
	normalizedSelector := config.NormalizeSkillSelector(selector)
	for i, block := range blocks {
		if config.NormalizeSkillRepository(block.Repository) != normalizedRepository {
			continue
		}
		for _, candidate := range block.Selectors {
			if config.NormalizeSkillSelector(candidate) == normalizedSelector {
				return block, i, true
			}
		}
	}
	return config.SkillImport{}, 0, false
}

// blockForSelector finds the configured block that owns a repository and
// selector pair.
func (s *state) blockForSelector(repository string, selector string) (config.SkillImport, int, bool) {
	return blockForSelectorIn(s.importBlocks(), repository, selector)
}

// configuredBlockForEntry finds the unique current block that owns an
// independent entry, including after a manual selector replacement that still
// selects the recorded path.
func (s *state) configuredBlockForEntry(entry skilllock.Entry) (config.SkillImport, int, bool) {
	blocks := s.importBlocks()
	if block, index, ok := blockForSelectorIn(blocks, entry.Repository, entry.Selector); ok {
		return block, index, true
	}
	for index, block := range blocks {
		if entryBelongsToBlock(blocks, block, entry) {
			return block, index, true
		}
	}
	return config.SkillImport{}, 0, false
}

// configuredSelectionCount returns how many current blocks in the recorded
// repository select an entry's path after exclusions. A count above one is an
// ownership error; callers must not choose one block arbitrarily.
func (s *state) configuredSelectionCount(entry skilllock.Entry) int {
	count := 0
	for _, block := range s.importBlocks() {
		if config.NormalizeSkillRepository(block.Repository) != config.NormalizeSkillRepository(entry.Repository) {
			continue
		}
		if _, selected := selectingPositiveSelector(block, entry.SelectedPath); selected {
			count++
		}
	}
	return count
}

func collisionName(name string) string { return strings.ToLower(skilltree.NormalizeName(name)) }

// validateSkillDirectory checks the root itself; skilltree.Read checks its children.
func validateSkillDirectory(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("skill node %s is a symbolic link; replace it with a real directory before changing imports", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("skill node %s is not a directory; resolve it before changing imports", dir)
	}
	return nil
}

// readTierEntries refuses a symlinked tier root before inspecting any candidates.
func readTierEntries(dir string) ([]os.DirEntry, error) {
	if err := validateSkillDirectory(dir); err != nil {
		return nil, err
	}
	return os.ReadDir(dir)
}
