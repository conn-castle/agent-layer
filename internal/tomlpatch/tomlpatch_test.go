package tomlpatch

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/require"
)

func TestMultilineValueEndIndex_TripleQuotedStringInsideArray(t *testing.T) {
	t.Parallel()
	// A bracketed value whose element is a multiline basic string containing an
	// interior quote followed by `]` inside the string body: the array does not
	// end until the standalone `]` on line 3.
	lines := []string{
		`status_line = [ """`,
		` he said "hi]`,
		` """,`,
		`]`,
		`next = "keep"`,
	}
	if got := MultilineValueEndIndex(lines, 0); got != 3 {
		t.Fatalf("MultilineValueEndIndex basic = %d, want 3", got)
	}
	litLines := []string{
		`status_line = [ '''`,
		` it is ]`,
		` ''',`,
		`]`,
	}
	if got := MultilineValueEndIndex(litLines, 0); got != 3 {
		t.Fatalf("MultilineValueEndIndex literal = %d, want 3", got)
	}
}

func TestMultilineValueEndIndex_BracketDepthIgnoresStringsAndComments(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		lines []string
		want  int
	}{
		{
			name:  "escaped quote and bracket inside basic string",
			lines: []string{`x = [`, `  "a\"b]",`, `]`},
			want:  2,
		},
		{
			name:  "comment after opening bracket",
			lines: []string{`x = [ # note`, `  1,`, `]`},
			want:  2,
		},
		{
			name:  "closing bracket inside single-line literal string",
			lines: []string{`x = [ 'a]b', 'c' ]`},
			want:  0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := MultilineValueEndIndex(tt.lines, 0); got != tt.want {
				t.Fatalf("MultilineValueEndIndex = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestParseKeyPath_QuotedSegments(t *testing.T) {
	t.Parallel()
	got, ok := ParseKeyPath(`projects."/tmp/repo\"quote]#\\slash"`)
	if !ok {
		t.Fatal("expected quoted path to parse")
	}
	want := []string{"projects", `/tmp/repo"quote]#\slash`}
	if len(got) != len(want) {
		t.Fatalf("len = %d (%#v), want %d (%#v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("segment %d = %q, want %q; full=%#v", i, got[i], want[i], got)
		}
	}
	if rendered := FormatDottedKeyPath(got); !strings.Contains(rendered, `"`) {
		t.Fatalf("expected rendered path to quote special segment, got %q", rendered)
	}
}

func TestEditorPreamble(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ preamble, tables string }{
		{"", ""},
		{"# comment\n# another", ""},
		{"# comment\nmodel = \"gpt\"\n", "[hooks.state]\nlast = \"keep\"\n"},
		{"notes = \"\"\"\n[hooks.state]\n\"\"\"\nitems = [\n  [\"real\"]\n]\n", "[real]\nkeep = true\n"},
	} {
		editor := NewEditor(tc.preamble)
		if tc.tables != "" {
			editor = NewEditor(tc.preamble + "\n" + tc.tables)
		}
		require.Equal(t, tc.preamble, strings.Join(editor.Preamble(), "\n"))
	}
}

func TestWalkLinesOutsideMultiline_AdvanceAndStop(t *testing.T) {
	t.Parallel()
	lines := []string{
		`first = 1`,
		`skip = [`,
		`  "value"`,
		`]`,
		`text = """`,
		`inside = false`,
		`"""`,
		`last = 2`,
	}
	var visited []int
	WalkLinesOutsideMultiline(lines, func(i int, _ string, _ StringState) LineWalkResult {
		visited = append(visited, i)
		switch i {
		case 1:
			return LineWalkResult{AdvanceTo: 3}
		case 7:
			return LineWalkResult{Stop: true}
		default:
			return LineWalkResult{}
		}
	})

	want := []int{0, 1, 4, 7}
	if len(visited) != len(want) {
		t.Fatalf("visited %#v, want %#v", visited, want)
	}
	for i := range want {
		if visited[i] != want[i] {
			t.Fatalf("visited %#v, want %#v", visited, want)
		}
	}
}

func TestEditorSetAndCommentTableKey(t *testing.T) {
	t.Parallel()
	const other = "\n[other]\nmodel = 1"
	template := NewEditor("[t]\n  model = \"template\" # template note\nstatusline = false")
	for _, tc := range []struct {
		name, input string
		key         string
		value       any // nil comments the key out
		template    *Editor
		after       string
		want        string
	}{
		{"collapses duplicates into template form", "[t]\n# model = \"a\"\nx = 1\nmodel = \"b\" # mine", "model", "new", template, "",
			"[t]\nx = 1\n  model = \"new\" # template note"},
		{"keeps existing form without template", "[t]\n  model = \"a\" # keep", "model", "new", nil, "", "[t]\n  model = \"new\" # keep"},
		{"inserts after a multiline anchor", "[t]\nargs = [\n  \"a\",\n]\nx = 1", "model", "new", nil, "args",
			"[t]\nargs = [\n  \"a\",\n]\nmodel = \"new\"\nx = 1"},
		{"inserts under the header without anchor", "[t]\nx = 1", "model", "new", nil, "missing", "[t]\nmodel = \"new\"\nx = 1"},
		{"ignores text in strings", "[t]\nx = \"\"\"\nmodel = 1\n\"\"\"\nmodel = 2", "model", "new", nil, "", "[t]\nx = \"\"\"\nmodel = 1\n\"\"\"\nmodel = \"new\""},
		{"replaces a whole multiline value", "[t]\nmodel = \"\"\"\na\"\"\"\nx = 1", "model", "new", nil, "", "[t]\nmodel = \"new\"\nx = 1"},
		{"keeps the active comment over an example's", "[t]\n  # model = 1 # example\nmodel = 2 # mine", "model", "new", nil, "", "[t]\nmodel = \"new\" # mine"},
		{"keeps the comment after a multiline value", "[t]\nmodel = [\n  1, # gone\n] # mine", "model", "new", nil, "", "[t]\nmodel = \"new\" # mine"},
		{"comments the active line, not an example", "[t]\n# model = 1 # example\nmodel = 2 # mine", "model", nil, nil, "", "[t]\n# model = 2 # mine"},
		{"comments existing line", "[t]\n  model = \"a\" # keep", "model", nil, nil, "", "[t]\n  # model = \"a\" # keep"},
		{"comments every line of a value", "[t]\nmodel = [\n  1,\n]", "model", nil, nil, "", "[t]\n# model = [\n  # 1,\n# ]"},
		{"inserts commented template line", "[t]\nx = 1", "statusline", nil, template, "x", "[t]\nx = 1\n# statusline = false"},
		{"comments nothing when absent", "[t]\nx = 1", "model", nil, nil, "", "[t]\nx = 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			editor := NewEditor(tc.input + other)
			editor.SetFirstTableKey(tc.template, tc.key, tc.value, tc.after)
			require.Equal(t, tc.want+other, strings.Join(editor.Lines, "\n"))
			require.Equal(t, tc.want, strings.Join(editor.TableLines(editor.Tables()[0]), "\n"))
		})
	}
}

// Rename and delete must handle every form a value can take, keep unrelated
// text byte for byte, and keep user comments.
func TestEditorRenameAndDeleteKey(t *testing.T) {
	t.Parallel()
	const next = "\n# next table\n[next]\nk = 1\n"
	for _, tc := range []struct{ name, input, from, to, want string }{
		{"rename in place", "[a]\n# note\n  old  = [\n  1, # one\n] # tail\n" + next, "a.old", "a.new", "[a]\n# note\n  new  = [\n  1, # one\n] # tail\n" + next},
		{"rename dotted prefix", "[a]\nold.x = 1 # x\nold.y = 2\n", "a.old", "a.new", "[a]\nnew.x = 1 # x\nnew.y = 2\n"},
		{"rename tables", "[a.old] # h\nx = 1\n[[a.old.list]]\ny = 1\n" + next, "a.old", "b", "[b] # h\nx = 1\n[[b.list]]\ny = 1\n" + next},
		{"move with comments and prune parent", "[a] # h\n# note\nold = 'x' # tail\n" + next + "[b]\ny = 1\n", "a.old", "b.new", "# h\n" + next + "[b]\n# note\nnew = 'x' # tail\ny = 1\n"},
		{"move keeps order", "[a]\nold.x = 1\nold.y = 2\nz = 3\n", "a.old", "b", "[a]\nz = 3\n\n[b]\nx = 1\ny = 2\n"},
		{"rename inline", "a = { z = 1.0, old = 'x' } # tail\n", "a.old", "a.new", "a = { z = 1.0, new = 'x' } # tail\n"},
		{"move out of inline", "a = { z = 1.0, old = [1, 2] } # tail\n" + next, "a.old", "next.new", "a = { z = 1.0 } # tail\n\n# next table\n[next]\nnew = [1, 2]\nk = 1\n"},
		{"move into inline", "old = 'x' # why\na = { z = 1.0 }\n", "old", "a.new", "# why\na = { new = 'x', z = 1.0 }\n"},
		{"delete table keeps next comments", "[a]\nx = 1\n\n[a.old]\ny = 1\n# y = 2\n" + next, "a.old", "", "[a]\nx = 1\n\n" + next[1:]},
		{"delete last tables after blank lines", "z = 1\n[a]\nx = 1\n\n\n[a.sub]\ny = 2\n", "a", "", "z = 1\n"},
		{"delete last tables without final newline", "[a]\nx = 1\n\n[a.sub]\ny = 2", "a", "", "\n"},
		{"delete key prunes parents", "[a]\n[a.b]\n# note\nold = 1\n" + next, "a.b.old", "", "# note\n" + next},
		{"delete dotted keys", "a.old.x = 1\na.old.y = 2\na.z = 3 # z\n", "a.old", "", "a.z = 3 # z\n"},
		{"delete inline keeps comments", "a = {\n  # z\n  z = 1.0, # one\n  old = \"},\"\n}\n", "a.old", "", "a = {\n  # z\n  z = 1.0, # one\n}\n"},
		{"delete before comma on next line", "a = { old = [1, 2] # why,\n  , z = 1 }\n", "a.old", "", "a = {  # why,\n  z = 1 }\n"},
		{"delete first inline entry", "a = { old = { b = [1] }, z = 'x' }\n", "a.old.b", "", "a = { z = 'x' }\n"},
		{"delete only inline entry", "a = { old = 1 }\n" + next, "a.old", "", next},
		{"delete absent key", "[a]\nx = 1\n", "a.old", "", "[a]\nx = 1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			editor := NewEditor(tc.input)
			if tc.to == "" {
				editor.DeleteKey(strings.Split(tc.from, "."))
			} else {
				require.NoError(t, editor.RenameKey(strings.Split(tc.from, "."), strings.Split(tc.to, ".")))
			}
			require.Equal(t, tc.want, editor.String())
		})
	}
	for _, input := range []string{
		"from = 1\n", // beneath itself
		"from.to = { a = 1 }\n[from.b]\nk = 1\n",
		"to = { a = 1 }\n[from]\nk = 1\n",
		"[from]\nk = 1\n[to]\nx.a = 1\n", // the header would precede the dotted keys
	} {
		to := []string{"to", "x", "b"}
		if strings.HasPrefix(input, "from") {
			to = []string{"from", "to", "b"}
		}
		editor := NewEditor(input)
		require.Error(t, editor.RenameKey([]string{"from"}, to), input)
		require.Equal(t, input, editor.String())
	}
}

