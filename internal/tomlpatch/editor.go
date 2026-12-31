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
	Name    string // Header spelling before parsing the dotted path.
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

func (r LineRange) contains(line int) bool {
	return line >= r.Start && line <= r.End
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
	if e.setInlinePath(path, value) {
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
			e.insertRootLines(line)
		}
		return
	}
	e.insertAssignment(path, literal)
}

// InsertPathValue adds a known missing key to a validated document without
// reformatting the other entries in an enclosing inline table.
func (e *Editor) InsertPathValue(path []string, value any) error {
	if len(path) == 0 {
		return fmt.Errorf("empty TOML path")
	}
	return e.insertLiteral(path, FormatValue(value))
}

// insertLiteral adds a missing key with a rendered value. Comments precede the
// new assignment and must be empty when an inline table encloses path.
func (e *Editor) insertLiteral(path []string, literal string, comments ...string) error {
	target := e.ancestorAssignment(path)
	if len(target.FullPath) == 0 {
		e.insertAssignment(path, literal, comments...)
		return nil
	}
	source, parent, err := e.inlineTable(target)
	if err != nil {
		return err
	}
	table, rest := inlineParent(parent, path[len(target.FullPath):])
	// Insert before the first key, or just inside the opening brace if empty.
	pos := int(table.Raw.Offset) + 1
	insert := FormatDottedKeyPath(rest) + " = " + literal
	if first := table.Child(); first != nil {
		pos = int(first.Raw.Offset)
		insert += ", "
	}
	e.replaceLines(target.LineRange, source[:pos]+insert+source[pos:])
	return nil
}

// inlineTable returns the source text and parsed inline table of an assignment.
func (e *Editor) inlineTable(target AssignmentInfo) (string, *unstable.Node, error) {
	source := strings.Join(e.Lines[target.Start:target.End+1], "\n")
	var parser unstable.Parser
	// Restore the line terminator for parsing so CRLF never ends in a bare CR.
	parser.Reset([]byte(source + "\n"))
	if !parser.NextExpression() {
		return "", nil, fmt.Errorf("parse inline assignment: %w", parser.Error())
	}
	table := parser.Expression().Value()
	if table.Kind != unstable.InlineTable {
		return "", nil, fmt.Errorf("expected inline table at %s", FormatDottedKeyPath(target.FullPath))
	}
	return source, table, nil
}

