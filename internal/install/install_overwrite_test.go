package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/agent-layer/internal/messages"
)

func TestShouldOverwrite_MemoryPathPromptsPerFile(t *testing.T) {
	root := t.TempDir()
	memoryPath := filepath.Join(root, "docs", "agent-layer", "ISSUES.md")

	perFilePromptCalled := false
	perFilePath := ""

	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		prompter: &PromptFuncs{
			OverwriteAllUnifiedPreviewFunc: func([]DiffPreview, []DiffPreview) (bool, bool, error) { return false, false, nil },
			OverwritePreviewFunc: func(preview DiffPreview) (bool, error) {
				perFilePromptCalled = true
				perFilePath = preview.Path
				return true, nil
			},
		},
	}

	ok, err := inst.shouldOverwrite(memoryPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatalf("expected true when per-file prompt returns true")
	}
	if !perFilePromptCalled {
		t.Fatalf("expected per-file prompt to be called")
	}
	if perFilePath != filepath.Join("docs", "agent-layer", "ISSUES.md") {
		t.Fatalf("expected relative path, got %q", perFilePath)
	}
}

func TestShouldOverwrite_UsesUnifiedOverwritePrompter(t *testing.T) {
	root := t.TempDir()
	managedPath := filepath.Join(root, ".agent-layer", "gitignore.block")
	if err := os.MkdirAll(filepath.Dir(managedPath), 0o700); err != nil {
		t.Fatalf("mkdir managed dir: %v", err)
	}
	if err := os.WriteFile(managedPath, []byte("# local override\n"), 0o600); err != nil {
		t.Fatalf("write managed file: %v", err)
	}

	unifiedCalled := 0
	perFilePromptCalled := false

	inst := &installer{
		root:      root,
		overwrite: true,
		sys:       RealSystem{},
		prompter: &PromptFuncs{
			OverwriteAllUnifiedPreviewFunc: func(managed []DiffPreview, memory []DiffPreview) (bool, bool, error) {
				unifiedCalled++
				if len(managed) == 0 {
					t.Fatal("expected managed previews in unified callback")
				}
				return true, false, nil
			},
			OverwritePreviewFunc: func(preview DiffPreview) (bool, error) {
				perFilePromptCalled = true
				return false, nil
			},
		},
	}

	ok, err := inst.shouldOverwrite(managedPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatalf("expected true when unified managed decision is true")
	}
	if unifiedCalled != 1 {
		t.Fatalf("expected unified callback once, got %d", unifiedCalled)
	}
	if perFilePromptCalled {
		t.Fatalf("did not expect per-file prompt when overwrite-all managed is true")
	}
	if !inst.overwriteAllDecided {
		t.Fatalf("expected the overwrite-all decision to be cached")
	}
}

func TestShouldOverwrite_MissingPrompter(t *testing.T) {
	root := t.TempDir()
	inst := &installer{
		root:                root,
		overwrite:           true,
		overwriteAllDecided: true,
		overwriteAll:        false,
		sys:                 RealSystem{},
		prompter:            nil,
	}

	_, err := inst.shouldOverwrite(filepath.Join(root, ".agent-layer", "unknown.file"))
	if err == nil || err.Error() != messages.InstallOverwritePromptRequired {
		t.Fatalf("expected missing prompter error before preview lookup, got %v", err)
	}
}

func TestResolveOverwriteAllDecisions_MissingPrompter(t *testing.T) {
	for _, p := range []*PromptFuncs{nil, {}} {
		// A missing callback must fail before diff listing, even without a System.
		inst := &installer{prompter: p}
		if err := inst.resolveOverwriteAllDecisions(); err == nil || err.Error() != messages.InstallOverwritePromptRequired {
			t.Fatalf("expected missing unified prompt error before listing diffs, got %v", err)
		}
	}
}

func TestResolveOverwriteAllDecisions_NoDiffsSkipsPrompt(t *testing.T) {
	root := t.TempDir()
	unifiedCalls := 0
	inst := &installer{
		root: root,
		sys:  RealSystem{},
		prompter: &PromptFuncs{
			OverwriteAllUnifiedPreviewFunc: func([]DiffPreview, []DiffPreview) (bool, bool, error) {
				unifiedCalls++
				return true, true, nil
			},
		},
	}

	if err := inst.resolveOverwriteAllDecisions(); err != nil {
		t.Fatalf("resolveOverwriteAllDecisions: %v", err)
	}
	if unifiedCalls != 0 {
		t.Fatalf("expected no unified prompt calls when there are no diffs, got %d", unifiedCalls)
	}
	if !inst.overwriteAllDecided {
		t.Fatalf("expected overwrite-all decisions to be marked decided")
	}
	if inst.overwriteAll || inst.overwriteMemoryAll {
		t.Fatalf("expected overwrite-all defaults to remain false when no diffs exist")
	}
}