func TestMultilineValueEndIndex_CoversStringsArraysAndTables(t *testing.T) {
	t.Parallel()
	lines := []string{
		`basic = """open`,
		`value with ] bracket still open`,
		`closed""" # done`,
		`literal = '''open`,
		`closed'''`,
		`arr = [`,
		`  "value with ] bracket",`,
		`  "done",`,
		`]`,
		`table = {`,
		`  nested = { key = "}" },`,
		`}`,
	}
	tests := []struct {
		start int
		want  int
	}{
		{start: 0, want: 2},
		{start: 3, want: 4},
		{start: 5, want: 8},
		{start: 9, want: 11},
		{start: 100, want: 100},
	}
	for _, tt := range tests {
		if got := MultilineValueEndIndex(lines, tt.start); got != tt.want {
			t.Fatalf("start %d: got %d, want %d", tt.start, got, tt.want)
		}
	}
	if !containsUnescapedTripleQuote(`a """ close`) {
		t.Fatal("expected unescaped triple quote to be detected")
	}
	if containsUnescapedTripleQuote(`a \""" not-close`) {
		t.Fatal("expected escaped triple quote to be ignored")
	}
	if !containsUnescapedTripleQuote(`a \\""" close`) {
		t.Fatal("expected even backslash parity to leave the triple quote unescaped")
	}
	if containsUnescapedTripleQuote(`a \\\""" not-close`) {
		t.Fatal("expected odd backslash parity to escape the triple quote")
	}
	if !containsUnescapedTripleQuote(`a \""" then """ close`) {
		t.Fatal("expected a later unescaped triple quote to be detected after skipping an escaped one")
	}
}

