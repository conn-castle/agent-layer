package codextools

import (
	"strings"
	"testing"
)

// Aliases stay within Codex's alphabet and off its reserved mcp__ prefix.
func TestDynamicNames(t *testing.T) {
	used := map[string]hostTool{}
	for _, pair := range [][2]string{{"wf", "search.docs"}, {"wf", "search_docs"}, {"mcp", "ping"}, {strings.Repeat("s", 64), strings.Repeat("t", 80)}} {
		alias := dynamicName(pair[0], pair[1], used)
		if _, dup := used[alias]; dup || alias == "" || len(alias) > 128 || strings.HasPrefix(alias, "mcp__") || strings.ContainsAny(alias, ". ") {
			t.Fatalf("invalid or duplicate dynamic tool alias %q for %v", alias, pair)
		}
		used[alias] = hostTool{name: pair[1]}
	}
}
