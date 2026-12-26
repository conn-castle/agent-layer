package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/skillimport"
	"github.com/conn-castle/agent-layer/internal/templates"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

// skillsTestRepoConfig is a minimally valid Agent Layer configuration for the
// `al skills` command tests.
const skillsTestRepoConfig = `[[instructions.local]]
selectors = ["00_rules.md"]
order = 0

[approvals]
mode = "none"

[agents.antigravity]
enabled = false

[agents.claude]
enabled = true

[agents.claude_vscode]
enabled = false

[agents.codex]
enabled = false

[agents.vscode]
enabled = false

[agents.copilot_cli]
enabled = false

[agents.grok]
enabled = false
`

// newSkillsRepo creates a repository root and makes it the working directory
// so the commands resolve it the same way a user invocation does.
func newSkillsRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	agentLayer := filepath.Join(root, ".agent-layer")
	for _, dir := range []string{agentLayer, filepath.Join(agentLayer, "skills"), filepath.Join(agentLayer, "instructions")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	files := map[string]string{
		"config.toml":     skillsTestRepoConfig,
		".env":            "",
		"commands.allow":  "",
		"gitignore.block": "/.agent-layer/tmp/\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(agentLayer, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(agentLayer, "instructions", "00_rules.md"), []byte("Rules.\n"), 0o600); err != nil {
		t.Fatalf("write instructions: %v", err)
	}

	previous, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })
	// os.Getwd may report the symlinked temporary path; resolve it so path
	// comparisons in assertions match what the command sees.
	resolved, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return resolved
}

// runSkillsCommand executes one `al skills` invocation and returns its stdout,
// stderr, and error.
func runSkillsCommand(t *testing.T, args ...string) (string, string, error) {
	return runSkillsCommandWithInput(t, "", args...)
}