func (e *Editor) replaceLines(r LineRange, text string) {
	e.Lines = slices.Replace(e.Lines, r.Start, r.End+1, strings.Split(text, "\n")...)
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

func (e *Editor) insertAssignment(path []string, literal string, comments ...string) {
	assignment := func(key string) []string {
		return slices.Concat(comments, strings.Split(key+" = "+literal, "\n"))
	}
	lines := assignment(FormatKey(path[len(path)-1]))
	if len(path) == 1 {
		e.insertRootLines(lines...)
		return
	}
	tablePath := path[:len(path)-1]
	if table, ok := e.FindTable(tablePath); ok {
		e.Lines = slices.Insert(e.Lines, table.Start+1, lines...)
		return
	}
	// A header would redeclare a table already defined by dotted keys.
	if sibling, ok := e.dottedAncestorAssignment(tablePath); ok {
		startLine := e.Lines[sibling.Start]
		indent := startLine[:len(startLine)-len(strings.TrimLeft(startLine, " \t"))]
		lines = assignment(indent + FormatDottedKeyPath(path[len(sibling.TablePath):]))
		e.Lines = slices.Insert(e.Lines, sibling.End+1, lines...)
		return
	}
	e.AppendBlock(append([]string{"[" + FormatDottedKeyPath(tablePath) + "]"}, lines...))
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
	formattedKey := FormatKey(key)
	matches := findKeyMatches(e.Lines, table.Start, formattedKey)
	var active []LineRange
	for _, match := range matches {
		if !match.Commented {
			active = append(active, match.LineRange)
		}
	}
	switch {
	case len(active) > 0:
		e.RemoveRanges(active[1:])
		e.RewriteAssignment(active[0], literal)
	case len(matches) > 0:
		e.Lines[matches[0].Start] = BuildKeyLine(matches[0].KeyLine, formattedKey, literal, false)
	default:
		e.Lines = slices.Insert(e.Lines, table.Start+1, formattedKey+" = "+literal)
	}
	return true
}

// SetFirstTableKey edits a section or array element starting at line zero,
// leaving nested tables alone. A nil value comments the key out. The template
// supplies indentation, comments and defaults. Missing keys follow afterKey
// or the header.
func (e *Editor) SetFirstTableKey(template *Editor, key string, value any, afterKey string) {
	matches := findKeyMatches(e.Lines, 0, key)
	// Collapse duplicates at the active assignment, or the first example.
	target := max(0, slices.IndexFunc(matches, func(m keyMatch) bool { return !m.Commented }))
	var base KeyLine
	if template != nil {
		base, _ = FindKeyLine(template.Lines, key)
	}
	var lines []string
	switch {
	case value != nil:
		if base.Raw == "" && len(matches) > 0 {
			base = matches[target].KeyLine
			if !base.Commented {
				// The comment may follow a multiline value's last line.
				_, base.InlineComment = splitTrailingComment(strings.Join(e.Lines[matches[target].Start:matches[target].End+1], "\n"))
			}
		}
		lines = []string{BuildKeyLine(base, key, FormatValue(value), false)}
	case base.Raw != "":
		lines = []string{EnsureCommented(base.Raw)}
	case len(matches) > 0:
		lines = slices.Clone(e.Lines[matches[target].Start : matches[target].End+1])
		for i, line := range lines {
			lines[i] = EnsureCommented(line)
		}
	default:
		return
	}

	if len(matches) == 0 {
		at := min(1, len(e.Lines))
		if anchors := findKeyMatches(e.Lines, 0, afterKey); len(anchors) > 0 {
			at = anchors[0].End + 1
		}
		e.Lines = slices.Insert(e.Lines, at, lines...)
		return
	}
	for i, match := range slices.Backward(matches) {
		if i == target {
			e.Lines = slices.Replace(e.Lines, match.Start, match.End+1, lines...)
		} else {
			e.Lines = slices.Delete(e.Lines, match.Start, match.End+1)
		}
	}
}

// RemoveTableKeys removes active assignments at or beneath the specified keys,
// including multiline values. It keeps table's range current.
func (e *Editor) RemoveTableKeys(table *Table, keys ...string) {
	before := len(e.Lines)
	var ranges []LineRange
	for info := range Assignments(e.Lines) {
		if table.contains(info.Start) && slices.Contains(keys, info.KeyPath[0]) {
			ranges = append(ranges, info.LineRange)
		}
	}
	e.RemoveRanges(ranges)
	table.End += len(e.Lines) - before
}

// RemovePath deletes an assignment at exact path or removes the nested key from
// an enclosing inline table, dropping the inline table if it becomes empty.
func (e *Editor) RemovePath(path []string) {
	if len(path) == 0 || e.removeInlinePath(path) {
		return
	}
	e.RemoveRanges(e.rangesForExactPath(path))
}

// removeInlinePath removes the entries at or beneath path, and any inline table
// they leave empty, from an enclosing inline table. Other entries and comments
// keep their text. It returns false when no inline table encloses path.
func (e *Editor) removeInlinePath(path []string) bool {
	target := e.ancestorAssignment(path)
	if len(target.FullPath) == 0 {
		return false
	}
	source, table, err := e.inlineTable(target)
	if err != nil {
		return false
	}
	entries, emptied := inlineEntries(table, target.FullPath, path, true)
	if emptied {
		e.RemoveRanges([]LineRange{target.LineRange})
		return true
	}
	for _, entry := range slices.Backward(entries) {
		source = cutInlineEntry(source, entry.node.Raw)
	}
	e.replaceLines(target.LineRange, source)
	return true
}

// DeleteKey removes the value at path, whichever TOML form declares it, and the
// headers of parent tables it leaves empty. Comments outside a removed table
// stay in place.
func (e *Editor) DeleteKey(path []string) {
	if len(path) == 0 {
		return
	}
	if !e.removeInlinePath(path) {
		// Removing a table can shift or shorten the others, so find each anew.
		for {
			tables := slices.DeleteFunc(e.Tables(), func(table Table) bool {
				return !table.Parsed || !PathHasPrefix(table.Path, path)
			})
			if len(tables) == 0 {
				break
			}
			e.RemoveTable(tables[len(tables)-1])
		}
		e.RemoveNamespace(path)
	}
	e.pruneEmptyParents(path)
}

// RenameKey moves the value at from, whichever TOML form declares it, to the
// absent path to. Values keep their source text; comments attached to a key
// move with it unless to is inside an inline table, which cannot hold them. It
// returns an error and leaves the document unchanged when the result would not
// be valid TOML, such as a [table] moved into an inline table.
func (e *Editor) RenameKey(from []string, to []string) error {
	original := slices.Clone(e.Lines)
	err := e.renameKey(from, to)
	if err == nil {
		var parsed map[string]any
		err = toml.Unmarshal([]byte(e.String()), &parsed)
	}
	if err != nil {
		e.Lines = original
		return fmt.Errorf("cannot rename TOML key %s to %s: %w", FormatDottedKeyPath(from), FormatDottedKeyPath(to), err)
	}
	return nil
}

func (e *Editor) renameKey(from []string, to []string) error {
	if len(from) == 0 || len(to) == 0 || PathHasPrefix(to, from) {
		return fmt.Errorf("a key cannot be empty or move beneath itself")
	}
	last := len(from) - 1
	sameParent := slices.Equal(from[:last], to[:len(to)-1])
	renamed := func(path []string) []string { return slices.Concat(to, path[len(from):]) }

	type assignment struct {
		path     []string
		literal  string
		comments []string
	}
	var moved []assignment
	if target := e.ancestorAssignment(from); len(target.FullPath) > 0 {
		source, table, err := e.inlineTable(target)
		if err != nil {
			return err
		}
		entries, _ := inlineEntries(table, target.FullPath, from, false)
		for _, entry := range slices.Backward(entries) {
			if !sameParent {
				raw := entry.node.Raw
				_, value, _ := splitAssignment(source[raw.Offset : raw.Offset+raw.Length])
				moved = append(moved, assignment{path: renamed(entry.path), literal: strings.TrimSpace(value)})
				continue
			}
			raw := entry.key
			source = source[:raw.Offset] + FormatKey(to[last]) + source[raw.Offset+raw.Length:]
		}
		if sameParent {
			e.replaceLines(target.LineRange, source)
			return nil
		}
		e.removeInlinePath(from)
	} else {
		for _, table := range e.Tables() {
			if table.Parsed && PathHasPrefix(table.Path, from) {
				line := e.Lines[table.Start]
				e.Lines[table.Start] = strings.Replace(line, table.Name, FormatDottedKeyPath(renamed(table.Path)), 1)
			}
		}
		intoInline := len(e.ancestorAssignment(to).FullPath) > 0
		outside := outsideMultilineMask(e.Lines)
		for _, info := range slices.Backward(slices.Collect(Assignments(e.Lines))) {
			// Keys below a renamed header already resolve beneath to.
			if !info.StandardContext || !PathHasPrefix(info.FullPath, from) {
				continue
			}
			if sameParent {
				line := e.Lines[info.Start]
				key, _, _ := splitAssignment(line)
				info.KeyPath[last-len(info.TablePath)] = to[last]
				e.Lines[info.Start] = strings.Replace(line, strings.TrimSpace(key), FormatDottedKeyPath(info.KeyPath), 1)
				continue
			}
			source := strings.Join(e.Lines[info.Start:info.End+1], "\n")
			start := info.Start
			var keep []string
			if intoInline {
				var comment string
				source, comment = splitTrailingComment(source)
				if comment != "" {
					keep = []string{comment}
				}
			} else {
				for start > 0 && outside[start-1] && strings.HasPrefix(strings.TrimSpace(e.Lines[start-1]), "#") {
					start--
				}
			}
			_, value, _ := splitAssignment(source)
			moved = append(moved, assignment{renamed(info.FullPath), strings.TrimSpace(value), slices.Clone(e.Lines[start:info.Start])})
			e.Lines = slices.Replace(e.Lines, start, info.End+1, keep...)
		}
	}
	// Entries were collected last to first because each lands above the previous.
	for _, entry := range moved {
		if err := e.insertLiteral(entry.path, entry.literal, entry.comments...); err != nil {
			return err
		}
	}
	e.pruneEmptyParents(from)
	return nil
}

// pruneEmptyParents removes the headers of path's ancestors, deepest first,
// while nothing is declared beneath them. Comments under them stay.
func (e *Editor) pruneEmptyParents(path []string) {
	for n := len(path) - 1; n > 0; n-- {
		header, declared := e.FindTable(path[:n])
		if !declared {
			continue
		}
		if len(e.rangesForNamespace(path[:n])) > 1 { // More than the header itself.
			return
		}
		at := header.Start
		if comment := InlineComment(e.Lines[at], StateNone); comment != "" {
			e.Lines[at] = comment
			continue
		}
		e.Lines = slices.Delete(e.Lines, at, at+1)
		if at < len(e.Lines) && isBlank(e.Lines[at]) && (at == 0 || isBlank(e.Lines[at-1])) {
			e.Lines = slices.Delete(e.Lines, at, at+1)
		}
	}
}

// RemoveTable removes one table. Comments documenting the next table stay with
// the separator before the removed header; removing the last table also drops
// that separator and keeps the document's final-newline convention.
func (e *Editor) RemoveTable(table Table) {
	if table.End+1 < len(e.Lines) {
		e.Lines = slices.Delete(e.Lines, table.Start, e.nextTableComments(table))
		return
	}
	finalNewline := e.Lines[table.End] == ""
	e.Lines = TrimTrailingEmptyLines(e.Lines[:table.Start])
	if finalNewline || len(e.Lines) == 0 {
		e.Lines = append(e.Lines, "")
	}
}

// nextTableComments returns where the comments documenting the table after
// table begin, or that table's header when there are none. A comment group
// directly after table's last value belongs to table; a group separated from it
// by a blank line documents the next table.
func (e *Editor) nextTableComments(table Table) int {
	at := e.TableContent(table).End + 1
	for at <= table.End && !isBlank(e.Lines[at]) {
		at++
	}
	for at <= table.End && isBlank(e.Lines[at]) {
		at++
	}
	return at
}

// TableContent returns table's range without its trailing blank and comment
// lines, which may document the following table. Lines inside a multiline
// string are value content and always kept.
func (e *Editor) TableContent(table Table) LineRange {
	return trimTrailingComments(e.Lines, outsideMultilineMask(e.Lines), table.LineRange)
}

func trimTrailingComments(lines []string, outside []bool, r LineRange) LineRange {
	for r.End > r.Start && outside[r.End] && (isBlank(lines[r.End]) || strings.HasPrefix(strings.TrimSpace(lines[r.End]), "#")) {
		r.End--
	}
	return r
}

func isBlank(line string) bool {
	return strings.TrimSpace(line) == ""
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

// RewriteAssignment replaces an assignment's value, preserving its left-hand
// side and any comment after the value.
func (e *Editor) RewriteAssignment(r LineRange, literal string) {
	lhs, _, _ := splitAssignment(e.Lines[r.Start])
	newLine := strings.TrimRight(lhs, " \t") + " = " + literal
	if _, comment := splitTrailingComment(strings.Join(e.Lines[r.Start:r.End+1], "\n")); comment != "" {
		newLine += " " + comment
	}
	if strings.HasSuffix(e.Lines[r.End], "\r") {
		newLine += "\r"
	}
	e.replaceLines(r, newLine)
}

// Tables returns all tables in document order, skipping header-like text in values.
func (e *Editor) Tables() []Table {
	var tables []Table
	WalkLinesOutsideMultiline(e.Lines, func(i int, line string, state StringState) LineWalkResult {
		if _, ok := AssignmentKeyPath(line, state); ok {
			return LineWalkResult{AdvanceTo: MultilineValueEndIndex(e.Lines, i)}
		}
		if name, isArray, ok := ParseHeader(line); ok {
			if len(tables) > 0 {
				tables[len(tables)-1].End = i - 1
			}
			path, parsed := ParseKeyPath(name)
			tables = append(tables, Table{LineRange: LineRange{i, len(e.Lines) - 1}, Name: name, Path: path, Parsed: parsed, IsArray: isArray})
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

// TableGroups returns the document's independent blocks in source order: each
// standard table alone, and each outermost array-of-tables element followed by
// the tables nested under it. As in TOML, a nested header belongs to the latest
// element of its array even when unrelated tables appear in between.
func (e *Editor) TableGroups() [][]Table {
	var groups [][]Table
tables:
	for _, table := range e.Tables() {
		for i, group := range slices.Backward(groups) {
			parent := group[0]
			if parent.IsArray && parent.Parsed && len(table.Path) > len(parent.Path) && PathHasPrefix(table.Path, parent.Path) {
				groups[i] = append(group, table)
				continue tables
			}
		}
		groups = append(groups, []Table{table})
	}
	return groups
}

// TableLines returns a copy of the lines of tables in the given order.
func (e *Editor) TableLines(tables ...Table) []string {
	var lines []string
	for _, table := range tables {
		lines = append(lines, e.Lines[table.Start:table.End+1]...)
	}
	return lines
}

// Preamble returns a copy of the lines before the first table header.
func (e *Editor) Preamble() []string {
	if tables := e.Tables(); len(tables) > 0 {
		return slices.Clone(e.Lines[:tables[0].Start])
	}
	return slices.Clone(e.Lines)
}

// TableAssignment returns the active assignment of an unescaped key segment
// directly in table, which may be an array table.
func (e *Editor) TableAssignment(table Table, key string) (LineRange, bool) {
	for _, match := range findKeyMatches(e.Lines, table.Start, FormatKey(key)) {
		if !match.Commented {
			return match.LineRange, true
		}
	}
	return LineRange{}, false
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

func (e *Editor) insertRootLines(lines ...string) {
	insertAt := len(e.Lines)
	if tables := e.Tables(); len(tables) > 0 {
		insertAt = tables[0].Start
		for insertAt > 0 && strings.HasPrefix(strings.TrimSpace(e.Lines[insertAt-1]), "#") {
			insertAt--
		}
	}
	if insertAt > 0 && strings.TrimSpace(e.Lines[insertAt-1]) != "" {
		lines = append([]string{""}, lines...)
	}
	e.Lines = slices.Insert(e.Lines, insertAt, lines...)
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
		ranges[i] = trimTrailingComments(e.Lines, outsideMultiline, ranges[i])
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

// setInlinePath sets path inside the deepest standard-context inline table
// assignment enclosing it. It returns false when there is none.
func (e *Editor) setInlinePath(path []string, value any) bool {
	target := e.ancestorAssignment(path)
	if len(target.FullPath) == 0 {
		return false
	}
	assignment := strings.Join(e.Lines[target.Start:target.End+1], "\n")
	var parsed map[string]any
	// Restore the line terminator so a CRLF document does not end in a bare CR.
	if err := toml.Unmarshal([]byte(assignment+"\n"), &parsed); err != nil {
		return false
	}
	current, _ := ValueAtPath(parsed, target.KeyPath)
	table, ok := current.(map[string]any)
	if !ok {
		return false
	}
	setNestedValue(table, path[len(target.FullPath):], value)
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

// inlineEntry records an assignment and the key segment matched for renaming.
type inlineEntry struct {
	node *unstable.Node
	path []string
	key  unstable.Range
}

// inlineEntries returns the entries of table, whose full path is base, at or
// beneath path, and whether they are all it has. With prune, an entry whose
// nested table would be emptied stands in for that table's entries.
func inlineEntries(table *unstable.Node, base []string, path []string, prune bool) (matches []inlineEntry, emptied bool) {
	kept := false
	for entries := table.Children(); entries.Next(); {
		entry := inlineEntry{node: entries.Node(), path: slices.Clone(base)}
		for key := entry.node.Key(); key.Next(); {
			entry.path = append(entry.path, string(key.Node().Data))
			if len(entry.path) == len(path) {
				entry.key = key.Node().Raw
			}
		}
		if PathHasPrefix(entry.path, path) {
			matches = append(matches, entry)
			continue
		}
		if PathHasPrefix(path, entry.path) && entry.node.Value().Kind == unstable.InlineTable {
			nested, nestedEmptied := inlineEntries(entry.node.Value(), entry.path, path, prune)
			if prune && nestedEmptied {
				matches = append(matches, entry)
				continue
			}
			matches = append(matches, nested...)
		}
		kept = true
	}
	return matches, len(matches) > 0 && !kept
}

// A KeyValue node spans the entire assignment, including multiline values,
// but excludes any trailing comment. An unfinished value has no trailing comment.
func splitTrailingComment(source string) (string, string) {
	var parser unstable.Parser
	parser.Reset([]byte(source + "\n"))
	if !parser.NextExpression() {
		return source, ""
	}
	raw := parser.Expression().Raw
	end := raw.Offset + raw.Length
	return source[:end], strings.TrimSpace(source[end:])
}

// cutInlineEntry removes an inline assignment and its separator. A comma may
// follow whitespace and whole comments in a multiline table.
func cutInlineEntry(source string, raw unstable.Range) string {
	before, after := source[:raw.Offset], source[raw.Offset+raw.Length:]
	rest := strings.TrimLeft(after, " \t\r\n")
	for strings.HasPrefix(rest, "#") {
		_, rest, _ = strings.Cut(rest, "\n")
		rest = strings.TrimLeft(rest, " \t\r\n")
	}
	if strings.HasPrefix(rest, ",") {
		after = after[:len(after)-len(rest)] + strings.TrimLeft(rest[1:], " \t")
	} else {
		// A comma left on an earlier line is a valid trailing comma.
		before = strings.TrimSuffix(strings.TrimRight(before, " \t"), ",")
	}
	// Drop the line when the entry was all it held.
	lineStart := strings.LastIndexByte(before, '\n') + 1
	if rest, next, ok := strings.Cut(after, "\n"); ok && lineStart > 0 && isBlank(before[lineStart:]) && isBlank(rest) {
		return before[:lineStart] + next
	}
	return before + after
}
