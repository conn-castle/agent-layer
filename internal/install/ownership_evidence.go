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

// The checks below validate recorded baseline and manifest evidence for a
// differing or removable managed file so corrupt managed-baseline.json,
// unreadable source or pin files, invalid pinned manifests, or malformed
// legacy docs snapshots fail loudly before planning or overwrite review.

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
	if reasonCode, err := validateComparable(relPath, templateBytes); err != nil {
		return fmt.Errorf("parse target comparable for %s (%s): %w", relPath, reasonCode, err)
	}
	localComp, hasLocalComp := parseLocalComparable(relPath, localBytes)
	return inst.checkBaselineEvidence(relPath, localComp, hasLocalComp)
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
	localComp, hasLocalComp := parseLocalComparable(relPath, localBytes)
	return inst.checkBaselineEvidence(relPath, localComp, hasLocalComp)
}

func (inst *installer) checkBaselineEvidence(relPath string, localComp ownershipComparable, hasLocalComp bool) error {
	canonicalState, err := readManagedBaselineState(inst.root, inst.sys)
	if err == nil {
		if entry, ok := findManifestFileEntry(canonicalState.Files, relPath); ok {
			_, parseErr := comparableFromManifestEntry(entry)
			return parseErr
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// A broken pin counts as no pin so the plan can still preview its repair.
	pinVersion, pinErr := readCurrentPinVersion(inst.root, inst.sys)
	if pinErr != nil && !errors.As(pinErr, new(invalidPinError)) {
		return pinErr
	}
	if pinVersion != "" {
		manifest, manifestErr := loadTemplateManifestByVersion(pinVersion)
		switch {
		case manifestErr == nil:
			if entry, ok := findManifestFileEntry(manifest.Files, relPath); ok {
				comp, parseErr := comparableFromManifestEntry(entry)
				if parseErr != nil {
					return parseErr
				}
				if hasLocalComp && comp.PolicyID == localComp.PolicyID && comparableKey(comp) == comparableKey(localComp) {
					return nil
				}
			}
		case !errors.Is(manifestErr, os.ErrNotExist):
			return manifestErr
		}
	}
	return inst.checkLegacyDocsBaseline(relPath)
}

func parseLocalComparable(relPath string, content []byte) (ownershipComparable, bool) {
	if !strings.HasPrefix(relPath, "docs/agent-layer/") {
		return ownershipComparable{}, false
	}
	comp, err := buildOwnershipComparable(relPath, content)
	if err != nil {
		return ownershipComparable{}, false
	}
	return comp, true
}

func (inst *installer) checkLegacyDocsBaseline(relPath string) error {
	if !strings.HasPrefix(relPath, "docs/agent-layer/") {
		return nil
	}
	suffix := strings.TrimPrefix(relPath, "docs/agent-layer/")
	legacyPath := filepath.Join(inst.root, ".agent-layer", "templates", "docs", filepath.FromSlash(suffix))
	legacyBytes, err := inst.sys.ReadFile(legacyPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	reasonCode, compErr := validateComparable(relPath, legacyBytes)
	if compErr != nil {
		if reasonCode == "" {
			reasonCode = ownershipReasonPolicyPayloadInvalid
		}
		return fmt.Errorf("parse legacy baseline comparable for %s (%s): %w", relPath, reasonCode, compErr)
	}
	return nil
}

func findManifestFileEntry(entries []manifestFileEntry, relPath string) (manifestFileEntry, bool) {
	for _, entry := range entries {
		if entry.Path == relPath {
			return entry, true
		}
	}
	return manifestFileEntry{}, false
}

func validateComparable(relPath string, content []byte) (string, error) {
	if _, err := buildOwnershipComparable(relPath, content); err != nil {
		var compErr ownershipComparableError
		if errors.As(err, &compErr) {
			return compErr.reasonCode, compErr
		}
		return ownershipReasonPolicyPayloadInvalid, err
	}
	return "", nil
}