func TestResolveOverwriteAllDecisions_UnifiedPromptError(t *testing.T) {
	root := t.TempDir()
	managedPath := filepath.Join(root, ".agent-layer", "gitignore.block")
	if err := os.MkdirAll(filepath.Dir(managedPath), 0o700); err != nil {
		t.Fatalf("mkdir managed dir: %v", err)
	}
	if err := os.WriteFile(managedPath, []byte("local override\n"), 0o600); err != nil {
		t.Fatalf("write managed file: %v", err)
	}

	inst := &installer{
		root: root,
		sys:  RealSystem{},
		prompter: &PromptFuncs{
			OverwriteAllUnifiedPreviewFunc: func([]DiffPreview, []DiffPreview) (bool, bool, error) {
				return false, false, errors.New("unified prompt failed")
			},
		},
	}

	if err := inst.resolveOverwriteAllDecisions(); err == nil {
		t.Fatalf("expected unified prompt error")
	}
}

func TestLookupDiffPreview_FallbackPinPreview(t *testing.T) {
	root := t.TempDir()
	pinPath := filepath.Join(root, ".agent-layer", "al.version")
	if err := os.MkdirAll(filepath.Dir(pinPath), 0o700); err != nil {
		t.Fatalf("mkdir .agent-layer: %v", err)
	}
	if err := os.WriteFile(pinPath, []byte("0.1.0\n"), 0o600); err != nil {
		t.Fatalf("write pin: %v", err)
	}

	inst := &installer{
		root:       root,
		pinVersion: "0.2.0",
		sys:        RealSystem{},
	}
	preview, err := inst.lookupDiffPreview(pinVersionRelPath)
	if err != nil {
		t.Fatalf("lookupDiffPreview: %v", err)
	}
	if preview.Path != pinVersionRelPath {
		t.Fatalf("preview path = %q, want %s", preview.Path, pinVersionRelPath)
	}
}

func TestLookupDiffPreview_MissingTemplateMapping(t *testing.T) {
	root := t.TempDir()
	sys := newFaultSystem(RealSystem{})
	path := ".agent-layer/unknown.file"
	sys.readErrs[filepath.Join(root, filepath.FromSlash(path))] = errors.New("must report mapping error before reading")
	inst := &installer{root: root, sys: sys}
	_, err := inst.lookupDiffPreview(path)
	if err == nil || err.Error() != fmt.Sprintf(messages.InstallMissingTemplatePathMappingFmt, path) {
		t.Fatalf("expected missing-template-mapping error before read, got %v", err)
	}
}

func TestLookupDiffPreview_NotExistFallback(t *testing.T) {
	root := t.TempDir()
	inst := &installer{root: root, sys: RealSystem{}}

	preview, err := inst.lookupDiffPreview(".agent-layer/gitignore.block")
	if err != nil {
		t.Fatalf("lookupDiffPreview: %v", err)
	}
	if preview != (DiffPreview{Path: ".agent-layer/gitignore.block", Category: DiffPreviewCategoryManaged}) {
		t.Fatalf("expected bare preview, got %#v", preview)
	}
}

