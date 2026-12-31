package benchmark

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitref"
	"github.com/conn-castle/agent-layer/internal/skilltree"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

// InitStudyOptions configures a self-contained benchmark study scaffold.
type InitStudyOptions struct {
	RepoRoot      string
	SelectionPath string
	Directory     string
}

// InitStudy creates a reproducible bare-versus-current-Agent-Layer study.
func InitStudy(options InitStudyOptions) (string, error) {
	if options.RepoRoot == "" || options.SelectionPath == "" || options.Directory == "" {
		return "", fmt.Errorf("benchmark init requires a selection and destination directory")
	}
	directory := options.Directory
	if !filepath.IsAbs(directory) {
		directory = filepath.Join(options.RepoRoot, directory)
	}
	destination, err := filepath.Abs(directory)
	if err != nil {
		return "", err
	}
	if entries, readErr := os.ReadDir(destination); readErr == nil && len(entries) > 0 {
		return "", fmt.Errorf("benchmark study directory %s is not empty", destination)
	} else if readErr != nil && !os.IsNotExist(readErr) {
		return "", readErr
	}
	selection, _, err := loadMatrixSelection(options.SelectionPath, nil)
	if err != nil {
		return "", err
	}
	model, effort, err := ParseModelSelection(modelNameForPublished(selection.Selector.Model) + ":" + selection.Selector.Reasoning)
	if err != nil {
		return "", err
	}
	requestedDestination := destination
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(filepath.Dir(destination), ".al-study-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	destination = stage
	if err := os.MkdirAll(filepath.Join(destination, "treatment"), 0o700); err != nil {
		return "", err
	}
	if err := copyScaffoldFile(options.SelectionPath, filepath.Join(destination, "selection.json")); err != nil {
		return "", err
	}
	// Load both project tiers under one lock, even if a prior sync projected personal files.
	policy := alsync.Policy{DisableUserConfig: true}
	project, err := policy.LoadProjectForWorkspace(context.Background(), options.RepoRoot, options.RepoRoot)
	if err != nil {
		return "", err
	}
	for _, skill := range project.Skills {
		target := filepath.Join(destination, "treatment", "project-skills", skill.Name)
		if err := os.MkdirAll(target, 0o750); err != nil {
			return "", err
		}
		if err := skilltree.Materialize(skill.Tree, target); err != nil {
			return "", err
		}
	}
	projectDir := filepath.Join(destination, "treatment", "project-instructions")
	if len(project.Instructions) > 0 {
		if err := os.MkdirAll(projectDir, 0o700); err != nil {
			return "", err
		}
	}
	type instructionPosition struct {
		Name     string `json:"name"`
		Order    int    `json:"order"`
		Imported bool   `json:"imported"`
	}
	positions := map[string]instructionPosition{}

	for _, local := range project.Config.Instructions.Local {
		positions[local.Selectors[0]] = instructionPosition{Name: local.Selectors[0], Order: *local.Order}
	}
	for _, imp := range project.Config.Instructions.Imports {
		name := filepath.Base(imp.Selectors[0])
		positions[name] = instructionPosition{Name: name, Order: *imp.Order, Imported: true}
	}
	ordered := make([]instructionPosition, 0, len(project.Instructions))
	for _, file := range project.Instructions {
		position := positions[file.Name]
		ordered = append(ordered, position)
		if err := os.WriteFile(filepath.Join(projectDir, file.Name), []byte(file.Content), 0o600); err != nil {
			return "", err
		}
	}
	orderData, err := json.MarshalIndent(ordered, "", "  ")
	if err != nil {
		return "", err
	}

	if err := os.WriteFile(filepath.Join(destination, "treatment", "project-instructions-order.json"), append(orderData, '\n'), 0o600); err != nil {
		return "", err
	}

	config, err := scaffoldConfig(dispatchAgent(model), dispatchModel(model), effort)
	if err != nil {
		return "", err
	}
	for _, pos := range ordered {
		literal, err := tomlpatch.FormatString(pos.Name)
		if err != nil {
			return "", err
		}
		config += fmt.Sprintf("\n[[instructions.local]]\nselectors = [%s]\norder = %d\n", literal, pos.Order)
	}
	if err := os.WriteFile(filepath.Join(destination, "treatment", "config.toml"), []byte(config), 0o600); err != nil {
		return "", err
	}
	study := fmt.Sprintf(`selection = "selection.json"

[[experiments]]
name = "bare"
model = %q
reasoning = %q

[[experiments]]
name = "agent-layer"
model = %q
reasoning = %q
config = "treatment/config.toml"
`, modelNameForPublished(model.PublishedIdentifier), effort, modelNameForPublished(model.PublishedIdentifier), effort)
	if len(ordered) > 0 {
		if err := validateTreatmentInstructionDependencies(projectDir); err != nil {
			return "", err
		}
		study += "instructions = \"treatment/project-instructions\"\n"
	}
	if len(project.Skills) > 0 {
		study += `skills = "treatment/project-skills"
entry_prompt = "treatment/prompt.md"
required_dispatch_roles = []
`
		prompt := `Complete the following task using the supplied project instructions and available skills.

{{task}}
`
		if err := os.WriteFile(filepath.Join(destination, "treatment", "prompt.md"), []byte(prompt), 0o600); err != nil {
			return "", err
		}
	}
	path := filepath.Join(destination, "study.toml")
	if err := os.WriteFile(path, []byte(study), 0o600); err != nil {
		return "", err
	}
	// A destination that was originally empty must still be empty. Rename publishes
	// the complete scaffold; failure leaves any pre-existing content intact.
	if entries, err := os.ReadDir(requestedDestination); err == nil {
		if len(entries) > 0 {
			return "", fmt.Errorf("study destination changed during setup: %s", requestedDestination)
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	// os.Rename rejects an existing directory in Go. The native rename atomically
	// replaces an empty directory on supported Unix hosts and refuses nonempty ones.
	if err := syscall.Rename(stage, requestedDestination); err != nil {
		return "", fmt.Errorf("publish benchmark study %s: %w", requestedDestination, err)
	}
	return filepath.Join(requestedDestination, "study.toml"), nil
}

// SkillSnapshotSource records genuine Git and canonical tree evidence for frozen content.
type SkillSnapshotSource struct {
	Repository      string            `json:"repository"`
	ConfiguredRef   string            `json:"configured_ref,omitempty"`
	ResolvedRef     string            `json:"resolved_ref"`
	Commit          string            `json:"commit"`
	Trees           map[string]string `json:"trees"`
	InstructionPath string            `json:"instruction_path,omitempty"`
	InstructionHash string            `json:"instruction_hash,omitempty"`
}

// scaffoldConfig renders the required config fields with only agent enabled.
func scaffoldConfig(agent, model, effort string) (string, error) {
	editor := tomlpatch.NewEditor("")
	set := func(key string, value any) { editor.SetPathValue(strings.Split(key, "."), value) }
	for _, field := range config.RequiredFields() {
		name, isAgent := strings.CutPrefix(field.Key, "agents.")
		name, isEnabled := strings.CutSuffix(name, ".enabled")
		switch {
		case field.Key == "approvals.mode":
			set(field.Key, config.ApprovalModeYOLO)
		case isAgent && isEnabled:
			if name == agent {
				// The editor inserts below the table header, so add keys in reverse.
				effortKey := "agents." + name + ".reasoning_effort"
				if _, supported := config.LookupField(effortKey); supported {
					set(effortKey, effort)
				}
				set("agents."+name+".model", model)
			}
			set(field.Key, name == agent)
		default:
			return "", fmt.Errorf("benchmark scaffold has no value for required config field %s", field.Key)
		}
	}
	set("notifications.chime", false)
	return editor.Render(), nil
}

func copyScaffoldFile(source, destination string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("benchmark input %s is not a regular file", source)
	}
	data, err := os.ReadFile(source) // #nosec G304 -- explicit scaffold source.
	if err != nil {
		return err
	}
	return os.WriteFile(destination, data, 0o600) // #nosec G703 -- destination is below the validated new scaffold root.
}

// Read and validate once so copying uses the exact trees bound by provenance.
func readFrozenSkillsSource(path, skills, instructions string) (map[string]skilltree.Tree, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- path is the resolved study input snapshot.
	if err != nil {
		return nil, err
	}
	var source SkillSnapshotSource
	if err := json.Unmarshal(data, &source); err != nil {
		return nil, err
	}
	if source.InstructionPath != "" || source.InstructionHash != "" {
		if source.InstructionPath != "instructions/rules.md" || source.InstructionHash == "" || instructions == "" {
			return nil, fmt.Errorf("invalid frozen instruction provenance")
		}
		tree, err := skilltree.ReadFileNode(skilltree.OSFS{}, filepath.Join(instructions, "00_rules.md"), "rules.md")
		if err != nil {
			return nil, err
		}
		if tree.Hash() != source.InstructionHash {
			return nil, fmt.Errorf("frozen instruction differs from source provenance")
		}
	}
	if source.Repository == "" || strings.TrimSpace(source.Repository) != source.Repository || strings.Contains(source.Repository, "${") || gitref.ValidateRepository(source.Repository) != nil || !gitref.IsCommitID(source.Commit) || !validFrozenRef(source.ResolvedRef) || (source.ConfiguredRef != "" && !validFrozenRef(source.ConfiguredRef)) || len(source.Trees) == 0 {
		return nil, fmt.Errorf("invalid external skill source provenance")
	}
	if err := validateSnapshotDirectory(skills); err != nil {
		return nil, err
	}
	expected := map[string]string{}
	for selector := range source.Trees {
		if selector == "" || selector != config.NormalizeSkillSelector(selector) || config.ValidateSkillSelectorPath(selector) != nil || strings.ContainsAny(selector, "*?[!") {
			return nil, fmt.Errorf("invalid exact external skill path %q", selector)
		}
		name := filepath.Base(selector)
		if skilltree.NormalizeName(name) != name || skilltree.IsIgnoredName(name) {
			return nil, fmt.Errorf("invalid external skill name %q", name)
		}
		if _, duplicate := expected[name]; duplicate {
			return nil, fmt.Errorf("duplicate external skill name %s", name)
		}
		expected[name] = selector
	}
	entries, err := os.ReadDir(skills)
	if err != nil {
		return nil, err
	}
	trees := map[string]skilltree.Tree{}
	for _, entry := range entries {
		if skilltree.IsIgnoredName(entry.Name()) {
			continue
		}
		selector, ok := expected[entry.Name()]
		if !ok {
			return nil, fmt.Errorf("external skill snapshot membership differs from provenance: unexpected %s", entry.Name())
		}
		dir := filepath.Join(skills, entry.Name())
		tree, err := skilltree.ReadStrict(skilltree.OSFS{}, dir)
		if err != nil {
			return nil, err
		}
		_, err = skilltree.ValidateSkill(tree, selector)
		if err != nil {
			return nil, err
		}
		if tree.Hash() != source.Trees[selector] {
			return nil, fmt.Errorf("external skill snapshot %s differs from frozen provenance", selector)
		}
		trees[entry.Name()] = tree
	}
	if len(trees) != len(expected) {
		return nil, fmt.Errorf("external skill snapshot membership differs from provenance")
	}
	return trees, nil
}

func validateSnapshotDirectory(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("external skill snapshot %s must be a real directory", dir)
	}
	return nil
}

// Frozen refs are evidence, never resolved against today's remote. Apply Git's
// ref syntax rules offline, also allowing recorded object IDs.
func validFrozenRef(ref string) bool {
	if ref == "" || ref == "@" || strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") || strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.Contains(ref, "//") {
		return false
	}
	for _, r := range ref {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune("~^:?*[\\", r) {
			return false
		}
	}
	for _, part := range strings.Split(ref, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// Freeze only the view bound by provenance. Inspect all trees before creating
// the skills destination; never traverse or copy root Git/private metadata.
func copyFrozenSkillsSource(provenance, source, destination, instructions string) error {
	trees, err := readFrozenSkillsSource(provenance, source, instructions)
	if err != nil {
		return err
	}
	for name, tree := range trees {
		if err := skilltree.Materialize(tree, filepath.Join(destination, name)); err != nil {
			return err
		}
	}
	return nil
}
