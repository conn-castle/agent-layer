package install

import (
	"path/filepath"
	"testing"
)

func seedWorkflowBundleForTest(t *testing.T, root string) {
	t.Helper()
	inst := newInstaller(root, RealSystem{})
	for _, dir := range inst.discovery.managedTemplateDirs() {
		if err := inst.writeTemplateDirCached(dir); err != nil {
			t.Fatalf("seed managed workflow dir %s: %v", dir.destRoot, err)
		}
	}
	for _, dir := range inst.discovery.memoryTemplateDirs() {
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
