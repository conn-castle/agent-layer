// Package tomlpatch provides line-aware TOML patch helpers for generated
// configuration files that must preserve unrelated comments and formatting.
package tomlpatch

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
)

// FormatString renders one string as a TOML value using the repository's TOML
// encoder. Invalid UTF-8 and values the encoder cannot represent are rejected
// instead of being written with Go-specific escaping rules.
func FormatString(value string) (string, error) {
	if !utf8.ValidString(value) {
		return "", fmt.Errorf("TOML strings must contain valid UTF-8")
	}
	encoded, err := toml.Marshal(struct {
		Value string `toml:"value"`
	}{Value: value})
	if err != nil {
		return "", fmt.Errorf("value cannot be represented as TOML: %w", err)
	}
	line := strings.TrimSuffix(string(encoded), "\n")
	const prefix = "value = "
	if !strings.HasPrefix(line, prefix) || strings.Contains(strings.TrimPrefix(line, prefix), "\n") {
		return "", fmt.Errorf("TOML encoder returned an unexpected string representation")
	}
	return strings.TrimPrefix(line, prefix), nil
}

// StringState tracks parser position relative to TOML string literals.
type StringState int

const (
	// StateNone means parsing is outside any TOML string.
	StateNone StringState = iota
	// StateBasic means parsing is inside a basic string.
	StateBasic
	// StateLiteral means parsing is inside a literal string.
	StateLiteral
	// StateMultiBasic means parsing is inside a multiline basic string.
	StateMultiBasic
	// StateMultiLiteral means parsing is inside a multiline literal string.
	StateMultiLiteral
)

const (
	// tripleBasicQuote opens and closes a TOML multiline basic string.
	tripleBasicQuote = `"""`
	// tripleLiteralQuote opens and closes a TOML multiline literal string.
	tripleLiteralQuote = `'''`
)

// LineWalkResult controls TOML line walking.
type LineWalkResult struct {
	AdvanceTo int
	Stop      bool
}

// KeyLine holds a parsed key/value line with comment metadata.
type KeyLine struct {
	Raw           string
	Indent        string
	Commented     bool
	InlineComment string
}

// ScanLineForComment scans a TOML line and returns the position of any inline
// comment, or -1 if none, plus the next parser state for multiline strings.
func ScanLineForComment(line string, state StringState) (commentPos int, nextState StringState) {
	// NUL never affects string state, so the discarded depth is the only effect
	// of using it as the opener and closer.
	commentPos, _, nextState = scanLine(line, state, '#', 0, 0)
	return commentPos, nextState
}

// scanLine finds the first delimiter outside strings, counting unmatched
// brackets before it and tracking string state across lines.
func scanLine(line string, state StringState, delimiter, opener, closer byte) (position int, depth int, nextState StringState) {
	stops := string([]byte{delimiter, opener, closer})
	for i := 0; ; i++ {
		i, state = scanUntil(line, i, state, stops)
		if i < 0 {
			return -1, depth, state
		}
		switch line[i] {
		case delimiter:
			return i, depth, state
		case opener:
			depth++
		case closer:
			depth--
		}
	}
}

// scanUntil returns the index at or after i of the first byte of stops outside
// TOML strings, or -1, along with the string state where scanning ended.
func scanUntil(s string, i int, state StringState, stops string) (int, StringState) {
	for i < len(s) {
		ch := s[i]
		if ch == '\\' && i+1 < len(s) && (state == StateBasic || state == StateMultiBasic) {
			i += 2
			continue
		}
		switch state {
		case StateNone:
			switch {
			case strings.IndexByte(stops, ch) >= 0:
				return i, state
			case strings.HasPrefix(s[i:], tripleBasicQuote):
				state = StateMultiBasic
				i += 3
				continue
			case strings.HasPrefix(s[i:], tripleLiteralQuote):
				state = StateMultiLiteral
				i += 3
				continue
			case ch == '"':
				state = StateBasic
			case ch == '\'':
				state = StateLiteral
			}
		case StateBasic:
			if ch == '"' {
				state = StateNone
			}
		case StateLiteral:
			if ch == '\'' {
				state = StateNone
			}
		case StateMultiBasic, StateMultiLiteral:
			quote := byte('"')
			if state == StateMultiLiteral {
				quote = '\''
			}
			if n := multilineCloseLen(s, i, quote); n > 0 {
				state = StateNone
				i += n
				continue
			}
		}
		i++
	}
	return -1, state
}

