package tomlpatch

import (
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Editor performs comment- and formatting-preserving path, table, and line
// edits on a TOML document.
type Editor struct {
	lines []string
}

// HeaderLine describes a TOML table or array-of-tables header line found
// outside multiline strings.
type HeaderLine struct {
	Index   int
	Path    []string
	Parsed  bool
	IsArray bool
}

// AssignmentInfo describes an uncommented TOML key assignment outside
// multiline strings.
type AssignmentInfo struct {
	Start     int
	End       int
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
	return &Editor{lines: strings.Split(content, "\n")}
}

// Lines returns a copy of the editor's current lines.
func (e *Editor) Lines() []string {
	return CloneLines(e.lines)
}

// Render trims trailing empty lines, collapses consecutive blank lines, and
// returns the document ending with a single newline.
func (e *Editor) Render() string {
	lines := collapseConsecutiveBlankLines(TrimTrailingEmptyLines(e.lines))
	return strings.Join(lines, "\n") + "\n"
}

// String joins the editor's current lines verbatim and ensures a trailing
// newline without collapsing existing blank lines.
func (e *Editor) String() string {
	out := strings.Join(e.lines, "\n")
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
	literal := FormatInlineValue(value)
	if e.mutateInlineTablePrefix(path, func(table map[string]any, rest []string) bool {
		setNestedValue(table, rest, value)
		return true
	}) {
		return
	}
	// Update an existing key line in place so repeated edits stay byte-stable and
	// a user's inline comment and surrounding blank lines are preserved. Only fall
	// through to a fresh insert when the key is absent.
	if ranges := e.rangesForExactPath(path); len(ranges) > 0 {
		e.replaceAssignmentValue(ranges, literal)
		return
	}
	// A value stored as [[path]] array tables has no assignment line. Replace
	// those tables (and their descendants) in place without declaring a parent
	// table.
	if ranges := e.rangesForArrayTablePath(path); len(ranges) > 0 {
		first := ranges[0].Start
		e.RemoveRanges(ranges)
		if replacement := arrayTableLines(path, value); len(replacement) > 0 {
			e.lines = replaceLineRange(e.lines, first, first, replacement)
			return
		}
		// Empty arrays and scalars need an assignment in an existing ancestor's
		// context, or at the root. A new parent header could redeclare a table
		// already defined by a dotted sibling assignment.
		tableStart, prefixLen := -1, 0
		for _, header := range e.Headers() {
			if header.Parsed && len(header.Path) > prefixLen && len(header.Path) < len(path) && PathHasPrefix(path, header.Path) {
				tableStart, prefixLen = header.Index, len(header.Path)
			}
		}
		line := FormatDottedKeyPath(path[prefixLen:]) + " = " + literal
		if tableStart >= 0 {
			e.lines = replaceLineRange(e.lines, tableStart+1, tableStart+1, []string{line})
		} else {
			e.insertRootLine(line)
		}
		return
	}
	if len(path) == 1 {
		e.insertRootLine(FormatDottedKeyPath(path) + " = " + literal)
		return
	}
	tablePath := path[:len(path)-1]
	key := path[len(path)-1]
	tableStart, ok := e.TableHeaderIndex(tablePath)
	if !ok {
		// A [tablePath] header would redeclare a table that dotted keys already
		// define, so extend those dotted keys in their own context instead.
		if sibling, ok := e.dottedAncestorAssignment(tablePath); ok {
			startLine := e.lines[sibling.Start]
			indent := startLine[:len(startLine)-len(strings.TrimLeft(startLine, " \t"))]
			line := indent + FormatDottedKeyPath(path[len(sibling.TablePath):]) + " = " + literal
			e.lines = replaceLineRange(e.lines, sibling.End+1, sibling.End+1, []string{line})
			return
		}
		e.AppendBlock([]string{"[" + FormatDottedKeyPath(tablePath) + "]"})
		tableStart = len(e.lines) - 1
	}
	insertAt := tableStart + 1
	e.lines = append(e.lines[:insertAt], append([]string{FormatKey(key) + " = " + literal}, e.lines[insertAt:]...)...)
}

// SetSectionKey updates or inserts key = value inside an existing standard
// [section] table using SetKeyValue (uncommenting and preserving indentation
// and inline comments on a matching commented line). It returns false if no
// standard [section] header exists.
func (e *Editor) SetSectionKey(section []string, key string, value any) bool {
	headers := e.Headers()
	start := -1
	end := len(e.lines)
	for i, header := range headers {
		if header.IsArray || !header.Parsed || !slices.Equal(header.Path, section) {
			continue
		}
		start = header.Index
		if i+1 < len(headers) {
			end = headers[i+1].Index
		}
		break
	}
	if start < 0 {
		return false
	}
	block := &Block{
		Name:  FormatDottedKeyPath(section),
		Lines: CloneLines(e.lines[start:end]),
	}
	SetKeyValue(block, nil, key, FormatInlineValue(value), "")
	e.lines = replaceLineRange(e.lines, start, end, block.Lines)
	return true
}

// RemovePath deletes an assignment at exact path or removes the nested key from
// an enclosing inline table, dropping the inline table if it becomes empty.
func (e *Editor) RemovePath(path []string) {
	if len(path) == 0 {
		return
	}
	if e.mutateInlineTablePrefix(path, deleteNestedValue) {
		return
	}
	ranges := e.rangesForExactPath(path)
	e.RemoveRanges(ranges)
}

// RemoveNamespace removes all table headers, array-of-table blocks, and
// assignments at or beneath path.
func (e *Editor) RemoveNamespace(path []string) {
	if len(path) == 0 {
		return
	}
	ranges := e.rangesForNamespace(path)
	e.RemoveRanges(ranges)
}

// ExtractNamespace returns trimmed line blocks for all table headers,
// array-of-table blocks, and assignments at or beneath path.
func (e *Editor) ExtractNamespace(path []string) []string {
	if len(path) == 0 {
		return nil
	}
	ranges := mergeLineRanges(e.rangesForNamespace(path))
	var out []string
	for _, r := range ranges {
		if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
			out = append(out, "")
		}
		out = append(out, TrimEmptyLines(e.lines[r.Start:r.End+1])...)
	}
	return out
}

