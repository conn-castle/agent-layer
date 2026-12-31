package vscodesettings

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestRenderVSCodeSettingsIgnoresMarkerExamples(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, prefix, body string }{
		{"block comment", "", "  /* Example only:\n  // >>> agent-layer\n  // <<< agent-layer\n  */\n"},
		{"nested profile", "", "  \"[python]\": {\n    // >>> agent-layer\n    // <<< agent-layer\n    \"editor.formatOnSave\": true\n  },\n"},
		{"header comment", "// >>> agent-layer\n// <<< agent-layer\n", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			existing := test.prefix + "{\n" + test.body + "  \"editor.wordWrap\": \"on\"\n}\n"
			settings := Settings{ChatAgentSkillsLocations: map[string]bool{".agents/skills": true}}
			updated, err := Merge(existing, settings)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(updated, test.prefix+"{\n  // >>> agent-layer\n") || !strings.Contains(updated, test.body) {
				t.Fatalf("root settings must precede preserved user examples:\n%s", updated)
			}
			repeated, err := Merge(updated, settings)
			if err != nil || repeated != updated {
				t.Fatalf("repeated render changed preserved settings: %v", err)
			}
		})
	}
}

func TestRenderVSCodeSettingsContentPreservesBOMAndNewlines(t *testing.T) {
	t.Parallel()
	settings := Settings{
		ChatToolsTerminalAutoApprove: map[string]bool{"/^git(\\b.*)?$/": true},
	}
	existing := "\ufeff\r\n"

	updated, err := Merge(existing, settings)
	if err != nil {
		t.Fatalf("Merge error: %v", err)
	}
	if !strings.HasPrefix(updated, "\ufeff") {
		t.Fatalf("expected BOM to be preserved")
	}
	for i := 0; i < len(updated); i++ {
		if updated[i] == '\n' && (i == 0 || updated[i-1] != '\r') {
			t.Fatalf("expected CRLF newlines only")
		}
	}
}

func TestRenderVSCodeSettingsContentEmpty(t *testing.T) {
	t.Parallel()
	settings := Settings{}
	updated, err := Merge(" \n", settings)
	if err != nil {
		t.Fatalf("Merge error: %v", err)
	}
	if !strings.HasPrefix(updated, "{") {
		t.Fatalf("expected output to start with root object")
	}
	if !strings.Contains(updated, ManagedBlockStart) {
		t.Fatalf("expected managed block markers")
	}
	if strings.Contains(updated, "chat.tools.terminal.autoApprove") {
		t.Fatalf("unexpected settings content in empty settings")
	}
}

func TestRenderVSCodeSettingsContentReplaceManagedBlockFallbackIndent(t *testing.T) {
	t.Parallel()
	existing := "{\n// >>> agent-layer\n// Managed by Agent Layer. To customize, edit .agent-layer/config.toml\n// and .agent-layer/commands.allow, then re-run `al sync`.\n//\n\"chat.tools.terminal.autoApprove\": {\n  \"/^old(\\\\b.*)?$/\": true\n}\n// <<< agent-layer\n}\n"
	settings := Settings{
		ChatToolsTerminalAutoApprove: map[string]bool{"/^git(\\b.*)?$/": true},
	}

	updated, err := Merge(existing, settings)
	if err != nil {
		t.Fatalf("Merge error: %v", err)
	}
	if !strings.Contains(updated, "\n  // >>> agent-layer") {
		t.Fatalf("expected fallback indent for managed block")
	}
	if strings.Contains(updated, "},\n  // <<< agent-layer") {
		t.Fatalf("expected no trailing comma when block is last")
	}
}

func TestRenderVSCodeSettingsContentInsertBlockComplexJSONC(t *testing.T) {
	t.Parallel()
	existing := "{\n  // line comment\n  \"path\": \"C:\\tmp\\\"{\\\"}\",\n  /* block comment { } */\n  \"nested\": {\"inner\": \"value\"}\n}\n"
	settings := Settings{
		ChatToolsTerminalAutoApprove: map[string]bool{"/^git(\\b.*)?$/": true},
	}

	updated, err := Merge(existing, settings)
	if err != nil {
		t.Fatalf("Merge error: %v", err)
	}
	idxBlock := strings.Index(updated, ManagedBlockStart)
	idxPath := strings.Index(updated, "\"path\":")
	if idxBlock == -1 || idxPath == -1 || idxBlock > idxPath {
		t.Fatalf("expected managed block to be inserted before existing fields")
	}
	if !strings.Contains(updated, "\"nested\"") {
		t.Fatalf("expected existing fields to be preserved")
	}
}

