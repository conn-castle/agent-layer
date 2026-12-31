package install

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/conn-castle/agent-layer/internal/templates"
)

const (
	ownershipPolicyMemoryEntries = "memory_entries_v1"
	ownershipPolicyMemoryRoadmap = "memory_roadmap_v1"
	ownershipPolicyCatalogSkills = "catalog_skills_v1"

	ownershipMarkerEntriesStart = "<!-- ENTRIES START -->"
	ownershipMarkerPhasesStart  = "<!-- PHASES START -->"

	pinVersionRelPath = ".agent-layer/al.version"
)

// catalogSkillRelPathPrefixes returns the .agent-layer/skills/<id>/ prefixes
// that are managed by current or historical skill catalogs. Paths under these
// prefixes are assigned ownershipPolicyCatalogSkills for manifest hashing and
// validation. Current ids come from the embedded catalog. Retired and
// pre-rename ids stay listed so a repo that has not yet run the converting or
// renaming upgrade still receives the catalog policy.
func catalogSkillRelPathPrefixes() ([]string, error) {
	catalog, err := templates.LoadCLISkillCatalog()
	if err != nil {
		return nil, err
	}
	prefixes := []string{
		".agent-layer/skills/tavily-web/",
		".agent-layer/skills/playwright/",
		".agent-layer/skills/playwright-cli/",
		".agent-layer/skills/find-docs/",
		".agent-layer/skills/agent-dispatch/",
	}
	prefixes = slices.Grow(prefixes, len(catalog))
	for _, entry := range catalog {
		prefixes = append(prefixes, ".agent-layer/skills/"+entry.ID+"/")
	}
	return prefixes, nil
}

const (
	ownershipReasonSectionMarkerMissing   = "section_marker_missing"
	ownershipReasonSectionMarkerAmbiguous = "section_marker_ambiguous"
)

var memoryEntriesPaths = map[string]struct{}{
	issuesPath:                      {},
	backlogPath:                     {},
	"docs/agent-layer/DECISIONS.md": {},
	"docs/agent-layer/COMMANDS.md":  {},
	"docs/agent-layer/CONTEXT.md":   {},
}

type ownershipComparable struct {
	PolicyID    string
	FullHash    string
	ManagedHash string
}

type memoryPolicyPayload struct {
	Marker             string `json:"marker"`
	ManagedSectionHash string `json:"managed_section_hash"`
}

type ownershipComparableError struct {
	reasonCode string
	err        error
}

func (e ownershipComparableError) Error() string {
	return e.err.Error()
}

func (e ownershipComparableError) Unwrap() error {
	return e.err
}

func memoryOwnershipPolicyForPath(relPath string) string {
	if relPath == roadmapPath {
		return ownershipPolicyMemoryRoadmap
	}
	if _, ok := memoryEntriesPaths[relPath]; ok {
		return ownershipPolicyMemoryEntries
	}
	return ""
}

func ownershipPolicyForPath(relPath string) (string, error) {
	if policy := memoryOwnershipPolicyForPath(relPath); policy != "" {
		return policy, nil
	}
	if !strings.HasPrefix(relPath, ".agent-layer/skills/") {
		return "", nil
	}
	prefixes, err := catalogSkillRelPathPrefixes()
	if err != nil {
		return "", err
	}
	return ownershipPolicyForCatalog(relPath, prefixes), nil
}

// ownershipPolicyForCatalog classifies relPath, treating catalogSkillPrefixes
// as the complete set of catalog-skill path prefixes.
func ownershipPolicyForCatalog(relPath string, catalogSkillPrefixes []string) string {
	if policy := memoryOwnershipPolicyForPath(relPath); policy != "" {
		return policy
	}
	for _, prefix := range catalogSkillPrefixes {
		if strings.HasPrefix(relPath, prefix) {
			return ownershipPolicyCatalogSkills
		}
	}
	return ""
}

func buildOwnershipComparable(relPath string, content []byte) (ownershipComparable, error) {
	policy, err := ownershipPolicyForPath(relPath)
	if err != nil {
		return ownershipComparable{}, err
	}
	return ownershipComparableForPolicy(policy, content)
}

func ownershipComparableForPolicy(policyID string, content []byte) (ownershipComparable, error) {
	normalizedContent := normalizeTemplateContent(string(content))
	out := ownershipComparable{
		PolicyID: policyID,
		FullHash: hashOwnershipString(normalizedContent),
	}

	if marker, ok := memorySectionMarker(policyID); ok {
		section, reasonCode, err := managedMarkerSection(string(content), marker)
		if err != nil {
			return ownershipComparable{}, ownershipComparableError{reasonCode: reasonCode, err: err}
		}
		out.ManagedHash = hashOwnershipString(section)
	}
	return out, nil
}