// multilineCloseLen returns the number of bytes in s[i:] that end a multiline
// string delimited by quote, or 0 when s[i:] does not close it. TOML allows one
// or two quote characters just before the closing delimiter, so a run of four
// or five quotes is content followed by the delimiter.
func multilineCloseLen(s string, i int, quote byte) int {
	n := 0
	for i+n < len(s) && n < 5 && s[i+n] == quote {
		n++
	}
	if n < 3 {
		return 0
	}
	return n
}

// StateInMultiline returns true if state is inside a multiline string.
func StateInMultiline(state StringState) bool {
	return state == StateMultiBasic || state == StateMultiLiteral
}

// WalkLinesOutsideMultiline walks lines while skipping callbacks inside
// multiline strings and inline tables.
func WalkLinesOutsideMultiline(lines []string, fn func(i int, line string, state StringState) LineWalkResult) {
	state := StateNone
	tableDepth, skipThrough := 0, -1
	for i, line := range lines {
		if i > skipThrough && !StateInMultiline(state) && tableDepth == 0 {
			result := fn(i, line, state)
			if result.Stop {
				return
			}
			skipThrough = result.AdvanceTo
		}
		_, delta, next := scanLine(line, state, '#', '{', '}')
		tableDepth += delta
		state = next
	}
}

// ExtractBlockKeyValue returns the unquoted value for a key in a TOML block.
func ExtractBlockKeyValue(lines []string, key string) string {
	value := ""
	WalkLinesOutsideMultiline(lines, func(_ int, line string, state StringState) LineWalkResult {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			return LineWalkResult{}
		}
		_, parsedValue, ok := ParseKeyValueWithState(trimmed, key, state)
		if ok {
			value = strings.Trim(parsedValue, "\"'")
			return LineWalkResult{Stop: true}
		}
		return LineWalkResult{}
	})
	return value
}

// MultilineValueEndIndex returns the index of the last line of a value that
// starts at startIdx.
func MultilineValueEndIndex(lines []string, startIdx int) int {
	if startIdx >= len(lines) {
		return startIdx
	}
	line := lines[startIdx]
	eqIdx, _, _ := scanLine(line, StateNone, '=', 0, 0)
	if eqIdx < 0 {
		return startIdx
	}
	valuePart := strings.TrimSpace(line[eqIdx+1:])

	var closesString func(string) bool
	switch {
	case strings.HasPrefix(valuePart, tripleBasicQuote):
		closesString = containsUnescapedTripleQuote
	case strings.HasPrefix(valuePart, tripleLiteralQuote):
		closesString = func(s string) bool { return strings.Contains(s, tripleLiteralQuote) }
	}
	if closesString != nil {
		if closesString(valuePart[3:]) {
			return startIdx
		}
		for i := startIdx + 1; i < len(lines); i++ {
			if closesString(lines[i]) {
				return i
			}
		}
		return startIdx
	}

	var opener, closer byte
	switch {
	case strings.HasPrefix(valuePart, "["):
		opener, closer = '[', ']'
	case strings.HasPrefix(valuePart, "{"):
		opener, closer = '{', '}'
	default:
		return startIdx
	}

	depth := 0
	state := StateNone
	for i := startIdx; i < len(lines); i++ {
		from := 0
		if i == startIdx {
			from = eqIdx + 1
		}
		var delta int
		_, delta, state = scanLine(lines[i][from:], state, '#', opener, closer)
		depth += delta
		if depth <= 0 {
			return i
		}
	}
	return startIdx
}

