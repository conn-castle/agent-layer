package skillimport

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/gitenv"
	"github.com/conn-castle/agent-layer/internal/skilllock"
	"github.com/conn-castle/agent-layer/internal/skilltree"
)

// baseConfigTOML is a minimally valid Agent Layer configuration. Import blocks
// are appended to it by the test helpers.
const baseConfigTOML = `
[[instructions.local]]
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

// gitRepo is a hermetic local Git repository used as an import source or push
// destination. No network or credential is involved.
type gitRepo struct {
	t   *testing.T
	dir string
}

var (
	seedRepoMu   sync.Mutex
	seedRepoRoot string
	seedRepos    = map[string]string{}
)

func TestMain(m *testing.M) {
	code := m.Run()
	if seedRepoRoot != "" {
		_ = os.RemoveAll(seedRepoRoot)
	}
	os.Exit(code)
}

func cachedSeedGitRepo(t *testing.T, defaultBranch string) string {
	t.Helper()
	seedRepoMu.Lock()
	defer seedRepoMu.Unlock()
	if dir, ok := seedRepos[defaultBranch]; ok {
		return dir
	}
	if seedRepoRoot == "" {
		root, err := os.MkdirTemp("", "skillimport-seed-*")
		if err != nil {
			t.Fatalf("create seed repo root: %v", err)
		}
		seedRepoRoot = root
	}
	dir, err := os.MkdirTemp(seedRepoRoot, "repo-*")
	if err != nil {
		t.Fatalf("create seed repo dir: %v", err)
	}
	repo := &gitRepo{t: t, dir: dir}
	repo.run("init", "--quiet", "--initial-branch="+defaultBranch)
	repo.run("config", "user.name", "Agent Layer Test")
	repo.run("config", "user.email", "test@example.invalid")
	// Local push destinations must accept updates to their checked-out branch.
	repo.run("config", "receive.denyCurrentBranch", "updateInstead")
	repo.WriteFile("README.md", "seed\n", 0o644)
	repo.Commit("seed")
	seedRepos[defaultBranch] = dir
	return dir
}

// newGitRepo creates an initialized repository with an initial commit on the
// named default branch.
func newGitRepo(t *testing.T, defaultBranch string) *gitRepo {
	t.Helper()
	requireGit(t)
	configureTestGitIdentity(t)
	seedDir := cachedSeedGitRepo(t, defaultBranch)
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(seedDir)); err != nil {
		t.Fatalf("copy seed git repo: %v", err)
	}
	return &gitRepo{t: t, dir: dir}
}

// configureTestGitIdentity is a no-op because git_env_test.go sets the constant
// test Git identity once at package init, allowing tests to run in parallel.
func configureTestGitIdentity(t *testing.T) {
	t.Helper()
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git is required for skill import tests: %v", err)
	}
}

// URL returns the repository reference used in configuration.
func (r *gitRepo) URL() string { return r.dir }

func (r *gitRepo) run(args ...string) string {
	r.t.Helper()
	return runGit(r.t, r.dir, args...)
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...) // #nosec G204 -- test-controlled arguments.
	cmd.Dir = dir
	// Resolve the repository from the directory above, never from an inherited
	// GIT_DIR: git exports it to hooks, so under pre-commit this fixture would
	// otherwise commit into the developer's own checkout.
	cmd.Env = append(gitenv.WithoutDiscovery(), "GIT_TERMINAL_PROMPT=0")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return strings.TrimSpace(string(output))
}

// WriteFile writes a file into the repository working tree.
func (r *gitRepo) WriteFile(relative string, content string, mode os.FileMode) {
	r.t.Helper()
	path := filepath.Join(r.dir, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		r.t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil { // #nosec G306 -- mode is part of the fixture contract.
		r.t.Fatalf("write %s: %v", relative, err)
	}
}

// RemovePath deletes a path from the repository working tree.
func (r *gitRepo) RemovePath(relative string) {
	r.t.Helper()
	if err := os.RemoveAll(filepath.Join(r.dir, filepath.FromSlash(relative))); err != nil {
		r.t.Fatalf("remove %s: %v", relative, err)
	}
}

// WriteSkill writes a minimal valid skill at a repository path.
func (r *gitRepo) WriteSkill(path string, name string, body string) {
	r.t.Helper()
	r.WriteFile(path+"/SKILL.md", skillManifest(name, body), 0o644)
}

func skillManifest(name string, body string) string {
	return "---\nname: " + name + "\ndescription: The " + name + " skill.\n---\n" + body + "\n"
}

// Commit stages everything and records a commit, returning its object id.
func (r *gitRepo) Commit(message string) string {
	r.t.Helper()
	r.run("add", "--all")
	r.run("commit", "--quiet", "--allow-empty", "--message", message)
	return r.run("rev-parse", "HEAD")
}

// Tag creates a lightweight tag at HEAD.
func (r *gitRepo) Tag(name string) { r.t.Helper(); r.run("tag", name) }

// Checkout switches to a branch, creating it when create is true.
func (r *gitRepo) Checkout(branch string, create bool) {
	r.t.Helper()
	if create {
		r.run("checkout", "--quiet", "-b", branch)
		return
	}
	r.run("checkout", "--quiet", branch)
}

// Head returns the commit id of a branch.
func (r *gitRepo) Head(branch string) string {
	r.t.Helper()
	return r.run("rev-parse", branch)
}

// FileAt returns a file's content at a ref.
func (r *gitRepo) FileAt(ref string, path string) string {
	r.t.Helper()
	return r.run("show", ref+":"+path)
}

// HasPath reports whether a path exists at a ref.
func (r *gitRepo) HasPath(ref string, path string) bool {
	r.t.Helper()
	cmd := exec.Command("git", "cat-file", "-e", ref+":"+path) // #nosec G204 -- test-controlled arguments.
	cmd.Dir = r.dir
	cmd.Env = gitenv.WithoutDiscovery()
	return cmd.Run() == nil
}

// project is a hermetic Agent Layer repository root used by import tests.
type project struct {
	t     *testing.T
	root  string
	paths config.Paths
}

// newProject creates a repository root with valid Agent Layer scaffolding.
func newProject(t *testing.T) *project {
	t.Helper()
	requireGit(t)
	root := t.TempDir()
	agentLayer := filepath.Join(root, ".agent-layer")
	for _, dir := range []string{agentLayer, filepath.Join(agentLayer, "skills"), filepath.Join(agentLayer, "instructions")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	writeProjectFile(t, filepath.Join(agentLayer, "config.toml"), baseConfigTOML)
	writeProjectFile(t, filepath.Join(agentLayer, ".env"), "")
	writeProjectFile(t, filepath.Join(agentLayer, "commands.allow"), "")
	writeProjectFile(t, filepath.Join(agentLayer, "gitignore.block"), "/.agent-layer/tmp/\n")
	writeProjectFile(t, filepath.Join(agentLayer, "instructions", "00_rules.md"), "Follow the rules.\n")
	return &project{t: t, root: root, paths: config.DefaultPaths(root)}
}

// newPulledAlpha creates a source repository whose main branch holds only the
// skill skills/alpha, and a project that has already pulled it. The extra lines
// are added to the project's import block.
func newPulledAlpha(t *testing.T, body string, extra ...string) (*gitRepo, *project) {
	t.Helper()
	source := newGitRepo(t, "main")
	source.WriteSkill("skills/alpha", "alpha", body)
	source.Commit("add alpha")

	proj := newProject(t)
	proj.AppendConfig(importBlock(source.URL(), []string{"skills/alpha"}, extra...))
	proj.MustPull()
	return source, proj
}

func writeProjectFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil { // #nosec G703 -- path is always rooted at a t.TempDir() the test owns.
		t.Fatalf("write %s: %v", path, err)
	}
}

// Service returns an import service bound to this project.
func (p *project) Service() *Service { return New(p.root) }

// MustPull pulls and fails the test on an operation error. Per-skill failures
// stay in the returned report for the caller to assert on.
func (p *project) MustPull() *Report {
	p.t.Helper()
	report, err := p.Service().Pull(context.Background())
	if err != nil {
		p.t.Fatalf("Pull: %v\n%s", err, report.Render("pull"))
	}
	return report
}

// MustPullOutcome pulls and asserts one skill's outcome.
func (p *project) MustPullOutcome(name string, want Outcome) SkillResult {
	p.t.Helper()
	return requireOutcome(p.t, p.MustPull(), name, want)
}

// MustPush pushes and fails the test on an operation error. Per-skill failures
// stay in the returned report for the caller to assert on.
func (p *project) MustPush() *Report {
	p.t.Helper()
	report, err := p.Service().Push(context.Background())
	if err != nil {
		p.t.Fatalf("Push: %v\n%s", err, report.Render("push"))
	}
	return report
}

// MustPushOutcome pushes and asserts one skill's outcome.
func (p *project) MustPushOutcome(name string, want Outcome) SkillResult {
	p.t.Helper()
	return requireOutcome(p.t, p.MustPush(), name, want)
}

// AppendConfig appends raw configuration content.
func (p *project) AppendConfig(content string) {
	p.t.Helper()
	existing, err := os.ReadFile(p.paths.ConfigPath) // #nosec G304 -- test-controlled path.
	if err != nil {
		p.t.Fatalf("read config: %v", err)
	}
	writeProjectFile(p.t, p.paths.ConfigPath, string(existing)+content) // #nosec G703 -- the path is the test project's own configuration file.
}

// WriteEnv writes .agent-layer/.env with the given AL_ keys, which is where a
// repository placeholder resolves its value from.
func (p *project) WriteEnv(values map[string]string) {
	p.t.Helper()
	var builder strings.Builder
	for _, key := range slices.Sorted(maps.Keys(values)) {
		builder.WriteString(key + "=" + values[key] + "\n")
	}
	writeProjectFile(p.t, p.paths.EnvPath, builder.String())
}

// LockContent returns the raw lockfile bytes, so a test can assert on what was
// actually persisted rather than on the parsed view.
func (p *project) LockContent() string {
	p.t.Helper()
	data, err := os.ReadFile(p.paths.SkillsLockPath) // #nosec G304 -- test-controlled path.
	if err != nil {
		p.t.Fatalf("read lock: %v", err)
	}
	return string(data)
}

// ReplaceInConfig rewrites the configuration file, replacing the first
// occurrence of old. It models a user editing config.toml after an import.
func (p *project) ReplaceInConfig(old string, replacement string) {
	p.t.Helper()
	content := p.ConfigContent()
	updated := strings.Replace(content, old, replacement, 1)
	if updated == content {
		p.t.Fatalf("configuration does not contain %q", old)
	}
	writeProjectFile(p.t, p.paths.ConfigPath, updated)
}

// ConfigContent returns the current configuration file content.
func (p *project) ConfigContent() string {
	p.t.Helper()
	data, err := os.ReadFile(p.paths.ConfigPath) // #nosec G304 -- test-controlled path.
	if err != nil {
		p.t.Fatalf("read config: %v", err)
	}
	return string(data)
}

// Lock returns the current lock document, or nil when none exists.
func (p *project) Lock() *skilllock.File {
	p.t.Helper()
	file, err := skilllock.Load(p.paths.SkillsLockPath)
	if err != nil {
		if strings.Contains(err.Error(), "does not exist") {
			return nil
		}
		p.t.Fatalf("load lock: %v", err)
	}
	return file
}

// ImportedFile returns the content of a file inside an imported skill.
func (p *project) ImportedFile(skill string, relative string) string {
	p.t.Helper()
	path := filepath.Join(p.paths.ImportedSkillsDir, skill, filepath.FromSlash(relative))
	data, err := os.ReadFile(path) // #nosec G304 -- test-controlled path.
	if err != nil {
		p.t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// WriteImportedFile edits a file inside an imported skill, simulating local work.
func (p *project) WriteImportedFile(skill string, relative string, content string) {
	p.t.Helper()
	path := filepath.Join(p.paths.ImportedSkillsDir, skill, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		p.t.Fatalf("mkdir: %v", err)
	}
	writeProjectFile(p.t, path, content)
}

// ImportedExists reports whether an imported skill directory is present.
func (p *project) ImportedExists(skill string) bool {
	p.t.Helper()
	_, err := os.Stat(filepath.Join(p.paths.ImportedSkillsDir, skill))
	return err == nil
}

// WriteUserSkill creates a user-managed skill.
func (p *project) WriteUserSkill(name string) {
	p.t.Helper()
	dir := filepath.Join(p.paths.SkillsDir, name)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		p.t.Fatalf("mkdir: %v", err)
	}
	writeProjectFile(p.t, filepath.Join(dir, "SKILL.md"), skillManifest(name, "User body"))
}

// ProjectedFile returns a projected Claude skill file's content.
func (p *project) ProjectedFile(skill string, relative string) (string, bool) {
	p.t.Helper()
	path := filepath.Join(p.root, ".claude", "skills", skill, filepath.FromSlash(relative))
	data, err := os.ReadFile(path) // #nosec G304 -- test-controlled path.
	if err != nil {
		return "", false
	}
	return string(data), true
}

// outcomeFor returns the recorded outcome for a skill.
func outcomeFor(t *testing.T, report *Report, name string) SkillResult {
	t.Helper()
	for _, skill := range report.Skills {
		if skill.Name == name {
			return skill
		}
	}
	t.Fatalf("report has no result for %q: %s", name, report.Render("test"))
	return SkillResult{}
}

// requireOutcome asserts one skill's outcome.
func requireOutcome(t *testing.T, report *Report, name string, want Outcome) SkillResult {
	t.Helper()
	result := outcomeFor(t, report, name)
	if result.Outcome != want {
		t.Fatalf("%s outcome = %q (%v), want %q", name, result.Outcome, result.Err, want)
	}
	return result
}

// resultFor returns the report line for one repository and selected path,
// which identifies a skill even when two blocks resolve the same name.
func resultFor(t *testing.T, report *Report, repository string, selectedPath string) SkillResult {
	t.Helper()
	for _, result := range report.Skills {
		if result.Repository == repository && result.SelectedPath == selectedPath {
			return result
		}
	}
	t.Fatalf("no result for %s %s in:\n%s", repository, selectedPath, report.Render("operation"))
	return SkillResult{}
}

// mustSkillTree builds a minimal valid skill tree for transaction tests.
func mustSkillTree(t *testing.T, name string, body string) skilltree.Tree {
	t.Helper()
	tree, err := skilltree.NewTree([]skilltree.File{{
		Path: skilltree.SkillManifestName,
		Data: []byte(skillManifest(name, body)),
	}})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	return tree
}

// mustEmptyLock returns an empty lock document.
func mustEmptyLock() *skilllock.File { return skilllock.New() }

// mustEscapingTree returns a tree carrying a path that escapes its root. Only
// the transaction and materialization safety checks construct one.
func mustEscapingTree(t *testing.T) skilltree.Tree {
	t.Helper()
	tree, err := skilltree.NewTree([]skilltree.File{{Path: skilltree.SkillManifestName, Data: []byte("x")}})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	// Materialize validates each path, so an unsafe path is injected by
	// re-reading the tree's files through a modified copy.
	files := tree.Files()
	files[0].Path = "../escape.md"
	unsafe, err := skilltree.NewTree(files)
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	return unsafe
}