// AppendBlock appends non-empty trimmed block lines separated by a blank line.
func (e *Editor) AppendBlock(block []string) {
	block = TrimEmptyLines(block)
	if len(block) == 0 {
		return
	}
	e.lines = TrimTrailingEmptyLines(e.lines)
	if len(e.lines) > 0 && strings.TrimSpace(e.lines[len(e.lines)-1]) != "" {
		e.lines = append(e.lines, "")
	}
	e.lines = append(e.lines, block...)
}

// RemoveRanges merges overlapping or adjacent inclusive ranges and removes them.
func (e *Editor) RemoveRanges(ranges []LineRange) {
	if len(ranges) == 0 {
		return
	}
	ranges = mergeLineRanges(ranges)
	for i := len(ranges) - 1; i >= 0; i-- {
		r := ranges[i]
		e.lines = append(e.lines[:r.Start], e.lines[r.End+1:]...)
	}
}

// ReplaceLines replaces the half-open line range [start, end) with replacement.
func (e *Editor) ReplaceLines(start, end int, replacement []string) {
	e.lines = replaceLineRange(e.lines, start, end, replacement)
}

// RewriteAssignment replaces the inclusive assignment range [start, end] with a
// single line keeping its left-hand side and any inline comment when start == end.
func (e *Editor) RewriteAssignment(start, end int, literal string) {
	startLine := e.lines[start]
	stripped := StripLineComment(startLine)
	lhs, _, ok := splitAssignment(stripped)
	if !ok {
		lhs = stripped
	}
	newLine := strings.TrimRight(lhs, " \t") + " = " + literal
	if start == end {
		if comment := InlineComment(startLine, StateNone); comment != "" {
			newLine += " " + comment
		}
	}
	e.lines = replaceLineRange(e.lines, start, end+1, []string{newLine})
}

// Headers returns every TOML table or array-of-tables header line in order,
// ignoring header-looking text inside multiline strings.
func (e *Editor) Headers() []HeaderLine {
	var out []HeaderLine
	WalkLinesOutsideMultiline(e.lines, func(i int, line string, _ StringState) LineWalkResult {
		name, isArray, ok := ParseHeader(line)
		if !ok {
			return LineWalkResult{}
		}
		path, parsed := ParseKeyPath(name)
		out = append(out, HeaderLine{Index: i, Path: path, Parsed: parsed, IsArray: isArray})
		return LineWalkResult{}
	})
	return out
}

// TableHeaderIndex returns the line index of the standard [path] table header.
func (e *Editor) TableHeaderIndex(path []string) (int, bool) {
	for _, header := range e.Headers() {
		if header.IsArray || !header.Parsed {
			continue
		}
		if slices.Equal(header.Path, path) {
			return header.Index, true
		}
	}
	return 0, false
}

