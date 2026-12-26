package tomlpatch

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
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

func TestRemoveKeyFromBlock_TripleQuotedArrayValueNotCorrupted(t *testing.T) {
	t.Parallel()
	block := &Block{Name: "tui", Lines: []string{
		"[tui]",
		`status_line = [ """`,
		` he said "hi]`,
		` """,`,
		`]`,
		`notifications = true`,
	}}
	RemoveKeyFromBlock(block, "status_line")
	got := strings.Join(block.Lines, "\n")
	for _, leftover := range []string{"status_line", `"""`, "he said"} {
		if strings.Contains(got, leftover) {
			t.Fatalf("expected multiline status_line fully removed, leftover %q in:\n%s", leftover, got)
		}
	}
	if !strings.Contains(got, "notifications = true") {
		t.Fatalf("expected sibling key preserved, got:\n%s", got)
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

func TestRemoveKeyFromBlock_RemovesMultilineAndQuotedDottedPrefix(t *testing.T) {
	t.Parallel()
	block := &Block{
		Name: "root",
		Lines: []string{
			"[root]",
			`headers = {`,
			`  "Authorization" = "old",`,
			`}`,
			`"headers"."Content-Type" = "application/json"`,
			`# headers.Keep = "commented"`,
			`other = true`,
		},
	}

	RemoveKeyFromBlock(block, "headers")

	got := strings.Join(block.Lines, "\n")
	if strings.Contains(got, "Authorization") || strings.Contains(got, "Content-Type") {
		t.Fatalf("expected active headers entries removed, got:\n%s", got)
	}
	if !strings.Contains(got, "# headers.Keep") {
		t.Fatalf("expected commented header to remain, got:\n%s", got)
	}
	if !strings.Contains(got, "other = true") {
		t.Fatalf("expected unrelated key to remain, got:\n%s", got)
	}
}

func TestParseDocument_PreservesCommentsAndRootBeforeTables(t *testing.T) {
	t.Parallel()
	content := "# preamble\nmodel = \"gpt\"\n\n[hooks.state]\nlast = \"keep\"\n"

	doc := ParseDocument(content)

	if len(doc.Preamble) < 2 || doc.Preamble[0] != "# preamble" || doc.Preamble[1] != `model = "gpt"` {
		t.Fatalf("unexpected preamble: %#v", doc.Preamble)
	}
	block := doc.Sections["hooks.state"]
	if block == nil {
		t.Fatalf("expected hooks.state section in %#v", doc.Sections)
	}
	if strings.Join(block.Lines, "\n") != "[hooks.state]\nlast = \"keep\"\n" {
		t.Fatalf("unexpected hooks.state block: %#v", block.Lines)
	}
}

func TestParseDocument_IgnoresHeadersInsideMultilineStrings(t *testing.T) {
	t.Parallel()
	content := "notes = \"\"\"\n[hooks.state]\nlast = \"x\"\n\"\"\"\n\n[real]\nkeep = true\n"

	doc := ParseDocument(content)

	if _, embedded := doc.Sections["hooks.state"]; embedded {
		t.Fatalf("header-looking line inside a multiline string must not become a section: %#v", doc.Sections)
	}
	if doc.Sections["real"] == nil {
		t.Fatalf("expected real section, got %#v", doc.Sections)
	}
	joinedPreamble := strings.Join(doc.Preamble, "\n")
	if !strings.Contains(joinedPreamble, "[hooks.state]") || !strings.Contains(joinedPreamble, `last = "x"`) {
		t.Fatalf("expected multiline string body kept intact, got:\n%s", joinedPreamble)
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

func TestBlockMutationHelpers_PreserveCommentsAndOrdering(t *testing.T) {
	t.Parallel()
	block := &Block{
		Name: "agents.codex",
		Lines: []string{
			"[agents.codex]",
			`enabled = true`,
			`# model = "old"`,
			`model = "old" # keep note`,
			`reasoning_effort = "low"`,
		},
	}
	template := &Block{
		Name: "agents.codex",
		Lines: []string{
			"[agents.codex]",
			`  model = "template" # template note`,
			`statusline = false`,
		},
	}

	if got := ExtractBlockKeyValue(block.Lines, "model"); got != "old" {
		t.Fatalf("expected active model value, got %q", got)
	}
	SetKeyValue(block, template, "model", `"gpt-5"`, "enabled")
	if strings.Count(strings.Join(block.Lines, "\n"), "model") != 1 {
		t.Fatalf("expected duplicate model lines collapsed, got %#v", block.Lines)
	}
	if got := block.Lines[2]; got != `  model = "gpt-5" # template note` {
		t.Fatalf("expected template indent/comment preserved, got %q", got)
	}

	SetCommentedKeyLine(block, template, "statusline", "model")
	if got := block.Lines[3]; got != `# statusline = false` {
		t.Fatalf("expected statusline inserted after model as commented template line, got %q", got)
	}

	ReplaceOrInsertLine(block, "reasoning_effort", `reasoning_effort = "high"`, "model")
	if got := block.Lines[4]; got != `reasoning_effort = "high"` {
		t.Fatalf("expected existing reasoning line replaced in place, got %#v", block.Lines)
	}
	if got := FindInsertIndex(block.Lines, "missing"); got != 1 {
		t.Fatalf("expected missing anchor to insert after header, got %d", got)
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

func TestRenderAndCloneHelpers_DoNotAliasInputs(t *testing.T) {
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

	if CloneLines(nil) != nil {
		t.Fatal("expected nil line clone to remain nil")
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

func TestParseDocument_MultilineEndingInQuotesBeforeLaterMultiline(t *testing.T) {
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

		doc := ParseDocument(content)

		if strings.Join(doc.Order, ",") != "a,b" {
			t.Fatalf("quote %s: Order = %v, want [a b]\n%s", quote, doc.Order, content)
		}
		if len(doc.Arrays) != 0 {
			t.Fatalf("quote %s: header inside later string became an array table: %#v", quote, doc.Arrays)
		}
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

func TestMutationHelpers_FallbackBranches(t *testing.T) {
	t.Parallel()
	block := &Block{Name: "root", Lines: []string{"[root]", "enabled = true"}}

	SetKeyValue(block, nil, "model", `"gpt"`, "enabled")
	if got := strings.Join(block.Lines, "\n"); !strings.Contains(got, "enabled = true\nmodel = \"gpt\"") {
		t.Fatalf("expected model inserted after enabled, got:\n%s", got)
	}
	SetCommentedKeyLine(block, nil, "model", "")
	if got := block.Lines[2]; got != `# model = "gpt"` {
		t.Fatalf("expected existing model commented, got %q", got)
	}
	if got := BuildKeyLine(KeyLine{Indent: "\t"}, "debug", "true", true); got != "\t# debug = true" {
		t.Fatalf("unexpected commented key line %q", got)
	}
	if got := EnsureCommented("  # already = true"); got != "  # already = true" {
		t.Fatalf("already-commented line changed to %q", got)
	}
	if got := FindInsertIndex(nil, "enabled"); got != 0 {
		t.Fatalf("empty insert index = %d, want 0", got)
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

func TestParseDocument_AttachesNestedHeadersToOwningArrayElement(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`[[mcp.servers]]`,
		`id = "alpha"`,
		`[mcp.servers.headers]`,
		`Authorization = "alpha"`,
		``,
		`[[mcp.servers]]`,
		`id = "beta"`,
		`[ mcp . servers . "headers" ]`,
		`Authorization = "beta"`,
		``,
		`[warnings]`,
		`enabled = true`,
		``,
		`[mcp.servers.env]`,
		`TOKEN = "beta"`,
		`[[mcp.servers.extra]]`,
		`name = "nested"`,
		``,
		`[mcp]`,
		`enabled = true`,
		`[mcp.servers_extra]`,
		`enabled = false`,
	}, "\n")

	doc := ParseDocument(content)

	servers := doc.Arrays["mcp.servers"]
	if len(servers) != 2 {
		t.Fatalf("expected two mcp.servers elements, got %#v", servers)
	}
	subTableText := func(block *Block) []string {
		var out []string
		for _, subTable := range block.SubTables {
			out = append(out, strings.TrimSpace(strings.Join(subTable.Lines, "\n")))
		}
		return out
	}
	if got := subTableText(servers[0]); len(got) != 1 || got[0] != "[mcp.servers.headers]\nAuthorization = \"alpha\"" {
		t.Fatalf("unexpected alpha sub-tables: %#v", got)
	}
	want := []string{
		"[ mcp . servers . \"headers\" ]\nAuthorization = \"beta\"",
		"[mcp.servers.env]\nTOKEN = \"beta\"",
		"[[mcp.servers.extra]]\nname = \"nested\"",
	}
	if got := subTableText(servers[1]); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("unexpected beta sub-tables: %#v", got)
	}
	if len(doc.Arrays) != 1 {
		t.Fatalf("nested array-of-tables must not become a top-level array: %#v", doc.Arrays)
	}
	if len(doc.Sections) != 3 || doc.Sections["mcp"] == nil || doc.Sections["mcp.servers_extra"] == nil || doc.Sections["warnings"] == nil {
		t.Fatalf("expected only ordinary top-level sections: %#v", doc.Sections)
	}
	if strings.Join(doc.Order, ",") != "warnings,mcp,mcp.servers_extra" {
		t.Fatalf("nested headers must not become top-level sections, order: %#v", doc.Order)
	}
}

func TestParseDocument_ArrayPathsWithNULKeepOwnDescendants(t *testing.T) {
	t.Parallel()
	content := `[[extra."a\u0000b"]]
id = "quoted-first"
[[extra.a.b]]
id = "dotted-first"
[[extra."a\u0000b"]]
id = "quoted-last"
[[extra.a.b]]
id = "dotted-last"
[extra."a\u0000b".meta]
owner = "quoted-last"
[extra.a.b.meta]
owner = "dotted-last"
`
	doc := ParseDocument(content)
	for _, tt := range []struct {
		name string
		body string
	}{
		{name: `extra."a\u0000b"`, body: `owner = "quoted-last"`},
		{name: "extra.a.b", body: `owner = "dotted-last"`},
	} {
		blocks := doc.Arrays[tt.name]
		if len(blocks) != 2 {
			t.Fatalf("expected two %s elements, got %#v", tt.name, blocks)
		}
		if len(blocks[0].SubTables) != 0 || len(blocks[1].SubTables) != 1 {
			t.Fatalf("descendant must belong only to the latest %s element: %#v", tt.name, blocks)
		}
		subTable := blocks[1].SubTables[0]
		if subTable.Name != tt.name+".meta" || strings.TrimSpace(strings.Join(subTable.Lines[1:], "\n")) != tt.body {
			t.Fatalf("wrong descendant for %s: %#v", tt.name, subTable)
		}
	}
}

func TestParseDocument_DuplicateSectionsAndArrays(t *testing.T) {
	t.Parallel()
	doc := ParseDocument("[a]\nfirst = true\n\n[a]\nsecond = true\n\n[[mcp.servers]]\nid = \"one\"\n\n[[mcp.servers]]\nid = \"two\"\n")

	if got := strings.Join(doc.Sections["a"].Lines, "\n"); strings.Contains(got, "second") {
		t.Fatalf("expected first duplicate section to win, got:\n%s", got)
	}
	if len(doc.Arrays["mcp.servers"]) != 2 {
		t.Fatalf("expected two array blocks, got %#v", doc.Arrays["mcp.servers"])
	}
	if len(doc.Order) != 1 || doc.Order[0] != "a" {
		t.Fatalf("unexpected section order %#v", doc.Order)
	}
	if _, ok := ParseKeyPath(""); ok {
		t.Fatal("expected empty key path to fail")
	}
	if _, ok := ParseKeyPath(`"bad\q"`); ok {
		t.Fatal("expected invalid basic-string escape in key path to fail")
	}
}

func TestParseDocument_EmptyAndPreambleOnly(t *testing.T) {
	t.Parallel()
	if doc := ParseDocument(""); len(doc.Sections) != 0 || len(doc.Arrays) != 0 || len(doc.Order) != 0 {
		t.Fatalf("empty content parsed to %#v, want no tables", doc)
	}
	doc := ParseDocument("# preamble comment\n# another line")
	if len(doc.Preamble) != 2 || doc.Preamble[0] != "# preamble comment" || len(doc.Sections) != 0 {
		t.Fatalf("preamble-only content parsed to %#v", doc)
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
	if got := FindInsertIndex(lines, "key"); got != 5 {
		t.Fatalf("FindInsertIndex after real key = %d, want 5", got)
	}
	if got := FindInsertIndex([]string{"[section]", `description = """`, `after = "fake"`, `"""`}, "after"); got != 1 {
		t.Fatalf("FindInsertIndex for anchor inside multiline string = %d, want 1", got)
	}
	if got := FindInsertIndex(lines, ""); got != 1 {
		t.Fatalf("FindInsertIndex without anchor = %d, want 1", got)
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

	block := &Block{Name: "section", Lines: CloneLines(lines)}
	ReplaceOrInsertLine(block, "key", `key = "new"`, "")
	want := []string{"[section]", `description = """`, `key = "fake"`, `"""`, `key = "new"`}
	if strings.Join(block.Lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ReplaceOrInsertLine lines = %#v, want %#v", block.Lines, want)
	}
}

func TestKeyLineRendering_PreservesIndentAndComments(t *testing.T) {
	t.Parallel()
	block := &Block{Name: "agents.claude", Lines: []string{"[agents.claude]", "  enabled = false # keep"}}
	SetKeyValue(block, nil, "enabled", "true", "")
	if got := block.Lines[1]; got != "  enabled = true # keep" {
		t.Fatalf("SetKeyValue without template = %q, want existing indent and comment kept", got)
	}
	if got := BuildKeyLine(KeyLine{Indent: "  ", InlineComment: "# note"}, "model", `"x"`, true); got != `  # model = "x" # note` {
		t.Fatalf("BuildKeyLine = %q", got)
	}
	if got := EnsureCommented("\tmodel = \"x\""); got != "\t# model = \"x\"" {
		t.Fatalf("EnsureCommented = %q", got)
	}
}

func TestRemoveKeyFromBlock_KeepsCommentsAndOtherKeys(t *testing.T) {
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
			name:  "escaped triple quote inside multiline string",
			key:   "command",
			lines: []string{"[[mcp.servers]]", `id = "test"`, `command = """`, `path with \""" embedded`, `still going`, `"""`, `enabled = true`},
			want:  []string{"[[mcp.servers]]", `id = "test"`, `enabled = true`},
		},
	}
	for _, tt := range tests {
		block := &Block{Name: "mcp.servers", Lines: tt.lines}
		RemoveKeyFromBlock(block, tt.key)
		if strings.Join(block.Lines, "\n") != strings.Join(tt.want, "\n") {
			t.Fatalf("%s: lines = %#v, want %#v", tt.name, block.Lines, tt.want)
		}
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

func parseTOMLMap(t *testing.T, content string) map[string]any {
	t.Helper()
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(content), &parsed); err != nil {
		t.Fatalf("invalid TOML: %v\n%s", err, content)
	}
	return parsed
}

func TestBlockDocumentAndActiveKeyHelpers(t *testing.T) {
	t.Parallel()
	var doc Document
	sec := doc.EnsureSection("agents.claude")
	if doc.EnsureSection("agents.claude") != sec || len(doc.Order) != 1 || sec.Lines[0] != "[agents.claude]" {
		t.Fatalf("EnsureSection produced unexpected doc: %#v", doc)
	}

	orig := &Block{
		Name:      "mcp.servers",
		Lines:     []string{"[[mcp.servers]]", `id = "a"`},
		SubTables: []*Block{{Name: "mcp.servers.env", Lines: []string{"[mcp.servers.env]", `K = "1"`}}},
	}
	cloned := orig.Clone()
	cloned.Lines[1] = `id = "b"`
	cloned.SubTables[0].Lines[1] = `K = "2"`
	if orig.Lines[1] != `id = "a"` || orig.SubTables[0].Lines[1] != `K = "1"` {
		t.Fatalf("Clone aliased source block: %#v", orig)
	}
	if (*Block)(nil).Clone() != nil || (*Block)(nil).RenderedLines() != nil || CloneBlocks(nil) != nil {
		t.Fatal("nil block/slice helpers must return nil")
	}
	if got := strings.Join(orig.RenderedLines(), "\n"); got != "[[mcp.servers]]\nid = \"a\"\n[mcp.servers.env]\nK = \"1\"" {
		t.Fatalf("RenderedLines = %q", got)
	}

	lines := []string{
		"[agents.codex.agent_specific]",
		`# features.apps = true`,
		`notes = """`,
		`features.hidden = true`,
		`"""`,
		`features.apps = false`,
	}
	if !HasAnyActiveKey(lines) || HasAnyActiveKey([]string{"[empty]", "# k = 1"}) || HasAnyActiveKey([]string{`[warnings."a=b"]`}) {
		t.Fatal("HasAnyActiveKey mismatch")
	}
	for _, quotedLine := range []string{`"custom=key" = true`, `'custom=key' = true`, `"" = true`, `a."b=c" = "x=y"`} {
		if !HasAnyActiveKey([]string{quotedLine}) {
			t.Fatalf("HasAnyActiveKey(%q) = false, want true", quotedLine)
		}
	}
	if !HasActiveKey(lines, "features.apps") || HasActiveKey(lines, "features.hidden") || HasActiveKey(lines, "features") || HasActiveKey(lines, "") {
		t.Fatal("HasActiveKey mismatch")
	}
	if !HasActiveKey([]string{`"custom=key" = true`}, `"custom=key"`) || !HasActiveSubKey([]string{`"features"."a=b" = true`}, "features") {
		t.Fatal("quoted-equals key matching failed")
	}
	if !HasActiveSubKey(lines, "features") || HasActiveSubKey([]string{`features = { apps = true }`}, "features") || !HasActiveSubKey(lines) {
		t.Fatal("HasActiveSubKey mismatch")
	}
}

func TestFormatInlineValue(t *testing.T) {
	t.Parallel()
	got := FormatInlineValue(map[string]any{
		"enabled": true,
		"limit":   int64(3),
		"count":   2,
		"names":   []any{"one", "two"},
		"tags":    []string{"a"},
		"ratio":   1.5,
	})
	for _, want := range []string{`count = 2`, `enabled = true`, `limit = 3`, `names = ["one", "two"]`, `ratio = 1.5`, `tags = ["a"]`} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in %q", want, got)
		}
	}
}

func TestEditor_SetPathAndComments(t *testing.T) {
	t.Parallel()
	editor := NewEditor("model = \"old\" # keep me\n[tui]\nstatus_line = [\"old\"] # and me\n")
	editor.SetPathValue([]string{"model"}, "gpt-5")
	editor.SetPathValue([]string{"tui", "status_line"}, []string{"new"})
	out := editor.Render()
	if !strings.Contains(out, `model = "gpt-5" # keep me`) || !strings.Contains(out, `status_line = ["new"] # and me`) {
		t.Fatalf("inline comments not preserved:\n%s", out)
	}
	parseTOMLMap(t, out)

	dup := NewEditor("model = \"a\"\nmodel = \"b\"\n[hooks]\nx = 1\n")
	dup.SetPathValue([]string{"model"}, "gpt-5")
	if out := dup.Render(); strings.Count(out, "model = ") != 1 || !strings.Contains(out, `model = "gpt-5"`) || !strings.Contains(out, "[hooks]") {
		t.Fatalf("duplicate collapse failed:\n%s", out)
	}

	rootTable := NewEditor("[hooks.state]\nlast_seen = \"keep\"\n")
	rootTable.SetPathValue([]string{"model"}, "gpt-5")
	rootTable.SetPathValue([]string{"tui", "status_line"}, []string{"weekly-limit"})
	out = rootTable.Render()
	if !strings.HasPrefix(out, "model = \"gpt-5\"\n[hooks.state]") || !strings.Contains(out, "\n[tui]\nstatus_line = [\"weekly-limit\"]") {
		t.Fatalf("unexpected root/table insertion:\n%s", out)
	}
	parseTOMLMap(t, out)

	commented := NewEditor("[compat.claude]\n  # agents = true # local policy\n")
	if !commented.SetSectionKey([]string{"compat", "claude"}, "agents", false) {
		t.Fatal("SetSectionKey returned false for existing section")
	}
	if got, want := commented.String(), "[compat.claude]\n  agents = false # local policy\n"; got != want {
		t.Fatalf("SetSectionKey = %q, want %q", got, want)
	}
	if commented.SetSectionKey([]string{"missing"}, "k", true) {
		t.Fatal("SetSectionKey returned true for missing section")
	}

	quotedEq := NewEditor("\"custom=key\" = \"old\" # keep\n")
	quotedEq.SetPathValue([]string{"custom=key"}, "new")
	if got, want := quotedEq.String(), "\"custom=key\" = \"new\" # keep\n"; got != want {
		t.Fatalf("quoted-equals SetPathValue = %q, want %q", got, want)
	}
}

func TestEditor_RootInsertPreservesLeadingComments(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"attached comment block", "# hooks settings\n# kept with the table\n[hooks]\nx = 1\n", "model = \"gpt-5\"\n# hooks settings\n# kept with the table\n[hooks]\nx = 1\n"},
		{"blank-separated preamble", "# file preamble\n\n# hooks settings\n# kept with the table\n[hooks]\nx = 1\n", "# file preamble\n\nmodel = \"gpt-5\"\n# hooks settings\n# kept with the table\n[hooks]\nx = 1\n"},
		{"no table terminal comment", "# terminal comment", "# terminal comment\n\nmodel = \"gpt-5\"\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			editor := NewEditor(tt.input)
			editor.SetPathValue([]string{"model"}, "gpt-5")
			if out := editor.Render(); out != tt.want {
				t.Fatalf("got:\n%s\nwant:\n%s", out, tt.want)
			}
		})
	}
}

func TestEditor_MultilineStringsNotMisparsedAsHeaders(t *testing.T) {
	t.Parallel()
	t.Run("remove namespace skips multiline headers", func(t *testing.T) {
		t.Parallel()
		editor := NewEditor("notes = \"\"\"\n[mcp_servers.example]\ncommand = \"demo\"\n\"\"\"\n\n[mcp_servers.real]\ncommand = \"real-tool\"\n\n[hooks]\nx = 1\n")
		editor.RemoveNamespace([]string{"mcp_servers"})
		out := editor.Render()
		parsed := parseTOMLMap(t, out)
		if strings.Contains(out, "real-tool") || !strings.Contains(parsed["notes"].(string), "[mcp_servers.example]") {
			t.Fatalf("unexpected output:\n%s", out)
		}
	})
	t.Run("remove namespace after multiline ending in quotes", func(t *testing.T) {
		t.Parallel()
		editor := NewEditor("developer_instructions = \"\"\"Always end with \"Done.\"\"\"\"\n\n[profiles.review]\nmodel_instructions = \"\"\"\n[mcp_servers.example]\n\"\"\"\n\n[mcp_servers.old]\ncommand = \"old-tool\"\n")
		editor.RemoveNamespace([]string{"mcp_servers"})
		out := editor.Render()
		parsed := parseTOMLMap(t, out)
		if strings.Contains(out, "old-tool") || parsed["developer_instructions"] != `Always end with "Done."` {
			t.Fatalf("unexpected output:\n%s", out)
		}
	})
	t.Run("root and table inserts skip multiline headers", func(t *testing.T) {
		t.Parallel()
		editor := NewEditor("notes = \"\"\"\n[tui]\nstatus_line = [\"from-string\"]\n\"\"\"\n")
		editor.SetPathValue([]string{"model"}, "gpt-5")
		editor.SetPathValue([]string{"tui", "status_line"}, []string{"real"})
		parsed := parseTOMLMap(t, editor.Render())
		if parsed["model"] != "gpt-5" {
			t.Fatalf("model = %#v", parsed["model"])
		}
		if got, _ := ValueAtPath(parsed, []string{"tui", "status_line"}); !reflect.DeepEqual(got, []any{"real"}) {
			t.Fatalf("tui.status_line = %#v", got)
		}
	})
}

func TestEditor_InlineTablesAndDottedContexts(t *testing.T) {
	t.Parallel()
	t.Run("root inline table preserves indent and comment", func(t *testing.T) {
		t.Parallel()
		editor := NewEditor("  features = { apps = true, custom = true } # keep me\n")
		editor.SetPathValue([]string{"features", "apps"}, false)
		out := editor.Render()
		if !strings.HasPrefix(out, "  features = {") || !strings.HasSuffix(strings.TrimSpace(out), "# keep me") {
			t.Fatalf("lost indent or comment:\n%s", out)
		}
		parsed := parseTOMLMap(t, out)
		if got, _ := ValueAtPath(parsed, []string{"features", "apps"}); got != false {
			t.Fatalf("features.apps = %#v", got)
		}
	})
	t.Run("nested inline table updated in place", func(t *testing.T) {
		t.Parallel()
		editor := NewEditor("[compat]\nclaude = { agents = true, skills = true } # note\n")
		editor.SetPathValue([]string{"compat", "claude", "agents"}, false)
		out := editor.String()
		if !strings.Contains(out, "# note") {
			t.Fatalf("lost inline comment:\n%s", out)
		}
		parsed := parseTOMLMap(t, out)
		if got, _ := ValueAtPath(parsed, []string{"compat", "claude", "agents"}); got != false {
			t.Fatalf("compat.claude.agents = %#v", got)
		}
	})
	t.Run("remove path drops empty inline table and leaves untouched inline table alone", func(t *testing.T) {
		t.Parallel()
		editor := NewEditor("features = { apps = false }\n[hooks.state]\nkeep = true\n")
		editor.RemovePath([]string{"features", "apps"})
		out := editor.Render()
		if strings.Contains(out, "features") || !strings.Contains(out, "[hooks.state]") {
			t.Fatalf("unexpected removal:\n%s", out)
		}
		unchanged := "features = {  custom = true  }\n\n[other]\nk = 1\n"
		ed2 := NewEditor(unchanged)
		ed2.RemovePath([]string{"features", "apps"})
		if ed2.String() != unchanged {
			t.Fatalf("untouched inline table or blank lines changed:\n%q", ed2.String())
		}
	})
	t.Run("remove namespace covers inline, dotted, and table forms", func(t *testing.T) {
		t.Parallel()
		editor := NewEditor("\nmcp_servers = { inline = { command = \"old\" } }\nmcp_servers.dotted.command = \"old\"\n\n[mcp_servers.table]\ncommand = \"old\"\n\n[unrelated]\nmcp_servers = \"not-root\"\n")
		editor.RemoveNamespace([]string{"mcp_servers"})
		out := editor.Render()
		if strings.Contains(out, "inline") || strings.Contains(out, "dotted") || strings.Contains(out, "[mcp_servers.table]") || !strings.Contains(out, `mcp_servers = "not-root"`) {
			t.Fatalf("unexpected namespace removal:\n%s", out)
		}
		parseTOMLMap(t, out)
	})
}

func TestEditor_ArrayTableReplacement(t *testing.T) {
	t.Parallel()
	const existing = `[[x.y]]
name = "a"
[[x.y.z]]
old = true
[[x.y]]
name = "b"
script = '''
echo hi
# done'''
[other]
k = 1
notes = """
[[x.y.fake]]
"""
[x.y.extra]
old = true
# trailing note
`
	parsed := parseTOMLMap(t, existing)
	tests := []struct {
		name        string
		value       any
		wantHeaders int
	}{
		{"array tables", []any{map[string]any{"name": "c", "quoted key": map[string]any{"enabled": true}, "z": []any{map[string]any{"new": true}}}, map[string]any{"name": "d"}}, 2},
		{"empty array", []any{}, 0},
		{"scalar array", []any{"c", "d"}, 0},
		{"scalar", "c", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			editor := NewEditor(existing)
			editor.SetPathValue([]string{"x", "y"}, tt.value)
			content := editor.Render()
			result := parseTOMLMap(t, content)
			if got, ok := ValueAtPath(result, []string{"x", "y"}); !ok || !reflect.DeepEqual(got, tt.value) {
				t.Fatalf("got %#v, want %#v", got, tt.value)
			}
			if !reflect.DeepEqual(result["other"], parsed["other"]) || !strings.Contains(content, "# trailing note") || strings.Contains(content, "echo hi") {
				t.Fatalf("unexpected surrounding content:\n%s", content)
			}
			if !strings.Contains(content, "[other]\nk = 1\nnotes = \"\"\"\n[[x.y.fake]]\n\"\"\"") {
				t.Fatalf("expected unrelated table text untouched, got:\n%s", content)
			}
			arrayHeaders := 0
			for _, header := range editor.Headers() {
				if header.Parsed && PathHasPrefix(header.Path, []string{"x", "y"}) {
					if !header.IsArray || !slices.Equal(header.Path, []string{"x", "y"}) {
						t.Fatalf("unexpected descendant header: %#v", header)
					}
					arrayHeaders++
				}
			}
			if tt.wantHeaders > 0 && (strings.Contains(content, "\n[x]\n") || !strings.HasPrefix(content, "[[x.y]]\n")) {
				t.Fatalf("expected array tables replaced in place without parent header, got:\n%s", content)
			}
			if arrayHeaders != tt.wantHeaders {
				t.Fatalf("array headers = %d, want %d", arrayHeaders, tt.wantHeaders)
			}
		})
	}
}
