package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/install"
	"github.com/conn-castle/agent-layer/internal/messages"
	"github.com/conn-castle/agent-layer/internal/wizard"
)

type stubUpgradeKeepListUI struct {
	selected []string
	title    string
	options  []string
	err      error
}

func (ui *stubUpgradeKeepListUI) MultiSelect(title string, options []string, selected *[]string) error {
	ui.title = title
	ui.options = append([]string(nil), options...)
	if ui.err != nil {
		return ui.err
	}
	*selected = append([]string(nil), ui.selected...)
	return nil
}

func TestBuildUpgradePrompter_SelectUnknownsToKeep(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ui         stubUpgradeKeepListUI
		paths      []string
		wantHeader string
	}{
		{
			"interactive", stubUpgradeKeepListUI{selected: []string{"docs/agent-layer/NOTES.md"}},
			[]string{".agent-layer/local", "docs/agent-layer/NOTES.md"}, "Found 2 unknown paths eligible",
		},
		{"back continues", stubUpgradeKeepListUI{err: wizard.ErrBack}, []string{".agent-layer/local"}, "Found 1 unknown path eligible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := defaultCLIDeps()
			deps.newUpgradeKeepListUI = func(context.Context) upgradeKeepListUI { return &tc.ui }
			p, out := newTestUpgradePrompter(deps, "\n")
			selected, err := p.SelectUnknownsToKeepFunc(tc.paths)
			require.NoError(t, err)
			require.Equal(t, tc.ui.selected, selected)
			require.Equal(t, tc.paths, tc.ui.options)
			require.Equal(t, messages.UpgradeKeepListSelectTitle, tc.ui.title)
			// The candidate paths must be listed before the yes/no question so the
			// user can decide with the actual list in view.
			listed, _, asked := strings.Cut(out.String(), messages.UpgradeAddToKeepListPrompt)
			require.True(t, asked, out.String())
			requireOutput(t, listed, append([]string{tc.wantHeader}, tc.paths...), nil)
		})
	}
}

func TestBuildUpgradePrompter_DeleteUnknownTmpAllInteractive(t *testing.T) {
	// Tmp deletion is destructive, so an initial "y" needs a second "y" to
	// confirm. All three calls share one stdin.
	p, _ := newTestUpgradePrompter(defaultCLIDeps(), "y\ny\nn\ny\nn\n")
	for _, tc := range []struct {
		name  string
		paths []string
		want  bool
	}{
		{"confirmed", []string{".agent-layer/tmp/a", ".agent-layer/tmp/b"}, true},
		{"declined", []string{".agent-layer/tmp/c"}, false},
		{"declined at confirmation", []string{".agent-layer/tmp/d"}, false},
	} {
		got, err := p.DeleteUnknownTmpAllFunc(tc.paths)
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.want, got, tc.name)
	}
}

func TestBuildUpgradePrompter_StatuslineSourceInteractiveReview(t *testing.T) {
	p, out := newTestUpgradePrompter(defaultCLIDeps(), "y\n")
	apply, err := p.StatuslineSourcePreviewFunc(install.DiffPreview{
		Path:         ".agent-layer/claude-statusline.sh",
		Category:     install.DiffPreviewCategoryStatusline,
		UnifiedDiff:  "--- current\n+++ template\n-old\n+new\n",
		LinesAdded:   1,
		LinesRemoved: 1,
	})
	require.NoError(t, err)
	require.True(t, apply)
	requireOutput(t, out.String(), []string{"User-owned statusline source", ".agent-layer/claude-statusline.sh"}, nil)
}

func TestBuildUpgradePrompter_ConfigSetDefaultFallbackAcceptDecline(t *testing.T) {
	p, _ := newTestUpgradePrompter(defaultCLIDeps(), "y\nn\n")
	accepted, err := p.ConfigSetDefaultFunc("new.required", "alpha", "needed for test", nil)
	require.NoError(t, err)
	require.Equal(t, "alpha", accepted)
	_, err = p.ConfigSetDefaultFunc("new.required", "beta", "needed for test", nil)
	require.ErrorContains(t, err, "user declined default value")
}

