package install

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aymanbagabas/go-udiff"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/projectpaths"
	"github.com/conn-castle/agent-layer/internal/templates"
)

const (
	// DefaultDiffMaxLines is the default maximum number of diff lines shown per file.
	DefaultDiffMaxLines = 40
	// diffLineCapFlagName is the CLI flag name used to raise per-file diff line caps.
	diffLineCapFlagName = "--diff-lines"
)

// DiffPreviewCategory classifies the ownership category of a diff preview.
type DiffPreviewCategory string

const (
	// DiffPreviewCategoryManaged identifies a managed template file under .agent-layer/.
	DiffPreviewCategoryManaged DiffPreviewCategory = "managed"
	// DiffPreviewCategoryMemory identifies a memory document under docs/agent-layer/.
	DiffPreviewCategoryMemory DiffPreviewCategory = "memory"
	// DiffPreviewCategoryStatusline identifies an editable user-owned statusline source.
	DiffPreviewCategoryStatusline DiffPreviewCategory = "statusline"
)

// DiffPreview is a user-facing, per-file diff preview used by upgrade prompts and plans.
type DiffPreview struct {
	Path         string
	Category     DiffPreviewCategory
	UnifiedDiff  string
	LinesAdded   int
	LinesRemoved int
}

func diffPreviewCategoryForPath(relPath string) DiffPreviewCategory {
	normalized := normalizeRelPath(strings.TrimSpace(relPath))
	if _, ok := statuslineSourceByRelPath(normalized); ok {
		return DiffPreviewCategoryStatusline
	}
	if projectpaths.Contains(docsAgentLayerDir, normalized) {
		return DiffPreviewCategoryMemory
	}
	return DiffPreviewCategoryManaged
}

func normalizeDiffMaxLines(value int) int {
	if value <= 0 {
		return DefaultDiffMaxLines
	}
	return value
}

func (inst *installer) buildManagedDiffPreviews(entries []string) ([]DiffPreview, map[string]DiffPreview, error) {
	templatePathByRel, err := inst.managedTemplatePathByRel()
	if err != nil {
		return nil, nil, err
	}
	filtered := inst.filterMigrationCoveredDiffs(entries)
	previews, err := inst.buildDiffPreviews(filtered, templatePathByRel)
	if err != nil {
		return nil, nil, err
	}
	return previews, indexDiffPreviews(previews), nil
}