func TestRenderHelpers(t *testing.T) {
	t.Parallel()
	if got := FormatValue(`a"b`); got != `"a\"b"` {
		t.Fatalf("unexpected string literal %q", got)
	}
	if got := FormatValue(true); got != "true" {
		t.Fatalf("unexpected bool literal %q", got)
	}
	if got := FormatValue(42); got != "42" {
		t.Fatalf("unexpected int literal %q", got)
	}

	output := []string{"root = true"}
	AppendBlock(&output, []string{"", "[x]", "a = 1", ""})
	if got := strings.Join(output, "\n"); got != "root = true\n\n[x]\na = 1" {
		t.Fatalf("unexpected appended block:\n%s", got)
	}
	if got := strings.Join(TrimEmptyLines([]string{"", " a ", ""}), "|"); got != " a " {
		t.Fatalf("unexpected trim-empty result %q", got)
	}
	if got := strings.Join(TrimTrailingEmptyLines([]string{"a", "", ""}), "|"); got != "a" {
		t.Fatalf("unexpected trim-trailing result %q", got)
	}
}

// TestFormatStringUsesTOMLRules proves arbitrary valid UTF-8 round-trips
// through the TOML encoder while malformed UTF-8 is rejected before an editor
// can place it into configuration.
func TestFormatStringUsesTOMLRules(t *testing.T) {
	t.Parallel()
	value := "quotes \" and control \a and unicode λ"
	literal, err := FormatString(value)
	if err != nil {
		t.Fatalf("FormatString: %v", err)
	}
	var decoded struct {
		Value string `toml:"value"`
	}
	if err := toml.Unmarshal([]byte("value = "+literal+"\n"), &decoded); err != nil {
		t.Fatalf("rendered literal does not parse: %v", err)
	}
	if decoded.Value != value {
		t.Fatalf("round trip = %q, want %q", decoded.Value, value)
	}
	if _, err := FormatString(string([]byte{0xff})); err == nil {
		t.Fatal("invalid UTF-8 was accepted")
	}
}

