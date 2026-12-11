package install

import (
	"encoding/json"
	"errors"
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
		if got := ownershipPolicyForPath(tc.path); got != tc.want {
			t.Fatalf("ownershipPolicyForPath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestBuildOwnershipComparable_MemoryMarkerErrors(t *testing.T) {
	_, err := buildOwnershipComparable("docs/agent-layer/BACKLOG.md", []byte("# BACKLOG\n\nmissing marker\n"))
	if err == nil {
		t.Fatal("expected missing marker error")
	}
	var compErr ownershipComparableError
	if !errors.As(err, &compErr) {
		t.Fatalf("expected ownershipComparableError, got %T", err)
	}
	if compErr.reasonCode != ownershipReasonSectionMarkerMissing {
		t.Fatalf("reasonCode = %q, want %q", compErr.reasonCode, ownershipReasonSectionMarkerMissing)
	}

	ambiguous := strings.Join([]string{
		"# BACKLOG",
		"<!-- ENTRIES START -->",
		"content",
		"<!-- ENTRIES START -->",
		"",
	}, "\n")
	_, err = buildOwnershipComparable("docs/agent-layer/BACKLOG.md", []byte(ambiguous))
	if err == nil {
		t.Fatal("expected ambiguous marker error")
	}
	if !errors.As(err, &compErr) {
		t.Fatalf("expected ownershipComparableError, got %T", err)
	}
	if compErr.reasonCode != ownershipReasonSectionMarkerAmbiguous {
		t.Fatalf("reasonCode = %q, want %q", compErr.reasonCode, ownershipReasonSectionMarkerAmbiguous)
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

func TestOwnershipComparableError_ErrorAndUnwrap(t *testing.T) {
	inner := errors.New("boom")
	err := ownershipComparableError{reasonCode: ownershipReasonPolicyPayloadInvalid, err: inner}
	if err.Error() != "boom" {
		t.Fatalf("Error() = %q", err.Error())
	}
	if !errors.Is(err, inner) {
		t.Fatal("expected wrapped error")
	}
}
