// Package vscodesettings locates and merges Agent Layer's root-level managed
// block in VS Code JSONC settings files.
package vscodesettings

import (
	"fmt"
	"strings"
)

// ManagedBlockStart and ManagedBlockEnd delimit Agent Layer's settings block.
const (
	ManagedBlockStart = "// >>> agent-layer"
	ManagedBlockEnd   = "// <<< agent-layer"
)

// ValidateManagedMarkers validates root-level managed block markers in raw
// JSONC content after normalizing CRLF/CR line endings. Returns nil when
// markers are absent or form a single ordered start/end pair.
func ValidateManagedMarkers(content string) error {
	lines := strings.Split(normalizeNewlines(content), "\n")
	_, _, err := validateManagedMarkerLines(lines)
	return err
}

// HasManagedBlock reports whether data contains root-level managed block start
// and end markers. Duplicate or misordered markers still count as present;
// ValidateManagedMarkers reports those as conflicts.
func HasManagedBlock(data []byte) bool {
	starts, ends := ManagedMarkerLines(strings.Split(normalizeNewlines(string(data)), "\n"))
	return len(starts) > 0 && len(ends) > 0
}

// validateManagedMarkerLines returns the root-level start/end line indices
// (both -1 when no markers are present) or an error if markers are malformed.
func validateManagedMarkerLines(lines []string) (start, end int, err error) {
	starts, ends := ManagedMarkerLines(lines)
	if len(starts) > 1 {
		return -1, -1, fmt.Errorf("duplicate managed block start")
	}
	if len(ends) > 1 {
		return -1, -1, fmt.Errorf("duplicate managed block end")
	}
	if len(starts) == 0 && len(ends) == 0 {
		return -1, -1, nil
	}
	if len(starts) == 0 || len(ends) == 0 {
		return -1, -1, fmt.Errorf("managed block markers are incomplete")
	}
	if ends[0] < starts[0] {
		return -1, -1, fmt.Errorf("managed block end appears before start")
	}
	return starts[0], ends[0], nil
}

// ManagedMarkerLines returns the indices of complete marker lines directly in
// the root object of normalized JSONC lines. Marker text inside strings, block
// comments, nested objects or arrays, and comments outside the root object does
// not count as a managed boundary. Callers still validate the document grammar.
func ManagedMarkerLines(lines []string) (starts, ends []int) {
	depth := 0
	blockComment, quoted, escaped := false, false, false
	for index, line := range lines {
		if depth == 1 && !blockComment && !quoted {
			switch strings.TrimSpace(line) {
			case ManagedBlockStart:
				starts = append(starts, index)
			case ManagedBlockEnd:
				ends = append(ends, index)
			}
		}
	scan:
		for i := 0; i < len(line); i++ {
			ch := line[i]
			switch {
			case blockComment:
				if ch == '*' && i+1 < len(line) && line[i+1] == '/' {
					blockComment = false
					i++
				}
			case quoted:
				switch {
				case escaped:
					escaped = false
				case ch == '\\':
					escaped = true
				case ch == '"':
					quoted = false
				}
			case ch == '/' && i+1 < len(line) && line[i+1] == '/':
				break scan
			case ch == '/' && i+1 < len(line) && line[i+1] == '*':
				blockComment = true
				i++
			case ch == '"':
				quoted = true
			case ch == '{' || ch == '[':
				depth++
			case ch == '}' || ch == ']':
				depth--
			}
		}
	}
	return starts, ends
}
