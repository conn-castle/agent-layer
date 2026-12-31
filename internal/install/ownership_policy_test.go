package install

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestOwnershipPolicyForPath(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{path: commandsAllowRelPath, want: ""},
		{path: "docs/agent-layer/ROADMAP.md", want: ownershipPolicyMemoryRoadmap},
		{path: "docs/agent-layer/BACKLOG.md", want: ownershipPolicyMemoryEntries},
		{path: "docs/agent-layer/CONTEXT.md", want: ownershipPolicyMemoryEntries},
		{path: ".agent-layer/config.toml", want: ""},
	}
	for _, tc := range cases {
		got, err := ownershipPolicyForPath(tc.path)
		if err != nil {
			t.Fatalf("ownershipPolicyForPath(%q) error = %v", tc.path, err)
		}
		if got != tc.want {
			t.Fatalf("ownershipPolicyForPath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestBuildOwnershipComparable_MemoryMarkerErrors(t *testing.T) {
	const marker = "<!-- ENTRIES START -->\n"
	for content, want := range map[string]string{
		"# BACKLOG\n\nmissing marker\n":               "missing",
		"# BACKLOG\n" + marker + "content\n" + marker: "must appear exactly once",
	} {
		_, err := buildOwnershipComparable("docs/agent-layer/BACKLOG.md", []byte(content))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("buildOwnershipComparable(%q) error = %v, want %q", content, err, want)
		}
	}
}

func TestOwnershipPolicyPayload_RoundTrip(t *testing.T) {
	memoryContent := "# COMMANDS\n\nheader\n\n<!-- ENTRIES START -->\n\n- x\n"
	memoryComp, err := buildOwnershipComparable("docs/agent-layer/COMMANDS.md", []byte(memoryContent))
	if err != nil {
		t.Fatalf("build memory comparable: %v", err)
	}
	memoryPayload, err := ownershipPolicyPayload(memoryComp)
	if err != nil {
		t.Fatalf("ownershipPolicyPayload(memory): %v", err)
	}
	memoryParsed, err := parseMemoryPolicyPayload(memoryComp.PolicyID, memoryPayload)
	if err != nil {
		t.Fatalf("parseMemoryPolicyPayload: %v", err)
	}
	if memoryParsed.ManagedSectionHash != memoryComp.ManagedHash {
		t.Fatalf("managed hash mismatch: got %q want %q", memoryParsed.ManagedSectionHash, memoryComp.ManagedHash)
	}

}

func TestParseMemoryPolicyPayload_ErrorPaths(t *testing.T) {
	if _, err := parseMemoryPolicyPayload(ownershipPolicyMemoryEntries, nil); err == nil {
		t.Fatal("expected empty payload error")
	}
	if _, err := parseMemoryPolicyPayload(ownershipPolicyMemoryEntries, json.RawMessage("{bad")); err == nil {
		t.Fatal("expected decode error")
	}

	wrongMarker, err := json.Marshal(memoryPolicyPayload{
		Marker:             ownershipMarkerPhasesStart,
		ManagedSectionHash: "abc",
	})
	if err != nil {
		t.Fatalf("marshal wrongMarker: %v", err)
	}
	if _, err := parseMemoryPolicyPayload(ownershipPolicyMemoryEntries, wrongMarker); err == nil {
		t.Fatal("expected marker mismatch error")
	}

	missingHash, err := json.Marshal(memoryPolicyPayload{
		Marker: ownershipMarkerEntriesStart,
	})
	if err != nil {
		t.Fatalf("marshal missingHash: %v", err)
	}
	if _, err := parseMemoryPolicyPayload(ownershipPolicyMemoryEntries, missingHash); err == nil {
		t.Fatal("expected missing managed_section_hash error")
	}
}

func TestComparableFromManifestEntry_MissingFullHash(t *testing.T) {
	_, err := comparableFromManifestEntry(manifestFileEntry{Path: ".agent-layer/config.toml", FullHashNormalized: ""})
	if err == nil {
		t.Fatal("expected missing full hash error")
	}
}

func TestComparableFromManifestEntry_ErrorPaths(t *testing.T) {
	_, err := comparableFromManifestEntry(manifestFileEntry{Path: "x", FullHashNormalized: "abc", PolicyID: "unknown_policy"})
	if err == nil {
		t.Fatal("expected unknown policy error")
	}

	payload, marshalErr := json.Marshal(memoryPolicyPayload{Marker: ownershipMarkerEntriesStart, ManagedSectionHash: "hash"})
	if marshalErr != nil {
		t.Fatalf("marshal payload: %v", marshalErr)
	}
	_, err = comparableFromManifestEntry(manifestFileEntry{Path: "x", FullHashNormalized: "abc", PolicyID: ownershipPolicyMemoryRoadmap, PolicyPayload: payload})
	if err == nil {
		t.Fatal("expected marker mismatch error")
	}
}