func TestParseHelpers_RejectInvalidKeysAndHeaders(t *testing.T) {
	t.Parallel()
	if _, _, ok := ParseHeader(`[[mcp.servers]] # catalog`); !ok {
		t.Fatal("expected array header with comment to parse")
	}
	if _, _, ok := ParseHeader(`# [ignored]`); ok {
		t.Fatal("expected commented header to be ignored")
	}
	if _, ok := ParseKeyPath(`projects."unterminated`); ok {
		t.Fatal("expected unterminated quoted key to fail")
	}
	if _, ok := ParseKeyPath(`a.`); ok {
		t.Fatal("expected trailing dot to fail")
	}
	if _, ok := ParseKeyPath(`a..b`); ok {
		t.Fatal("expected empty dotted-key segment to fail")
	}
	if _, ok := ParseKeyPath(`'literal.key'.leaf`); !ok {
		t.Fatal("expected literal quoted key path to parse")
	}
	if key, value, ok := ParseKeyValueWithState(`"complex.key" = "value" # note`, `"complex.key"`, StateNone); !ok || key != `"complex.key"` || value != `"value"` {
		t.Fatalf("unexpected parsed key/value key=%q value=%q ok=%v", key, value, ok)
	}
	if _, _, ok := ParseKeyValueWithState(`complex = "value"`, `other`, StateNone); ok {
		t.Fatal("expected mismatched key to fail")
	}
	if got := MultilineValueEndIndex([]string{"not an assignment"}, 0); got != 0 {
		t.Fatalf("non-assignment end index = %d, want 0", got)
	}
	if got := MultilineValueEndIndex([]string{`key = """unterminated`}, 0); got != 0 {
		t.Fatalf("unterminated multiline end index = %d, want 0", got)
	}
	if got := FormatKey(""); got != `""` {
		t.Fatalf("empty TOML key rendered as %q, want quoted empty key", got)
	}
}

func TestScanLineForComment_StateTransitions(t *testing.T) {
	t.Parallel()
	if comment, state := ScanLineForComment(`key = 'value' # note`, StateNone); comment < 0 || state != StateNone {
		t.Fatalf("literal string comment parse = (%d, %v), want comment and none", comment, state)
	}
	if comment, state := ScanLineForComment(`escaped \" # still string`, StateBasic); comment != -1 || state != StateBasic {
		t.Fatalf("basic escaped quote parse = (%d, %v), want no comment and basic", comment, state)
	}
	if comment, state := ScanLineForComment(`done" # note`, StateBasic); comment < 0 || state != StateNone {
		t.Fatalf("basic closing parse = (%d, %v), want comment and none", comment, state)
	}
	if comment, state := ScanLineForComment(`done' # note`, StateLiteral); comment < 0 || state != StateNone {
		t.Fatalf("literal closing parse = (%d, %v), want comment and none", comment, state)
	}
	if _, state := ScanLineForComment(`key = '''open`, StateNone); state != StateMultiLiteral {
		t.Fatalf("expected multiline literal state, got %v", state)
	}
	if comment, state := ScanLineForComment(`close''' # note`, StateMultiLiteral); comment < 0 || state != StateNone {
		t.Fatalf("multiline literal closing parse = (%d, %v), want comment and none", comment, state)
	}
	if comment, state := ScanLineForComment("a\x00\"b\x00\" # note", StateNone); comment != 7 || state != StateNone {
		t.Fatalf("NUL bytes parse = (%d, %v), want (7, none)", comment, state)
	}
}

// TOML allows one or two quotes just inside a multiline closing delimiter, so
// a run of four or five quotes is content followed by the delimiter.
func TestScanLineForComment_MultilineEndsWithExtraQuotes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		line string
		in   StringState
	}{
		{name: "basic one extra quote", line: `x = """say "ok"""" # note`, in: StateNone},
		{name: "basic two extra quotes", line: `x = """say ""ok""""" # note`, in: StateNone},
		{name: "basic only a quote", line: `x = """"""" # note`, in: StateNone},
		{name: "basic continuation", line: `end with "quote"""" # note`, in: StateMultiBasic},
		{name: "basic escaped quote before extra quote", line: `end \""""" # note`, in: StateMultiBasic},
		{name: "literal one extra quote", line: `x = '''it'''' # note`, in: StateNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			comment, state := ScanLineForComment(tt.line, tt.in)
			if state != StateNone {
				t.Fatalf("state = %v, want none", state)
			}
			if comment < 0 || tt.line[comment:] != "# note" {
				t.Fatalf("comment position = %d, want the trailing # note", comment)
			}
		})
	}
}

// groupHeaders joins each table group's headers with "+" and groups with "|".
func groupHeaders(editor *Editor) string {
	var groups []string
	for _, group := range editor.TableGroups() {
		var headers []string
		for _, table := range group {
			headers = append(headers, editor.Lines[table.Start])
		}
		groups = append(groups, strings.Join(headers, "+"))
	}
	return strings.Join(groups, "|")
}

func TestTables_MultilineEndingInQuotesBeforeLaterMultiline(t *testing.T) {
	t.Parallel()
	for _, quote := range []string{`"`, `'`} {
		triple := strings.Repeat(quote, 3)
		content := "[a]\n" +
			"x = " + triple + "Reply " + quote + "ok" + quote + triple + "\n" +
			"y = " + triple + "\n[[fake]]\n" + triple + "\n" +
			"[b]\nk = 1\n"
		var parsed map[string]any
		if err := toml.Unmarshal([]byte(content), &parsed); err != nil {
			t.Fatalf("fixture must be valid TOML: %v\n%s", err, content)
		}

		require.Equal(t, "[a]|[b]", groupHeaders(NewEditor(content)), content)
	}
}

func TestMultilineValueEndIndex_ArrayWithStringEndingInQuotes(t *testing.T) {
	t.Parallel()
	lines := []string{
		`x = [ """say "ok""""`,
		`, """`,
		`]`,
		`""" ]`,
		`next = 1`,
	}
	if got := MultilineValueEndIndex(lines, 0); got != 3 {
		t.Fatalf("MultilineValueEndIndex = %d, want 3", got)
	}
}

