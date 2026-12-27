package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/agent-layer/internal/messages"
)

// shouldOverwrite decides whether to overwrite the given path.
// It returns true to overwrite, false to keep existing content, or an error.
func (inst *installer) shouldOverwrite(path string) (bool, error) {
	if !inst.overwrite {
		return false, nil
	}
	if err := inst.resolveOverwriteAllDecisions(); err != nil {
		return false, err
	}
	rel := inst.relativePath(path)
	apply := inst.overwriteAll
	if diffPreviewCategoryForPath(rel) == DiffPreviewCategoryMemory {
		apply = inst.overwriteMemoryAll
	}
	if apply || inst.policy != (ApplyPolicy{}) {
		return apply, nil
	}
	if inst.prompter == nil {
		return false, fmt.Errorf(messages.InstallOverwritePromptRequired)
	}
	preview, err := inst.lookupDiffPreview(rel)
	if err != nil {
		return false, err
	}
	return inst.prompter.overwrite(preview)
}

func (inst *installer) resolveOverwriteAllDecisions() error {
	if inst.overwriteAllDecided {
		return nil
	}
	prompt := inst.policy == (ApplyPolicy{})
	if prompt && (inst.prompter == nil || inst.prompter.OverwriteAllUnifiedPreviewFunc == nil) {
		return fmt.Errorf(messages.InstallOverwritePromptRequired)
	}

	managedDiffs, err := inst.listManagedDiffs()
	if err != nil {
		return err
	}
	managedPreviews, managedIndex, err := inst.buildManagedDiffPreviews(managedDiffs)
	if err != nil {
		return err
	}
	inst.managedDiffPreviews = managedIndex

	memoryDiffs, err := inst.listMemoryDiffs()
	if err != nil {
		return err
	}
	memoryPreviews, memoryIndex, err := inst.buildMemoryDiffPreviews(memoryDiffs)
	if err != nil {
		return err
	}
	inst.memoryDiffPreviews = memoryIndex

	managed, memory := inst.policy.ApplyManagedUpdates, inst.policy.ApplyMemoryUpdates
	if prompt && (len(managedPreviews) > 0 || len(memoryPreviews) > 0) {
		managed, memory, err = inst.prompter.OverwriteAllUnifiedPreviewFunc(managedPreviews, memoryPreviews)
		if err != nil {
			return err
		}
	}
	inst.overwriteAll = managed
	inst.overwriteMemoryAll = memory
	inst.overwriteAllDecided = true
	return nil
}

func (inst *installer) relativePath(path string) string {
	return relativePath(inst.root, path)
}

// relativePath returns path relative to root, or path unchanged when root is
// empty or no relative form exists.
func relativePath(root string, path string) string {
	rel := path
	if root != "" {
		if candidate, err := filepath.Rel(root, path); err == nil {
			rel = candidate
		}
	}
	return rel
}

func (inst *installer) lookupDiffPreview(relPath string) (DiffPreview, error) {
	relPath = filepath.ToSlash(relPath)
	if relPath == "" {
		return DiffPreview{}, fmt.Errorf(messages.InstallDiffPreviewPathRequired)
	}
	if preview, ok := inst.managedDiffPreviews[relPath]; ok {
		return preview, nil
	}
	if preview, ok := inst.memoryDiffPreviews[relPath]; ok {
		return preview, nil
	}
	category := diffPreviewCategoryForPath(relPath)
	paths := inst.templates().managedTemplatePathByRel
	if category == DiffPreviewCategoryMemory {
		paths = inst.templates().memoryTemplatePathByRel
	}
	templatePathByRel, err := paths()
	if err != nil {
		return DiffPreview{}, err
	}
	if relPath != pinVersionRelPath {
		templatePath := templatePathByRel[relPath]
		if strings.TrimSpace(templatePath) == "" {
			return DiffPreview{}, fmt.Errorf(messages.InstallMissingTemplatePathMappingFmt, relPath)
		}
		if err := inst.checkTemplateDiffEvidence(relPath, templatePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return DiffPreview{}, err
		}
	}
	preview, err := inst.buildSingleDiffPreview(relPath, templatePathByRel)
	if err == nil {
		return preview, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return DiffPreview{}, err
	}
	return DiffPreview{Path: relPath, Category: category}, nil
}