// WalkAssignments visits every uncommented TOML assignment outside multiline
// strings with its resolved table and key paths.
func (e *Editor) WalkAssignments(fn func(AssignmentInfo)) {
	var tablePath []string
	standardContext := true
	WalkLinesOutsideMultiline(e.lines, func(i int, line string, state StringState) LineWalkResult {
		if name, isArray, ok := ParseHeader(line); ok {
			var parsedOK bool
			tablePath, parsedOK = ParseKeyPath(name)
			standardContext = parsedOK && !isArray
			return LineWalkResult{}
		}
		keyPath, ok := AssignmentKeyPath(line, state)
		if !ok {
			return LineWalkResult{}
		}
		end := MultilineValueEndIndex(e.lines, i)
		fullPath := append(append([]string(nil), tablePath...), keyPath...)
		fn(AssignmentInfo{
			Start:           i,
			End:             end,
			FullPath:        fullPath,
			KeyPath:         keyPath,
			TablePath:       tablePath,
			StandardContext: standardContext,
		})
		return LineWalkResult{AdvanceTo: end}
	})
}

// HasRootAssignment reports whether key is assigned directly at the document
// root (for example an inline table such as `projects = { ... }`, which forbids
// a later `[projects.<key>]` table header).
func (e *Editor) HasRootAssignment(key string) bool {
	found := false
	e.WalkAssignments(func(info AssignmentInfo) {
		if len(info.TablePath) == 0 && len(info.KeyPath) == 1 && info.KeyPath[0] == key {
			found = true
		}
	})
	return found
}

// replaceAssignmentValue rewrites the first assignment range's value with
// literal and deletes any duplicate ranges for the same key.
func (e *Editor) replaceAssignmentValue(ranges []LineRange, literal string) {
	for i := len(ranges) - 1; i >= 1; i-- {
		r := ranges[i]
		e.lines = append(e.lines[:r.Start], e.lines[r.End+1:]...)
	}
	e.RewriteAssignment(ranges[0].Start, ranges[0].End, literal)
}

func (e *Editor) insertRootLine(line string) {
	insertAt := e.firstTableIndex()
	if insertAt < len(e.lines) {
		for insertAt > 0 && strings.HasPrefix(strings.TrimSpace(e.lines[insertAt-1]), "#") {
			insertAt--
		}
	}
	if insertAt > 0 && strings.TrimSpace(e.lines[insertAt-1]) != "" {
		e.lines = append(e.lines[:insertAt], append([]string{"", line}, e.lines[insertAt:]...)...)
		return
	}
	e.lines = append(e.lines[:insertAt], append([]string{line}, e.lines[insertAt:]...)...)
}

func (e *Editor) firstTableIndex() int {
	if headers := e.Headers(); len(headers) > 0 {
		return headers[0].Index
	}
	return len(e.lines)
}

// dottedAncestorAssignment finds an assignment whose dotted key defines
// tablePath or one of its ancestors, such as `features.multi_agent = true` at
// the root for tablePath [features]. Only the context of the deepest ancestor
// header (or the root) can hold one, because a dotted key in a shallower
// context cannot define a table that a deeper header declares.
func (e *Editor) dottedAncestorAssignment(tablePath []string) (AssignmentInfo, bool) {
	var context []string
	for _, header := range e.Headers() {
		if header.Parsed && !header.IsArray && len(header.Path) > len(context) && len(header.Path) < len(tablePath) && PathHasPrefix(tablePath, header.Path) {
			context = header.Path
		}
	}
	var found AssignmentInfo
	ok := false
	e.WalkAssignments(func(info AssignmentInfo) {
		if ok || !info.StandardContext || !slices.Equal(info.TablePath, context) {
			return
		}
		depth := len(info.TablePath)
		for depth < len(tablePath) && depth < len(info.FullPath)-1 && info.FullPath[depth] == tablePath[depth] {
			depth++
		}
		if depth > len(info.TablePath) {
			found, ok = info, true
		}
	})
	return found, ok
}

func (e *Editor) rangesForExactPath(path []string) []LineRange {
	var ranges []LineRange
	e.WalkAssignments(func(info AssignmentInfo) {
		if slices.Equal(info.FullPath, path) {
			ranges = append(ranges, LineRange{Start: info.Start, End: info.End})
		}
	})
	return ranges
}

