package install

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildUpgradePlanDiffPreviews_GeneratesChangedFileAndPinDiffs(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}, PinVersion: "1.0.0"}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}

	blockPath := filepath.Join(root, ".agent-layer", "gitignore.block")
	if err := os.WriteFile(blockPath, []byte("# custom block\n"), 0o600); err != nil {
		t.Fatalf("write managed customization: %v", err)
	}

	plan, err := BuildUpgradePlan(root, UpgradePlanOptions{
		TargetPinVersion: "0.7.0",
		System:           RealSystem{},
	})
	if err != nil {
		t.Fatalf("BuildUpgradePlan: %v", err)
	}

	previews, err := BuildUpgradePlanDiffPreviews(root, plan, UpgradePlanDiffPreviewOptions{
		System:       RealSystem{},
		MaxDiffLines: 20,
	})
	if err != nil {
		t.Fatalf("BuildUpgradePlanDiffPreviews: %v", err)
	}

	blockPreview, ok := previews[".agent-layer/gitignore.block"]
	if !ok {
		t.Fatalf("expected preview for .agent-layer/gitignore.block, got keys: %v", mapsKeys(previews))
	}
	if strings.TrimSpace(blockPreview.UnifiedDiff) == "" {
		t.Fatalf("expected non-empty diff preview for gitignore.block")
	}

	if _, ok := previews[pinVersionRelPath]; ok {
		t.Fatalf("did not expect preview for %s even when pin changes", pinVersionRelPath)
	}
}

func TestBuildPlanChangeDiffPreview_Modes(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}, PinVersion: "1.0.0"}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	inst := &installer{
		root:         root,
		sys:          RealSystem{},
		discovery:    newTemplateDiscovery(root, RealSystem{}),
		diffMaxLines: 20,
	}
	blockPath := filepath.Join(root, ".agent-layer", "gitignore.block")
	if err := os.WriteFile(blockPath, []byte("# custom block\n"), 0o600); err != nil {
		t.Fatalf("write managed customization: %v", err)
	}
	templatePathByRel, err := inst.discovery.allTemplatePathByRel()
	if err != nil {
		t.Fatalf("allTemplatePathByRel: %v", err)
	}

	tests := []struct {
		name string
		mode planDiffMode
		path string
	}{
		{name: "update", mode: planDiffModeUpdate, path: ".agent-layer/gitignore.block"},
		{name: "addition", mode: planDiffModeAddition, path: ".agent-layer/gitignore.block"},
		{name: "removal", mode: planDiffModeRemoval, path: ".agent-layer/gitignore.block"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			preview, err := inst.buildPlanChangeDiffPreview(UpgradeChange{
				Path: tc.path,
			}, tc.mode, templatePathByRel)
			if err != nil {
				t.Fatalf("buildPlanChangeDiffPreview(%s): %v", tc.mode, err)
			}
			if preview.Path != tc.path {
				t.Fatalf("preview path = %q, want %q", preview.Path, tc.path)
			}
			if strings.TrimSpace(preview.UnifiedDiff) == "" {
				t.Fatalf("expected non-empty diff for mode %s", tc.mode)
			}
		})
	}
}

func TestBuildPlanChangeDiffPreview_Errors(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}, PinVersion: "1.0.0"}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	inst := &installer{
		root:         root,
		sys:          RealSystem{},
		discovery:    newTemplateDiscovery(root, RealSystem{}),
		diffMaxLines: 20,
	}
	templatePathByRel, err := inst.discovery.allTemplatePathByRel()
	if err != nil {
		t.Fatalf("allTemplatePathByRel: %v", err)
	}

	_, err = inst.buildPlanChangeDiffPreview(UpgradeChange{
		Path: "missing/path.md",
	}, planDiffModeAddition, templatePathByRel)
	if err == nil || !strings.Contains(err.Error(), "missing template path mapping") {
		t.Fatalf("expected missing template path mapping error, got: %v", err)
	}

	_, err = inst.buildPlanChangeDiffPreview(UpgradeChange{
		Path: ".agent-layer/gitignore.block",
	}, planDiffMode("unknown"), templatePathByRel)
	if err == nil || !strings.Contains(err.Error(), "unknown plan diff mode") {
		t.Fatalf("expected unknown mode error, got: %v", err)
	}
}

