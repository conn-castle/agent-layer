package agentdispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestStartPublishesHandleBeforeAuthorizingWorker(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	var stdout bytes.Buffer
	var gateRead *os.File
	launcher := func(string, string, string) (launchedWorker, error) {
		read, write, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		gateRead = read
		return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, nil
	}
	err := Start(StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Model: "gpt-test",
		ReasoningEffort: "high", Role: "plan-reviewer", Prompt: "Review this", Stdout: &stdout,
		Env: []string{}, LookPath: alwaysFound,
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker:  launcher,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gateRead.Close() }()
	var token [1]byte
	if _, err := gateRead.Read(token[:]); err != nil || token[0] != 1 {
		t.Fatalf("worker authorization = %v, %v", token, err)
	}
	var response Result
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Handle == "" || response.State != dispatchStateRunning {
		t.Fatalf("start response = %#v", response)
	}
	session, err := loadSession(root, response.Handle)
	if err != nil {
		t.Fatal(err)
	}
	if session.Model != "gpt-test" || session.ReasoningEffort != "high" {
		t.Fatalf("conversation settings were not durable: %#v", session)
	}
	record, err := loadRunRecord(root, session.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if record.Role != "plan-reviewer" {
		t.Fatalf("dispatch role = %q", record.Role)
	}
}

func TestStartFailedCLIWriteDoesNotAuthorizeWorker(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	var gateRead *os.File
	var capturedRunID string
	launcher := func(_ string, runID string, _ string) (launchedWorker, error) {
		read, write, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		gateRead = read
		capturedRunID = runID
		return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, nil
	}
	err := Start(StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review this", Stdout: failingWriter{},
		Env: []string{}, LookPath: alwaysFound,
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker:  launcher,
	})
	requireDispatchExitCode(t, err, ExitTargetFailure)
	if gateRead == nil {
		t.Fatal("launcher was not invoked")
	}
	defer func() { _ = gateRead.Close() }()
	var token [1]byte
	if n, readErr := gateRead.Read(token[:]); n != 0 || !errors.Is(readErr, io.EOF) {
		t.Fatalf("failed CLI write authorized worker: n=%d token=%v err=%v", n, token, readErr)
	}
	if _, statErr := os.Stat(filepath.Join(filepathForRun(root, capturedRunID), workerRequestFile)); !os.IsNotExist(statErr) {
		t.Fatalf("worker request survived failed CLI publication: %v", statErr)
	}
}

