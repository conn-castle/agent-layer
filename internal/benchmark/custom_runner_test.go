package benchmark

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCustomRunnerStudyValidationAndBundleStaging(t *testing.T) {
	repo := t.TempDir()
	studyDir := filepath.Join(repo, "study")
	if err := writeJSON(filepath.Join(studyDir, "selection.json"), matrixSelectionFixture()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(studyDir, "treatment"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = writeStudyTreatmentConfig(t, filepath.Join(studyDir, "treatment"))
	runnerDir := filepath.Join(studyDir, "runner")
	if err := os.MkdirAll(runnerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runnerDir, "run"), []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runnerDir, "setup"), []byte("#!/bin/sh\necho setup\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runnerDir, "helper.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runnerDir, "foo.environment.js"), []byte("export const ok = true;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(runnerDir, "empty-dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(runnerDir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	helperScript := filepath.Join(runnerDir, "bin", "drive.sh")
	if err := os.WriteFile(helperScript, []byte("#!/bin/sh\necho hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(helperScript, 0o700); err != nil { // #nosec G302 -- executable helper script test fixture.
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(studyDir, "instructions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(studyDir, "instructions", "00_rules.md"), []byte("be thorough\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeStudy := func(body string) string {
		path := filepath.Join(studyDir, "study.toml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	validPath := writeStudy(`selection = "selection.json"

[[experiments]]
name = "custom"
model = "luna"
reasoning = "low"
config = "treatment/config.toml"
instructions = "instructions"
runner = "runner"
`)
	prepared, err := prepareStudy(StudyOptions{RepoRoot: repo, StudyPath: validPath})
	if err != nil {
		t.Fatalf("prepareStudy valid custom-runner: %v", err)
	}
	defer prepared.cleanupInputs()
	if prepared.experiments[0].inputHashes[studyInputRunner] == "" {
		t.Fatalf("missing runner digest: %#v", prepared.experiments[0].inputHashes)
	}
	progress := studyProgress(prepared, StudyOptions{})
	if !progress.Experiments[0].CustomRunner || len(progress.Experiments[0].DispatchTargets) != 1 {
		t.Fatalf("custom-runner progress = %#v", progress.Experiments[0])
	}

	bundle, err := BuildStudyTreatmentBundle(repo, prepared.experiments[0])
	if err != nil {
		t.Fatalf("BuildStudyTreatmentBundle: %v", err)
	}
	defer func() { _ = os.RemoveAll(bundle.Root) }()
	if bundle.Manifest.Mode != TreatmentCustomRunner || len(bundle.Manifest.RequiredRoles) != 0 {
		t.Fatalf("unexpected bundle manifest: %+v", bundle.Manifest)
	}
	for _, rel := range []string{runnerArchiveFile, "dispatch-targets.json", "adapter/al_dispatch_gate.py"} {
		if _, err := os.Stat(filepath.Join(bundle.Root, rel)); err != nil {
			t.Fatalf("bundle missing %s: %v", rel, err)
		}
	}
	// Verify staged runner.tar.gz preserves execute bits, non-env helpers, and empty directories.
	archiveBytes, err := os.ReadFile(filepath.Join(bundle.Root, runnerArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archiveBytes))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	members := map[string]*tar.Header{}
	for {
		hdr, nextErr := tr.Next()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		members[hdr.Name] = hdr
	}
	_ = gz.Close()
	if members["bin/drive.sh"] == nil || members["bin/drive.sh"].Mode != 0o755 ||
		members["foo.environment.js"] == nil || members["foo.environment.js"].Mode != 0o644 ||
		members["empty-dir"] == nil || members["empty-dir"].Typeflag != tar.TypeDir {
		t.Fatalf("unexpected staged runner.tar.gz members: %#v", members)
	}
	// Runner study identity (packRunnerArchive digest) reflects execute-bit and empty-dir changes,
	// while treeDigest (used for existing skills studies) stays unchanged for backward compatibility.
	beforeRunnerDigest := prepared.experiments[0].inputHashes[studyInputRunner]
	beforeTreeDigest, err := treeDigest(runnerDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := validatePinnedStudyBundle(bundle); err != nil {
		t.Fatalf("valid bundle rejected: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bundle.Root, runnerArchiveFile), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validatePinnedStudyBundle(bundle); err == nil {
		t.Fatal("expected validatePinnedStudyBundle to reject mutated runner.tar.gz")
	}
	if err := os.Chmod(helperScript, 0o600); err != nil {
		t.Fatal(err)
	}
	afterModeArchive, err := packRunnerArchive(runnerDir, maxStudyRunnerBytes)
	if err != nil || digestBytes(afterModeArchive) == beforeRunnerDigest {
		t.Fatalf("runner archive digest did not reflect execute-bit change: %v", err)
	}
	if afterTreeDigest, err := treeDigest(runnerDir); err != nil || afterTreeDigest != beforeTreeDigest {
		t.Fatalf("treeDigest changed on execute-bit change (breaks existing skills pins): %v", err)
	}
	if err := os.Chmod(helperScript, 0o700); err != nil { // #nosec G302 -- restore executable fixture.
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(runnerDir, "empty-dir")); err != nil {
		t.Fatal(err)
	}
	afterDirArchive, err := packRunnerArchive(runnerDir, maxStudyRunnerBytes)
	if err != nil || digestBytes(afterDirArchive) == beforeRunnerDigest {
		t.Fatalf("runner archive digest did not reflect empty-dir removal: %v", err)
	}
	// Forbidden dotenv matching blocks named/prefixed dotenv variants without false positives on foo.environment.js.
	for _, blocked := range []string{"runner/.env", "runner/.env.local", "runner/.env-local", "runner/.env_backup", "runner/.envrc", "runner/prod.env", "runner/secrets.env.local"} {
		if !isForbiddenTreatmentPath(blocked) {
			t.Fatalf("expected %q to be blocked as forbidden treatment content", blocked)
		}
	}
	if isForbiddenTreatmentPath("runner/foo.environment.js") {
		t.Fatal("expected runner/foo.environment.js to be allowed")
	}
	// copyRequiredFile must stay 0600 even on executable sources or pre-existing 0700 destinations.
	evidenceCopy := filepath.Join(repo, "evidence-copy")
	if err := os.WriteFile(evidenceCopy, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(evidenceCopy, 0o700); err != nil { // #nosec G302 -- pre-existing executable destination fixture.
		t.Fatal(err)
	}
	if err := copyRequiredFile(helperScript, evidenceCopy); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(evidenceCopy); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("copyRequiredFile mode = %o, err=%v, want 0600", info.Mode().Perm(), err)
	}
	// copyRequiredTree (used for skills/instructions) must NOT copy execute bits.
	skillsCopy := filepath.Join(repo, "skills-copy")
	if err := copyRequiredTree(filepath.Join(runnerDir, "bin"), skillsCopy); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(skillsCopy, "drive.sh")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("copyRequiredTree mode = %o, err=%v, want 0600", info.Mode().Perm(), err)
	}
	stagedConfig, err := os.ReadFile(filepath.Join(bundle.Root, ".agent-layer", "config.toml"))
	if err != nil || !strings.Contains(string(stagedConfig), "local_config_dir = true") {
		t.Fatalf("Codex custom-runner config missing local_config_dir: %v\n%s", err, stagedConfig)
	}

	for _, tc := range []struct {
		name, extra, want string
	}{
		{"missing config", `runner = "runner"`, "runner requires config"},
		{"with skills", "config = \"treatment/config.toml\"\nrunner = \"runner\"\nskills = \"instructions\"", "runner cannot be combined with skills"},
		{"with skills_source", "config = \"treatment/config.toml\"\nrunner = \"runner\"\nskills_source = \"treatment/config.toml\"", "runner cannot be combined with skills_source"},
		{"with entry_prompt", "config = \"treatment/config.toml\"\nrunner = \"runner\"\nentry_prompt = \"treatment/config.toml\"", "runner cannot be combined with entry_prompt"},
		{"with required_dispatch_roles", "config = \"treatment/config.toml\"\nrunner = \"runner\"\nrequired_dispatch_roles = []", "runner cannot be combined with required_dispatch_roles"},
	} {
		path := writeStudy(fmt.Sprintf("selection = \"selection.json\"\n\n[[experiments]]\nname = %q\nmodel = \"luna\"\nreasoning = \"low\"\n%s\n", tc.name, tc.extra))
		if _, err := prepareStudy(StudyOptions{RepoRoot: repo, StudyPath: path}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v, want %q", tc.name, err, tc.want)
		}
	}

	missingRunDir := filepath.Join(studyDir, "bad-runner")
	if err := os.MkdirAll(missingRunDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(missingRunDir, "helper.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	badPath := writeStudy("selection = \"selection.json\"\n\n[[experiments]]\nname = \"bad\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"treatment/config.toml\"\nrunner = \"bad-runner\"\n")
	if _, err := prepareStudy(StudyOptions{RepoRoot: repo, StudyPath: badPath}); err == nil || !strings.Contains(err.Error(), "entry file named run") {
		t.Fatalf("missing run entry file error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(missingRunDir, "run"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareStudy(StudyOptions{RepoRoot: repo, StudyPath: badPath}); err == nil || !strings.Contains(err.Error(), "non-empty regular file") {
		t.Fatalf("empty run entry file error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(missingRunDir, "run"), []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(missingRunDir, ".env.local"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareStudy(StudyOptions{RepoRoot: repo, StudyPath: badPath}); err == nil || !strings.Contains(err.Error(), "contains forbidden content") {
		t.Fatalf("forbidden runner file error = %v", err)
	}
	if err := validateRunnerDirectory(runnerDir, 4); err == nil || !strings.Contains(err.Error(), "maximum total size") {
		t.Fatalf("oversized runner error = %v", err)
	}
	// 3 MiB compressible runner passes (<= 4 MiB uncompressed and <= packed chunk ceiling);
	// 2.3 MiB incompressible runner (< 4 MiB uncompressed) fails up front on packed archive ceiling.
	packDir := filepath.Join(repo, "pack-runner")
	if err := os.MkdirAll(packDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "run"), []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "big.txt"), bytes.Repeat([]byte("a"), 3<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateRunnerDirectory(packDir, maxStudyRunnerBytes); err != nil {
		t.Fatalf("3 MiB compressible runner rejected: %v", err)
	}
	incompressible := make([]byte, 2400*1024)
	if _, err := rand.Read(incompressible); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "big.txt"), incompressible, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateRunnerDirectory(packDir, maxStudyRunnerBytes); err == nil || !strings.Contains(err.Error(), "packed archive exceeds Dockerfile install limit") {
		t.Fatalf("incompressible runner error = %v", err)
	}
}

func TestCustomRunnerCostAccountingConformanceAndPreflight(t *testing.T) {
	// 1. Claude custom-runner: ignores Pier coordinator cost and sums multi-turn dispatch continue.
	claudeStage := t.TempDir()
	dispatchDir := filepath.Join(claudeStage, "jobs", "task", "agent", dispatchEvidenceDir)
	if err := os.MkdirAll(dispatchDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, run := range []struct {
		id   string
		cost float64
	}{{"run-1", 0.40}, {"run-2", 0.60}} {
		rec := fmt.Sprintf(`{"id":%q,"provider_session_id":"sess-shared","state":"completed"}`, run.id)
		out := fmt.Sprintf(`{"type":"result","session_id":"sess-shared","total_cost_usd":%.2f}`+"\n", run.cost)
		if err := os.WriteFile(filepath.Join(dispatchDir, run.id+".json"), []byte(rec), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dispatchDir, run.id+".stdout"), []byte(out), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bogusCoordinator := 99.0
	claudeCost, err := treatmentClaudeCostForMode(claudeStage, &bogusCoordinator, true)
	if err != nil {
		t.Fatalf("treatmentClaudeCostForMode: %v", err)
	}
	if claudeCost.coordinator.maximum != 0 || math.Abs(claudeCost.child.minimum-1.0) > 1e-9 || claudeCost.invocations != 2 {
		t.Fatalf("Claude custom-runner cost = %+v", claudeCost)
	}
	// Genuine Claude sidechain subagent log tied to a dispatched parent session is allowed.
	sidechainClaude := filepath.Join(claudeStage, "jobs", "task", "agent", "sessions", "projects", "-app", "agent-sub1.jsonl")
	if err := os.MkdirAll(filepath.Dir(sidechainClaude), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidechainClaude, []byte(`{"isSidechain":true,"sessionId":"sess-shared","type":"assistant"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := treatmentClaudeCostForMode(claudeStage, &bogusCoordinator, true); err != nil {
		t.Fatalf("dispatched Claude sidechain log rejected: %v", err)
	}
	// Mixed file containing a sidechain event plus a non-sidechain main-thread event must be rejected.
	if err := os.WriteFile(sidechainClaude, []byte("{\"isSidechain\":true,\"sessionId\":\"sess-shared\",\"type\":\"assistant\"}\n{\"sessionId\":\"sess-shared\",\"type\":\"assistant\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := treatmentClaudeCostForMode(claudeStage, &bogusCoordinator, true); err == nil || !strings.Contains(err.Error(), "unexpected non-dispatch session") {
		t.Fatalf("mixed sidechain/main Claude file error = %v", err)
	}
	if err := os.Remove(sidechainClaude); err != nil {
		t.Fatal(err)
	}
	rogueClaude := filepath.Join(claudeStage, "jobs", "task", "agent", "sessions", "projects", "-app", "rogue.jsonl")
	if err := os.WriteFile(rogueClaude, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := treatmentClaudeCostForMode(claudeStage, &bogusCoordinator, true); err == nil || !strings.Contains(err.Error(), "unexpected non-dispatch session") {
		t.Fatalf("rogue Claude session error = %v", err)
	}

	// 1b. Claude non-custom-runner: completed run A + caller-cancelled pre-usage runs (with & without session ID) pass;
	// corrupted/unbilled-inference cancelled runs and unbilled failed/completed runs fail loudly.
	claudeCancelStage := t.TempDir()
	cancelDispatchDir := filepath.Join(claudeCancelStage, "jobs", "task", "agent", dispatchEvidenceDir)
	if err := os.MkdirAll(cancelDispatchDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cancelDispatchDir, "run-a.json"), []byte(`{"id":"run-a","provider_session_id":"sess-1","state":"completed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cancelDispatchDir, "run-a.stdout"), []byte(`{"type":"result","session_id":"sess-1","total_cost_usd":0.25}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cancelDispatchDir, "run-b.json"), []byte(`{"id":"run-b","provider_session_id":"sess-1","state":"cancelled","terminal_reason":"cancelled by caller"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cancelDispatchDir, "run-b.stdout"), []byte(`{"type":"system","subtype":"init","session_id":"sess-1","usage":null}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cancelDispatchDir, "run-nosess.json"), []byte(`{"id":"run-nosess","state":"cancelled","terminal_reason":"cancelled by caller"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cancelDispatchDir, "run-nosess.stdout"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	// Pre-launch failed continuation (retry_safe, no launch intent, pid=0) sharing an already-billed session with no stdout is exempted.
	if err := os.WriteFile(filepath.Join(cancelDispatchDir, "run-fail-startup.json"), []byte(`{"id":"run-fail-startup","provider_session_id":"sess-1","state":"failed","recovery_state":"retry_safe"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	coordCost := 0.50
	cancelCost, err := treatmentClaudeCostForMode(claudeCancelStage, &coordCost, false)
	if err != nil || math.Abs(cancelCost.total.minimum-0.75) > 1e-9 || cancelCost.invocations != 2 {
		t.Fatalf("Claude caller-cancelled/startup-failed continuation cost = %+v, err=%v", cancelCost, err)
	}
	// Corrupted JSON, non-object JSON, missing event type, assistant inference, or partial stream_event inference on a cancelled run must fail loudly.
	for _, badBody := range []string{
		"not-json\n",
		"null\n",
		"{}\n",
		`{"type":"assistant"}` + "\n",
		`{"type":"stream_event","event":{"type":"content_block_delta"}}` + "\n",
	} {
		if err := os.WriteFile(filepath.Join(cancelDispatchDir, "run-b.stdout"), []byte(badBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := treatmentClaudeCostForMode(claudeCancelStage, &coordCost, false); err == nil {
			t.Fatalf("expected error for cancelled stdout %q", badBody)
		}
	}
	if err := os.WriteFile(filepath.Join(cancelDispatchDir, "run-b.stdout"), []byte(`{"type":"system","subtype":"init"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Arbitrary failed continuation without pre-launch proof and missing stdout must fail loudly.
	if err := os.WriteFile(filepath.Join(cancelDispatchDir, "run-fail-unknown.json"), []byte(`{"id":"run-fail-unknown","provider_session_id":"sess-1","state":"failed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := treatmentClaudeCostForMode(claudeCancelStage, &coordCost, false); err == nil || !strings.Contains(err.Error(), "missing billing evidence") {
		t.Fatalf("unproven failed Claude continuation error = %v", err)
	}
	if err := os.Remove(filepath.Join(cancelDispatchDir, "run-fail-unknown.json")); err != nil {
		t.Fatal(err)
	}
	// Failed continuation that emitted inference output without terminal billing must fail loudly.
	if err := os.WriteFile(filepath.Join(cancelDispatchDir, "run-fail-startup.stdout"), []byte(`{"type":"assistant"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := treatmentClaudeCostForMode(claudeCancelStage, &coordCost, false); err == nil {
		t.Fatal("expected unbilled inference on failed Claude continuation to fail loudly")
	}

	// 2. Codex custom-runner: attributes dispatched sessions and linked thread_spawn subagents to child; rejects unmatched thread_spawn & rogue sessions.
	codexSession := `{"type":"session_meta","payload":{"id":"sess-1"}}` + "\n" +
		`{"type":"turn_context","payload":{"model":"gpt-5.6-luna"}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1000,"cached_input_tokens":0,"output_tokens":100},"total_token_usage":{"input_tokens":1000,"cached_input_tokens":0,"output_tokens":100}}}}` + "\n"
	linkedSubagent := `{"type":"session_meta","payload":{"id":"sub-1","source":{"subagent":{"thread_spawn":{"parent_thread_id":"sess-1"}}}}}` + "\n" +
		`{"type":"turn_context","payload":{"model":"gpt-5.6-luna"}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":500,"cached_input_tokens":0,"output_tokens":50},"total_token_usage":{"input_tokens":500,"cached_input_tokens":0,"output_tokens":50}}}}` + "\n"
	codexStage := writeCodexCostStage(t,
		map[string][]byte{"s1.jsonl": []byte(codexSession), "sub1.jsonl": []byte(linkedSubagent)},
		map[string][]byte{"run-1.json": []byte(`{"id":"run-1","provider_session_id":"sess-1","state":"completed"}`)},
	)
	codexCost, err := codexAttemptCostForMode(codexStage, true)
	if err != nil || codexCost.coordinator.maximum != 0 || codexCost.child.minimum <= 0 || codexCost.invocations != 2 {
		t.Fatalf("Codex custom-runner cost = %+v, err=%v", codexCost, err)
	}
	unmatchedSubagent := strings.ReplaceAll(strings.ReplaceAll(linkedSubagent, `"sub-1"`, `"sub-orphan"`), `"sess-1"`, `"undispatched-parent"`)
	if err := os.WriteFile(filepath.Join(codexStage, "jobs", "job", "agent", "sessions", "sub-orphan.jsonl"), []byte(unmatchedSubagent), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := codexAttemptCostForMode(codexStage, true); err == nil || !strings.Contains(err.Error(), "unexpected Codex session") {
		t.Fatalf("unmatched Codex thread_spawn error = %v", err)
	}

	// 3. Stream provider custom-runner: expects 0 coordinator sessions and >= 1 completed child.
	streamStage := t.TempDir()
	streamDispatch := filepath.Join(streamStage, "jobs", "task", "agent", dispatchEvidenceDir)
	if err := os.MkdirAll(streamDispatch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(streamDispatch, "r1.json"), []byte(`{"id":"r1","provider_session_id":"g1","state":"completed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	streamData := `{"type":"usage","usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"reasoning_tokens":0}}` + "\n" +
		`{"type":"end","sessionId":"g1","stopReason":"end_turn","total_cost_usd":0.12}` + "\n"
	if err := os.WriteFile(filepath.Join(streamDispatch, "r1.stdout"), []byte(streamData), 0o600); err != nil {
		t.Fatal(err)
	}
	streamCost, err := streamProviderAttemptCostForMode(streamStage, adapterGrok, modelGrok45, true)
	if err != nil || streamCost.coordinator.maximum != 0 || math.Abs(streamCost.child.minimum-0.12) > 1e-9 {
		t.Fatalf("Grok custom-runner cost = %+v, err=%v", streamCost, err)
	}

	// 4. Conformance: passes with locked fresh top-level + resume without model; fails on off-target model.
	model, effort, _ := ParseModelSelection("luna:low")
	req := ExecutionRequest{
		Arm: ArmTreatment, Model: model, Effort: effort, Task: "t1", TaskChecksum: "chk",
		Bundle: &TreatmentBundle{Manifest: TreatmentManifest{
			Mode: TreatmentCustomRunner, DispatchConfig: defaultTreatmentDispatchConfig(model, effort),
		}},
	}
	confStage := t.TempDir()
	confDir := filepath.Join(confStage, "jobs", "t1", "agent", dispatchEvidenceDir)
	if err := os.MkdirAll(confDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "r1.json"), []byte(`{"id":"r1","agent":"codex","model":"gpt-5.6-luna","reasoning_effort":"low","mode":"fresh","state":"completed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "r2.json"), []byte(`{"id":"r2","agent":"codex","mode":"resume","state":"completed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := dispatchConformance(confStage, req); err != nil || !ok {
		t.Fatalf("valid custom-runner conformance = %t, %v", ok, err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "r3.json"), []byte(`{"id":"r3","agent":"codex","model":"other-model","reasoning_effort":"low","mode":"fresh","state":"completed","parent_run_id":"r1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := dispatchConformance(confStage, req); err != nil || ok {
		t.Fatalf("off-target custom-runner conformance = %t, %v, want false", ok, err)
	}

	// 5. Preflight: custom-runner requires dispatch-options-preflight.json without provider MCP evidence.
	preflightStage := t.TempDir()
	trialDir := filepath.Join(preflightStage, "jobs", "job", "t1")
	if err := os.MkdirAll(filepath.Join(trialDir, "agent", dispatchEvidenceDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(trialDir, "result.json"), []byte(`{"task_checksum":"chk","exception_info":null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validatePierTreatmentPreflight(preflightStage, req); err == nil {
		t.Fatal("expected preflight failure without dispatch-options-preflight.json")
	}
	if err := os.WriteFile(filepath.Join(trialDir, "agent", dispatchEvidenceDir, dispatchOptionsPreflightFile), []byte(`{"agents":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validatePierTreatmentPreflight(preflightStage, req); err != nil {
		t.Fatalf("custom-runner preflight failed despite dispatch-options-preflight.json: %v", err)
	}
}