func TestRenderVSCodeSettingsContentManagedBlockMalformed(t *testing.T) {
	t.Parallel()
	existing := "{\n  // >>> agent-layer\n  \"editor.tabSize\": 2\n}\n"
	settings := Settings{}
	if _, err := Merge(existing, settings); err == nil {
		t.Fatalf("expected error for malformed managed block")
	}
}

func TestDetectNormalizeNewlines(t *testing.T) {
	t.Parallel()
	content := "a\r\nb\r\n"
	if detectNewline(content) != "\r\n" {
		t.Fatalf("expected CRLF newline detection")
	}
	if detectNewline("a\rb") != "\r" {
		t.Fatalf("expected CR newline detection")
	}
	if detectNewline("a\nb") != "\n" {
		t.Fatalf("expected LF newline detection")
	}
	normalized := normalizeNewlines(content)
	if normalized != "a\nb\n" {
		t.Fatalf("unexpected normalized content: %q", normalized)
	}
	applied := applyNewlineStyle(normalized, "\r")
	if applied != "a\rb\r" {
		t.Fatalf("unexpected newline application: %q", applied)
	}
	if applyNewlineStyle(normalized, "\n") != normalized {
		t.Fatalf("expected newline style to remain unchanged for LF")
	}
}

func TestStripUTF8BOM(t *testing.T) {
	t.Parallel()
	bom, stripped := stripUTF8BOM("\ufeff{}")
	if bom != "\ufeff" || stripped != "{}" {
		t.Fatalf("unexpected bom handling: %q %q", bom, stripped)
	}
	bom, stripped = stripUTF8BOM("{}")
	if bom != "" || stripped != "{}" {
		t.Fatalf("unexpected bom handling: %q %q", bom, stripped)
	}
}

func TestFindJSONCRootBounds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, content, wantErr string }{
		{name: "missing root object", content: "// comment\n", wantErr: "missing root object"},
		{name: "unterminated root object", content: "{\n  \"a\": 1\n", wantErr: "root object: "},
		{name: "isolated closing braces", content: "}}}", wantErr: "before root object"},
		{name: "nested braces", content: "{\n  \"nested\": {\n    \"inner\": {}\n  }\n}\n"},
		{name: "comments and strings", content: "// leading comment\n{\n  \"value\": \"brace { inside } and escaped \\\"quote\\\" \\\\\",\n  /* block { comment } */\n  \"nested\": {\"inner\": \"x\"}\n}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, end, err := findJSONCRootBounds(tc.content, jsoncStrict)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			wantStart, wantEnd := strings.Index(tc.content, "{"), strings.LastIndex(tc.content, "}")
			if err != nil || start != wantStart || end != wantEnd {
				t.Fatalf("bounds = %d-%d, err = %v, want %d-%d", start, end, err, wantStart, wantEnd)
			}
		})
	}
}

func TestIndexToLineColAndWhitespaceHelpers(t *testing.T) {
	t.Parallel()
	content := "a\nbc"
	line, col := indexToLineCol(content, 0)
	if line != 0 || col != 0 {
		t.Fatalf("unexpected line/col for idx 0: %d/%d", line, col)
	}
	line, col = indexToLineCol(content, 2)
	if line != 1 || col != 0 {
		t.Fatalf("unexpected line/col for idx 2: %d/%d", line, col)
	}
	if leadingWhitespace(" \tvalue") != " \t" {
		t.Fatalf("expected leading whitespace to be preserved")
	}
	if leadingWhitespace("value") != "" {
		t.Fatalf("expected no leading whitespace")
	}
}

func TestIndexToLineColSingleLine(t *testing.T) {
	t.Parallel()
	line, col := indexToLineCol("abc", 2)
	if line != 0 || col != 2 {
		t.Fatalf("unexpected line/col for single line: %d/%d", line, col)
	}
}