func TestRenderHelpers_FallbackBranches(t *testing.T) {
	t.Parallel()
	if got := BuildKeyLine(KeyLine{Indent: "\t"}, "debug", "true", true); got != "\t# debug = true" {
		t.Fatalf("unexpected commented key line %q", got)
	}
	if got := EnsureCommented("  # already = true"); got != "  # already = true" {
		t.Fatalf("already-commented line changed to %q", got)
	}
	var output []string
	AppendBlock(&output, []string{"", ""})
	if len(output) != 0 {
		t.Fatalf("empty block should not append, got %#v", output)
	}
	if got := FormatValue(1.25); got != "1.25" {
		t.Fatalf("unexpected fallback literal %q", got)
	}
}

func TestEditorTableGroups(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		headers []string
		want    string
	}{
		{"nested headers join the latest element", []string{
			"[[mcp.servers]]", "[mcp.servers.headers]", "[[mcp.servers]]", `[ mcp . servers . "headers" ]`,
			"[warnings]", "[mcp.servers.env]", "[[mcp.servers.extra]]", "[mcp]", "[mcp.servers_extra]",
		}, `[[mcp.servers]]+[mcp.servers.headers]|[[mcp.servers]]+[ mcp . servers . "headers" ]+[mcp.servers.env]+[[mcp.servers.extra]]|[warnings]|[mcp]|[mcp.servers_extra]`},
		{"NUL in a segment is not a separator", []string{
			`[[extra."a\u0000b"]]`, "[[extra.a.b]]", `[extra."a\u0000b".meta]`, "[extra.a.b.meta]",
		}, `[[extra."a\u0000b"]]+[extra."a\u0000b".meta]|[[extra.a.b]]+[extra.a.b.meta]`},
		{"no tables", nil, ""},
	} {
		require.Equal(t, tc.want, groupHeaders(&Editor{Lines: tc.headers}), tc.name)
	}
}

func TestParseKeyPath_RejectsInvalid(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"", `"bad\q"`} {
		if _, ok := ParseKeyPath(path); ok {
			t.Fatalf("expected key path %q to fail", path)
		}
	}
}

func TestParseHeader_ValidHeaders(t *testing.T) {
	t.Parallel()
	tests := []struct {
		line    string
		name    string
		isArray bool
		ok      bool
	}{
		{"[section]", "section", false, true},
		{"[[array]]", "array", true, true},
		{"[[dotted.array]]", "dotted.array", true, true},
		{"  [indented]  ", "indented", false, true},
		{"[dotted.name] # with comment", "dotted.name", false, true},
		{"", "", false, false},
		{"key = value", "", false, false},
	}
	for _, tt := range tests {
		name, isArray, ok := ParseHeader(tt.line)
		if name != tt.name || isArray != tt.isArray || ok != tt.ok {
			t.Fatalf("ParseHeader(%q) = (%q, %v, %v), want (%q, %v, %v)", tt.line, name, isArray, ok, tt.name, tt.isArray, tt.ok)
		}
	}
}

func TestKeyLineHelpers_SkipMultilineStringContent(t *testing.T) {
	t.Parallel()
	lines := []string{
		"[section]",
		`description = """`,
		`key = "fake"`,
		`"""`,
		`key = "real"`,
	}
	if got, ok := FindKeyLine(lines, "key"); !ok || got.Raw != `key = "real"` {
		t.Fatalf("FindKeyLine = (%q, %v), want the line after the multiline string", got.Raw, ok)
	}
	if _, ok := FindKeyLine(lines, "missing"); ok {
		t.Fatal("expected missing key to be absent")
	}
	for _, quote := range []string{`"""`, `'''`} {
		serverLines := []string{"[[mcp.servers]]", "description = " + quote, `id = "fake-id"`, quote, `# id = "commented"`, `id = "real-id"`}
		if got := ExtractBlockKeyValue(serverLines, "id"); got != "real-id" {
			t.Fatalf("ExtractBlockKeyValue with %s string = %q, want real-id", quote, got)
		}
	}
	if got := ExtractBlockKeyValue([]string{"[[mcp.servers]]", `id = "test"`}, "transport"); got != "" {
		t.Fatalf("ExtractBlockKeyValue for missing key = %q, want empty", got)
	}
	if _, _, ok := ParseKeyValueWithState(`id "x"`, "id", StateNone); ok {
		t.Fatal("expected assignment without = to fail")
	}
}

func TestKeyLineRendering_PreservesIndentAndComments(t *testing.T) {
	t.Parallel()
	if got := BuildKeyLine(KeyLine{Indent: "  ", InlineComment: "# note"}, "model", `"x"`, true); got != `  # model = "x" # note` {
		t.Fatalf("BuildKeyLine = %q", got)
	}
	if got := EnsureCommented("\tmodel = \"x\""); got != "\t# model = \"x\"" {
		t.Fatalf("EnsureCommented = %q", got)
	}
}