func runSkillsCommandWithInput(t *testing.T, input string, args ...string) (string, string, error) {
	t.Helper()
	cmd := newRootCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetIn(strings.NewReader(input))
	cmd.SetArgs(append([]string{"skills"}, args...))
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

// TestSkillsCommandSurfaceMatchesTheContract proves the command family exposes
// exactly the specified subcommands, argument counts, and flags — and that no
// `sync` alias exists.
func TestSkillsCommandSurfaceMatchesTheContract(t *testing.T) {
	t.Parallel()
	skills := newSkillsCmd()
	if !strings.Contains(skills.Long, "Remove also contacts a") || !strings.Contains(skills.Long, "selector stays local") {
		t.Fatalf("skills help misstates remove's network boundary:\n%s", skills.Long)
	}

	got := map[string]bool{}
	for _, sub := range skills.Commands() {
		got[sub.Name()] = true
	}
	for _, want := range []string{"add", "remove", "status", "diff", "pull", "reset", "resolve", "push"} {
		if !got[want] {
			t.Fatalf("missing subcommand %q", want)
		}
	}
	if got["sync"] {
		t.Fatal("an al skills sync alias was added")
	}
	if len(skills.Commands()) != 8 {
		t.Fatalf("subcommands = %d, want exactly 8", len(skills.Commands()))
	}

	find := func(name string) *cobra.Command {
		for _, sub := range skills.Commands() {
			if sub.Name() == name {
				return sub
			}
		}
		t.Fatalf("subcommand %q not found", name)
		return nil
	}

	add := find("add")
	for _, flag := range []string{"ref", "tracking", "write", "push-repository", "push-branch", "yes"} {
		if add.Flags().Lookup(flag) == nil {
			t.Fatalf("al skills add is missing --%s", flag)
		}
	}
	if err := add.Args(add, []string{"repo"}); err == nil {
		t.Fatal("al skills add accepted a repository with no selector")
	}
	if err := add.Args(add, []string{"repo", "skills/a", "skills/b"}); err != nil {
		t.Fatalf("al skills add rejected multiple selectors: %v", err)
	}

	remove := find("remove")
	if remove.Flags().Lookup("yes") == nil {
		t.Fatal("al skills remove is missing --yes")
	}
	if err := remove.Args(remove, []string{"repo"}); err == nil {
		t.Fatal("al skills remove accepted one argument")
	}
	if err := remove.Args(remove, []string{"repo", "a", "b"}); err == nil {
		t.Fatal("al skills remove accepted three arguments")
	}

	status := find("status")
	if status.Flags().Lookup("all") == nil {
		t.Fatal("al skills status is missing --all")
	}
	if err := status.Args(status, []string{"extra"}); err == nil {
		t.Fatal("al skills status accepted an argument")
	}

	diff := find("diff")
	if err := diff.Args(diff, nil); err == nil {
		t.Fatal("al skills diff accepted no name")
	}
	if err := diff.Args(diff, []string{"alpha", "beta"}); err == nil {
		t.Fatal("al skills diff accepted more than one name")
	}
	if diff.Flags().Lookup("from") == nil || diff.Flags().Lookup("to") == nil {
		t.Fatal("al skills diff is missing --from/--to")
	}
	if diff.Flags().Lookup("yes") != nil {
		t.Fatal("al skills diff should not require confirmation")
	}
	var diffHelp bytes.Buffer
	diff.SetOut(&diffHelp)
	diff.SetErr(&diffHelp)
	if err := diff.Help(); err != nil {
		t.Fatalf("al skills diff --help: %v", err)
	}
	help := diffHelp.String()
	if strings.Contains(help, "(default: local)") || strings.Contains(help, "(default: upstream)") {
		t.Fatalf("al skills diff --help duplicates pflag defaults:\n%s", help)
	}
	if !strings.Contains(help, `(default "local")`) || !strings.Contains(help, `(default "upstream")`) {
		t.Fatalf("al skills diff --help omitted pflag defaults:\n%s", help)
	}

	reset := find("reset")
	if err := reset.Args(reset, nil); err == nil {
		t.Fatal("al skills reset accepted no name")
	}
	if err := reset.Args(reset, []string{"alpha", "beta"}); err == nil {
		t.Fatal("al skills reset accepted more than one name")
	}
	if err := reset.Args(reset, []string{"alpha"}); err != nil {
		t.Fatalf("al skills reset rejected exactly one name: %v", err)
	}
	if reset.Flags().Lookup("all") != nil {
		t.Fatal("al skills reset exposes a forbidden --all form")
	}
	if reset.Flags().Lookup("yes") == nil {
		t.Fatal("al skills reset is missing --yes")
	}

	resolve := find("resolve")
	if err := resolve.Args(resolve, nil); err == nil {
		t.Fatal("al skills resolve accepted no name")
	}
	if err := resolve.Args(resolve, []string{"alpha", "beta"}); err == nil {
		t.Fatal("al skills resolve accepted more than one name")
	}
	if resolve.Flags().Lookup("yes") != nil {
		t.Fatal("al skills resolve should not require confirmation")
	}

	push := find("push")
	if push.Flags().Lookup("yes") == nil {
		t.Fatal("al skills push is missing --yes")
	}
	if find("pull").Flags().Lookup("yes") != nil {
		t.Fatal("al skills pull should not require destructive-operation confirmation")
	}
}

// TestSkillsStatusRunsWithoutImports proves status is local and read-only and
// renders a stable summary even before anything is imported.
func TestSkillsStatusRunsWithoutImports(t *testing.T) {
	newSkillsRepo(t)
	out, _, err := runSkillsCommand(t, "status")
	if err != nil {
		t.Fatalf("al skills status: %v", err)
	}
	for _, want := range []string{"imported skills: 0 total", "configured exclusions: 0"} {
		if !strings.Contains(out, want) {
			t.Fatalf("status output %q does not contain %q", out, want)
		}
	}
}

// TestSkillsAddPullAndStatusRoundTrip proves the command family drives a real
// import end to end and that status then reflects it.
func TestSkillsAddPullAndStatusRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git is required: %v", err)
	}
	root := newSkillsRepo(t)
	source := newSkillsSourceRepo(t)

	if _, _, err := runSkillsCommand(t, "add", source, "skills/alpha", "--yes"); err != nil {
		t.Fatalf("al skills add: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".agent-layer", "skills-imported", "alpha", "SKILL.md")); err != nil {
		t.Fatalf("add did not import the skill: %v", err)
	}

	out, _, err := runSkillsCommand(t, "status", "--all")
	if err != nil {
		t.Fatalf("al skills status --all: %v", err)
	}
	if !strings.Contains(out, "alpha\tclean") {
		t.Fatalf("status --all = %q", out)
	}

	if _, _, err := runSkillsCommand(t, "pull"); err != nil {
		t.Fatalf("al skills pull: %v", err)
	}
	if _, _, err := runSkillsCommand(t, "push", "--yes"); err != nil {
		t.Fatalf("al skills push with the default write policy: %v", err)
	}

	if _, _, err := runSkillsCommand(t, "remove", source, "skills/alpha", "--yes"); err != nil {
		t.Fatalf("al skills remove: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".agent-layer", "skills-imported", "alpha")); !os.IsNotExist(err) {
		t.Fatalf("remove did not retire the clean skill: %v", err)
	}
}

func TestSkillsMutationsRequireExplicitConfirmation(t *testing.T) {
	newSkillsRepo(t)
	originalIsTerminal := isTerminal
	t.Cleanup(func() { isTerminal = originalIsTerminal })

	isTerminal = func() bool { return false }
	for _, args := range [][]string{
		{"add", "https://example.invalid/skills.git", "skills/alpha"},
		{"remove", "https://example.invalid/skills.git", "skills/alpha"},
		{"reset", "alpha"},
		{"push"},
	} {
		_, _, err := runSkillsCommand(t, args...)
		if err == nil || !strings.Contains(err.Error(), "requires --yes outside a terminal") {
			t.Fatalf("al skills %s error = %v, want non-interactive confirmation failure", args[0], err)
		}
	}
	if _, _, err := runSkillsCommand(t, "push", "--yes"); err != nil {
		t.Fatalf("al skills push --yes: %v", err)
	}
	if _, _, err := runSkillsCommand(t, "reset", "alpha", "--yes"); err == nil || !strings.Contains(err.Error(), "no lock entry") {
		t.Fatalf("al skills reset --yes error = %v, want service validation after confirmation", err)
	}

	isTerminal = func() bool { return true }
	out, _, err := runSkillsCommandWithInput(t, "n\n", "push")
	if err == nil || !strings.Contains(err.Error(), "confirmation declined") {
		t.Fatalf("declined al skills push error = %v", err)
	}
	if !strings.Contains(out, "Publish local changes") || !strings.Contains(out, "[y/N]") {
		t.Fatalf("push confirmation output = %q", out)
	}
	if _, _, err := runSkillsCommandWithInput(t, "yes\n", "push"); err != nil {
		t.Fatalf("confirmed al skills push: %v", err)
	}
}

func TestConfirmSkillsMutationStopsOnCancellation(t *testing.T) {
	originalIsTerminal := isTerminal
	t.Cleanup(func() { isTerminal = originalIsTerminal })
	isTerminal = func() bool { return true }

	const prompt = "Apply import change?"
	for _, tc := range []struct {
		newCmd func() *cobra.Command
		spec   importCommandSpec
	}{
		{newCmd: newSkillsCmd, spec: skillsCommandSpec},
		{newCmd: newInstructionsCmd, spec: instructionsCommandSpec},
	} {
		for _, buffered := range []bool{false, true} {
			ctx, cancel := context.WithCancel(context.Background())
			cmd := tc.newCmd()
			cmd.SetContext(ctx)
			prompted := make(chan struct{}, 1)
			var input io.Reader = strings.NewReader("yes\n")
			if buffered {
				// The approval is already readable when the interrupt arrives.
				cmd.SetOut(promptCancelWriter{prompt: prompt, cancel: cancel})
			} else {
				// The open pipe writer means only cancellation can end the prompt.
				reader, writer, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				input = reader
				t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
				cmd.SetOut(promptCancelWriter{prompt: prompt, prompted: prompted})
			}
			cmd.SetIn(input)

			done := make(chan error, 1)
			go func() { done <- confirmSkillsMutation(cmd, tc.spec, "add", prompt, false) }()
			if !buffered {
				select {
				case <-prompted:
				case <-time.After(3 * time.Second):
					t.Fatalf("%s confirmation never prompted", cmd.Name())
				}
				// Let the prompt block on stdin before interrupting it.
				time.Sleep(100 * time.Millisecond)
				cancel()
			}
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("%s confirmation (buffered=%v) error = %v, want context.Canceled", cmd.Name(), buffered, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s confirmation (buffered=%v) kept waiting for stdin after cancellation", cmd.Name(), buffered)
			}
			cancel()
		}
	}
}

// newSkillsSourceRepo builds a hermetic local source repository.
func newSkillsSourceRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...) // #nosec G204 -- test-controlled arguments.
		cmd.Dir = dir
		// Resolve the repository from the directory above, never from an
		// inherited GIT_DIR: git exports it to hooks, so under pre-commit this
		// fixture would otherwise commit into the developer's own checkout.
		cmd.Env = gitenv.WithoutDiscovery()
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
		}
	}
	run("init", "--quiet", "--initial-branch=main")
	run("config", "user.name", "Agent Layer Test")
	run("config", "user.email", "test@example.invalid")
	skillDir := filepath.Join(dir, "skills", "alpha")
	if err := os.MkdirAll(skillDir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	manifest := "---\nname: alpha\ndescription: The alpha skill.\n---\nAlpha body\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(manifest), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	run("add", "--all")
	run("commit", "--quiet", "--message", "add alpha")
	return dir
}