// filterMigrationCoveredDiffs removes non-rename migration coverage from reviews
// built after migrations run. Rename sources are gone; destination diffs describe
// pending template overwrites and must remain visible.
func (inst *installer) filterMigrationCoveredDiffs(entries []string) []string {
	if len(inst.migrationManifestCoverage) == 0 || len(entries) == 0 {
		return entries
	}
	filtered := make([]string, 0, len(entries))
	for _, entry := range entries {
		if isCoveredByMigration(entry, inst.migrationManifestCoverage) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

func (inst *installer) buildMemoryDiffPreviews(entries []string) ([]DiffPreview, map[string]DiffPreview, error) {
	templatePathByRel, err := inst.memoryTemplatePathByRel()
	if err != nil {
		return nil, nil, err
	}
	previews, err := inst.buildDiffPreviews(entries, templatePathByRel)
	if err != nil {
		return nil, nil, err
	}
	return previews, indexDiffPreviews(previews), nil
}

func indexDiffPreviews(previews []DiffPreview) map[string]DiffPreview {
	index := make(map[string]DiffPreview, len(previews))
	for _, preview := range previews {
		index[filepath.ToSlash(preview.Path)] = preview
	}
	return index
}

func (inst *installer) buildDiffPreviews(entries []string, templatePathByRel map[string]string) ([]DiffPreview, error) {
	out := make([]DiffPreview, 0, len(entries))
	for _, entry := range entries {
		preview, err := inst.buildSingleDiffPreview(entry, templatePathByRel)
		if err != nil {
			return nil, err
		}
		out = append(out, preview)
	}
	return out, nil
}

func (inst *installer) buildSingleDiffPreview(relPath string, templatePathByRel map[string]string) (DiffPreview, error) {
	relPath = filepath.ToSlash(relPath)
	if relPath == "" {
		return DiffPreview{}, fmt.Errorf(messages.InstallDiffPreviewPathRequired)
	}
	if relPath == pinVersionRelPath {
		return inst.pinVersionDiffPreview(relPath)
	}

	// Report a missing mapping before any read error for the local file.
	if strings.TrimSpace(templatePathByRel[relPath]) == "" {
		return DiffPreview{}, fmt.Errorf(messages.InstallMissingTemplatePathMappingFmt, relPath)
	}
	localPath := filepath.Join(inst.root, filepath.FromSlash(relPath))
	readFile := inst.sys.ReadFile
	if _, ok := statuslineSourceByRelPath(relPath); ok {
		readFile = inst.readStatuslineSource
	}
	localBytes, err := readFile(localPath)
	if err != nil {
		return DiffPreview{}, err
	}
	return inst.buildSingleDiffPreviewFromBytes(relPath, templatePathByRel, localBytes)
}

// buildSingleDiffPreviewFromBytes renders relPath's template diff against
// localBytes, which may come from a path a migration will move to relPath.
func (inst *installer) buildSingleDiffPreviewFromBytes(relPath string, templatePathByRel map[string]string, localBytes []byte) (DiffPreview, error) {
	relPath = filepath.ToSlash(relPath)
	templatePath := templatePathByRel[relPath]
	if strings.TrimSpace(templatePath) == "" {
		return DiffPreview{}, fmt.Errorf(messages.InstallMissingTemplatePathMappingFmt, relPath)
	}

	templateBytes, err := templates.Read(templatePath)
	if err != nil {
		return DiffPreview{}, err
	}
	if templatePath == templateGitignoreBlock {
		merged, mergeErr := mergeGitignoreBlockTemplate(localBytes, templateBytes)
		if mergeErr != nil {
			return DiffPreview{}, fmt.Errorf(messages.InstallGitignoreMergeTrackingFmt, relPath, mergeErr)
		}
		templateBytes = merged
	}

	fromName := relPath
	toName := relPath
	fromContent := normalizeTemplateContent(string(localBytes))
	toContent := normalizeTemplateContent(string(templateBytes))

	if marker, ok := sectionAwareMarkerForPath(relPath); ok {
		localManaged, _, err := splitSectionAwareContent(relPath, marker, localBytes)
		if err != nil {
			return DiffPreview{}, err
		}
		templateManaged, _, err := splitSectionAwareContent(relPath, marker, templateBytes)
		if err != nil {
			return DiffPreview{}, err
		}
		fromName = relPath + " (current managed section)"
		toName = relPath + " (template managed section)"
		fromContent = normalizeTemplateContent(localManaged)
		toContent = normalizeTemplateContent(templateManaged)
	}

	return inst.renderDiffPreview(relPath, fromName, toName, fromContent, toContent), nil
}

func (inst *installer) pinVersionDiffPreview(relPath string) (DiffPreview, error) {
	path := filepath.Join(inst.root, ".agent-layer", "al.version")
	current := ""
	if data, err := inst.sys.ReadFile(path); err == nil {
		current = strings.TrimSpace(string(data))
	}
	target := strings.TrimSpace(inst.pinVersion)

	from := ""
	if current != "" {
		from = current + "\n"
	}
	to := ""
	if target != "" {
		to = target + "\n"
	}

	return inst.renderDiffPreview(
		relPath,
		pinVersionRelPath+" (current)",
		pinVersionRelPath+" (target)",
		from,
		to,
	), nil
}

// renderDiffPreview renders path's diff preview from fromContent to toContent,
// capped at the installer's per-file diff line limit.
func (inst *installer) renderDiffPreview(path string, fromName string, toName string, fromContent string, toContent string) DiffPreview {
	rendered, added, removed := renderTruncatedUnifiedDiff(fromName, toName, fromContent, toContent, inst.diffMaxLines)
	return DiffPreview{
		Path:         path,
		Category:     diffPreviewCategoryForPath(path),
		UnifiedDiff:  rendered,
		LinesAdded:   added,
		LinesRemoved: removed,
	}
}

// renderTruncatedUnifiedDiff renders a normalized unified diff capped at
// maxLines, and also reports the full added/removed line counts (computed
// before truncation so callers can show accurate stats even when the diff
// body itself is shortened).
func renderTruncatedUnifiedDiff(fromName string, toName string, fromContent string, toContent string, maxLines int) (string, int, int) {
	if equivalentNormalizedLineMultisets(fromContent, toContent) {
		return "", 0, 0
	}
	limit := normalizeDiffMaxLines(maxLines)
	diff := normalizeUnifiedDiffPreview(udiff.Unified(fromName, toName, fromContent, toContent))
	lines := splitDiffLines(diff)
	added, removed := countDiffLineStats(lines)
	if len(lines) <= limit {
		return ensureTrailingNewline(strings.Join(lines, "\n")), added, removed
	}
	truncated := lines[:limit]
	truncated = append(
		truncated,
		fmt.Sprintf("... (truncated to %d lines; rerun with %s <n> to see more)", limit, diffLineCapFlagName),
	)
	return ensureTrailingNewline(strings.Join(truncated, "\n")), added, removed
}

// equivalentNormalizedLineMultisets reports whether two complete files differ
// only by line order or trailing horizontal whitespace. Counts are retained so
// duplicate lines cannot make a real addition or removal disappear.
func equivalentNormalizedLineMultisets(left string, right string) bool {
	counts := make(map[string]int)
	for _, line := range strings.Split(left, "\n") {
		counts[normalizeComparableDiffPayload(line)]++
	}
	for _, line := range strings.Split(right, "\n") {
		key := normalizeComparableDiffPayload(line)
		counts[key]--
		if counts[key] == 0 {
			delete(counts, key)
		}
	}
	return len(counts) == 0
}

// countDiffLineStats counts unified-diff added (`+`) and removed (`-`) body
// lines. Only lines after the first `@@` hunk header are counted, so file
// headers (`--- path` / `+++ path`) are skipped without misclassifying body
// lines whose content happens to start with `---` or `+++` (e.g. YAML
// frontmatter delimiters in template files).
func countDiffLineStats(lines []string) (added, removed int) {
	inBody := false
	for _, line := range lines {
		if !inBody {
			if strings.HasPrefix(line, "@@") {
				inBody = true
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "+"):
			added++
		case strings.HasPrefix(line, "-"):
			removed++
		}
	}
	return added, removed
}

func splitDiffLines(content string) []string {
	trimmed := strings.TrimRight(content, "\n")
	if trimmed == "" {
		return []string{}
	}
	return strings.Split(trimmed, "\n")
}

func ensureTrailingNewline(content string) string {
	if content == "" {
		return ""
	}
	if strings.HasSuffix(content, "\n") {
		return content
	}
	return content + "\n"
}

func normalizeUnifiedDiffPreview(diff string) string {
	lines := splitDiffLines(diff)
	if len(lines) == 0 {
		return ""
	}
	collapsed := make([]string, 0, len(lines))
	for idx := 0; idx < len(lines); {
		line := lines[idx]
		if isUnifiedDiffChangeLine(line) {
			end := idx
			for end < len(lines) && isUnifiedDiffChangeLine(lines[end]) {
				end++
			}
			collapsed = append(collapsed, collapseEquivalentDiffRun(lines[idx:end])...)
			idx = end
			continue
		}
		collapsed = append(collapsed, line)
		idx++
	}
	pruned := pruneEmptyUnifiedDiffHunks(collapsed)
	if !hasUnifiedDiffChangeLine(pruned) {
		return ""
	}
	return ensureTrailingNewline(strings.Join(pruned, "\n"))
}

func isUnifiedDiffChangeLine(line string) bool {
	if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") {
		return false
	}
	return strings.HasPrefix(line, "-") || strings.HasPrefix(line, "+")
}

func collapseEquivalentDiffRun(run []string) []string {
	if len(run) == 0 {
		return nil
	}
	removedByNormalized := make(map[string][]int)
	addedByNormalized := make(map[string][]int)
	for idx, line := range run {
		if strings.HasPrefix(line, "-") {
			key := normalizeComparableDiffPayload(line[1:])
			removedByNormalized[key] = append(removedByNormalized[key], idx)
		}
		if strings.HasPrefix(line, "+") {
			key := normalizeComparableDiffPayload(line[1:])
			addedByNormalized[key] = append(addedByNormalized[key], idx)
		}
	}

	skip := make([]bool, len(run))
	for key, removedIndexes := range removedByNormalized {
		addedIndexes := addedByNormalized[key]
		pairCount := len(removedIndexes)
		if len(addedIndexes) < pairCount {
			pairCount = len(addedIndexes)
		}
		for idx := 0; idx < pairCount; idx++ {
			skip[removedIndexes[idx]] = true
			skip[addedIndexes[idx]] = true
		}
	}

	out := make([]string, 0, len(run))
	for idx, line := range run {
		if skip[idx] {
			continue
		}
		out = append(out, line)
	}
	return out
}

func normalizeComparableDiffPayload(payload string) string {
	return strings.TrimRight(payload, " \t")
}

func pruneEmptyUnifiedDiffHunks(lines []string) []string {
	if len(lines) == 0 {
		return nil
	}
	firstHunk := -1
	for idx, line := range lines {
		if strings.HasPrefix(line, "@@") {
			firstHunk = idx
			break
		}
	}
	if firstHunk < 0 {
		return lines
	}

	prefix := lines[:firstHunk]
	out := make([]string, 0, len(lines))
	out = append(out, prefix...)
	keptHunks := 0
	for idx := firstHunk; idx < len(lines); {
		if !strings.HasPrefix(lines[idx], "@@") {
			out = append(out, lines[idx])
			idx++
			continue
		}
		hunkHeader := lines[idx]
		end := idx + 1
		for end < len(lines) && !strings.HasPrefix(lines[end], "@@") {
			end++
		}
		hunkBody := lines[idx+1 : end]
		if hasUnifiedDiffChangeLine(hunkBody) {
			out = append(out, hunkHeader)
			out = append(out, hunkBody...)
			keptHunks++
		}
		idx = end
	}
	if keptHunks == 0 {
		return nil
	}
	return out
}

func hasUnifiedDiffChangeLine(lines []string) bool {
	return slices.ContainsFunc(lines, isUnifiedDiffChangeLine)
}

func sectionAwareMarkerForPath(relPath string) (string, bool) {
	return memorySectionMarker(ownershipPolicyForPath(relPath))
}

func splitSectionAwareContent(relPath string, marker string, content []byte) (managed string, user string, err error) {
	lines := strings.SplitAfter(string(content), "\n")
	index := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\n"))
		if trimmed != marker {
			continue
		}
		if index >= 0 {
			return "", "", fmt.Errorf(messages.InstallSectionAwareMarkerDuplicateFmt, marker, relPath)
		}
		index = i
	}
	if index < 0 {
		return "", "", fmt.Errorf(messages.InstallSectionAwareMarkerMissingFmt, marker, relPath)
	}
	managed = strings.Join(lines[:index+1], "")
	user = strings.Join(lines[index+1:], "")
	return managed, user, nil
}