func TestEditorRemoveTableKeys(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		key   string
		lines []string
		want  []string
	}{
		{
			name:  "preserves commented key",
			key:   "headers",
			lines: []string{"[[mcp.servers]]", `# headers = { old = "commented" }`, `headers = { new = "active" }`},
			want:  []string{"[[mcp.servers]]", `# headers = { old = "commented" }`},
		},
		{
			name:  "noop when key absent",
			key:   "headers",
			lines: []string{"[[mcp.servers]]", `id = "test"`},
			want:  []string{"[[mcp.servers]]", `id = "test"`},
		},
		{
			name:  "single-line array",
			key:   "args",
			lines: []string{"[[mcp.servers]]", `args = ["-y", "pkg@1.0"]`, `command = "keep"`},
			want:  []string{"[[mcp.servers]]", `command = "keep"`},
		},
		{
			name:  "inline table and quoted dotted keys",
			key:   "headers",
			lines: []string{"[[mcp.servers]]", "headers = {", `  "Authorization" = "old",`, "}", `"headers"."Content-Type" = "json"`, `# headers.Keep = "commented"`},
			want:  []string{"[[mcp.servers]]", `# headers.Keep = "commented"`},
		},
		{
			name:  "triple-quoted string inside an array",
			key:   "args",
			lines: []string{"[[mcp.servers]]", `args = [ """`, ` he said "hi]`, ` """,`, "]", "enabled = true"},
			want:  []string{"[[mcp.servers]]", "enabled = true"},
		},
		{
			name:  "escaped triple quote inside multiline string",
			key:   "command",
			lines: []string{"[[mcp.servers]]", `id = "test"`, `command = """`, `path with \""" embedded`, `still going`, `"""`, `enabled = true`},
			want:  []string{"[[mcp.servers]]", `id = "test"`, `enabled = true`},
		},
	}
	for _, tt := range tests {
		// The same key in the next table must survive.
		next := []string{"[next]", tt.key + " = 1"}
		editor := &Editor{Lines: slices.Concat(tt.lines, next)}
		table := editor.Tables()[0]
		editor.RemoveTableKeys(&table, tt.key)
		require.Equal(t, slices.Concat(tt.want, next), editor.Lines, tt.name)
		require.Equal(t, tt.want, editor.TableLines(table), tt.name)
	}
}

func TestScanLineForComment_MultilineStrings(t *testing.T) {
	t.Parallel()
	tests := []struct {
		line        string
		in          StringState
		wantComment int
		wantState   StringState
	}{
		{`key = """start`, StateNone, -1, StateMultiBasic},
		{`middle # not a comment`, StateMultiBasic, -1, StateMultiBasic},
		{`escape \" here`, StateMultiBasic, -1, StateMultiBasic},
		{`end"""`, StateMultiBasic, -1, StateNone},
		{`middle # not a comment`, StateMultiLiteral, -1, StateMultiLiteral},
		{`end'''`, StateMultiLiteral, -1, StateNone},
		{`key = "value \" more"`, StateNone, -1, StateNone},
		{`key = "value`, StateNone, -1, StateBasic},
		{`key = 'value`, StateNone, -1, StateLiteral},
		{`key = "value" # comment`, StateNone, 14, StateNone},
	}
	for _, tt := range tests {
		comment, state := ScanLineForComment(tt.line, tt.in)
		if comment != tt.wantComment || state != tt.wantState {
			t.Fatalf("ScanLineForComment(%q, %v) = (%d, %v), want (%d, %v)", tt.line, tt.in, comment, state, tt.wantComment, tt.wantState)
		}
	}
}

func TestRenderHelpers_WhitespaceOnlyLines(t *testing.T) {
	t.Parallel()
	output := []string{"[section]"}
	AppendBlock(&output, []string{"", "  ", ""})
	if len(output) != 1 {
		t.Fatalf("AppendBlock of whitespace-only block = %#v, want unchanged output", output)
	}
	if got := TrimTrailingEmptyLines([]string{"a", "", "  "}); len(got) != 1 || got[0] != "a" {
		t.Fatalf("TrimTrailingEmptyLines = %#v, want [a]", got)
	}
}

func TestActiveKeys(t *testing.T) {
	t.Parallel()
	lines := []string{`[warnings."a=b"]`, "# features.apps = true"}
	require.False(t, HasAnyActiveKey(lines))
	lines = append(lines, `notes = """`, "features.hidden = true", `"""`, "features.apps = false")
	require.True(t, HasActiveKey(lines, "features.apps"))
	require.False(t, HasActiveKey(lines, "features.hidden"))
	require.False(t, HasActiveKey(lines, "features"))
	require.False(t, HasActiveKey(lines, ""))
	require.True(t, HasAnyActiveKey(lines, "features"))
	require.False(t, HasAnyActiveKey([]string{"features = { apps = true }"}, "features"))
	require.True(t, HasAnyActiveKey([]string{`"features"."a=b" = true`}, "features"))
	for _, key := range []string{`"custom=key"`, `'custom=key'`, `""`, `a."b=c"`} {
		assignment := []string{key + ` = "x=y"`}
		require.True(t, HasAnyActiveKey(assignment), key)
		require.True(t, HasActiveKey(assignment, key), key)
	}
}