// containsUnescapedTripleQuote reports whether s contains an unescaped basic
// multiline-string delimiter.
func containsUnescapedTripleQuote(s string) bool {
	for search := s; ; {
		idx := strings.Index(search, tripleBasicQuote)
		if idx < 0 {
			return false
		}
		backslashes := 0
		for i := idx - 1; i >= 0 && search[i] == '\\'; i-- {
			backslashes++
		}
		if backslashes%2 == 0 {
			return true
		}
		search = search[idx+1:]
	}
}

// ParseKeyValueWithState extracts a simple key/value pair from a TOML line.
func ParseKeyValueWithState(line string, key string, state StringState) (string, string, bool) {
	commentPos, _ := ScanLineForComment(line, state)
	clean := line
	if commentPos >= 0 {
		clean = strings.TrimSpace(line[:commentPos])
	}
	left, value, ok := splitAssignment(clean)
	if !ok {
		return "", "", false
	}
	path, ok := ParseKeyPath(left)
	if !ok {
		return "", "", false
	}
	wantPath, ok := ParseKeyPath(key)
	if !ok || !slices.Equal(path, wantPath) {
		return "", "", false
	}
	return key, strings.TrimSpace(value), true
}

// FindKeyLine returns the first active or commented line for key.
func FindKeyLine(lines []string, key string) (KeyLine, bool) {
	if matches := findKeyMatches(lines, key); len(matches) > 0 {
		return matches[0].KeyLine, true
	}
	return KeyLine{}, false
}

// keyMatch is a line for a key along with the lines its value spans.
type keyMatch struct {
	KeyLine
	LineRange
}

// findKeyMatches returns every active or commented line for key in order.
func findKeyMatches(lines []string, key string) []keyMatch {
	var matches []keyMatch
	WalkLinesOutsideMultiline(lines, func(i int, line string, state StringState) LineWalkResult {
		end := i
		if _, ok := AssignmentKeyPath(line, state); ok {
			end = MultilineValueEndIndex(lines, i)
		}
		if parsed, ok := ParseKeyLineWithState(line, key, state); ok {
			matches = append(matches, keyMatch{parsed, LineRange{i, end}})
		}
		return LineWalkResult{AdvanceTo: end}
	})
	return matches
}

// ParseKeyLineWithState parses a key/value assignment line with explicit state.
func ParseKeyLineWithState(line string, key string, state StringState) (KeyLine, bool) {
	indentLen := len(line) - len(strings.TrimLeft(line, " \t"))
	indent := line[:indentLen]
	trimmed := strings.TrimLeft(line[indentLen:], " \t")
	commented := false
	if strings.HasPrefix(trimmed, "#") {
		commented = true
		trimmed = strings.TrimLeft(strings.TrimPrefix(trimmed, "#"), " \t")
	}
	commentPos, _ := ScanLineForComment(trimmed, state)
	clean := trimmed
	if commentPos >= 0 {
		clean = strings.TrimSpace(trimmed[:commentPos])
	}
	path, ok := assignmentKeyPath(clean)
	if !ok {
		return KeyLine{}, false
	}
	wantPath, ok := ParseKeyPath(key)
	if !ok || !slices.Equal(path, wantPath) {
		return KeyLine{}, false
	}
	inlineComment := InlineComment(trimmed, state)
	return KeyLine{Raw: line, Indent: indent, Commented: commented, InlineComment: inlineComment}, true
}

// InlineComment returns the trimmed inline comment portion of line, or "".
func InlineComment(line string, state StringState) string {
	commentPos, _ := ScanLineForComment(line, state)
	if commentPos < 0 {
		return ""
	}
	return strings.TrimSpace(line[commentPos:])
}

// BuildKeyLine renders a key/value line using indentation and inline comment
// from base.
func BuildKeyLine(base KeyLine, key string, value string, commented bool) string {
	indent := base.Indent
	prefix := ""
	if commented {
		prefix = "# "
	}
	line := fmt.Sprintf("%s%s%s = %s", indent, prefix, key, value)
	if base.InlineComment != "" {
		line += " " + base.InlineComment
	}
	return line
}