func TestStartUsesOneLockedSkillSnapshotForRootAndTargetProjection(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	workDir := t.TempDir()
	skillDir := filepath.Join(root, ".agent-layer", "skills", "snapshot")
	if err := os.MkdirAll(skillDir, 0o750); err != nil {
		t.Fatal(err)
	}
	oldManifest := []byte("---\nname: snapshot\ndescription: Original snapshot.\n---\nold bytes")
	newManifest := []byte("---\nname: snapshot\ndescription: Mutated source.\n---\nnew bytes")
	source := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(source, oldManifest, 0o600); err != nil {
		t.Fatal(err)
	}

	launcher := func(string, string, string) (launchedWorker, error) {
		read, write, err := os.Pipe()
		if err != nil {
			return launchedWorker{}, err
		}
		go func() {
			defer func() { _ = read.Close() }()
			var token [1]byte
			_, _ = read.Read(token[:])
		}()
		return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, nil
	}
	var lookups atomic.Int32
	err := Start(StartOptions{
		Root: root, WorkDir: workDir, Agent: AgentCodex, Skill: "snapshot", Prompt: "Use the skill",
		Env: []string{}, LookPath: alwaysFound, launchWorker: launcher,
		VersionLookup: func(string, string) (string, error) {
			lookups.Add(1)
			if err := os.WriteFile(source, newManifest, 0o600); err != nil {
				return "", err
			}
			return supportedProviderVersions[AgentCodex], nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if lookups.Load() != 1 {
		t.Fatalf("provider version lookups = %d, want 1", lookups.Load())
	}
	for _, projectionRoot := range []string{root, workDir} {
		projected, readErr := os.ReadFile(filepath.Join(projectionRoot, ".agents", "skills", "snapshot", "SKILL.md")) // #nosec G304 -- test-controlled path.
		if readErr != nil || string(projected) != string(oldManifest) {
			t.Fatalf("projection at %s did not use the original locked snapshot: %q, %v", projectionRoot, projected, readErr)
		}
	}
	mutated, err := os.ReadFile(source) // #nosec G304 -- test-controlled path.
	if err != nil || string(mutated) != string(newManifest) {
		t.Fatalf("test mutation did not occur: %q, %v", mutated, err)
	}
}

func TestStartRequiresExplicitAgentAndOnePromptSource(t *testing.T) {
	tests := []StartOptions{
		{Model: "model", ReasoningEffort: "high", Prompt: "p"},
		{Agent: AgentCodex, Model: "model", ReasoningEffort: "high"},
		{Agent: AgentCodex, Model: "model", ReasoningEffort: "high", Prompt: "p", PromptFile: "p.md"},
	}
	for _, opts := range tests {
		err := Start(opts)
		requireDispatchExitCode(t, err, ExitUsage)
	}
}

func TestResolvePromptSourceNormalizesPathButRejectsWhitespaceOnlySources(t *testing.T) {
	promptPath := filepath.Join(t.TempDir(), "prompt.md")
	if err := os.WriteFile(promptPath, []byte("Review this."), 0o600); err != nil {
		t.Fatal(err)
	}
	prompt, err := resolvePromptSource(context.Background(), "", "  "+promptPath+"  ")
	if err != nil {
		t.Fatalf("resolve trimmed prompt file path: %v", err)
	}
	if prompt != "Review this." {
		t.Fatalf("prompt = %q", prompt)
	}
	for _, source := range []struct {
		prompt string
		file   string
	}{
		{prompt: " \t\n "},
		{file: " \t\n "},
	} {
		_, err := resolvePromptSource(context.Background(), source.prompt, source.file)
		requireDispatchExitCode(t, err, ExitUsage)
	}
	if err := os.WriteFile(promptPath, []byte(" \t\n "), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = resolvePromptSource(context.Background(), "", promptPath)
	requireDispatchExitCode(t, err, ExitUsage)
}

func TestResolvePromptSourcePrefersExistingLiteralPath(t *testing.T) {
	dir := t.TempDir()
	literal := filepath.Join(dir, "question.txt ")
	for path, content := range map[string]string{literal: "WANTED", filepath.Join(dir, "question.txt"): "WRONG"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prompt, err := resolvePromptSource(context.Background(), "", literal)
	if err != nil {
		t.Fatal(err)
	}
	if prompt != "WANTED" {
		t.Fatalf("prompt = %q, want the selected literal file", prompt)
	}
}

func TestResolvePromptSourceMissingFileReportsCause(t *testing.T) {
	promptPath := filepath.Join(t.TempDir(), "missing.md")
	_, err := resolvePromptSource(context.Background(), "", promptPath)
	requireDispatchExitCode(t, err, ExitUsage)
	if !strings.HasPrefix(err.Error(), "read dispatch prompt file: ") || !strings.Contains(err.Error(), promptPath) {
		t.Fatalf("missing prompt file error = %q, want the read failure and its path", err)
	}
}

func TestStartDoesNotCreateRunWhenRetentionFails(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	stateDir := dispatchStatePath(root)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "tiny-round-capacitor.json"), []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := Start(StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review this",
		Env: []string{}, LookPath: alwaysFound,
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker: func(string, string, string) (launchedWorker, error) {
			t.Fatal("Start launched a worker after retention failed")
			return launchedWorker{}, errors.New("unreachable")
		},
	})
	if err == nil {
		t.Fatal("Start ignored a corrupt mapping during retention")
	}
	requireDispatchExitCode(t, err, ExitConfig)
	entries, readErr := os.ReadDir(dispatchRunPath(root))
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatalf("list dispatch runs: %v", readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("Start created run evidence after retention failed: %v", entries)
	}
}

func TestStartRemovesUnpublishedRunWhenReservationFails(t *testing.T) {
	originalSizes, originalShapes, originalElectrical := nameSizes, nameShapes, nameElectrical
	t.Cleanup(func() { nameSizes, nameShapes, nameElectrical = originalSizes, originalShapes, originalElectrical })
	nameSizes, nameShapes, nameElectrical = []string{"x"}, []string{"y"}, []string{"z"}

	root := writeDispatchRepo(t, dispatchRepoConfig{})
	now := time.Now().UTC()
	if err := persistSession(root, Session{
		Name: "x-y-z", Agent: AgentCodex, State: sessionStateDurable,
		ProviderSessionID: runtimeSessionID, CreatedAt: now, LastUsedAt: now,
	}); err != nil {
		t.Fatalf("persist occupying mapping: %v", err)
	}
	err := Start(StartOptions{
		Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review this",
		Env: []string{}, LookPath: alwaysFound,
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker: func(string, string, string) (launchedWorker, error) {
			t.Fatal("Start launched a worker after reservation failed")
			return launchedWorker{}, errors.New("unreachable")
		},
	})
	if err == nil {
		t.Fatal("Start allocated a name from a full pool")
	}
	requireDispatchExitCode(t, err, ExitConfig)
	if !strings.Contains(err.Error(), "could not allocate a unique dispatch name") {
		t.Fatalf("Start error = %v, want name-pool exhaustion", err)
	}
	entries, readErr := os.ReadDir(dispatchRunPath(root))
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatalf("list dispatch runs: %v", readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("Start left unpublished run evidence after reservation failed: %v", entries)
	}
}

func TestStartUsesConfiguredRetentionWhenPruningMappings(t *testing.T) {
	now := time.Now().UTC()
	startWithRetention := func(t *testing.T, days int, lastUsed time.Time) string {
		t.Helper()
		root := writeDispatchRepo(t, dispatchRepoConfig{DispatchSessionRetentionDays: days})
		session := Session{
			Name: "tiny-round-capacitor", Agent: AgentCodex, State: sessionStateDurable,
			ProviderSessionID: runtimeSessionID, CreatedAt: lastUsed, LastUsedAt: lastUsed,
		}
		if err := persistSession(root, session); err != nil {
			t.Fatalf("persist planted mapping: %v", err)
		}
		var stdout bytes.Buffer
		launcher := func(string, string, string) (launchedWorker, error) {
			read, write, err := os.Pipe()
			if err != nil {
				return launchedWorker{}, err
			}
			go func() { defer func() { _ = read.Close() }(); var token [1]byte; _, _ = read.Read(token[:]) }()
			return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, nil
		}
		err := Start(StartOptions{
			Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review this", Stdout: &stdout,
			Env: []string{}, LookPath: alwaysFound,
			VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
			launchWorker:  launcher,
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		return root
	}

	shortRoot := startWithRetention(t, 2, now.Add(-10*24*time.Hour))
	if _, err := os.Stat(filepath.Join(dispatchStatePath(shortRoot), "tiny-round-capacitor.json")); !os.IsNotExist(err) {
		t.Fatalf("Start did not apply a 2-day retention window: %v", err)
	}

	longRoot := startWithRetention(t, 60, now.Add(-40*24*time.Hour))
	if _, err := os.Stat(filepath.Join(dispatchStatePath(longRoot), "tiny-round-capacitor.json")); err != nil {
		t.Fatalf("Start pruned a mapping still inside a 60-day window: %v", err)
	}
}

func TestStartAllowsOmittedOverrides(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	var stdout bytes.Buffer
	launcher := func(string, string, string) (launchedWorker, error) {
		read, write, err := os.Pipe()
		if err != nil {
			return launchedWorker{}, err
		}
		go func() { defer func() { _ = read.Close() }(); var token [1]byte; _, _ = read.Read(token[:]) }()
		return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, nil
	}
	err := Start(StartOptions{
		Root: root, WorkDir: root, Agent: AgentAntigravity, Prompt: "Review this", Stdout: &stdout,
		Env: []string{}, LookPath: alwaysFound,
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentAntigravity], nil },
		launchWorker:  launcher,
	})
	if err != nil {
		t.Fatal(err)
	}
	var response Result
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	session, err := loadSession(root, response.Handle)
	if err != nil {
		t.Fatal(err)
	}
	if session.Model != "" || session.ReasoningEffort != "" {
		t.Fatalf("optional overrides unexpectedly set: %#v", session)
	}
}

func TestContinueUsesWorkDirForWorkerRequestAndTargetProjection(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	workDir := t.TempDir()
	_, session := terminalConversationForAsyncTest(t, root)
	skillDir := filepath.Join(root, ".agent-layer", "skills", "snapshot")
	if err := os.MkdirAll(skillDir, 0o750); err != nil {
		t.Fatal(err)
	}
	manifest := []byte("---\nname: snapshot\ndescription: Continuation snapshot.\n---\nshared bytes")
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	launched := false
	launcher := func(workerRoot string, runID string, _ string) (launchedWorker, error) {
		launched = true
		data, err := os.ReadFile(filepath.Join(filepathForRun(workerRoot, runID), workerRequestFile)) // #nosec G304 -- test-owned run path.
		if err != nil {
			t.Fatal(err)
		}
		var request workerRequest
		if err := json.Unmarshal(data, &request); err != nil {
			t.Fatal(err)
		}
		if workerRoot != root || request.Root != root || request.WorkDir != workDir || request.Mode != dispatchModeResume {
			t.Fatalf("continuation worker request = %#v at %s", request, workerRoot)
		}
		projected, err := os.ReadFile(filepath.Join(workDir, ".agents", "skills", "snapshot", "SKILL.md")) // #nosec G304 -- test-owned projection path.
		if err != nil || !bytes.Equal(projected, manifest) {
			t.Fatalf("continuation target projection = %q, %v", projected, err)
		}
		read, write, err := os.Pipe()
		if err != nil {
			return launchedWorker{}, err
		}
		go func() {
			defer func() { _ = read.Close() }()
			var token [1]byte
			_, _ = read.Read(token[:])
		}()
		return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, nil
	}
	var stdout bytes.Buffer
	if err := Continue(ContinueOptions{
		Root: root, WorkDir: workDir, Handle: session.Name, Prompt: "Continue", Stdout: &stdout,
		Env: []string{}, LookPath: alwaysFound, launchWorker: launcher,
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
	}); err != nil {
		t.Fatal(err)
	}
	var result Result
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !launched || result.Handle != session.Name || result.State != dispatchStateRunning {
		t.Fatalf("continuation response = %#v, launched = %t", result, launched)
	}
}

func TestConcurrentContinueStartsOnlyOneInvocation(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	_, session := terminalConversationForAsyncTest(t, root)
	var launches atomic.Int32
	launcher := func(string, string, string) (launchedWorker, error) {
		launches.Add(1)
		read, write, err := os.Pipe()
		if err != nil {
			return launchedWorker{}, err
		}
		go func() { defer func() { _ = read.Close() }(); var token [1]byte; _, _ = read.Read(token[:]) }()
		return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, nil
	}
	options := ContinueOptions{
		Root: root, WorkDir: root, Handle: session.Name, Prompt: "Continue",
		Env: []string{}, LookPath: alwaysFound,
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker:  launcher,
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out bytes.Buffer
			opts := options
			opts.Stdout = &out
			errs <- Continue(opts)
		}()
	}
	wg.Wait()
	close(errs)
	succeeded := 0
	for err := range errs {
		if err == nil {
			succeeded++
		}
	}
	if succeeded != 1 || launches.Load() != 1 {
		t.Fatalf("successful continues=%d worker launches=%d", succeeded, launches.Load())
	}
}

func TestContinueFailureBeforeResponsePreservesCurrentInvocation(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	current, session := terminalConversationForAsyncTest(t, root)
	err := Continue(ContinueOptions{
		Root: root, WorkDir: root, Handle: session.Name, Prompt: "Continue",
		Env: []string{}, LookPath: alwaysFound,
		VersionLookup: func(string, string) (string, error) { return supportedProviderVersions[AgentCodex], nil },
		launchWorker: func(string, string, string) (launchedWorker, error) {
			return launchedWorker{}, errors.New("worker unavailable")
		},
	})
	if err == nil {
		t.Fatal("continue unexpectedly succeeded")
	}
	retained, err := loadSession(root, session.Name)
	if err != nil {
		t.Fatal(err)
	}
	if retained.RunID != current.Record.ID || retained.ActiveRunID != "" {
		t.Fatalf("failed continue replaced current invocation: %#v", retained)
	}
}

// TestStartCancelledDuringPreparationLaunchesNothing proves cancellation during
// version lookup is observed at the publication check and no worker is launched.
func TestStartCancelledDuringPreparationLaunchesNothing(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout bytes.Buffer
	err := Start(StartOptions{
		Context: ctx, Root: root, WorkDir: root, Agent: AgentCodex, Prompt: "Review this", Stdout: &stdout,
		Env: []string{}, LookPath: alwaysFound,
		VersionLookup: func(string, string) (string, error) {
			cancel()
			return supportedProviderVersions[AgentCodex], nil
		},
		launchWorker: func(string, string, string) (launchedWorker, error) {
			t.Fatal("cancelled start launched a worker")
			return launchedWorker{}, nil
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Start error = %v, want context cancellation", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("cancelled start published a response: %s", stdout.String())
	}
	runs, err := os.ReadDir(dispatchRunPath(root))
	if err != nil || len(runs) != 1 {
		t.Fatalf("dispatch runs = %v, %v; want the one failed start", runs, err)
	}
	record, err := loadRunRecord(root, runs[0].Name())
	if err != nil {
		t.Fatal(err)
	}
	if record.State != dispatchStateFailed {
		t.Fatalf("cancelled start state = %q, want failed", record.State)
	}
}

// TestContinueCancelledDuringPreparationKeepsCurrentInvocation proves cancellation
// during version lookup is observed at the publication check, launches no worker,
// and keeps the current invocation available for a retry.
func TestContinueCancelledDuringPreparationKeepsCurrentInvocation(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	current, session := terminalConversationForAsyncTest(t, root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	options := ContinueOptions{
		Context: ctx, Root: root, WorkDir: root, Handle: session.Name, Prompt: "Continue",
		Env: []string{}, LookPath: alwaysFound,
		VersionLookup: func(string, string) (string, error) {
			cancel()
			return supportedProviderVersions[AgentCodex], nil
		},
		launchWorker: func(string, string, string) (launchedWorker, error) {
			t.Fatal("cancelled continue launched a worker")
			return launchedWorker{}, nil
		},
	}
	if err := Continue(options); !errors.Is(err, context.Canceled) {
		t.Fatalf("Continue error = %v, want context cancellation", err)
	}
	retained, err := loadSession(root, session.Name)
	if err != nil {
		t.Fatal(err)
	}
	if retained.RunID != current.Record.ID || retained.ActiveRunID != "" {
		t.Fatalf("cancelled continue replaced the current invocation: %#v", retained)
	}

	options.Context = nil
	options.launchWorker = func(string, string, string) (launchedWorker, error) {
		read, write, err := os.Pipe()
		if err != nil {
			return launchedWorker{}, err
		}
		go func() { defer func() { _ = read.Close() }(); var token [1]byte; _, _ = read.Read(token[:]) }()
		return launchedWorker{gate: write, pid: os.Getpid(), startIdentity: processStartIdentity(os.Getpid())}, nil
	}
	if err := Continue(options); err != nil {
		t.Fatalf("retried continue failed: %v", err)
	}
}

func TestCancelIsIdempotentOnlyForCancelledInvocation(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, session := newWaitTestRun(t, root)
	run.Record.State = dispatchStateRunning
	run.Record.SupervisorPID = os.Getpid()
	run.Record.SupervisorStartIdentity = processStartIdentity(os.Getpid())
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		var stdout bytes.Buffer
		if err := Cancel(CancelRequest{Root: root, ID: session.Name, Stdout: &stdout}); err != nil {
			t.Fatal(err)
		}
		var result Result
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.State != dispatchStateCancelled {
			t.Fatalf("cancel result = %#v", result)
		}
	}
}

// TestRunWorkerUnauthorizedOnlySupervisorTerminalizes proves that an
// unauthorized worker invocation (for example a manual `__dispatch-worker`
// call against a live run) cannot terminalize an invocation it does not own,
// while the recorded worker still fails its own run when its gate is closed.
func TestRunWorkerUnauthorizedOnlySupervisorTerminalizes(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, _ := newWaitTestRun(t, root)
	run.Record.State = dispatchStateRunning
	run.Record.SupervisorPID = os.Getpid()
	run.Record.SupervisorStartIdentity = "another-process"
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatal(err)
	}
	if err := RunWorker(root, run.Record.ID, bytes.NewReader(nil), "dev"); err == nil {
		t.Fatal("impostor worker reported success")
	}
	current, err := loadRunRecord(root, run.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != dispatchStateRunning {
		t.Fatalf("impostor worker terminalized a live run: %q", current.State)
	}
	current.SupervisorStartIdentity = processStartIdentity(os.Getpid())
	if err := writeRunRecord(filepathForRun(root, current.ID), &current); err != nil {
		t.Fatal(err)
	}
	if err := RunWorker(root, current.ID, bytes.NewReader(nil), "dev"); err == nil {
		t.Fatal("unauthorized recorded worker reported success")
	}
	current, err = loadRunRecord(root, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != dispatchStateFailed || current.RecoveryState != recoveryRetrySafe {
		t.Fatalf("recorded worker failure: state=%q recovery=%q", current.State, current.RecoveryState)
	}
}

func TestUnknownFieldsDoNotBreakPersistedState(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	run, session := terminalConversationForAsyncTest(t, root)
	mapping, err := sessionPath(root, session.Name)
	mustNoErr(t, err)
	for _, tc := range []struct {
		name string
		path string
		load func() (any, error)
	}{
		{"session", mapping, func() (any, error) { return loadSession(root, session.Name) }},
		{"run record", filepath.Join(run.Dir, dispatchRunFile), func() (any, error) { return loadRunRecord(root, run.Record.ID) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := tc.load()
			mustNoErr(t, err)
			data, err := os.ReadFile(tc.path)
			mustNoErr(t, err)
			var fields map[string]any
			mustNoErr(t, json.Unmarshal(data, &fields))
			fields["future_field"] = map[string]any{"nested": true}
			fields["last_activity_kind"] = "answer_candidate" // Retired field.
			mustNoErr(t, writeJSONAtomic(tc.path, fields))
			got, err := tc.load()
			mustNoErr(t, err)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("known fields changed:\n got %+v\nwant %+v", got, want)
			}
		})
	}
}

func terminalConversationForAsyncTest(t *testing.T, root string) (*dispatchRun, Session) {
	t.Helper()
	run, session := newWaitTestRun(t, root)
	session.Model = "gpt-test"
	session.ReasoningEffort = "high"
	session.ProviderSessionID = "provider-session"
	session.State = sessionStateDurable
	if err := persistSession(root, session); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	run.Record.State = dispatchStateCompleted
	run.Record.RecoveryState = recoveryResumeRequired
	run.Record.CompletedAt = &now
	if err := os.WriteFile(run.Record.AnswerPath, []byte("done"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeRunRecord(run.Dir, &run.Record); err != nil {
		t.Fatal(err)
	}
	if _, err := persistConfirmedTermination(run.Dir, nil); err != nil {
		t.Fatal(err)
	}
	if err := releaseConversation(root, run.Record); err != nil {
		t.Fatal(err)
	}
	return run, session
}