// TestFinishSkillsOperationExitsNonZeroOnPartialFailure proves a partially
// failed operation prints every outcome and still returns a nonzero exit
// without repeating the report as an error message.
func TestFinishSkillsOperationExitsNonZeroOnPartialFailure(t *testing.T) {
	t.Parallel()
	cmd, _, _ := newInstructionsCmd().Find([]string{"pull"})
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)

	report := &skillimport.Report{Skills: []skillimport.SkillResult{
		{Name: "alpha", Outcome: skillimport.OutcomeImported},
		{Name: "beta", Outcome: skillimport.OutcomeFailed, Err: errors.New("merge conflict")},
	}}
	err := finishSkillsOperation(cmd, instructionsCommandSpec, "pull", report, nil)

	var silent *SilentExitError
	if !errors.As(err, &silent) || silent.Code != 1 {
		t.Fatalf("error = %v, want a silent exit code 1", err)
	}
	for _, want := range []string{"imported alpha", "failed beta", "partially succeeded: 1 of 2"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output %q does not contain %q", out.String(), want)
		}
	}
	if !strings.HasSuffix(errOut.String(), "al instructions pull did not complete successfully\n") {
		t.Fatalf("stderr = %q", errOut.String())
	}
}

// TestFinishSkillsOperationReturnsSetupFailuresDirectly proves a failure that
// prevented the operation from producing results is surfaced as an ordinary
// error rather than a silent exit.
func TestFinishSkillsOperationReturnsSetupFailuresDirectly(t *testing.T) {
	t.Parallel()
	cmd := newImportPullCmd(skillsCommandSpec)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	setupErr := errors.New("orphan imported directory")
	if err := finishSkillsOperation(cmd, skillsCommandSpec, "pull", &skillimport.Report{}, setupErr); !errors.Is(err, setupErr) {
		t.Fatalf("error = %v, want the setup failure", err)
	}
	if out.Len() != 0 {
		t.Fatalf("a setup failure printed a report: %q", out.String())
	}

	success := &skillimport.Report{Skills: []skillimport.SkillResult{{Name: "alpha", Outcome: skillimport.OutcomeImported}}}
	if err := finishSkillsOperation(cmd, skillsCommandSpec, "pull", success, nil); err != nil {
		t.Fatalf("a successful operation returned %v", err)
	}
}