// EnsureCommented returns line with a leading comment marker.
func EnsureCommented(line string) string {
	trimmed := strings.TrimLeft(line, " \t")
	if strings.HasPrefix(trimmed, "#") {
		return line
	}
	indentLen := len(line) - len(strings.TrimLeft(line, " \t"))
	indent := line[:indentLen]
	return indent + "# " + strings.TrimLeft(line[indentLen:], " \t")
}

// FormatValue renders scalars, arrays and inline tables as TOML literals.
func FormatValue(value any) string {
	switch v := value.(type) {
	case string:
		return formatBasicString(v)
	case bool:
		return strconv.FormatBool(v)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return formatFloat(v, 64)
	case float32:
		return formatFloat(float64(v), 32)
	case time.Time:
		return v.Format(time.RFC3339Nano)
	case toml.LocalDateTime:
		return v.String()
	case toml.LocalDate:
		return v.String()
	case toml.LocalTime:
		return v.String()
	case []any:
		return formatArray(v)
	case []string:
		return formatArray(v)
	case map[string]any:
		keys := slices.Sorted(maps.Keys(v))
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			parts = append(parts, FormatKey(key)+" = "+FormatValue(v[key]))
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	default:
		return fmt.Sprintf("%v", v)
	}
}

// formatBasicString renders s as a TOML basic string using only TOML-valid
// escapes (\b, \t, \n, \f, \r, \", \\, and \uXXXX for other control bytes).
func formatBasicString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func formatFloat(v float64, bitSize int) string {
	switch {
	case math.IsNaN(v):
		return "nan"
	case math.IsInf(v, 1):
		return "inf"
	case math.IsInf(v, -1):
		return "-inf"
	}
	s := strconv.FormatFloat(v, 'g', -1, bitSize)
	if !strings.ContainsAny(s, ".eE") {
		s += ".0"
	}
	return s
}

func formatArray[T any](values []T) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = FormatValue(value)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// ParseHeader detects a TOML table header and extracts its name.
func ParseHeader(line string) (string, bool, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", false, false
	}
	commentPos, _ := ScanLineForComment(trimmed, StateNone)
	if commentPos >= 0 {
		trimmed = strings.TrimSpace(trimmed[:commentPos])
	}
	if strings.HasPrefix(trimmed, "[[") && strings.HasSuffix(trimmed, "]]") {
		name := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trimmed, "[["), "]]"))
		return name, true, name != ""
	}
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		name := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]"))
		return name, false, name != ""
	}
	return "", false, false
}

// AppendBlock appends a block to output with one blank line separator.
func AppendBlock(output *[]string, block []string) {
	trimmed := TrimEmptyLines(block)
	if len(trimmed) == 0 {
		return
	}
	if len(*output) > 0 && (*output)[len(*output)-1] != "" {
		*output = append(*output, "")
	}
	*output = append(*output, trimmed...)
}

// TrimEmptyLines removes leading and trailing blank lines.
func TrimEmptyLines(lines []string) []string {
	start := 0
	for start < len(lines) && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	end := len(lines)
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return lines[start:end]
}

// TrimTrailingEmptyLines removes trailing blank lines.
func TrimTrailingEmptyLines(lines []string) []string {
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return lines[:end]
}

// ParseKeyPath parses a TOML dotted key or table path into unescaped segments.
func ParseKeyPath(input string) ([]string, bool) {
	var parts []string
	rest := strings.TrimSpace(input)
	for rest != "" {
		var part string
		var ok bool
		part, rest, ok = parseKeyPathSegment(rest)
		if !ok {
			return nil, false
		}
		parts = append(parts, part)
		rest = strings.TrimSpace(rest)
		if rest == "" {
			break
		}
		if rest[0] != '.' {
			return nil, false
		}
		rest = strings.TrimSpace(rest[1:])
		if rest == "" {
			return nil, false
		}
	}
	if len(parts) == 0 {
		return nil, false
	}
	return parts, true
}