// rangesForArrayTablePath returns the blocks of every header at or below path
// when path is stored as [[path]] array tables. Trailing blank and comment
// lines are left in place because they lead the following table.
func (e *Editor) rangesForArrayTablePath(path []string) []LineRange {
	headers := e.Headers()
	found := false
	for _, header := range headers {
		if header.Parsed && header.IsArray && slices.Equal(header.Path, path) {
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	var ranges []LineRange
	for i, header := range headers {
		if !header.Parsed || !PathHasPrefix(header.Path, path) {
			continue
		}
		end := len(e.lines)
		if i+1 < len(headers) {
			end = headers[i+1].Index
		}
		ranges = append(ranges, LineRange{Start: header.Index, End: end - 1})
	}
	ranges = mergeLineRanges(ranges)
	// Lines inside a multiline string body are value content, never trimmable comments.
	outsideMultiline := make([]bool, len(e.lines))
	WalkLinesOutsideMultiline(e.lines, func(i int, _ string, _ StringState) LineWalkResult {
		outsideMultiline[i] = true
		return LineWalkResult{}
	})
	for i := range ranges {
		for ranges[i].End > ranges[i].Start && outsideMultiline[ranges[i].End] {
			line := strings.TrimSpace(e.lines[ranges[i].End])
			if line != "" && !strings.HasPrefix(line, "#") {
				break
			}
			ranges[i].End--
		}
	}
	return ranges
}

func (e *Editor) rangesForNamespace(path []string) []LineRange {
	var ranges []LineRange
	headers := e.Headers()
	for k, header := range headers {
		if !header.Parsed || !PathHasPrefix(header.Path, path) {
			continue
		}
		// The block runs from this header to the line before the next real header
		// (or end of file). Using the multiline-aware header list means a
		// header-looking line inside a string body cannot truncate the block early.
		end := len(e.lines)
		if k+1 < len(headers) {
			end = headers[k+1].Index
		}
		ranges = append(ranges, LineRange{Start: header.Index, End: end - 1})
	}
	e.WalkAssignments(func(info AssignmentInfo) {
		if PathHasPrefix(info.FullPath, path) {
			ranges = append(ranges, LineRange{Start: info.Start, End: info.End})
		}
	})
	return ranges
}

// mutateInlineTablePrefix locates the deepest standard-context inline table
// assignment whose full path is a proper prefix of path, invokes mutate on the
// parsed inline table, and rewrites or removes the assignment when modified.
func (e *Editor) mutateInlineTablePrefix(path []string, mutate func(table map[string]any, rest []string) bool) bool {
	if len(path) < 2 {
		return false
	}
	var target AssignmentInfo
	found := false
	e.WalkAssignments(func(info AssignmentInfo) {
		if !info.StandardContext || len(info.FullPath) == 0 || len(info.FullPath) >= len(path) {
			return
		}
		if !PathHasPrefix(path, info.FullPath) {
			return
		}
		if found && len(info.FullPath) <= len(target.FullPath) {
			return
		}
		target = info
		found = true
	})
	if !found {
		return false
	}
	assignment := strings.Join(e.lines[target.Start:target.End+1], "\n")
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(assignment), &parsed); err != nil {
		return false
	}
	value, ok := ValueAtPath(parsed, target.KeyPath)
	if !ok {
		return false
	}
	table, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if !mutate(table, path[len(target.FullPath):]) {
		return true
	}
	if len(table) == 0 {
		e.lines = replaceLineRange(e.lines, target.Start, target.End+1, nil)
		return true
	}
	e.RewriteAssignment(target.Start, target.End, FormatInlineValue(table))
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
			lines = append(lines, FormatKey(key)+" = "+FormatInlineValue(entryMap[key]))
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
	if len(path) == 0 {
		return false
	}
	if len(path) == 1 {
		if _, exists := table[path[0]]; !exists {
			return false
		}
		delete(table, path[0])
		return true
	}
	next, ok := table[path[0]].(map[string]any)
	if !ok {
		return false
	}
	if !deleteNestedValue(next, path[1:]) {
		return false
	}
	if len(next) == 0 {
		delete(table, path[0])
	}
	return true
}

func replaceLineRange(lines []string, start int, end int, replacement []string) []string {
	out := make([]string, 0, len(lines)-(end-start)+len(replacement))
	out = append(out, lines[:start]...)
	out = append(out, replacement...)
	out = append(out, lines[end:]...)
	return out
}

func mergeLineRanges(ranges []LineRange) []LineRange {
	if len(ranges) == 0 {
		return nil
	}
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].Start == ranges[j].Start {
			return ranges[i].End < ranges[j].End
		}
		return ranges[i].Start < ranges[j].Start
	})
	merged := []LineRange{ranges[0]}
	for _, r := range ranges[1:] {
		last := &merged[len(merged)-1]
		if r.Start <= last.End+1 {
			if r.End > last.End {
				last.End = r.End
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged
}

func collapseConsecutiveBlankLines(lines []string) []string {
	out := make([]string, 0, len(lines))
	previousBlank := false
	for _, line := range lines {
		blank := strings.TrimSpace(line) == ""
		if blank && previousBlank {
			continue
		}
		out = append(out, line)
		previousBlank = blank
	}
	return out
}