func TestBuildUpgradePrompter_ColorizesDiffsOnlyForColorTerminals(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		terminal, noColor, want bool
	}{
		{name: "color terminal", terminal: true, want: true},
		{name: "color disabled", terminal: true, noColor: true},
		{name: "no terminal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := defaultCLIDeps()
			deps.noColor = tc.noColor
			deps.isTerminal = func() bool { return tc.terminal }
			p, out := newTestUpgradePrompter(deps, "y\n")
			_, err := p.OverwritePreviewFunc(install.DiffPreview{
				Path: "file-a.txt", UnifiedDiff: "--- a\n+++ b\n@@ -1 +1 @@\n-old\n+new\n",
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, strings.Contains(out.String(), "\x1b["), out.String())
			require.Contains(t, out.String(), "Diff for file-a.txt:")
		})
	}
}

func TestDiffPreviewOutput(t *testing.T) {
	diffs := []install.DiffPreview{
		{Path: "file-a.txt", UnifiedDiff: "--- a\n+++ b\n-old\n+new\n"},
		{Path: "file-b.txt"},
	}
	for _, tc := range []struct {
		name          string
		print         func(io.Writer, string, []install.DiffPreview, bool) error
		header        string
		previews      []install.DiffPreview
		colorize      bool
		want, notWant []string
		wantEmpty     bool
	}{
		{
			name: "diffs", print: printDiffPreviews, header: "Test Header", previews: diffs,
			want: []string{"Test Header", "file-a.txt", "Diff for file-a.txt:"}, notWant: []string{"Diff for file-b.txt:"},
		},
		{name: "no diffs", print: printDiffPreviews, header: "Header", wantEmpty: true},
		{name: "diffs without header", print: printDiffPreviews, previews: diffs[:1], notWant: []string{"Test Header"}},
		{
			name: "summary stats", print: printDiffPreviewSummary, header: "Header",
			previews: []install.DiffPreview{
				{Path: "file-a.txt", LinesAdded: 5, LinesRemoved: 2},
				{Path: "longer-name.md", LinesAdded: 0, LinesRemoved: 7},
			},
			want: []string{"Header", "file-a.txt", "+5", "-2", "longer-name.md", "+0", "-7"}, notWant: []string{"Diff for"},
		},
		{
			name: "summary colorized", print: printDiffPreviewSummary, header: "Header", colorize: true,
			previews: []install.DiffPreview{{Path: "a.txt", LinesAdded: 3, LinesRemoved: 1}}, want: []string{"\x1b["},
		},
		{
			name: "summary zero counts stay plain", print: printDiffPreviewSummary, header: "Header", colorize: true,
			previews: []install.DiffPreview{{Path: "a.txt"}}, notWant: []string{"\x1b["},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			require.NoError(t, tc.print(&buf, tc.header, tc.previews, tc.colorize))
			requireOutput(t, buf.String(), tc.want, tc.notWant)
			require.Equal(t, tc.wantEmpty, buf.Len() == 0, buf.String())
		})
	}
}

func TestUpgradeSectionOutput(t *testing.T) {
	for _, tc := range []struct {
		name     string
		colorize bool
		write    func(*errWriter)
		want     []string
	}{
		{
			name: "colorized preview block", colorize: true,
			write: func(ew *errWriter) {
				writeSinglePreviewBlock(ew, install.DiffPreview{Path: "file-a.txt", UnifiedDiff: "--- a\n+++ b\n-old\n+new\n"})
			},
			want: []string{"\x1b[", "    diff:"},
		},
		{
			name: "readiness truncates details",
			write: func(ew *errWriter) {
				writeReadinessSection(ew, []install.UpgradeReadinessCheck{{
					ID: "unrecognized_config_keys", Summary: "check summary", Action: "check action",
					Details: []string{"one", "two", "three", "four"},
				}})
			},
			want: []string{"check summary", "recommendation: check action", "note: ... and 1 more"},
		},
		{
			name: "summary without readiness warnings",
			write: func(ew *errWriter) {
				writeUpgradeSummary(ew, install.UpgradePlan{MigrationReport: install.UpgradeMigrationReport{
					Entries: []install.UpgradeMigrationEntry{
						{Status: install.UpgradeMigrationStatusPlanned},
						{Status: install.UpgradeMigrationStatusNoop},
					},
				}})
			},
			want: []string{"migrations planned: 1", "needs review before apply: no"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			ew := &errWriter{w: &buf, colorize: tc.colorize}
			tc.write(ew)
			require.NoError(t, ew.err)
			requireOutput(t, buf.String(), tc.want, nil)
		})
	}
}