func TestListMemoryDiffs_Success(t *testing.T) {
	root := t.TempDir()
	memoryDir := filepath.Join(root, "docs", "agent-layer")
	if err := os.MkdirAll(memoryDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Write a file that differs from template
	issuesPath := filepath.Join(memoryDir, "ISSUES.md")
	if err := os.WriteFile(issuesPath, []byte("# Custom issues"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	inst := &installer{root: root, sys: RealSystem{}}
	diffs, err := inst.listMemoryDiffs()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(diffs) != 1 || diffs[0] != filepath.Join("docs", "agent-layer", "ISSUES.md") {
		t.Fatalf("unexpected diffs: %v", diffs)
	}
}

func TestShouldOverwrite_UnifiedDecisionCachedAcrossManagedAndMemory(t *testing.T) {
	root := t.TempDir()
	paths := []string{
		".agent-layer/gitignore.block",
		".agent-layer/templates/docs/CONTEXT.md",
		"docs/agent-layer/ISSUES.md",
		"docs/agent-layer/BACKLOG.md",
	}
	for _, rel := range paths {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("# custom header\n<!-- ENTRIES START -->\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sys := newFaultSystem(RealSystem{})
	unifiedCalls := 0
	perFileCalls := 0
	inst := &installer{root: root, overwrite: true, sys: sys}
	inst.prompter = &PromptFuncs{
		OverwriteAllUnifiedPreviewFunc: func(managed, memory []DiffPreview) (bool, bool, error) {
			unifiedCalls++
			if len(managed) != 2 || len(memory) != 2 {
				t.Fatalf("expected two managed and two memory previews, got %d and %d", len(managed), len(memory))
			}
			// Any later file read fails, so per-file prompts must use the caches.
			for _, rel := range paths {
				sys.readErrs[normalizePath(filepath.Join(root, filepath.FromSlash(rel)))] = errors.New("unexpected preview rebuild")
			}
			return false, false, nil
		},
		OverwritePreviewFunc: func(preview DiffPreview) (bool, error) {
			wantPath := paths[perFileCalls]
			perFileCalls++
			cache := inst.managedDiffPreviews
			if inst.isMemoryPath(filepath.Join(root, filepath.FromSlash(wantPath))) {
				cache = inst.memoryDiffPreviews
			}
			cached, ok := cache[wantPath]
			if !ok || preview != cached || preview.Path != wantPath || preview.UnifiedDiff == "" {
				t.Fatalf("per-file preview did not reuse populated cache for %s: %#v", wantPath, preview)
			}
			return true, nil
		},
	}
	for _, rel := range paths {
		if ok, err := inst.shouldOverwrite(filepath.Join(root, filepath.FromSlash(rel))); !ok || err != nil {
			t.Fatalf("shouldOverwrite(%s) = (%v, %v)", rel, ok, err)
		}
	}
	if unifiedCalls != 1 || perFileCalls != len(paths) {
		t.Fatalf("unified calls=%d, per-file calls=%d", unifiedCalls, perFileCalls)
	}
}

func TestResolveOverwriteAllDecisions_PreviewErrorsBeforePrompt(t *testing.T) {
	for _, rel := range []string{".agent-layer/gitignore.block", "docs/agent-layer/ISSUES.md"} {
		t.Run(rel, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("# custom header\n<!-- ENTRIES START -->\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			wantErr := errors.New("preview read failed")
			sys := newFaultSystem(RealSystem{})
			sys.readErrs[normalizePath(path)] = wantErr
			inst := &installer{
				root: root, sys: sys,
				prompter: &PromptFuncs{
					OverwriteAllUnifiedPreviewFunc: func([]DiffPreview, []DiffPreview) (bool, bool, error) {
						t.Fatal("prompt must not run after preview error")
						return false, false, nil
					},
				},
			}
			if err := inst.resolveOverwriteAllDecisions(); !errors.Is(err, wantErr) {
				t.Fatalf("resolve error = %v, want %v", err, wantErr)
			}
			if inst.overwriteAllDecided {
				t.Fatal("failed preview must not cache a decision")
			}
		})
	}
}

func TestDiffPreviewCategoryForPath(t *testing.T) {
	cases := []struct {
		path string
		want DiffPreviewCategory
	}{
		{"docs/agent-layer", DiffPreviewCategoryMemory},
		{"docs/agent-layer/ROADMAP.md", DiffPreviewCategoryMemory},
		{".agent-layer/claude-statusline.sh", DiffPreviewCategoryStatusline},
		{".agent-layer/codex-statusline.toml", DiffPreviewCategoryStatusline},
		{".agent-layer/gitignore.block", DiffPreviewCategoryManaged},
		{"docs/other/file.md", DiffPreviewCategoryManaged},
	}
	for _, tc := range cases {
		if got := diffPreviewCategoryForPath(tc.path); got != tc.want {
			t.Errorf("diffPreviewCategoryForPath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestRun_ApplyPolicyMatrix(t *testing.T) {
	cases := []struct {
		name           string
		policy         ApplyPolicy
		prompter       *PromptFuncs
		wantManaged    bool
		wantMemory     bool
		wantUnknownDel bool
		wantTmpDel     bool
		wantPrompted   bool
	}{
		{
			name:        "managed only non-interactive",
			policy:      ApplyPolicy{NonInteractive: true, ApplyManagedUpdates: true},
			wantManaged: true,
		},
		{
			name:       "memory only non-interactive",
			policy:     ApplyPolicy{NonInteractive: true, ApplyMemoryUpdates: true},
			wantMemory: true,
		},
		{
			name:           "deletions without tmp preserves tmp",
			policy:         ApplyPolicy{NonInteractive: true, ApplyDeletions: true},
			wantUnknownDel: true,
		},
		{
			name:       "tmp deletions alone leaves non-tmp unknowns",
			policy:     ApplyPolicy{NonInteractive: true, ApplyTmpDeletions: true},
			wantTmpDel: true,
		},
		{
			name:           "all categories non-interactive",
			policy:         ApplyPolicy{NonInteractive: true, ApplyManagedUpdates: true, ApplyMemoryUpdates: true, ApplyDeletions: true, ApplyTmpDeletions: true},
			wantManaged:    true,
			wantMemory:     true,
			wantUnknownDel: true,
			wantTmpDel:     true,
		},
		{
			name:        "interactive managed only skips prompts",
			policy:      ApplyPolicy{ApplyManagedUpdates: true},
			wantManaged: true,
		},
		{
			name:           "interactive deletions prompts for non-tmp and skips tmp",
			policy:         ApplyPolicy{ApplyDeletions: true},
			wantUnknownDel: true,
			wantPrompted:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := Run(root, Options{System: RealSystem{}}); err != nil {
				t.Fatalf("seed repo: %v", err)
			}
			seedWorkflowBundleForTest(t, root)
			managedPath := filepath.Join(root, ".agent-layer", "gitignore.block")
			memoryPath := filepath.Join(root, "docs", "agent-layer", "ISSUES.md")
			unknownPath := filepath.Join(root, ".agent-layer", "extra.txt")
			tmpPath := filepath.Join(root, ".agent-layer", "tmp", "scratch.txt")
			if err := os.WriteFile(managedPath, []byte("# custom block\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(memoryPath, []byte("# custom header\n<!-- ENTRIES START -->\n- keep\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(unknownPath, []byte("extra\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(tmpPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(tmpPath, []byte("tmp\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			prompted := false
			prompter := tc.prompter
			if tc.wantPrompted {
				prompter = &PromptFuncs{
					DeleteUnknownAllFunc: func([]string) (bool, error) { prompted = true; return true, nil },
					DeleteUnknownFunc:    func(string) (bool, error) { return true, nil },
					DeleteUnknownTmpAllFunc: func([]string) (bool, error) {
						t.Fatal("tmp prompt must not run without ApplyTmpDeletions")
						return false, nil
					},
				}
			}
			if err := Run(root, Options{Overwrite: true, ApplyPolicy: tc.policy, Prompter: prompter, System: RealSystem{}}); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if prompted != tc.wantPrompted {
				t.Errorf("prompted = %v, want %v", prompted, tc.wantPrompted)
			}
			managedData, _ := os.ReadFile(managedPath) // #nosec G304 -- test temporary file.
			if got := string(managedData) != "# custom block\n"; got != tc.wantManaged {
				t.Errorf("managed updated = %v, want %v", got, tc.wantManaged)
			}
			memoryData, _ := os.ReadFile(memoryPath) // #nosec G304 -- test temporary file.
			if got := string(memoryData) != "# custom header\n<!-- ENTRIES START -->\n- keep\n"; got != tc.wantMemory {
				t.Errorf("memory updated = %v, want %v", got, tc.wantMemory)
			}
			_, unknownErr := os.Stat(unknownPath)
			if got := errors.Is(unknownErr, os.ErrNotExist); got != tc.wantUnknownDel {
				t.Errorf("unknown deleted = %v, want %v", got, tc.wantUnknownDel)
			}
			_, tmpErr := os.Stat(tmpPath)
			if got := errors.Is(tmpErr, os.ErrNotExist); got != tc.wantTmpDel {
				t.Errorf("tmp deleted = %v, want %v", got, tc.wantTmpDel)
			}
		})
	}
}

func TestWriteStatuslineSources_NonInteractiveSkipsAndWarnsOnce(t *testing.T) {
	root := t.TempDir()
	if err := Run(root, Options{System: RealSystem{}}); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(root, ".agent-layer", "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[agents.claude]\nenabled = true\nstatusline = true\n[agents.codex]\nenabled = true\nstatusline = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{claudeStatuslineSourceRelPath, codexStatuslineSourceRelPath} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte("# custom\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	buf := &strings.Builder{}
	inst := &installer{
		root:       root,
		overwrite:  true,
		policy:     ApplyPolicy{NonInteractive: true, ApplyManagedUpdates: true},
		warnWriter: buf,
		sys:        RealSystem{},
	}
	if err := inst.writeStatuslineSources(); err != nil {
		t.Fatalf("writeStatuslineSources: %v", err)
	}
	if got := strings.Count(buf.String(), messages.UpgradeSkipStatuslineSourceUpdatesInfo); got != 1 {
		t.Fatalf("skip note count = %d, want 1 in %q", got, buf.String())
	}
}
