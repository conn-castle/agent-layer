package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/tomlpatch"
)

// skillImportsTableName is the array-of-tables name that holds import blocks.
const skillImportsTableName = "skills.imports"

// importTable is one array table with its decoded import.
type importTable struct {
	tomlpatch.Table
	parsed SkillImport
}

// SetSkillImportSelectors returns config TOML content whose `[[skills.imports]]`
// block matching identity declares exactly selectors, preserving every
// unrelated line, comment, and formatting choice.
//
// An empty selectors slice removes the matching block. A non-empty slice with
// no matching block appends a new block built from identity. Selector order is
// preserved as given so callers control the recorded configuration order.
// A matching import declared without its own `[[skills.imports]]` header is
// rejected rather than edited.
func SetSkillImportSelectors(content string, identity SkillImportBlockIdentity, selectors []string) (string, error) {
	return setImportSelectors(content, identity, selectors, nil)
}

// setImportSelectors shares comment-preserving edits between skills and instructions.
// Instructions declare one file per block and reject additions to an existing block.
func setImportSelectors(content string, identity SkillImportBlockIdentity, selectors []string, instruction *InstructionImport) (string, error) {
	table := skillImportsTableName
	if instruction != nil {
		table = "instructions.imports"
	}
	editor := tomlpatch.NewEditor(content)
	blocks, err := findImportTables(editor, table)
	if err != nil {
		return "", err
	}
	for _, block := range blocks {
		if block.parsed.Identity() != identity {
			continue
		}
		if len(selectors) == 0 {
			editor.RemoveTable(block.Table)
			return strings.Join(editor.Lines, "\n"), nil
		}
		if instruction != nil {
			return "", fmt.Errorf("instruction %s is already configured", identity.FileSelector)
		}
		if err := setTableSelectors(editor, block.Table, selectors); err != nil {
			return "", err
		}
		return strings.Join(editor.Lines, "\n"), nil
	}
	var cfg Config
	if err := toml.Unmarshal([]byte(content), &cfg); err != nil {
		return "", fmt.Errorf(messages.ConfigSkillImportsDocumentUnparsableFmt, err)
	}
	for _, imp := range cfg.ImportBlocks(table != skillImportsTableName) {
		if imp.Identity() == identity {
			return "", fmt.Errorf("import requires its own [[%s]] header before editing", table)
		}
	}
	if len(selectors) == 0 {
		return content, nil
	}
	if instruction != nil {
		if instruction.Order == nil {
			return "", fmt.Errorf("instruction add requires --order")
		}
		cfg.Instructions.Imports = append(cfg.Instructions.Imports, *instruction)
		if err := ValidateInstructions("config.toml", cfg.Instructions); err != nil {
			return "", err
		}
	}
	block, err := renderSkillImportBlock(identity, selectors)
	if err != nil {
		return "", err
	}
	if instruction != nil {
		block[0] = "[[" + table + "]]"
		block = append(block, fmt.Sprintf("order = %d", *instruction.Order))
	}
	editor.AppendBlock(block)
	// Keep the document's final-newline convention.
	if strings.HasSuffix(content, "\n") {
		return editor.String(), nil
	}
	return strings.Join(editor.Lines, "\n"), nil
}

// ImportBlocks returns the selected imports for read-only use. Instruction
// blocks include the exact file selector in their identity.
func (cfg *Config) ImportBlocks(instructions bool) []SkillImport {
	if !instructions {
		return cfg.Skills.Imports
	}
	imports := make([]SkillImport, 0, len(cfg.Instructions.Imports))
	for _, imp := range cfg.Instructions.Imports {
		imp.ExactFile = true
		imports = append(imports, imp.SkillImport)
	}
	return imports
}

// findArrayTables returns the array tables whose header spells name exactly.
func findArrayTables(editor *tomlpatch.Editor, name string) []tomlpatch.Table {
	return slices.DeleteFunc(editor.Tables(), func(table tomlpatch.Table) bool {
		header, isArray, _ := tomlpatch.ParseHeader(editor.Lines[table.Start])
		return !isArray || header != name
	})
}

