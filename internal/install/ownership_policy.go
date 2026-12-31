package install

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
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

// legacyCatalogSkillRelPathPrefixes lists retired or pre-rename catalog skill
// prefixes that are no longer in cli-skills-catalog.toml but remain classified
// under ownershipPolicyCatalogSkills so repos that have not yet converted or
// renamed those directories still receive the catalog policy.
var legacyCatalogSkillRelPathPrefixes = []string{
	".agent-layer/skills/tavily-web/",
	".agent-layer/skills/playwright/",
	".agent-layer/skills/playwright-cli/",
	".agent-layer/skills/find-docs/",
	".agent-layer/skills/agent-dispatch/",
}

// catalogSkillRelPathPrefixes lists the .agent-layer/skills/<id>/ prefixes that
// are managed by current or historical skill catalogs. Current catalog entries
// are derived from templates.LoadCLISkillCatalog(); legacy entries stay listed
// for repos that have not yet run the renaming or conversion upgrade.
var catalogSkillRelPathPrefixes = mustCatalogSkillRelPathPrefixes()

func mustCatalogSkillRelPathPrefixes() []string {
	entries, err := templates.LoadCLISkillCatalog()
	if err != nil {
		panic(fmt.Sprintf("load embedded CLI skills catalog: %v", err))
	}
	return buildCatalogSkillRelPathPrefixes(entries)
}

func buildCatalogSkillRelPathPrefixes(entries []templates.CLISkillCatalogEntry) []string {
	seen := make(map[string]struct{}, len(entries)+len(legacyCatalogSkillRelPathPrefixes))
	prefixes := make([]string, 0, len(entries)+len(legacyCatalogSkillRelPathPrefixes))
	add := func(prefix string) {
		if _, ok := seen[prefix]; ok {
			return
		}
		seen[prefix] = struct{}{}
		prefixes = append(prefixes, prefix)
	}
	for _, entry := range entries {
		add(".agent-layer/skills/" + entry.ID + "/")
	}
	for _, prefix := range legacyCatalogSkillRelPathPrefixes {
		add(prefix)
	}
	return prefixes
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

func ownershipPolicyForPath(relPath string) string {
	return ownershipPolicyForCatalog(relPath, catalogSkillRelPathPrefixes)
}

// ownershipPolicyForCatalog classifies relPath, treating catalogSkillPrefixes
// as the complete set of catalog-skill path prefixes.
func ownershipPolicyForCatalog(relPath string, catalogSkillPrefixes []string) string {
	if relPath == roadmapPath {
		return ownershipPolicyMemoryRoadmap
	}
	if _, ok := memoryEntriesPaths[relPath]; ok {
		return ownershipPolicyMemoryEntries
	}
	for _, prefix := range catalogSkillPrefixes {
		if strings.HasPrefix(relPath, prefix) {
			return ownershipPolicyCatalogSkills
		}
	}
	return ""
}

func buildOwnershipComparable(relPath string, content []byte) (ownershipComparable, error) {
	return ownershipComparableForPolicy(ownershipPolicyForPath(relPath), content)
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