func TestRenderUpgradePlanText_ConfigMigrationEntries(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, renderUpgradePlanText(&buf, install.UpgradePlan{
		ConfigKeyMigrations: []install.ConfigKeyMigration{{Key: "mcp.timeout", From: "30s", To: "60s"}},
	}, nil, false))
	require.Contains(t, buf.String(), "\nConfig updates:\n  - mcp.timeout: 30s -> 60s\n")
}

func TestWriteUpgradeSkippedCategoryNotes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy install.ApplyPolicy
		want   []string
	}{
		{
			name: "all skipped", policy: install.ApplyPolicy{ApplyTmpDeletions: true},
			want: []string{messages.UpgradeSkipManagedUpdatesInfo, messages.UpgradeSkipMemoryUpdatesInfo, messages.UpgradeSkipDeletionsInfo},
		},
		{
			name:   "none skipped",
			policy: install.ApplyPolicy{ApplyManagedUpdates: true, ApplyMemoryUpdates: true, ApplyDeletions: true, ApplyTmpDeletions: true},
		},
		{name: "not explicit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			require.NoError(t, writeUpgradeSkippedCategoryNotes(&buf, tc.policy))
			requireOutput(t, buf.String(), tc.want, nil)
			require.Equal(t, len(tc.want) == 0, buf.Len() == 0, buf.String())
		})
	}
}

func TestPromptUnifiedOverwriteSections(t *testing.T) {
	const diff = "--- a\n+++ b\n-old\n+new\n"
	bothPrompts := []string{messages.UpgradeOverwriteAllPrompt, messages.UpgradeOverwriteMemoryAllPrompt}
	allPrompts := append([]string{messages.UpgradeViewDiffPrompt}, bothPrompts...)
	for _, tc := range []struct {
		name            string
		input           string
		managed, memory install.DiffPreview
		prompts         []string
		want, notWant   []string
	}{
		{
			name: "enter declines diffs and memory but accepts managed", input: "\n\n\n",
			managed: install.DiffPreview{Path: "a.txt", UnifiedDiff: diff, LinesAdded: 1, LinesRemoved: 1},
			memory:  install.DiffPreview{Path: "docs/agent-layer/ISSUES.md", UnifiedDiff: diff},
			prompts: allPrompts, want: []string{"+1", "-1"}, notWant: []string{"Diff for ", "-old", "+new"},
		},
		{
			name: "asks to view diffs once", input: "y\ny\nn\n",
			managed: install.DiffPreview{Path: "managed.txt", UnifiedDiff: diff, LinesAdded: 1, LinesRemoved: 1},
			memory:  install.DiffPreview{Path: "docs/agent-layer/ROADMAP.md", UnifiedDiff: diff, LinesAdded: 1, LinesRemoved: 1},
			prompts: allPrompts, want: []string{"Diff for managed.txt:", "Diff for docs/agent-layer/ROADMAP.md:"},
		},
		{
			name: "no diff body skips view prompt", input: "y\nn\n",
			managed: install.DiffPreview{Path: "managed.txt"}, memory: install.DiffPreview{Path: "docs/agent-layer/ROADMAP.md"},
			prompts: bothPrompts, notWant: []string{messages.UpgradeViewDiffPrompt},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			managed, memory, err := promptUnifiedOverwriteSections(strings.NewReader(tc.input), &out,
				[]install.DiffPreview{tc.managed}, []install.DiffPreview{tc.memory}, false)
			require.NoError(t, err)
			require.True(t, managed)
			require.False(t, memory)
			requirePromptsOnce(t, out.String(), tc.prompts...)
			requireOutput(t, out.String(), append(tc.want, tc.managed.Path, tc.memory.Path), tc.notWant)
		})
	}
}