// findImportTables decodes each visible import with the configuration schema.
func findImportTables(editor *tomlpatch.Editor, name string) ([]importTable, error) {
	var imports []importTable
	for _, table := range findArrayTables(editor, name) {
		var cfg Config
		if err := toml.Unmarshal([]byte(strings.Join(editor.TableLines(table), "\n")), &cfg); err != nil {
			return nil, fmt.Errorf(messages.ConfigSkillImportBlockUnparsableFmt, err)
		}
		parsed := cfg.ImportBlocks(name != skillImportsTableName)
		if len(parsed) != 1 {
			return nil, fmt.Errorf("expected one %s block, found %d", name, len(parsed))
		}
		imports = append(imports, importTable{Table: table, parsed: parsed[0]})
	}
	return imports, nil
}

// setTableSelectors rewrites the table's `selectors` assignment in place.
func setTableSelectors(editor *tomlpatch.Editor, table tomlpatch.Table, selectors []string) error {
	assignment, ok := editor.TableAssignment(table, "selectors")
	if !ok {
		return fmt.Errorf(messages.ConfigSkillImportSelectorsAssignmentMissing)
	}
	line := editor.Lines[assignment.Start]
	literal, err := renderSelectors(line[:len(line)-len(strings.TrimLeft(line, " \t"))], selectors)
	if err != nil {
		return err
	}
	editor.RewriteAssignment(assignment, literal)
	return nil
}

// renderSelectors renders a deterministic multi-line selectors array.
func renderSelectors(indent string, selectors []string) (string, error) {
	var out strings.Builder
	out.WriteString("[\n")
	for _, selector := range selectors {
		literal, err := tomlpatch.FormatString(selector)
		if err != nil {
			return "", fmt.Errorf("selector %q cannot be written to config.toml: %w", selector, err)
		}
		out.WriteString(indent + "  " + literal + ",\n")
	}
	out.WriteString(indent + "]")
	return out.String(), nil
}

// renderSkillImportBlock renders a new `[[skills.imports]]` block, omitting
// every optional field the caller left at its default.
func renderSkillImportBlock(identity SkillImportBlockIdentity, selectors []string) ([]string, error) {
	repository, err := tomlpatch.FormatString(identity.Repository)
	if err != nil {
		return nil, fmt.Errorf("repository cannot be written to config.toml: %w", err)
	}
	renderedSelectors, err := renderSelectors("", selectors)
	if err != nil {
		return nil, err
	}
	lines := []string{
		"[[" + skillImportsTableName + "]]",
		"repository = " + repository,
		"selectors = " + renderedSelectors,
	}
	appendOptional := func(key string, value string) error {
		// Identity values are already normalized; a Unicode-whitespace ref or
		// branch is a real Git name and must still be written.
		if value == "" {
			return nil
		}
		literal, err := tomlpatch.FormatString(value)
		if err != nil {
			return fmt.Errorf("%s cannot be written to config.toml: %w", key, err)
		}
		lines = append(lines, key+" = "+literal)
		return nil
	}
	if err := appendOptional("ref", identity.Ref); err != nil {
		return nil, err
	}
	if err := appendOptional("tracking", identity.Tracking); err != nil {
		return nil, err
	}
	if identity.WritePolicy != SkillWritePolicyNone {
		if err := appendOptional("write_policy", identity.WritePolicy); err != nil {
			return nil, err
		}
	}
	if NormalizeSkillRepository(identity.PushRepository) != NormalizeSkillRepository(identity.Repository) {
		if err := appendOptional("push_repository", identity.PushRepository); err != nil {
			return nil, err
		}
	}
	if err := appendOptional("push_branch", identity.PushBranch); err != nil {
		return nil, err
	}
	return lines, nil
}