func memorySectionMarker(policyID string) (string, bool) {
	switch policyID {
	case ownershipPolicyMemoryEntries:
		return ownershipMarkerEntriesStart, true
	case ownershipPolicyMemoryRoadmap:
		return ownershipMarkerPhasesStart, true
	default:
		return "", false
	}
}

func ownershipPolicyPayload(comp ownershipComparable) (json.RawMessage, error) {
	switch comp.PolicyID {
	case ownershipPolicyMemoryEntries:
		payload := memoryPolicyPayload{
			Marker:             ownershipMarkerEntriesStart,
			ManagedSectionHash: comp.ManagedHash,
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		return data, nil
	case ownershipPolicyMemoryRoadmap:
		payload := memoryPolicyPayload{
			Marker:             ownershipMarkerPhasesStart,
			ManagedSectionHash: comp.ManagedHash,
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		return data, nil
	case ownershipPolicyCatalogSkills:
		// Catalog skills carry no payload; the manifest entry's full hash is the
		// only check needed (the wizard fully owns add/remove decisions).
		return nil, nil
	default:
		return nil, nil
	}
}

func comparableKey(comp ownershipComparable) string {
	switch comp.PolicyID {
	case ownershipPolicyMemoryEntries, ownershipPolicyMemoryRoadmap:
		return comp.ManagedHash
	case ownershipPolicyCatalogSkills:
		return comp.FullHash
	default:
		return comp.FullHash
	}
}

func comparableFromManifestEntry(entry manifestFileEntry) (ownershipComparable, error) {
	comp := ownershipComparable{
		PolicyID: entry.PolicyID,
		FullHash: entry.FullHashNormalized,
	}
	if strings.TrimSpace(comp.FullHash) == "" {
		return ownershipComparable{}, fmt.Errorf("manifest entry %s missing full hash", entry.Path)
	}
	switch entry.PolicyID {
	case "":
		return comp, nil
	case ownershipPolicyMemoryEntries, ownershipPolicyMemoryRoadmap:
		payload, err := parseMemoryPolicyPayload(entry.PolicyID, entry.PolicyPayload)
		if err != nil {
			return ownershipComparable{}, err
		}
		comp.ManagedHash = payload.ManagedSectionHash
	case ownershipPolicyCatalogSkills:
		// No payload — the full hash already captured above is the only
		// comparison key for catalog skill files.
	default:
		return ownershipComparable{}, fmt.Errorf("unknown ownership policy_id %q", entry.PolicyID)
	}
	return comp, nil
}

func validatePolicyPayload(policyID string, payload json.RawMessage) (ownershipComparable, error) {
	entry := manifestFileEntry{
		Path:               "<validation>",
		PolicyID:           policyID,
		PolicyPayload:      payload,
		FullHashNormalized: strings.Repeat("0", 64),
	}
	return comparableFromManifestEntry(entry)
}

func parseMemoryPolicyPayload(policyID string, payload json.RawMessage) (memoryPolicyPayload, error) {
	if len(payload) == 0 {
		return memoryPolicyPayload{}, fmt.Errorf("policy %s requires payload", policyID)
	}
	var parsed memoryPolicyPayload
	if err := json.Unmarshal(payload, &parsed); err != nil {
		return memoryPolicyPayload{}, fmt.Errorf("decode memory payload: %w", err)
	}
	expectedMarker := ownershipMarkerEntriesStart
	if policyID == ownershipPolicyMemoryRoadmap {
		expectedMarker = ownershipMarkerPhasesStart
	}
	if parsed.Marker != expectedMarker {
		return memoryPolicyPayload{}, fmt.Errorf("memory payload marker %q does not match expected %q", parsed.Marker, expectedMarker)
	}
	if strings.TrimSpace(parsed.ManagedSectionHash) == "" {
		return memoryPolicyPayload{}, fmt.Errorf("memory payload managed_section_hash is required")
	}
	return parsed, nil
}

func managedMarkerSection(content string, marker string) (string, string, error) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")
	markerLineIndex := -1
	for idx, line := range lines {
		if strings.TrimSpace(line) != marker {
			continue
		}
		if markerLineIndex >= 0 {
			return "", ownershipReasonSectionMarkerAmbiguous, fmt.Errorf("ownership marker %q must appear exactly once as a standalone line", marker)
		}
		markerLineIndex = idx
	}
	if markerLineIndex < 0 {
		return "", ownershipReasonSectionMarkerMissing, fmt.Errorf("ownership marker %q missing", marker)
	}
	return normalizeTemplateContent(strings.Join(lines[:markerLineIndex+1], "\n")), "", nil
}

func hashOwnershipString(content string) string {
	sum := sha256.Sum256([]byte(content))
	return fmt.Sprintf("%x", sum[:])
}
