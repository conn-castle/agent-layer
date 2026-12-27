package tomlpatch

import (
	"cmp"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

// Editor performs comment- and formatting-preserving path, table, and line
// edits on a TOML document.
type Editor struct {
	Lines []string
}

// Table spans a header and its body up to the next header or end of file.
type Table struct {
	LineRange
	Path    []string
	Parsed  bool
	IsArray bool
}

// AssignmentInfo describes an uncommented TOML key assignment outside
// multiline strings.
type AssignmentInfo struct {
	LineRange
	FullPath  []string
	KeyPath   []string
	TablePath []string
	// StandardContext reports that the assignment is at the root or under a
	// parsed [table] header, not an array table or an unparsable header.
	StandardContext bool
}

// LineRange is an inclusive [Start, End] line range within an Editor.
type LineRange struct {
	Start int
	End   int
}

// NewEditor creates an Editor initialized with the lines of content.
func NewEditor(content string) *Editor {
	return &Editor{Lines: strings.Split(content, "\n")}
}

// Render trims trailing empty lines, collapses consecutive blank lines outside
// multiline strings, and returns the document ending with a single newline.
func (e *Editor) Render() string {
	trimmed := TrimTrailingEmptyLines(e.Lines)
	outside := outsideMultilineMask(trimmed)
	lines := make([]string, 0, len(trimmed))
	prevBlank := false
	for i, line := range trimmed {
		blank := outside[i] && strings.TrimSpace(line) == ""
		if blank && prevBlank {
			continue
		}
		lines = append(lines, line)
		prevBlank = blank
	}
	return strings.Join(lines, "\n") + "\n"
}

// String joins the editor's current lines verbatim and ensures a trailing
// newline without collapsing existing blank lines.
func (e *Editor) String() string {
	out := strings.Join(e.Lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out
}

// SetPathValue updates path in place (handling enclosing inline tables, exact
// assignments, and array-of-table blocks) or inserts it in the matching table,
// dotted ancestor context, or a new table block.
func (e *Editor) SetPathValue(path []string, value any) {
	if len(path) == 0 {
		return
	}
	if e.mutateInlineTablePrefix(path, func(table map[string]any, rest []string) bool {
		setNestedValue(table, rest, value)
		return true
	}) {
		return
	}
	literal := FormatValue(value)
	// Update in place to preserve comments and surrounding blank lines.
	if ranges := e.rangesForExactPath(path); len(ranges) > 0 {
		e.RemoveRanges(ranges[1:])
		e.RewriteAssignment(ranges[0], literal)
		return
	}
	// A value stored as [[path]] array tables has no assignment line. Replace
	// those tables (and their descendants) in place without declaring a parent
	// table.
	if ranges := e.rangesForArrayTablePath(path); len(ranges) > 0 {
		first := ranges[0].Start
		e.RemoveRanges(ranges)
		if replacement := arrayTableLines(path, value); len(replacement) > 0 {
			e.Lines = slices.Insert(e.Lines, first, replacement...)
			return
		}
		// Empty arrays and scalars need an assignment in an existing ancestor's
		// context, or at the root. A new parent header could redeclare a table
		// already defined by a dotted sibling assignment.
		tableStart, prefixLen := -1, 0
		for _, header := range e.Tables() {
			if header.Parsed && len(header.Path) > prefixLen && len(header.Path) < len(path) && PathHasPrefix(path, header.Path) {
				tableStart, prefixLen = header.Start, len(header.Path)
			}
		}
		line := FormatDottedKeyPath(path[prefixLen:]) + " = " + literal
		if tableStart >= 0 {
			e.Lines = slices.Insert(e.Lines, tableStart+1, line)
		} else {
			e.insertRootLine(line)
		}
		return
	}
	if block := e.insertOrBuildBlock(path, literal); block != nil {
		e.AppendBlock(block)
	}
}

// InsertPathValue inserts a known missing key in a validated document.
// Keep inline siblings verbatim, including their order and multiline literals.
func (e *Editor) InsertPathValue(path []string, value any) error {
	if len(path) == 0 {
		return fmt.Errorf("empty TOML path")
	}
	literal := FormatValue(value)
	target := e.ancestorAssignment(path)
	if len(target.FullPath) == 0 {
		if block := e.insertOrBuildBlock(path, literal); block != nil {
			// Preserve trailing whitespace when adding a new section.
			if n := len(e.Lines); n > 0 && e.Lines[n-1] == "" {
				e.Lines = e.Lines[:n-1]
			}
			AppendBlock(&e.Lines, block)
		}
		return nil
	}
	lines := e.Lines[target.Start : target.End+1]
	source := strings.Join(lines, "\n")
	var parser unstable.Parser
	// Restore the line terminator for parsing so CRLF never ends in a bare CR.
	parser.Reset([]byte(source + "\n"))
	if !parser.NextExpression() {
		return fmt.Errorf("parse inline assignment: %w", parser.Error())
	}
	parent := parser.Expression().Value()
	if parent.Kind != unstable.InlineTable {
		return fmt.Errorf("expected inline table at %s", FormatDottedKeyPath(target.FullPath))
	}
	table, rest := inlineParent(parent, path[len(target.FullPath):])
	// Insert before the first key, or just inside the opening brace if empty.
	pos := int(table.Raw.Offset) + 1
	insert := FormatDottedKeyPath(rest) + " = " + literal
	if first := table.Child(); first != nil {
		key := first.Key()
		key.Next()
		pos = int(key.Node().Raw.Offset)
		insert += ", "
	}
	copy(lines, strings.Split(source[:pos]+insert+source[pos:], "\n"))
	return nil
}

// Descend through explicit inline tables. Any remaining path can be dotted.
func inlineParent(table *unstable.Node, path []string) (*unstable.Node, []string) {
	for entries := table.Children(); entries.Next(); {
		entry := entries.Node()
		if entry.Value().Kind != unstable.InlineTable {
			continue
		}
		var prefix []string
		for key := entry.Key(); key.Next(); {
			prefix = append(prefix, string(key.Node().Data))
		}
		if PathHasPrefix(path, prefix) {
			return inlineParent(entry.Value(), path[len(prefix):])
		}
	}
	return table, path
}

// insertOrBuildBlock inserts into the existing context or returns a new
// section for the caller to append with its own whitespace policy.
func (e *Editor) insertOrBuildBlock(path []string, literal string) []string {
	line := FormatKey(path[len(path)-1]) + " = " + literal
	if len(path) == 1 {
		e.insertRootLine(line)
		return nil
	}
	tablePath := path[:len(path)-1]
	if table, ok := e.FindTable(tablePath); ok {
		e.Lines = slices.Insert(e.Lines, table.Start+1, line)
		return nil
	}
	// A header would redeclare a table already defined by dotted keys.
	if sibling, ok := e.dottedAncestorAssignment(tablePath); ok {
		startLine := e.Lines[sibling.Start]
		indent := startLine[:len(startLine)-len(strings.TrimLeft(startLine, " \t"))]
		line = indent + FormatDottedKeyPath(path[len(sibling.TablePath):]) + " = " + literal
		e.Lines = slices.Insert(e.Lines, sibling.End+1, line)
		return nil
	}
	return []string{"[" + FormatDottedKeyPath(tablePath) + "]", line}
}

// SetSectionKey updates or inserts an unescaped key segment inside an existing
// standard [section] table. Active assignments (including multiline values) are
// updated in place, preserving their indentation, inline comments, and any
// surrounding commented examples. When no active assignment exists, a matching
// commented key line is uncommented in place; otherwise key = value is inserted
// after the header. It returns false if the section is absent.
func (e *Editor) SetSectionKey(section []string, key string, value any) bool {
	table, ok := e.FindTable(section)
	if !ok {
		return false
	}
	literal := FormatValue(value)
	var active []LineRange
	for info := range Assignments(e.Lines) {
		if info.StandardContext && info.Start > table.Start && info.Start <= table.End && slices.Equal(info.KeyPath, []string{key}) {
			active = append(active, info.LineRange)
		}
	}
	if len(active) > 0 {
		e.RemoveRanges(active[1:])
		e.RewriteAssignment(active[0], literal)
		return true
	}
	formattedKey := FormatKey(key)
	commentIdx := -1
	var commented KeyLine
	WalkLinesOutsideMultiline(e.Lines[table.Start:table.End+1], func(i int, line string, state StringState) LineWalkResult {
		if i == 0 {
			return LineWalkResult{}
		}
		if parsed, ok := ParseKeyLineWithState(line, formattedKey, state); ok && parsed.Commented {
			commentIdx = table.Start + i
			commented = parsed
			return LineWalkResult{Stop: true}
		}
		return LineWalkResult{}
	})
	if commentIdx >= 0 {
		e.Lines[commentIdx] = BuildKeyLine(commented, formattedKey, literal, false)
		return true
	}
	e.Lines = slices.Insert(e.Lines, table.Start+1, formattedKey+" = "+literal)
	return true
}

// RemovePath deletes an assignment at exact path or removes the nested key from
// an enclosing inline table, dropping the inline table if it becomes empty.
func (e *Editor) RemovePath(path []string) {
	if len(path) == 0 || e.mutateInlineTablePrefix(path, deleteNestedValue) {
		return
	}
	e.RemoveRanges(e.rangesForExactPath(path))
}

// RemoveNamespace removes all table headers, array-of-table blocks, and
// assignments at or beneath path.
func (e *Editor) RemoveNamespace(path []string) {
	e.RemoveRanges(e.rangesForNamespace(path))
}

// ExtractNamespace returns trimmed line blocks for all table headers,
// array-of-table blocks, and assignments at or beneath path.
func (e *Editor) ExtractNamespace(path []string) []string {
	ranges := mergeLineRanges(e.rangesForNamespace(path))
	var out []string
	for _, r := range ranges {
		AppendBlock(&out, e.Lines[r.Start:r.End+1])
	}
	return out
}

// AppendBlock appends non-empty trimmed block lines separated by a blank line.
func (e *Editor) AppendBlock(block []string) {
	if len(TrimEmptyLines(block)) > 0 {
		e.Lines = TrimTrailingEmptyLines(e.Lines)
		AppendBlock(&e.Lines, block)
	}
}

// RemoveRanges merges overlapping or adjacent inclusive ranges and removes them.
func (e *Editor) RemoveRanges(ranges []LineRange) {
	ranges = mergeLineRanges(ranges)
	for i := len(ranges) - 1; i >= 0; i-- {
		r := ranges[i]
		e.Lines = slices.Delete(e.Lines, r.Start, r.End+1)
	}
}

// RewriteAssignment replaces an assignment, preserving its left-hand side
// and any inline comment on a single-line value.
func (e *Editor) RewriteAssignment(r LineRange, literal string) {
	startLine := e.Lines[r.Start]
	lhs, _, _ := splitAssignment(startLine)
	newLine := strings.TrimRight(lhs, " \t") + " = " + literal
	if r.Start == r.End {
		if comment := InlineComment(startLine, StateNone); comment != "" {
			newLine += " " + comment
		}
	}
	e.Lines = slices.Replace(e.Lines, r.Start, r.End+1, newLine)
}

// Tables returns all tables in document order, skipping header-like text in strings.
func (e *Editor) Tables() []Table {
	var tables []Table
	WalkLinesOutsideMultiline(e.Lines, func(i int, line string, _ StringState) LineWalkResult {
		if name, isArray, ok := ParseHeader(line); ok {
			if len(tables) > 0 {
				tables[len(tables)-1].End = i - 1
			}
			path, parsed := ParseKeyPath(name)
			tables = append(tables, Table{LineRange: LineRange{i, len(e.Lines) - 1}, Path: path, Parsed: parsed, IsArray: isArray})
		}
		return LineWalkResult{}
	})
	return tables
}

// FindTable returns the standard table at path, excluding array tables.
func (e *Editor) FindTable(path []string) (Table, bool) {
	for _, table := range e.Tables() {
		if table.Parsed && !table.IsArray && slices.Equal(table.Path, path) {
			return table, true
		}
	}
	return Table{}, false
}

// Assignments yields active assignments with their resolved table and key paths.
func Assignments(lines []string) iter.Seq[AssignmentInfo] {
	return func(yield func(AssignmentInfo) bool) {
		var tablePath []string
		standardContext := true
		WalkLinesOutsideMultiline(lines, func(i int, line string, state StringState) LineWalkResult {
			if name, isArray, ok := ParseHeader(line); ok {
				var parsed bool
				tablePath, parsed = ParseKeyPath(name)
				standardContext = parsed && !isArray
				return LineWalkResult{}
			}
			keyPath, ok := AssignmentKeyPath(line, state)
			if !ok {
				return LineWalkResult{}
			}
			end := MultilineValueEndIndex(lines, i)
			more := yield(AssignmentInfo{
				LineRange:       LineRange{i, end},
				FullPath:        slices.Concat(tablePath, keyPath),
				KeyPath:         keyPath,
				TablePath:       tablePath,
				StandardContext: standardContext,
			})
			return LineWalkResult{AdvanceTo: end, Stop: !more}
		})
	}
}

// HasRootAssignment reports whether key is assigned directly at the document root.
func (e *Editor) HasRootAssignment(key string) bool {
	for info := range Assignments(e.Lines) {
		if info.StandardContext && len(info.FullPath) == 1 && info.FullPath[0] == key {
			return true
		}
	}
	return false
}

func (e *Editor) insertRootLine(line string) {
	insertAt := len(e.Lines)
	if tables := e.Tables(); len(tables) > 0 {
		insertAt = tables[0].Start
		for insertAt > 0 && strings.HasPrefix(strings.TrimSpace(e.Lines[insertAt-1]), "#") {
			insertAt--
		}
	}
	if insertAt > 0 && strings.TrimSpace(e.Lines[insertAt-1]) != "" {
		e.Lines = slices.Insert(e.Lines, insertAt, "", line)
		return
	}
	e.Lines = slices.Insert(e.Lines, insertAt, line)
}

// dottedAncestorAssignment finds an assignment whose dotted key defines
// tablePath or one of its ancestors, such as `features.multi_agent = true` at
// the root for tablePath [features]. Only the context of the deepest ancestor
// header (or the root) can hold one, because a dotted key in a shallower
// context cannot define a table that a deeper header declares.
func (e *Editor) dottedAncestorAssignment(tablePath []string) (AssignmentInfo, bool) {
	var context []string
	for _, header := range e.Tables() {
		if header.Parsed && !header.IsArray && len(header.Path) > len(context) && len(header.Path) < len(tablePath) && PathHasPrefix(tablePath, header.Path) {
			context = header.Path
		}
	}
	for info := range Assignments(e.Lines) {
		if info.StandardContext && slices.Equal(info.TablePath, context) &&
			len(info.KeyPath) > 1 && info.KeyPath[0] == tablePath[len(context)] {
			return info, true
		}
	}
	return AssignmentInfo{}, false
}

func (e *Editor) rangesForExactPath(path []string) []LineRange {
	var ranges []LineRange
	for info := range Assignments(e.Lines) {
		if info.StandardContext && slices.Equal(info.FullPath, path) {
			ranges = append(ranges, info.LineRange)
		}
	}
	return ranges
}

// rangesForArrayTablePath returns the blocks of every header at or below path
// when path is stored as [[path]] array tables. Trailing blank and comment
// lines are left in place because they lead the following table.
func (e *Editor) rangesForArrayTablePath(path []string) []LineRange {
	tables := e.Tables()
	if !slices.ContainsFunc(tables, func(t Table) bool {
		return t.IsArray && t.Parsed && slices.Equal(t.Path, path)
	}) {
		return nil
	}
	ranges := mergeLineRanges(tableRanges(tables, path))
	// Lines inside a multiline string body are value content, never trimmable comments.
	outsideMultiline := outsideMultilineMask(e.Lines)
	for i := range ranges {
		for ranges[i].End > ranges[i].Start && outsideMultiline[ranges[i].End] {
			line := strings.TrimSpace(e.Lines[ranges[i].End])
			if line != "" && !strings.HasPrefix(line, "#") {
				break
			}
			ranges[i].End--
		}
	}
	return ranges
}

func outsideMultilineMask(lines []string) []bool {
	outside := make([]bool, len(lines))
	WalkLinesOutsideMultiline(lines, func(i int, _ string, _ StringState) LineWalkResult {
		outside[i] = true
		return LineWalkResult{}
	})
	return outside
}

func tableRanges(tables []Table, path []string) []LineRange {
	var ranges []LineRange
	for _, table := range tables {
		if table.Parsed && PathHasPrefix(table.Path, path) {
			ranges = append(ranges, table.LineRange)
		}
	}
	return ranges
}

func (e *Editor) rangesForNamespace(path []string) []LineRange {
	if len(path) == 0 {
		return nil
	}
	ranges := tableRanges(e.Tables(), path)
	for info := range Assignments(e.Lines) {
		if info.StandardContext && PathHasPrefix(info.FullPath, path) {
			ranges = append(ranges, info.LineRange)
		}
	}
	return ranges
}

func (e *Editor) ancestorAssignment(path []string) AssignmentInfo {
	var target AssignmentInfo
	for info := range Assignments(e.Lines) {
		if info.StandardContext && len(info.FullPath) > len(target.FullPath) &&
			len(info.FullPath) < len(path) && PathHasPrefix(path, info.FullPath) {
			target = info
		}
	}
	return target
}

// mutateInlineTablePrefix locates the deepest standard-context inline table
// assignment whose full path is a proper prefix of path, invokes mutate on the
// parsed inline table, and rewrites or removes the assignment when modified.
func (e *Editor) mutateInlineTablePrefix(path []string, mutate func(table map[string]any, rest []string) bool) bool {
	if len(path) < 2 {
		return false
	}
	target := e.ancestorAssignment(path)
	if len(target.FullPath) == 0 {
		return false
	}
	assignment := strings.Join(e.Lines[target.Start:target.End+1], "\n")
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(assignment), &parsed); err != nil {
		return false
	}
	value, _ := ValueAtPath(parsed, target.KeyPath)
	table, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if !mutate(table, path[len(target.FullPath):]) {
		return true
	}
	if len(table) == 0 {
		e.Lines = slices.Delete(e.Lines, target.Start, target.End+1)
		return true
	}
	e.RewriteAssignment(target.LineRange, FormatValue(table))
	return true
}

// arrayTableLines renders a non-empty array of tables as [[path]] blocks with
// inline values, or returns nil when value is not an array of tables.
func arrayTableLines(path []string, value any) []string {
	entries, ok := value.([]any)
	if !ok || len(entries) == 0 {
		return nil
	}
	var lines []string
	for _, entry := range entries {
		entryMap, ok := entry.(map[string]any)
		if !ok {
			return nil
		}
		lines = append(lines, "[["+FormatDottedKeyPath(path)+"]]")
		keys := slices.Sorted(maps.Keys(entryMap))
		for _, key := range keys {
			lines = append(lines, FormatKey(key)+" = "+FormatValue(entryMap[key]))
		}
	}
	return lines
}

func setNestedValue(table map[string]any, path []string, value any) {
	if len(path) == 1 {
		table[path[0]] = value
		return
	}
	next, ok := table[path[0]].(map[string]any)
	if !ok {
		next = map[string]any{}
	}
	table[path[0]] = next
	setNestedValue(next, path[1:], value)
}

func deleteNestedValue(table map[string]any, path []string) bool {
	if len(path) == 1 {
		if _, exists := table[path[0]]; !exists {
			return false
		}
		delete(table, path[0])
		return true
	}
	next, ok := table[path[0]].(map[string]any)
	if !ok || !deleteNestedValue(next, path[1:]) {
		return false
	}
	if len(next) == 0 {
		delete(table, path[0])
	}
	return true
}

func mergeLineRanges(ranges []LineRange) []LineRange {
	if len(ranges) == 0 {
		return nil
	}
	ranges = slices.Clone(ranges)
	slices.SortFunc(ranges, func(a, b LineRange) int {
		if c := cmp.Compare(a.Start, b.Start); c != 0 {
			return c
		}
		return cmp.Compare(a.End, b.End)
	})
	merged := []LineRange{ranges[0]}
	for _, r := range ranges[1:] {
		last := &merged[len(merged)-1]
		if r.Start <= last.End+1 {
			last.End = max(last.End, r.End)
			continue
		}
		merged = append(merged, r)
	}
	return merged
}