func TestBuildUpgradePlanDiffPreviews_PropagatesChangeError(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}, PinVersion: "1.0.0"}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	plan := UpgradePlan{
		TemplateAdditions: []UpgradeChange{
			{
				Path: fmt.Sprintf("missing-%d.md", 1),
			},
		},
	}
	_, err := BuildUpgradePlanDiffPreviews(root, plan, UpgradePlanDiffPreviewOptions{
		System:       RealSystem{},
		MaxDiffLines: 20,
	})
	if err == nil || !strings.Contains(err.Error(), "missing template path mapping") {
		t.Fatalf("expected missing template path mapping error, got: %v", err)
	}
}

func TestBuildUpgradePlanDiffPreviews_CoversAllCollectionsWithoutPinDiff(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}, PinVersion: "1.0.0"}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	seedWorkflowBundleForTest(t, root)

	managedPath := filepath.Join(root, ".agent-layer", "gitignore.block")
	if err := os.WriteFile(managedPath, []byte("# custom block\n"), 0o600); err != nil {
		t.Fatalf("write managed customization: %v", err)
	}

	plan := UpgradePlan{
		TemplateAdditions: []UpgradeChange{
			{
				Path: ".agent-layer/templates/docs/CONTEXT.md",
			},
		},
		TemplateUpdates: []UpgradeChange{
			{
				Path: ".agent-layer/gitignore.block",
			},
		},
		SectionAwareUpdates: []UpgradeChange{
			{
				Path: "docs/agent-layer/ISSUES.md",
			},
		},
		TemplateRemovalsOrOrphans: []UpgradeChange{
			{
				Path: ".agent-layer/templates/docs/BACKLOG.md",
			},
		},
		PinVersionChange: UpgradePinVersionDiff{
			Action: UpgradePinActionNone,
			Target: "1.0.0",
		},
	}

	previews, err := BuildUpgradePlanDiffPreviews(root, plan, UpgradePlanDiffPreviewOptions{
		System:       RealSystem{},
		MaxDiffLines: 20,
	})
	if err != nil {
		t.Fatalf("BuildUpgradePlanDiffPreviews: %v", err)
	}

	required := []string{
		".agent-layer/templates/docs/CONTEXT.md",
		".agent-layer/gitignore.block",
		"docs/agent-layer/ISSUES.md",
		".agent-layer/templates/docs/BACKLOG.md",
	}
	for _, path := range required {
		if _, ok := previews[path]; !ok {
			t.Fatalf("expected preview for %q; keys=%v", path, mapsKeys(previews))
		}
	}
	if _, ok := previews[pinVersionRelPath]; ok {
		t.Fatalf("did not expect pin preview when action is %q", UpgradePinActionNone)
	}
}

func TestBuildUpgradePlanDiffPreviews_RemovalOfPathNotYetCreatedHasNoDiff(t *testing.T) {
	plan := UpgradePlan{
		TemplateRemovalsOrOrphans: []UpgradeChange{{Path: ".agent-layer/skills/renamed"}},
	}
	previews, err := BuildUpgradePlanDiffPreviews(t.TempDir(), plan, UpgradePlanDiffPreviewOptions{System: RealSystem{}, MaxDiffLines: 20})
	if err != nil {
		t.Fatalf("BuildUpgradePlanDiffPreviews: %v", err)
	}
	if preview := previews[".agent-layer/skills/renamed"]; preview.Path != ".agent-layer/skills/renamed" || preview.UnifiedDiff != "" {
		t.Fatalf("unexpected preview %#v", preview)
	}
}

func mapsKeys(m map[string]DiffPreview) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}