func TestFormatValueComposite(t *testing.T) {
	t.Parallel()
	ts := time.Date(1979, 5, 27, 7, 32, 0, 0, time.UTC)
	got := FormatValue(map[string]any{
		"enabled": true, "limit": int64(3), "count": 2, "ratio": 1.5, "whole": 1.0,
		"names": []any{"one", "two"}, "tags": []string{"a"},
		"ansi": "\x1b[32m\a\v\x7f", "ts": ts,
		"ldt": toml.LocalDateTime{LocalDate: toml.LocalDate{Year: 2026, Month: 12, Day: 26}, LocalTime: toml.LocalTime{Hour: 8, Minute: 30}},
		"ld":  toml.LocalDate{Year: 2026, Month: 12, Day: 26},
		"lt":  toml.LocalTime{Hour: 8, Minute: 30, Second: 5},
	})
	require.Equal(t, `{ ansi = "\u001b[32m\u0007\u000b\u007f", count = 2, enabled = true, ld = 2026-12-26, ldt = 2026-12-26T08:30:00, limit = 3, lt = 08:30:05, names = ["one", "two"], ratio = 1.5, tags = ["a"], ts = 1979-05-27T07:32:00Z, whole = 1.0 }`, got)
	var decoded map[string]any
	require.NoError(t, toml.Unmarshal([]byte("v = "+got+"\n"), &decoded))
	inner := decoded["v"].(map[string]any)
	require.Equal(t, float64(1.0), inner["whole"])
	require.Equal(t, "\x1b[32m\a\v\x7f", inner["ansi"])
	require.Equal(t, ts, inner["ts"])
	require.Equal(t, "nan", FormatValue(math.NaN()))
	require.Equal(t, "inf", FormatValue(math.Inf(1)))
	require.Equal(t, "-inf", FormatValue(math.Inf(-1)))
}

func TestEditorSetPathValue(t *testing.T) {
	t.Parallel()
	const hooks = "# hooks settings\n# kept with the table\n[hooks]\nx = 1\n"
	const preamble = "# file preamble\n\n"
	const notes = "notes = \"\"\"\n[tui]\nstatus_line = [\"from-string\"]\n\"\"\"\n"
	const model = "model = \"gpt-5\"\n"
	const status = "[tui]\nstatus_line = [\"new\"]\n"
	for _, tc := range []struct {
		name, input string
		path        []string
		value       any
		want        string
	}{
		{"root comment", `model = "old" # keep`, []string{"model"}, "gpt-5", "model = \"gpt-5\" # keep\n"},
		{"table comment", "[tui]\nstatus_line = [\"old\"] # keep", []string{"tui", "status_line"}, []string{"new"}, "[tui]\nstatus_line = [\"new\"] # keep\n"},
		{"multiline value comment", "[tui]\nstatus_line = [\n  \"old\", # gone\n] # keep", []string{"tui", "status_line"}, []string{"new"}, "[tui]\nstatus_line = [\"new\"] # keep\n"},
		{"unclosed value", "model = [1 # gone", []string{"model"}, "gpt-5", model},
		{"quoted equals", `"custom=key" = "old" # keep`, []string{"custom=key"}, "new", "\"custom=key\" = \"new\" # keep\n"},
		{"duplicate", "model = \"a\"\nmodel = \"b\"\n" + hooks, []string{"model"}, "gpt-5", model + hooks},
		{"attached comments", hooks, []string{"model"}, "gpt-5", model + hooks},
		{"file preamble", preamble + hooks, []string{"model"}, "gpt-5", preamble + model + hooks},
		{"terminal comment", "# end", []string{"model"}, "gpt-5", "# end\n\n" + model},
		{"root after string", notes + hooks, []string{"model"}, "gpt-5", notes + "\n" + model + hooks},
		{"table after string", notes, []string{"tui", "status_line"}, []string{"new"}, notes + "\n" + status},
		{"new table", hooks, []string{"tui", "status_line"}, []string{"new"}, hooks + "\n" + status},
		{"root inline", "  features = { apps = true, custom = true } # keep", []string{"features", "apps"}, false,
			"  features = { apps = false, custom = true } # keep\n"},
		{"nested inline", "[compat]\nclaude = { agents = true, skills = true } # note", []string{"compat", "claude", "agents"}, false,
			"[compat]\nclaude = { agents = false, skills = true } # note\n"},
		{"CRLF inline", "[compat]\r\nclaude = { agents = true } # note\r\n", []string{"compat", "claude", "skills"}, true,
			"[compat]\r\nclaude = { agents = true, skills = true } # note\r\n"},
		{"nested inline preserves float and datetime", "[features]\ncode_mode = { ratio = 1.0, created = 1979-05-27T07:32:00Z, enabled = true }",
			[]string{"features", "code_mode", "direct_only_tool_namespaces"}, []string{"mcp__agent_layer"},
			"[features]\ncode_mode = { created = 1979-05-27T07:32:00Z, direct_only_tool_namespaces = [\"mcp__agent_layer\"], enabled = true, ratio = 1.0 }\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			editor := NewEditor(tc.input)
			editor.SetPathValue(tc.path, tc.value)
			require.Equal(t, tc.want, editor.Render())
			var parsed map[string]any
			require.NoError(t, toml.Unmarshal([]byte(editor.Render()), &parsed))
		})
	}
}