func TestInstructionsCommandRequiresOrderAndAcceptsZero(t *testing.T) {
	testutil.CatalogGitFixture(t)
	root := newSkillsRepo(t)
	old := filepath.Join(root, ".agent-layer", "instructions", "00_rules.md")
	if err := os.Rename(old, filepath.Join(filepath.Dir(old), "conventions.md")); err != nil {
		t.Fatal(err)
	}
	raw := strings.Replace(skillsTestRepoConfig, `selectors = ["00_rules.md"]`, `selectors = ["conventions.md"]`, 1)
	raw = strings.Replace(raw, "order = 0", "order = 40", 1)
	if err := os.WriteFile(filepath.Join(root, ".agent-layer", "config.toml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	instCmd := newInstructionsCmd()
	if len(instCmd.Commands()) != len(newSkillsCmd().Commands()) {
		t.Fatal("instruction command parity lost")
	}
	if strings.Contains(instCmd.Short, "Agent Instruction") || !strings.Contains(instCmd.Short, "instruction") {
		t.Fatalf("instructions short description = %q", instCmd.Short)
	}
	for _, tc := range []struct {
		sub, want, forbid string
	}{
		{"add", "add <repository> <path.md>", "Agent Instruction"},
		{"remove", "order block", "adopt"},
		{"pull", "skill-conflicts/<name>/", "'al skills resolve'"},
		{"reset", "instruction filename", "wildcard"},
		{"resolve", "'al instructions push'", "'al skills"},
		{"push", "'al instructions resolve'", "'al skills"},
	} {
		sub, _, err := instCmd.Find([]string{tc.sub})
		if err != nil {
			t.Fatalf("find instructions %s: %v", tc.sub, err)
		}
		combined := sub.Use + "\n" + sub.Short + "\n" + sub.Long
		if !strings.Contains(combined, tc.want) {
			t.Fatalf("instructions %s help missing %q:\n%s", tc.sub, tc.want, combined)
		}
		if strings.Contains(combined, tc.forbid) {
			t.Fatalf("instructions %s help unexpectedly contains %q:\n%s", tc.sub, tc.forbid, combined)
		}
	}
	run := func(args ...string) (string, error) {
		cmd := newRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"instructions"}, args...))
		err := cmd.Execute()
		return out.String(), err
	}
	if _, err := run("add", templates.GeneralSkillsRepository, "instructions/rules.md", "--yes"); err == nil || !strings.Contains(err.Error(), "order") {
		t.Fatalf("missing --order: %v", err)
	}
	if _, err := run("add", templates.GeneralSkillsRepository, "instructions/rules.md", "instructions/memory.md", "--order", "0", "--yes"); err == nil {
		t.Fatal("multiple instruction files accepted")
	}
	if out, err := run("add", templates.GeneralSkillsRepository, "instructions/rules.md", "--order", "0", "--yes"); err != nil {
		t.Fatalf("explicit zero rejected: %v\n%s", err, out)
	}
	if out, err := run("status", "--all"); err != nil || (!strings.Contains(out, "rules.md") || !strings.Contains(out, templates.GeneralSkillsRepository) || !strings.Contains(out, "instructions/rules.md")) {
		t.Fatalf("status: %v\n%s", err, out)
	}
}

