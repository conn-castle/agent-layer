package install

import (
	"path/filepath"
	"testing"
)

func seedWorkflowBundleForTest(t *testing.T, root string) {
	t.Helper()
	inst := &installer{root: root, sys: RealSystem{}}
	for _, dir := range inst.templates().managedTemplateDirs() {
		if err := inst.writeTemplateDirCached(dir); err != nil {
			t.Fatalf("seed managed workflow dir %s: %v", dir.destRoot, err)
		}
	}
	for _, dir := range inst.templates().memoryTemplateDirs() {
		if err := inst.writeTemplateDirCached(dir); err != nil {
			t.Fatalf("seed memory workflow dir %s: %v", dir.destRoot, err)
		}
	}
	if err := inst.writeTemplateDirCached(templateDir{templateRoot: "skills-catalog/dispatch-agent", destRoot: filepath.Join(root, ".agent-layer", "skills", "dispatch-agent")}); err != nil {
		t.Fatal(err)
	}
	if err := inst.writeManagedBaselineIfConsistent(baselineStateSourceWrittenByInit); err != nil {
		t.Fatalf("write workflow baseline: %v", err)
	}
}