func TestFindVSCodeManagedBlockErrors(t *testing.T) {
	t.Parallel()
	lines := []string{
		"{",
		"// >>> agent-layer",
		"// >>> agent-layer",
		"// <<< agent-layer",
		"}",
	}
	if _, _, _, _, err := findVSCodeManagedBlock(lines, 0, len(lines)-1); err == nil {
		t.Fatalf("expected duplicate start error")
	}

	lines = []string{
		"{",
		"// >>> agent-layer",
		"// <<< agent-layer",
		"// <<< agent-layer",
		"}",
	}
	if _, _, _, _, err := findVSCodeManagedBlock(lines, 0, len(lines)-1); err == nil {
		t.Fatalf("expected duplicate end error")
	}

	lines = []string{
		"{",
		"// >>> agent-layer",
		"}",
	}
	if _, _, _, _, err := findVSCodeManagedBlock(lines, 0, len(lines)-1); err == nil {
		t.Fatalf("expected incomplete markers error")
	}

	lines = []string{
		"{",
		"// <<< agent-layer",
		"// >>> agent-layer",
		"}",
	}
	if _, _, _, _, err := findVSCodeManagedBlock(lines, 0, len(lines)-1); err == nil {
		t.Fatalf("expected end-before-start error")
	}

	lines = []string{
		"{",
		"// >>> agent-layer",
		"// <<< agent-layer",
		"}",
	}
	if _, _, _, _, err := findVSCodeManagedBlock(lines, 1, 1); err == nil {
		t.Fatalf("expected outside scan range error")
	}
}

func TestFindVSCodeManagedBlockNotFound(t *testing.T) {
	t.Parallel()
	lines := []string{"{", "  \"editor.tabSize\": 2", "}"}
	//nolint:dogsled // we only need found and err in this test
	_, _, _, found, err := findVSCodeManagedBlock(lines, 0, len(lines)-1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if found {
		t.Fatalf("expected managed block to be absent")
	}
}

func TestBuildVSCodeManagedBlock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		settings      Settings
		indentUnit    string
		trailingComma bool
		wantManaged   []string
	}{
		{
			name:          "trailing comma",
			settings:      Settings{ChatToolsTerminalAutoApprove: map[string]bool{"/^git(\\b.*)?$/": true}},
			indentUnit:    "  ",
			trailingComma: true,
			wantManaged:   []string{`  "chat.tools.terminal.autoApprove": {`, `    "/^git(\\b.*)?$/": true`, "  },"},
		},
		{name: "empty settings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			block, err := buildVSCodeManagedBlock(tc.settings, "  ", tc.indentUnit, tc.trailingComma)
			if err != nil {
				t.Fatalf("buildVSCodeManagedBlock error: %v", err)
			}
			want := []string{"  // >>> agent-layer"}
			for _, line := range vscodeSettingsManagedHeader {
				want = append(want, "  "+line)
			}
			want = append(append(want, tc.wantManaged...), "  // <<< agent-layer")
			if !slices.Equal(block, want) {
				t.Fatalf("block = %q, want %q", block, want)
			}
		})
	}
}

