package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/templates"
)

// Only a pinned memory document needs a local comparison. For other paths
// the baseline and manifest readers already validate the recorded evidence.
func (inst *installer) checkTemplateDiffEvidence(relPath, templatePath string) error {
	return inst.checkTemplateDiffEvidenceAtPath(relPath, filepath.Join(inst.root, filepath.FromSlash(relPath)), templatePath)
}

func (inst *installer) checkTemplateDiffEvidenceAtPath(relPath, localPath, templatePath string) error {
	localBytes, err := inst.sys.ReadFile(localPath)
	if err != nil {
		return err
	}
	templateBytes, err := templates.Read(templatePath)
	if err != nil {
		return err
	}
	if err := validateMemorySection(relPath, templateBytes, "target"); err != nil {
		return err
	}
	return inst.checkBaselineEvidence(relPath, localBytes)
}

func (inst *installer) checkRemovalEvidence(relPath string) error {
	localPath := filepath.Join(inst.root, filepath.FromSlash(relPath))
	info, err := inst.sys.Lstat(localPath)
	if errors.Is(err, os.ErrNotExist) {
		// A path a migration has yet to create has no content to check.
		return nil
	}
	if err != nil {
		return fmt.Errorf(messages.InstallFailedStatFmt, localPath, err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	localBytes, err := inst.sys.ReadFile(localPath)
	if err != nil {
		return err
	}
	if strings.HasPrefix(relPath, ".agent-layer/templates/docs/") {
		return nil
	}
	return inst.checkBaselineEvidence(relPath, localBytes)
}

func (inst *installer) checkBaselineEvidence(relPath string, localBytes []byte) error {
	canonicalState, err := readManagedBaselineState(inst.root, inst.sys)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if entry, ok := findManifestFileEntry(canonicalState.Files, relPath); ok {
		_, err := comparableFromManifestEntry(entry)
		return err
	}

	// A broken pin counts as no pin so the plan can still preview its repair.
	pinVersion, pinErr := readCurrentPinVersion(inst.root, inst.sys)
	if pinErr != nil && !errors.As(pinErr, new(invalidPinError)) {
		return pinErr
	}
	var manifest templateManifest
	if pinVersion != "" {
		manifest, err = loadTemplateManifestByVersion(pinVersion)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	// A matching pin supersedes the legacy snapshot. Changed headers and
	// policy mismatches still need the snapshot checked for corruption.
	suffix, memory := strings.CutPrefix(relPath, docsAgentLayerDir+"/")
	if entry, ok := findManifestFileEntry(manifest.Files, relPath); ok {
		pinned, err := comparableFromManifestEntry(entry)
		if err != nil || !memory {
			return err
		}
		local, ok := parseOwnershipComparable(relPath, localBytes)
		if ok && pinned.PolicyID == local.PolicyID && comparableKey(pinned) == comparableKey(local) {
			return nil
		}
	}
	if !memory {
		return nil
	}
	legacyPath := filepath.Join(inst.root, ".agent-layer", "templates", "docs", filepath.FromSlash(suffix))
	legacyBytes, err := inst.sys.ReadFile(legacyPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return validateMemorySection(relPath, legacyBytes, "legacy baseline")
}

func parseOwnershipComparable(relPath string, content []byte) (ownershipComparable, bool) {
	comp, err := buildOwnershipComparable(relPath, content)
	return comp, err == nil
}

func findManifestFileEntry(entries []manifestFileEntry, relPath string) (manifestFileEntry, bool) {
	for _, entry := range entries {
		if entry.Path == relPath {
			return entry, true
		}
	}
	return manifestFileEntry{}, false
}

func validateMemorySection(relPath string, content []byte, source string) error {
	marker, ok := sectionAwareMarkerForPath(relPath)
	if !ok {
		return nil
	}
	if _, reason, err := managedMarkerSection(string(content), marker); err != nil {
		return fmt.Errorf("parse %s comparable for %s (%s): %w", source, relPath, reason, err)
	}
	return nil
}