func TestBuildUpgradePrompter_UnifiedCallbackInteractive(t *testing.T) {
	p, out := newTestUpgradePrompter(defaultCLIDeps(), "n\nn\ny\n")
	managed, memory, err := p.OverwriteAllUnifiedPreviewFunc(
		[]install.DiffPreview{{Path: ".agent-layer/gitignore.block", UnifiedDiff: "-old\n+new\n"}},
		[]install.DiffPreview{{Path: "docs/agent-layer/ISSUES.md", UnifiedDiff: "-old\n+new\n"}},
	)
	require.NoError(t, err)
	require.False(t, managed)
	require.True(t, memory)
	requirePromptsOnce(t, out.String(), messages.UpgradeViewDiffPrompt, messages.UpgradeOverwriteAllPrompt, messages.UpgradeOverwriteMemoryAllPrompt)
	requireOutput(t, out.String(), []string{messages.UpgradeOverwriteManagedHeader, messages.UpgradeOverwriteMemoryHeader}, nil)
}

func TestHasNonEmptyDiff(t *testing.T) {
	require.False(t, hasNonEmptyDiff(nil))
	require.False(t, hasNonEmptyDiff([]install.DiffPreview{{UnifiedDiff: "  \n\t"}}))
	require.True(t, hasNonEmptyDiff([]install.DiffPreview{{UnifiedDiff: "real"}}))
}

func TestUpgradePromptCancellationRollsBackWithoutInput(t *testing.T) {
	root := t.TempDir()
	if err := install.Run(root, install.Options{System: install.RealSystem{}, PinVersion: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	block := filepath.Join(root, ".agent-layer", "gitignore.block")
	original := []byte("# cancellation custom block\n")
	if err := os.WriteFile(block, original, 0o600); err != nil {
		t.Fatal(err)
	}
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	defer func() { _ = writer.Close() }()
	if os.Getenv("AL_TEST_UPGRADE_PROMPT_TTY") == "1" {
		_ = input.Close()
		input, err = os.Open("/dev/tty")
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deps := defaultCLIDeps()
	cmd := newUpgradeCmd(deps)
	cmd.SetContext(ctx)
	cmd.SetIn(input)
	prompted := make(chan struct{}, 1)
	cmd.SetOut(promptCancelWriter{prompted: prompted})
	prompter := buildUpgradePrompter(deps, cmd)
	done := make(chan error, 1)
	go func() {
		done <- install.Run(root, install.Options{Context: ctx, System: install.RealSystem{}, Overwrite: true, PinVersion: "1.0.0", Prompter: prompter, WarnWriter: io.Discard})
	}()
	select {
	case <-prompted:
		cancel()
	case <-time.After(3 * time.Second):
		t.Fatal("upgrade never reached diff prompt")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "rolled back") {
			t.Fatalf("upgrade result = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled upgrade needed stdin")
	}
	for path, want := range map[string]string{block: string(original), filepath.Join(root, ".agent-layer", "al.version"): "1.0.0\n"} {
		got, err := os.ReadFile(path) // #nosec G304 -- paths are rooted in the test-owned temporary project.
		if err != nil || string(got) != want {
			t.Fatalf("rollback %s = %q, %v", path, got, err)
		}
	}
}

type promptCancelWriter struct {
	prompted chan<- struct{}
	prompt   string
	cancel   context.CancelFunc
}

func (w promptCancelWriter) Write(p []byte) (int, error) {
	prompt := w.prompt
	if prompt == "" {
		prompt = messages.UpgradeViewDiffPrompt
	}
	if strings.Contains(string(p), prompt) {
		if w.cancel != nil {
			w.cancel()
		}
		select {
		case w.prompted <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func TestUpgradePromptCancellationRejectsBufferedApproval(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deps := defaultCLIDeps()
	cmd := newUpgradeCmd(deps)
	cmd.SetContext(ctx)
	cmd.SetIn(strings.NewReader("n\ny\n"))
	cmd.SetOut(promptCancelWriter{prompt: messages.UpgradeOverwriteAllPrompt, cancel: cancel})
	prompter := buildUpgradePrompter(deps, cmd)
	previews := []install.DiffPreview{{Path: ".agent-layer/gitignore.block", UnifiedDiff: "custom diff"}}
	managed, memory, err := prompter.OverwriteAllUnifiedPreviewFunc(previews, nil)
	if !errors.Is(err, context.Canceled) || managed || memory {
		t.Fatalf("buffered approval after cancellation = %v, %v, %v", managed, memory, err)
	}
}