func parseKeyPathSegment(input string) (string, string, bool) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", "", false
	}
	switch input[0] {
	case '"':
		idx, ok := closingBasicStringIndex(input)
		if !ok {
			return "", "", false
		}
		// TOML hex escapes denote Unicode code points, not Go string bytes.
		var decoded struct{ Key string }
		if err := toml.Unmarshal([]byte("Key = "+input[:idx+1]), &decoded); err != nil {
			return "", "", false
		}
		return decoded.Key, input[idx+1:], true
	case '\'':
		idx := strings.Index(input[1:], "'")
		if idx < 0 {
			return "", "", false
		}
		idx++
		return input[1:idx], input[idx+1:], true
	default:
		end := 0
		for end < len(input) && input[end] != '.' {
			end++
		}
		part := strings.TrimSpace(input[:end])
		if part == "" {
			return "", "", false
		}
		return part, input[end:], true
	}
}

func closingBasicStringIndex(input string) (int, bool) {
	escaped := false
	for i := 1; i < len(input); i++ {
		ch := input[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			return i, true
		}
	}
	return 0, false
}

// FormatDottedKeyPath renders path as a TOML dotted key with quoted segments
// where required.
func FormatDottedKeyPath(path []string) string {
	parts := make([]string, 0, len(path))
	for _, part := range path {
		parts = append(parts, FormatKey(part))
	}
	return strings.Join(parts, ".")
}

// FormatKey renders key as a TOML bare key when possible, otherwise as a basic
// quoted key.
func FormatKey(key string) string {
	if isBareKey(key) {
		return key
	}
	return formatBasicString(key)
}

func isBareKey(key string) bool {
	if key == "" {
		return false
	}
	for _, r := range key {
		if (r >= 'A' && r <= 'Z') ||
			(r >= 'a' && r <= 'z') ||
			(r >= '0' && r <= '9') ||
			r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// AssignmentKeyPath returns the key path assigned by an uncommented line.
func AssignmentKeyPath(line string, state StringState) ([]string, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if strings.HasPrefix(trimmed, "#") {
		return nil, false
	}
	commentPos, _ := ScanLineForComment(trimmed, state)
	clean := trimmed
	if commentPos >= 0 {
		clean = strings.TrimSpace(trimmed[:commentPos])
	}
	return assignmentKeyPath(clean)
}

func assignmentKeyPath(clean string) ([]string, bool) {
	left, _, ok := splitAssignment(clean)
	if !ok {
		return nil, false
	}
	return ParseKeyPath(strings.TrimSpace(left))
}

// splitAssignment ignores equals signs inside quoted key segments.
func splitAssignment(line string) (string, string, bool) {
	i, _, _ := scanLine(line, StateNone, '=', 0, 0)
	if i < 0 {
		return line, "", false
	}
	return line[:i], line[i+1:], true
}

// HasActiveKey reports whether the block contains an uncommented assignment for key.
func HasActiveKey(lines []string, key string) bool {
	path, ok := ParseKeyPath(key)
	if !ok {
		return false
	}
	for info := range Assignments(lines) {
		if slices.Equal(info.KeyPath, path) {
			return true
		}
	}
	return false
}

// HasAnyActiveKey reports whether the block has any uncommented assignment
// strictly beneath prefix, or any assignment at all when prefix is omitted.
func HasAnyActiveKey(lines []string, prefix ...string) bool {
	for info := range Assignments(lines) {
		if len(info.KeyPath) > len(prefix) && PathHasPrefix(info.KeyPath, prefix) {
			return true
		}
	}
	return false
}

// StripLineComment returns line with any trailing TOML comment removed.
func StripLineComment(line string) string {
	commentPos, _ := ScanLineForComment(line, StateNone)
	if commentPos < 0 {
		return line
	}
	return line[:commentPos]
}

// PathHasPrefix reports whether path begins with all segments of prefix.
func PathHasPrefix(path []string, prefix []string) bool {
	return len(path) >= len(prefix) && slices.Equal(path[:len(prefix)], prefix)
}

// ValueAtPath walks nested map[string]any tables along path and returns the
// value when present.
func ValueAtPath(root map[string]any, path []string) (any, bool) {
	var current any = root
	for _, part := range path {
		table, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = table[part]
		if !ok {
			return nil, false
		}
	}
	return current, true
}