func TestEditorSetSectionKeyAndEdgeCases(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		input   string
		section []string
		key     string
		value   any
		wantOK  bool
		want    string
	}{
		{
			name:    "preserves commented example and active comment in quoted section",
			input:   "[compat.\"claude\"]\n# agents = false # example\n  agents = true # active note\n",
			section: []string{"compat", "claude"}, key: "agents", value: false, wantOK: true,
			want: "[compat.\"claude\"]\n# agents = false # example\n  agents = false # active note\n",
		},
		{
			name:    "uncomments commented example when no active key",
			input:   "[compat.claude]\n  # agents = true # local policy\n",
			section: []string{"compat", "claude"}, key: "agents", value: false, wantOK: true,
			want: "[compat.claude]\n  agents = false # local policy\n",
		},
		{
			name:    "replaces multiline active value without orphans",
			input:   "[section]\nitems = [\n  \"a\",\n  \"b\",\n]\nkeep = true\n",
			section: []string{"section"}, key: "items", value: []string{"c"}, wantOK: true,
			want: "[section]\nitems = [\"c\"]\nkeep = true\n",
		},
		{
			name:    "quotes non-bare key segment",
			input:   "[section]\n# \"my=key\" = \"old\" # note\n",
			section: []string{"section"}, key: "my=key", value: "new", wantOK: true,
			want: "[section]\n\"my=key\" = \"new\" # note\n",
		},
		{
			name:  "missing section returns false",
			input: "[other]\na = 1\n", section: []string{"missing"}, key: "k", value: true, wantOK: false, want: "[other]\na = 1\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			editor := NewEditor(tc.input)
			require.Equal(t, tc.wantOK, editor.SetSectionKey(tc.section, tc.key, tc.value))
			require.Equal(t, tc.want, strings.Join(editor.Lines, "\n"))
		})
	}

	// Render collapses blank lines outside multiline strings but keeps them inside string bodies.
	multiline := "developer_instructions = \"\"\"\nPara 1\n\n\nPara 2\n\"\"\"\n\n\n[other]\nk = 1\n"
	require.Equal(t, "developer_instructions = \"\"\"\nPara 1\n\n\nPara 2\n\"\"\"\n\n[other]\nk = 1\n", NewEditor(multiline).Render())

	// Path lookups and HasRootAssignment ignore assignments under unparsable headers.
	unparsable := "[\"bad\\q\"]\nmodel = \"inner\"\nhooks = 1\n"
	ed := NewEditor(unparsable)
	require.False(t, ed.HasRootAssignment("hooks"))
	ed.SetPathValue([]string{"model"}, "root-model")
	require.Equal(t, "model = \"root-model\"\n"+unparsable, ed.Render())

	// RemoveRanges does not mutate caller's slice.
	callerRanges := []LineRange{{Start: 2, End: 2}, {Start: 0, End: 0}}
	ed2 := NewEditor("a\nb\nc")
	ed2.RemoveRanges(callerRanges)
	require.Equal(t, []LineRange{{Start: 2, End: 2}, {Start: 0, End: 0}}, callerRanges)
	require.Equal(t, "b\n", ed2.Render())
}

func TestEditorRemovePath(t *testing.T) {
	t.Parallel()
	const other = "[other]\nk = 1\n"
	editor := NewEditor("features = { apps = false }\n" + other)
	editor.RemovePath([]string{"features", "apps"})
	require.Equal(t, other, editor.Render())

	unchanged := "features = {  custom = true  }\n\n" + other
	editor = NewEditor(unchanged)
	editor.RemovePath([]string{"features", "apps"})
	require.Equal(t, unchanged, editor.String())
}

func TestEditorRemoveNamespace(t *testing.T) {
	t.Parallel()
	const notes = `developer_instructions = """Always end with "Done.""""

[profiles.review]
notes = """
[mcp_servers.example]
command = "demo"
"""
`
	const other = "[unrelated]\nmcp_servers = \"not-root\"\n"
	const stale = "[mcp_servers.old]\ncommand = \"old-tool\"\n\n"
	for _, tc := range []struct{ input, want string }{
		{notes + "\n" + stale + other, notes + "\n" + other},
		{"mcp_servers = { inline = { command = \"old\" } }\nmcp_servers.dotted.command = \"old\"\n\n" + stale + other, "\n" + other},
	} {
		editor := NewEditor(tc.input)
		editor.RemoveNamespace([]string{"mcp_servers"})
		require.Equal(t, tc.want, editor.Render())
		var parsed map[string]any
		require.NoError(t, toml.Unmarshal([]byte(editor.Render()), &parsed))
	}
}

func TestEditorArrayTableReplacement(t *testing.T) {
	t.Parallel()
	const other = "[other]\nk = 1\nnotes = \"\"\"\n[[x.y.fake]]\n\"\"\"\n"
	const existing = `[[x.y]]
name = "a"
[[x.y.z]]
old = true
[[x.y]]
name = "b"
script = '''
echo hi
# done'''
` + other + `[x.y.extra]
old = true
# trailing note
`
	for _, tc := range []struct {
		name  string
		value any
		want  string
	}{
		{"array tables", []any{
			map[string]any{"name": "c", "quoted key": map[string]any{"enabled": true}, "z": []any{map[string]any{"new": true}}},
			map[string]any{"name": "d"},
		}, `[[x.y]]
name = "c"
"quoted key" = { enabled = true }
z = [{ new = true }]
[[x.y]]
name = "d"`},
		{"empty array", []any{}, "x.y = []"},
		{"scalar array", []any{"c", "d"}, `x.y = ["c", "d"]`},
		{"scalar", "c", `x.y = "c"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			editor := NewEditor(existing)
			editor.SetPathValue([]string{"x", "y"}, tc.value)
			out := editor.Render()
			require.Equal(t, tc.want+"\n"+other+"# trailing note\n", out)
			var parsed map[string]any
			require.NoError(t, toml.Unmarshal([]byte(out), &parsed))
			require.Equal(t, map[string]any{"y": tc.value}, parsed["x"])
		})
	}
}