func TestUserConfigCLISkillsAndInstructionsOutsideRepoAndDispatchBypass(t *testing.T) {
	xdgRoot := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgRoot)
	nonRepo := t.TempDir()
	origGetwd := getwd
	t.Cleanup(func() { getwd = origGetwd })
	getwd = func() (string, error) { return nonRepo, nil }

	// Verify version dispatch is bypassed for --user-config commands regardless of repo pins.
	for _, args := range [][]string{
		{"al", "init", "--user-config"},
		{"al", "skills", "pull", "--user-config"},
		{"al", "skills", "--user-config", "status"},
		{"al", "instructions", "add", "repo", "rules.md", "--order", "0", "--user-config", "--yes"},
		{"al", "--quiet", "skills", "status", "--user-config=true"},
	} {
		if !shouldBypassDispatch(args) {
			t.Fatalf("shouldBypassDispatch(%v) = false, want true", args)
		}
	}
	if shouldBypassDispatch([]string{"al", "skills", "pull"}) {
		t.Fatal("project-scoped al skills pull should not bypass version dispatch")
	}

	// Initialize User Config from outside any repo, then add/status/remove a skill via CLI.
	runRoot := func(args ...string) (string, error) {
		cmd := newRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}
	if out, err := runRoot("init", "--user-config"); err != nil {
		t.Fatalf("init --user-config: %v\n%s", err, out)
	}
	sourceRepo := newSkillsSourceRepo(t)
	if out, err := runRoot("skills", "add", sourceRepo, "skills/alpha", "--user-config", "--yes"); err != nil {
		t.Fatalf("skills add --user-config: %v\n%s", err, out)
	}
	if out, err := runRoot("skills", "status", "--all", "--user-config"); err != nil || !strings.Contains(out, "alpha") {
		t.Fatalf("skills status --user-config = (%q, %v)", out, err)
	}
	if out, err := runRoot("instructions", "status", "--user-config"); err != nil || !strings.Contains(out, "imported instructions: 0 total") {
		t.Fatalf("instructions status --user-config = (%q, %v)", out, err)
	}
	if out, err := runRoot("skills", "remove", sourceRepo, "skills/alpha", "--user-config", "--yes"); err != nil {
		t.Fatalf("skills remove --user-config: %v\n%s", err, out)
	}
}