func TestInsertVSCodeManagedBlock(t *testing.T) {
	t.Parallel()
	const start, end = "  // >>> agent-layer", "  // <<< agent-layer"
	for _, tc := range []struct {
		name, line string
		row, col   int
		want       []string
	}{
		{name: "invalid start line", line: "{", row: -1, want: []string{"{"}},
		{name: "column past end of line", line: "{", col: 10, want: []string{"{", start, end}},
		{name: "preserves content after column", line: "{\"editor.tabSize\": 2}", want: []string{"{", start, end, "\"editor.tabSize\": 2}"}},
		{name: "empty start line", line: "", want: []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := insertVSCodeManagedBlock([]string{tc.line}, tc.row, tc.col, []string{start, end}); !slices.Equal(got, tc.want) {
				t.Fatalf("lines = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMergeEdgeCases(t *testing.T) {
	t.Parallel()
	settings := Settings{ChatToolsTerminalAutoApprove: map[string]bool{"/^git(\\b.*)?$/": true}}
	for _, tc := range []struct {
		name, existing string
		settings       Settings
		want, wantErr  string
	}{
		{name: "content before root", existing: "garbage { \"editor.tabSize\": 2 }", wantErr: "before root object"},
		{name: "content after root", existing: "{ \"editor.tabSize\": 2 } garbage", wantErr: "after root object"},
		{name: "managed block gets comma before user content", existing: "{\n  \"editor.tabSize\": 2\n}\n", settings: settings, want: "},\n  // <<< agent-layer\n  \"editor.tabSize\": 2\n}\n"},
		{name: "adds trailing newline", existing: "{}", want: "// <<< agent-layer\n}\n"},
		{name: "existing block without indent", existing: "{\n// >>> agent-layer\n// <<< agent-layer\n}\n", settings: settings, want: "// >>> agent-layer\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated, err := Merge(tc.existing, tc.settings)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || !strings.Contains(updated, tc.want) || !strings.HasSuffix(updated, "\n") {
				t.Fatalf("Merge = %q, err = %v, want content %q", updated, err, tc.want)
			}
		})
	}
}

func TestDetectVSCodeIndent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, content string
		start, end    int
		want          string
	}{
		{name: "skips line comment", content: "{\n  // comment\n  \"editor.tabSize\": 2\n}", end: 3, want: "  "},
		{name: "skips block comment", content: "{\n  /* block comment\n   * continuation\n   */\n  \"key\": \"value\"\n}", end: 5, want: "  "},
		{name: "clamps out-of-range lines", content: "{\n\t\"editor.tabSize\": 2\n}", start: -5, end: 99, want: "\t"},
		{name: "comment and continuation only", content: "{\n  // comment\n  * continuation\n}", end: 3},
		{name: "bare comment markers only", content: "{\n  //\n  /*\n  *\n}", end: 4},
		{name: "blank lines only", content: "{\n\n\n}", end: 3},
		{name: "empty file", content: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := detectVSCodeIndent(strings.Split(tc.content, "\n"), tc.start, tc.end); got != tc.want {
				t.Fatalf("indent = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRenderVSCodeSettingsContentMovesUserSettingsOutOfManagedBlock(t *testing.T) {
	t.Parallel()
	settings := Settings{
		ChatToolsTerminalAutoApprove: map[string]bool{"/^git(\\b.*)?$/": true},
	}
	header := "  // >>> agent-layer\n" +
		"  // Managed by Agent Layer. To customize, edit .agent-layer/config.toml\n" +
		"  // and .agent-layer/commands.allow, then re-run `al sync`.\n" +
		"  //\n"
	managed := "  \"chat.tools.terminal.autoApprove\": {\n" +
		"    \"/^git(\\\\b.*)?$/\": true\n" +
		"  }"

	tests := []struct {
		name     string
		existing string
		want     string
	}{
		{
			name:     "setting appended by VS Code after the last managed property",
			existing: "{\n" + header + managed + ",\n  \"editor.formatOnSave\": true\n  // <<< agent-layer\n}\n",
			want:     "{\n" + header + managed + ",\n  // <<< agent-layer\n  \"editor.formatOnSave\": true\n}\n",
		},
		{
			name: "settings with comments, nested values, and content after the block",
			existing: "{\n" + header +
				"  // stale note on a managed key\n" +
				"  \"chat.tools.terminal.autoApprove\": {\"/^old(\\\\b.*)?$/\": true},\n" +
				"  \"chat.tools.global.autoApprove\": true,\n" +
				"  // Peacock color\n" +
				"  \"peacock.color\": \"#123\", // tint\n" +
				"  \"files.exclude\": {\n" +
				"    \"**/x\": true, // not // a } comment\n" +
				"    \"a}b\": [\"//\", {\"c\": null}]\n" +
				"  } /* end */\n" +
				"  // dangling note\n" +
				"  // <<< agent-layer\n" +
				"  \"editor.tabSize\": 2\n" +
				"}\n",
			want: "{\n" + header + managed + ",\n" +
				"  // <<< agent-layer\n" +
				"  // Peacock color\n" +
				"  \"peacock.color\": \"#123\", // tint\n" +
				"  \"files.exclude\": {\n" +
				"    \"**/x\": true, // not // a } comment\n" +
				"    \"a}b\": [\"//\", {\"c\": null}]\n" +
				"  }, /* end */\n" +
				"  // dangling note\n" +
				"  \"editor.tabSize\": 2\n" +
				"}\n",
		},
		{
			name:     "properties sharing a line with a trailing comma",
			existing: "{\n" + header + "  \"a\": 1, \"chat.agentSkillsLocations\": {}, \"b\": false,\n  // <<< agent-layer\n}\n",
			want:     "{\n" + header + managed + ",\n  // <<< agent-layer\n  \"a\": 1,\n  \"b\": false\n}\n",
		},
		{
			name:     "comment before the header",
			existing: "{\n  // >>> agent-layer\n  // mine\n" + header[len("  // >>> agent-layer\n"):] + "  \"a\": 1\n  // <<< agent-layer\n}\n",
			want:     "{\n" + header + managed + ",\n  // <<< agent-layer\n  // mine\n  \"a\": 1\n}\n",
		},
		{
			name:     "comma on the next line",
			existing: "{\n" + header + "  \"a\": 1\n  , \"b\": 2\n  // <<< agent-layer\n}\n",
			want:     "{\n" + header + managed + ",\n  // <<< agent-layer\n  \"a\": 1,\n  \"b\": 2\n}\n",
		},
		{
			name:     "separator after the end marker",
			existing: "{\n" + header + "  \"a\": 1\n  // <<< agent-layer\n  , \"b\": 2\n}\n",
			want:     "{\n" + header + managed + ",\n  // <<< agent-layer\n  \"a\": 1\n  , \"b\": 2\n}\n",
		},
		{
			name: "separator after comments following the end marker",
			existing: "{\n" + header +
				"  // first setting\n  \"a\": 1, // first\n  \"c\": 3 // last\n" +
				"  // dangling note\n  // <<< agent-layer\n" +
				"  // outside comment with ,\n  /* another ,\n     comment */ , \"b\": 2\n}\n",
			want: "{\n" + header + managed + ",\n  // <<< agent-layer\n" +
				"  // first setting\n  \"a\": 1, // first\n  \"c\": 3 // last\n" +
				"  // dangling note\n  // outside comment with ,\n" +
				"  /* another ,\n     comment */ , \"b\": 2\n}\n",
		},
		{
			name:     "separator after a block containing only managed properties",
			existing: "{\n" + header + managed + "\n  // <<< agent-layer\n  , \"b\": 2\n}\n",
			want:     "{\n" + header + managed + "\n  // <<< agent-layer\n  , \"b\": 2\n}\n",
		},
		{
			name:     "missing comma between properties and a bare literal",
			existing: "{\n" + header + "  \"a\": nonstandard\n  \"b\": false\n  // <<< agent-layer\n}\n",
			want:     "{\n" + header + managed + ",\n  // <<< agent-layer\n  \"a\": nonstandard,\n  \"b\": false\n}\n",
		},
		{
			name:     "nested missing comma and bare literals remain verbatim",
			existing: "{\n" + header + "  \"chat.tools.terminal.autoApprove\": false,\n  \"a\": {\"b\": nonstandard \"c\": [NaN, undefined]}\n  // <<< agent-layer\n}\n",
			want:     "{\n" + header + managed + ",\n  // <<< agent-layer\n  \"a\": {\"b\": nonstandard \"c\": [NaN, undefined]}\n}\n",
		},
		{
			name: "nested JSONC comments, strings, and trailing commas remain verbatim",
			existing: "{\n" + header + "  \"a\": [\n" +
				"    {}, [], {\"b\" /* key */: /* value */ [true, \"a\\\"}b\",],}, // item\n" +
				"    {\"c\": null /* end */},\n  ]\n  // <<< agent-layer\n}\n",
			want: "{\n" + header + managed + ",\n  // <<< agent-layer\n  \"a\": [\n" +
				"    {}, [], {\"b\" /* key */: /* value */ [true, \"a\\\"}b\",],}, // item\n" +
				"    {\"c\": null /* end */},\n  ]\n}\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			updated, err := Merge(tt.existing, settings)
			if err != nil {
				t.Fatalf("Merge error: %v", err)
			}
			if updated != tt.want {
				t.Fatalf("unexpected output:\n%s\nwant:\n%s", updated, tt.want)
			}
			again, err := Merge(updated, settings)
			if err != nil {
				t.Fatalf("second Merge error: %v", err)
			}
			if again != updated {
				t.Fatalf("second sync changed output:\n%s", again)
			}
		})
	}
}

func TestRenderVSCodeSettingsContentMovesUserSettingsWithBOMAndCRLF(t *testing.T) {
	t.Parallel()
	existing := "\ufeff{\r\n  // >>> agent-layer\r\n  \"editor.formatOnSave\": true\r\n  // <<< agent-layer\r\n}\r\n"
	want := "\ufeff{\r\n  // >>> agent-layer\r\n" +
		"  // Managed by Agent Layer. To customize, edit .agent-layer/config.toml\r\n" +
		"  // and .agent-layer/commands.allow, then re-run `al sync`.\r\n" +
		"  //\r\n" +
		"  // <<< agent-layer\r\n  \"editor.formatOnSave\": true\r\n}\r\n"

	updated, err := Merge(existing, Settings{})
	if err != nil {
		t.Fatalf("Merge error: %v", err)
	}
	if updated != want {
		t.Fatalf("unexpected output:\n%q\nwant:\n%q", updated, want)
	}
}

func TestRenderVSCodeSettingsContentMovesUserSettingsFromEmptyManagedBlock(t *testing.T) {
	t.Parallel()
	existing := "{\n  // >>> agent-layer\n  \"a\": 1\n  // note\n  // <<< agent-layer\n  \"b\": 2\n}\n"
	want := "{\n  // >>> agent-layer\n" +
		"  // Managed by Agent Layer. To customize, edit .agent-layer/config.toml\n" +
		"  // and .agent-layer/commands.allow, then re-run `al sync`.\n" +
		"  //\n" +
		"  // <<< agent-layer\n  \"a\": 1,\n  // note\n  \"b\": 2\n}\n"

	updated, err := Merge(existing, Settings{})
	if err != nil {
		t.Fatalf("Merge error: %v", err)
	}
	if updated != want {
		t.Fatalf("unexpected output:\n%s\nwant:\n%s", updated, want)
	}
}

func TestRenderVSCodeSettingsContentRejectsInvalidManagedBlockContent(t *testing.T) {
	t.Parallel()
	for _, inner := range []string{
		"  \"a\": tru e",
		"  \"a\" 1",
		"  \"a\": {\"b\": 1]",
		"  \"a\": \"unterminated",
		"  /* unterminated",
		"  , \"a\": 1",
		"  \"a\": 1,,",
		"  editor: 1",
		"  \"a\":",
		`  "a": {"b": }`,
		`  "a": {"b": /* no value */}`,
		`  "a": [{"b": }]`,
		`  "a": {"b": 1, "c": }`,
		`  "a": {"b": 1,, "c": 2}`,
		`  "a": {"b" 1}`,
		`  "a": {b: 1}`,
		`  "a": {"b": tru e}`,
		`  "a": {"b": [1,,2]}`,
		`  "a": [,1]`,
		`  "a": [1 2]`,
		`  "a": ["b": 1]`,
		`  "a": {"b": "bad\q"}`,
		`  "a": {"bad\q": 1}`,
	} {
		t.Run(inner, func(t *testing.T) {
			t.Parallel()
			existing := "{\n  // >>> agent-layer\n" + inner + "\n  // <<< agent-layer\n}\n"
			updated, err := Merge(existing, Settings{})
			if !errors.Is(err, ErrInvalidSettings) {
				t.Fatalf("block %q: expected invalid settings error, got %v", inner, err)
			}
			if updated != "" {
				t.Fatalf("expected no rewritten content on error, got %q", updated)
			}
		})
	}
}

func TestRenderVSCodeSettingsContentSeparatesPropertyBeforeManagedBlock(t *testing.T) {
	t.Parallel()
	skip := true
	settings := Settings{ClaudeCodeAllowDangerouslySkipPerms: &skip}
	block := "  // >>> agent-layer\n" +
		"  // Managed by Agent Layer. To customize, edit .agent-layer/config.toml\n" +
		"  // and .agent-layer/commands.allow, then re-run `al sync`.\n" +
		"  //\n"
	managed := "  \"claudeCode.allowDangerouslySkipPermissions\": true\n  // <<< agent-layer\n}\n"

	tests := []struct {
		name     string
		existing string
		want     string
	}{
		{
			name:     "property without a comma",
			existing: "{\n  \"editor.fontSize\": 14\n" + block + "  // <<< agent-layer\n}\n",
			want:     "{\n  \"editor.fontSize\": 14,\n" + block + managed,
		},
		{
			name:     "file broken by an earlier sync",
			existing: "{\n  \"editor.fontSize\": 14\n" + block + managed,
			want:     "{\n  \"editor.fontSize\": 14,\n" + block + managed,
		},
		{
			name:     "comma goes before a trailing comment",
			existing: "{\n  \"a\": \"x // \\\"y\" // note, with comma\n  /* block, comment */\n" + block + "  // <<< agent-layer\n}\n",
			want:     "{\n  \"a\": \"x // \\\"y\", // note, with comma\n  /* block, comment */\n" + block + managed,
		},
		{
			name:     "string ending in an escaped backslash",
			existing: "{\n  \"a\": \"x\\\\\"\n" + block + "  // <<< agent-layer\n}\n",
			want:     "{\n  \"a\": \"x\\\\\",\n" + block + managed,
		},
		{
			name:     "nested value",
			existing: "{\n  \"a\": {\"b\": [1]}\n" + block + "  // <<< agent-layer\n}\n",
			want:     "{\n  \"a\": {\"b\": [1]},\n" + block + managed,
		},
		{
			name:     "existing comma",
			existing: "{\n  \"a\": 1, // note\n" + block + "  // <<< agent-layer\n}\n",
			want:     "{\n  \"a\": 1, // note\n" + block + managed,
		},
		{
			name:     "block after the root brace",
			existing: "{ // settings\n" + block + "  // <<< agent-layer\n}\n",
			want:     "{ // settings\n" + block + managed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			updated, err := Merge(tt.existing, settings)
			if err != nil {
				t.Fatalf("Merge error: %v", err)
			}
			if updated != tt.want {
				t.Fatalf("unexpected output:\n%s\nwant:\n%s", updated, tt.want)
			}
			again, err := Merge(updated, settings)
			if err != nil {
				t.Fatalf("second Merge error: %v", err)
			}
			if again != updated {
				t.Fatalf("second sync changed output:\n%s", again)
			}
		})
	}
}

func TestRenderVSCodeSettingsContentKeepsPropertyBeforeEmptyManagedBlock(t *testing.T) {
	t.Parallel()
	existing := "{\n  \"editor.fontSize\": 14\n  // >>> agent-layer\n" +
		"  // Managed by Agent Layer. To customize, edit .agent-layer/config.toml\n" +
		"  // and .agent-layer/commands.allow, then re-run `al sync`.\n" +
		"  //\n  // <<< agent-layer\n}\n"

	updated, err := Merge(existing, Settings{})
	if err != nil {
		t.Fatalf("Merge error: %v", err)
	}
	if updated != existing {
		t.Fatalf("unexpected output:\n%s", updated)
	}
}

func TestRenderVSCodeSettingsContentInsertsBlockSeparatorOnlyBeforeProperties(t *testing.T) {
	t.Parallel()
	skip := true
	settings := Settings{ClaudeCodeAllowDangerouslySkipPerms: &skip}
	block := "  // >>> agent-layer\n" +
		"  // Managed by Agent Layer. To customize, edit .agent-layer/config.toml\n" +
		"  // and .agent-layer/commands.allow, then re-run `al sync`.\n" +
		"  //\n" +
		"  \"claudeCode.allowDangerouslySkipPermissions\": true"

	tests := []struct {
		name     string
		existing string
		want     string
	}{
		{
			name:     "comments only",
			existing: "{\n  // note }\n  /* block } */\n}\n",
			want:     "{\n" + block + "\n  // <<< agent-layer\n  // note }\n  /* block } */\n}\n",
		},
		{
			name:     "property after comments",
			existing: "{\n  /* note */ \"a\": \"x } \\\\\"\n}\n",
			want:     "{\n" + block + ",\n  // <<< agent-layer\n  /* note */ \"a\": \"x } \\\\\"\n}\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			updated, err := Merge(tt.existing, settings)
			if err != nil {
				t.Fatalf("Merge error: %v", err)
			}
			if updated != tt.want {
				t.Fatalf("unexpected output:\n%s\nwant:\n%s", updated, tt.want)
			}
		})
	}
}

func TestRenderVSCodeSettingsContentRejectsMalformedSettings(t *testing.T) {
	t.Parallel()
	for _, existing := range []string{
		"{\"a\" 1}\n",
		"{\"a\": [1 2]}\n",
		`{"a": nope}`,
		`{"a": NaN}`,
		`{"a": undefined}`,
		`{"a": 01}`,
		`{"a": +1}`,
		`{"a": 1.}`,
		`{"a": .1}`,
		`{"a": 1e}`,
		`{"a": --1}`,
		`{"a": truefalse}`,
		`{"a": 1 "b": 2}`,
		`{"a": {"b": 1 "c": 2}}`,
		`{"a": [{"b": nope}]}`,
		"{\"a\": \"bad\\q\"}\n",
		"{\"a\": \"line\nbreak\"}\n",
		"{}\n/* unterminated\n",
		"{\n  \"a\": \"bad\\q\"\n  // >>> agent-layer\n  // <<< agent-layer\n}\n",
		"{\n  \"a\": \"line\nbreak\"\n  // >>> agent-layer\n  // <<< agent-layer\n}\n",
		"{\n  \"a\": \"control\x01\"\n  // >>> agent-layer\n  // <<< agent-layer\n}\n",
		"{\n  /* unterminated\n  // >>> agent-layer\n  // <<< agent-layer\n}\n",
		"{\n  // >>> agent-layer\n  // <<< agent-layer\n  /* unterminated\n  \"b\": 2\n}\n",
		"{\n  // >>> agent-layer\n  // <<< agent-layer\n  \"a\": \"bad\\q\"\n}\n",
		"{\n  // >>> agent-layer\n  // <<< agent-layer\n  \"a\": \"line\nbreak\"\n}\n",
		"{\n  // >>> agent-layer\n  // <<< agent-layer\n  \"a\": \"control\x01\"\n}\n",
		"{\n  // >>> agent-layer\n  // <<< agent-layer\n  \"a\": {\"b\": }\n}\n",
		"{\n  \"a\" 1\n  // >>> agent-layer\n  // <<< agent-layer\n}\n",
		"{\n  // >>> agent-layer\n  // <<< agent-layer\n}\n/* unterminated",
		"{\n  // >>> agent-layer\n  // <<< agent-layer\n}\ngarbage",
	} {
		t.Run(existing, func(t *testing.T) {
			t.Parallel()
			skip := true
			for _, settings := range []Settings{{}, {ClaudeCodeAllowDangerouslySkipPerms: &skip}} {
				updated, err := Merge(existing, settings)
				if !errors.Is(err, ErrInvalidSettings) {
					t.Fatalf("settings %+v: expected invalid settings error, got %v", settings, err)
				}
				if updated != "" {
					t.Fatalf("expected no rewritten content on error, got %q", updated)
				}
			}
		})
	}
}

func TestRenderVSCodeSettingsContentPreservesStrictJSONCValues(t *testing.T) {
	t.Parallel()
	skip := true
	for _, settings := range []Settings{{}, {ClaudeCodeAllowDangerouslySkipPerms: &skip}} {
		// Every primitive form, comments at token boundaries, and trailing commas are valid.
		existing := "\ufeff/* before */\r\n{\r\n\t\"values\": [null, true, false, 0, -0, 12, -3, 1.25, 2e3, -4.5E-6, 7e+8,],\r\n" +
			"\t\"nested\" /* key */: {\"a\": 1/* value */, \"b\": [\"escaped\\\"quote\", \"\\u0061\"],},\r\n}\r\n/* after */\r\n"
		updated, err := Merge(existing, settings)
		if err != nil {
			t.Fatalf("Merge error: %v", err)
		}
		_, properties, _ := strings.Cut(existing, "{\r\n")
		if !strings.HasPrefix(updated, "\ufeff/* before */\r\n{\r\n\t// >>> agent-layer\r\n") ||
			!strings.HasSuffix(updated, properties) {
			t.Fatalf("expected BOM, CRLF, indentation, and user content to survive, got %q", updated)
		}
		again, err := Merge(updated, settings)
		if err != nil || again != updated {
			t.Fatalf("second sync changed output: %q, error: %v", again, err)
		}
	}
}
