package benchmark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const authPreflightSecret = "super-secret-credential-token"

func TestGrokPaidCredentialLifetimeStopsBeforeInference(t *testing.T) {
	repository := t.TempDir()
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	write := func(expiry time.Time) {
		t.Helper()
		writeJSONCredential(t, filepath.Join(repository, ".grok-config", "auth.json"), []byte(
			`{"https://auth.x.ai::profile":{"expires_at":"`+expiry.Format(time.RFC3339)+`"}}`,
		))
	}
	write(now.Add(31 * time.Minute))
	if err := validateGrokPaidCredentialLifetime(repository, now); err != nil {
		t.Fatalf("fresh Grok credential rejected: %v", err)
	}
	write(now.Add(30 * time.Minute))
	if err := validateGrokPaidCredentialLifetime(repository, now); err == nil ||
		!strings.Contains(err.Error(), "expires too soon") || !strings.Contains(err.Error(), "grok login --device-code") {
		t.Fatalf("expiring Grok credential = %v", err)
	}
}

func TestCodexAuthenticationPreflightUsesRepoLocalStatus(t *testing.T) {
	repository := t.TempDir()
	path := writeJSONCredential(t, filepath.Join(repository, ".codex", "auth.json"), []byte(`{"token":"`+authPreflightSecret+`"}`))
	before := mustReadFile(t, path)
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "unrelated-codex-home"))
	logDir := installAuthCommandStubs(t, successfulCodexStatusScript(), "")
	model, effort := mustParseModel(t, "luna:low")
	selections := []parsedSelection{{model: model, effort: effort}, {model: model, effort: effortHigh}}
	evidence, err := validateAuthentication(context.Background(), repository, selections)
	if err != nil {
		t.Fatal(err)
	}
	after := mustReadFile(t, path)
	if string(after) != string(before) {
		t.Fatalf("credential bytes changed")
	}
	item, ok := evidence[adapterCodex]
	if !ok || item.Provider != adapterCodex || item.Check != codexLoginStatusCheck || item.AuthenticationMethod != codexAuthMethodChatGPT {
		t.Fatalf("evidence=%#v", evidence)
	}
	if item.VerifiedAt.Location() != time.UTC || item.VerifiedAt.IsZero() || time.Since(item.VerifiedAt) > time.Minute {
		t.Fatalf("verified_at=%v", item.VerifiedAt)
	}
	if item.Check == CodexClientVersion || strings.Contains(item.Check, CodexClientVersion) {
		t.Fatalf("host status check used in-container client pin: %#v", item)
	}
	if calls := readStubFile(t, logDir, "calls"); strings.Count(calls, "invoked") != 1 {
		t.Fatalf("codex invocations=%q", calls)
	}
	if args := readStubFile(t, logDir, "args"); args != "login\nstatus\n" {
		t.Fatalf("codex args=%q", args)
	}
	if home := strings.TrimSpace(readStubFile(t, logDir, "codex_home")); home != filepath.Join(repository, ".codex") {
		t.Fatalf("CODEX_HOME=%q", home)
	}
	if _, err := os.Stat(filepath.Join(logDir, "claude-calls")); !os.IsNotExist(err) {
		t.Fatalf("claude invoked: %v", err)
	}
	payload := mustMarshalJSON(t, item)
	serialized := string(payload)
	for _, leaked := range []string{authPreflightSecret, "Logged in using", CodexClientVersion} {
		if strings.Contains(serialized, leaked) {
			t.Fatalf("evidence leaked %q: %s", leaked, serialized)
		}
	}
}

func TestCodexAuthenticationPreflightNormalizesAPIKeyStatusWithoutSecrets(t *testing.T) {
	repository := t.TempDir()
	writeJSONCredential(t, filepath.Join(repository, ".codex", "auth.json"), []byte(`{"token":"`+authPreflightSecret+`"}`))
	logDir := installAuthCommandStubs(t, "printf 'Logged in using an API key - sk-proj-***LEAK\\n' >&2\nexit 0\n", "")
	model, effort := mustParseModel(t, "luna:low")
	evidence, err := validateAuthentication(context.Background(), repository, []parsedSelection{{model: model, effort: effort}})
	if err != nil {
		t.Fatal(err)
	}
	item := evidence[adapterCodex]
	if item.AuthenticationMethod != codexAuthMethodAPIKey {
		t.Fatalf("method=%q", item.AuthenticationMethod)
	}
	payload := mustMarshalJSON(t, item)
	if strings.Contains(string(payload), "sk-proj") || strings.Contains(string(payload), "LEAK") || strings.Contains(string(payload), authPreflightSecret) {
		t.Fatalf("api key evidence leaked secrets: %s", payload)
	}
	if _, err := os.Stat(filepath.Join(logDir, "claude-calls")); !os.IsNotExist(err) {
		t.Fatalf("claude invoked: %v", err)
	}
}

func TestCodexAuthenticationPreflightFailuresStayPrivate(t *testing.T) {
	repository := t.TempDir()
	writeJSONCredential(t, filepath.Join(repository, ".codex", "auth.json"), []byte(`{"token":"`+authPreflightSecret+`"}`))
	model, effort := mustParseModel(t, "luna:low")
	selection := []parsedSelection{{model: model, effort: effort}}
	for _, test := range []struct {
		name, script, want string
		timeout            bool
		preflightTimeout   time.Duration
	}{
		{name: "unauthenticated", script: "printf 'Not logged in " + authPreflightSecret + "\\n' >&2\nexit 1\n", want: "command failed"},
		{name: "command failed", script: "printf 'Error checking login status: " + authPreflightSecret + "\\n' >&2\nexit 2\n", want: "command failed"},
		{name: "unrecognized", script: "printf 'unexpected status " + authPreflightSecret + "\\n' >&2\nexit 0\n", want: "unrecognized"},
		{name: "timeout", script: "sleep 5\nexit 0\n", want: "timed out", timeout: true},
		{name: "preflight timeout", script: "sleep 5\nexit 0\n", want: "timed out", preflightTimeout: 200 * time.Millisecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			installAuthCommandStubs(t, test.script, "")
			authentication := defaultBenchmarkAuthentication()
			if test.preflightTimeout > 0 {
				authentication.timeout = test.preflightTimeout
			}
			ctx := context.Background()
			if test.timeout {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 200*time.Millisecond)
				defer cancel()
			}
			_, err := authentication.validate(ctx, repository, selection)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error=%v", err)
			}
			message := err.Error()
			for _, leaked := range []string{authPreflightSecret, "Not logged in", "unexpected status", "Error checking login status"} {
				if strings.Contains(message, leaked) {
					t.Fatalf("error leaked %q: %s", leaked, message)
				}
			}
		})
	}
}

func TestClaudeAuthenticationFailsClosedWithoutInvokingClient(t *testing.T) {
	repository := t.TempDir()
	writeJSONCredential(t, filepath.Join(repository, ".claude-config", ".credentials.json"), []byte(`{"token":"`+authPreflightSecret+`"}`))
	logDir := installAuthCommandStubs(t, successfulCodexStatusScript(), "printf 'claude-output "+authPreflightSecret+"\\n' >&2\nexit 0\n")
	model, effort := mustParseModel(t, "opus:high")
	_, err := validateAuthentication(context.Background(), repository, []parsedSelection{{model: model, effort: effort}})
	if err == nil || !strings.Contains(err.Error(), "cannot be validated before task setup") {
		t.Fatalf("claude error=%v", err)
	}
	if strings.Contains(err.Error(), authPreflightSecret) {
		t.Fatalf("claude error leaked credential: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(logDir, "claude-calls")); !os.IsNotExist(statErr) {
		t.Fatalf("claude client invoked: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(logDir, "calls")); !os.IsNotExist(statErr) {
		t.Fatalf("codex invoked for claude-only selection: %v", statErr)
	}
}

func TestReplaceEnvValueReplacesWithoutDuplicateKeys(t *testing.T) {
	got := replaceEnvValue([]string{"PATH=/bin", "CODEX_HOME=/old", "CODEX_HOME=/other", "LANG=C"}, "CODEX_HOME", "/repo/.codex")
	count := 0
	for _, entry := range got {
		if strings.HasPrefix(entry, "CODEX_HOME=") {
			count++
			if entry != "CODEX_HOME=/repo/.codex" {
				t.Fatalf("entry=%q", entry)
			}
		}
	}
	if count != 1 || strings.Join(got, ",") != "PATH=/bin,LANG=C,CODEX_HOME=/repo/.codex" {
		t.Fatalf("env=%q", got)
	}
}

func TestRunStudyRejectsAuthenticationFailuresBeforeTaskSetup(t *testing.T) {
	const secret = `{"token":"` + authPreflightSecret + `"}`
	for _, test := range []struct{ name, selection, credential, codexScript, want string }{
		{"missing codex credentials", "luna:low", "", successfulCodexStatusScript(), "must be a non-empty JSON file"},
		{"unauthenticated codex", "luna:low", ".codex/auth.json", "printf 'Not logged in " + authPreflightSecret + "\\n' >&2\nexit 1\n", "command failed"},
		{"claude fail closed", "opus:high", ".claude-config/.credentials.json", successfulCodexStatusScript(), "cannot be validated before task setup"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			checks, preparedCalls := stubStudyInfrastructure(t, root)
			checks.validateAuthentication = validateAuthentication
			writeParsedBareStudy(t, root, test.selection)
			if test.credential != "" {
				writeJSONCredential(t, filepath.Join(root, test.credential), []byte(secret))
			}
			logDir := installAuthCommandStubs(t, test.codexScript, "echo invoked\nexit 0\n")
			_, err := runTestStudy(t, checks, root)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error=%v", err)
			}
			if strings.Contains(err.Error(), authPreflightSecret) || strings.Contains(err.Error(), "Not logged in") {
				t.Fatalf("error leaked provider output: %v", err)
			}
			if *preparedCalls != 0 {
				t.Fatalf("task preparation ran %d times", *preparedCalls)
			}
			if _, statErr := os.Stat(filepath.Join(logDir, "claude-calls")); !os.IsNotExist(statErr) {
				t.Fatalf("claude client invoked: %v", statErr)
			}
		})
	}
}

func TestRunStudyRecordsAuthenticationPreflightWithoutChangingIdentity(t *testing.T) {
	writeStudy := func(t *testing.T) string {
		t.Helper()
		root := t.TempDir()
		writeParsedBareStudy(t, root, "luna:low")
		writeJSONCredential(t, filepath.Join(root, ".codex", "auth.json"), []byte(`{"token":"`+authPreflightSecret+`"}`))
		return root
	}

	baselineRoot := writeStudy(t)
	baselineChecks, _ := stubStudyInfrastructure(t, baselineRoot)
	baseline, err := baselineChecks.runStudy(context.Background(), StudyOptions{RepoRoot: baselineRoot, StudyPath: filepath.Join(baselineRoot, "study.toml"), DryRun: true}, &studyWorkflowExecutor{})
	if err != nil {
		t.Fatal(err)
	}

	root := writeStudy(t)
	checks, _ := stubStudyInfrastructure(t, root)
	checks.validateAuthentication = validateAuthentication
	installAuthCommandStubs(t, successfulCodexStatusScript(), "")
	outcome := mustRunTestStudy(t, checks, root)
	if outcome.StudyID != baseline.StudyID || len(outcome.Experiments) != 1 || outcome.Experiments[0].Identity != baseline.Experiments[0].Identity {
		t.Fatalf("identity changed: outcome=%#v baseline=%#v", outcome, baseline)
	}
	if outcome.JSONPath == "" {
		t.Fatal("missing canonical report")
	}
	raw := mustReadFile(t, outcome.JSONPath)
	serialized := string(raw)
	if strings.Contains(serialized, authPreflightSecret) || strings.Contains(serialized, "Logged in using") {
		t.Fatalf("report leaked secrets: %s", serialized)
	}
	var report StudyReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Experiments) != 1 || report.Experiments[0].AuthenticationPreflight == nil {
		t.Fatalf("report experiments=%#v", report.Experiments)
	}
	item := *report.Experiments[0].AuthenticationPreflight
	if item.Provider != adapterCodex || item.Check != codexLoginStatusCheck || item.AuthenticationMethod != codexAuthMethodChatGPT || item.VerifiedAt.Location() != time.UTC {
		t.Fatalf("authentication_preflight=%#v", item)
	}
	if item.Check == CodexClientVersion || strings.Contains(serialized, `"check":"`+CodexClientVersion+`"`) {
		t.Fatalf("report used pinned client version as status check: %s", serialized)
	}
}

func TestRunStudyRegeneratesCompleteCachedStudiesWithoutAuthentication(t *testing.T) {
	for _, test := range []struct {
		name, selection string
	}{
		{name: adapterCodex, selection: "luna:low"},
		{name: providerClaude, selection: "opus:high"},
	} {
		t.Run(test.name, func(t *testing.T) {
			eachCachedReportState(t, func(t *testing.T, manifestOnly bool) {
				model, effort := mustParseModel(t, test.selection)
				root := t.TempDir()
				writeBareStudy(t, root, model.Name, effort)
				checks, preparedCalls := stubStudyInfrastructure(t, root)
				if model.Adapter == adapterCodex {
					checks.validateAuthentication = validateAuthentication
					writeJSONCredential(t, filepath.Join(root, ".codex", "auth.json"), []byte(`{"token":"`+authPreflightSecret+`"}`))
					installAuthCommandStubs(t, successfulCodexStatusScript(), "")
				}
				first := mustRunTestStudy(t, checks, root)
				if first.Completed != 2 || first.Missing != 0 || first.JSONPath == "" {
					t.Fatalf("seeded study=%#v", first)
				}
				if *preparedCalls != 1 {
					t.Fatalf("seeded task preparation calls=%d", *preparedCalls)
				}
				if manifestOnly {
					removeStudyReport(t, root, first.StudyID)
				}

				checks = blockStudyPreparation(t)
				switch model.Adapter {
				case adapterCodex:
					mustRemove(t, filepath.Join(root, ".codex", "auth.json"))
				case adapterClaudeCode:
					writeJSONCredential(t, filepath.Join(root, ".claude-config", ".credentials.json"), []byte(`{"token":"`+authPreflightSecret+`"}`))
				}
				executor := &studyWorkflowExecutor{}
				second, err := checks.runStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml")}, executor)
				if err != nil {
					t.Fatal(err)
				}
				if *preparedCalls != 1 {
					t.Fatalf("cached regeneration prepared tasks %d times", *preparedCalls)
				}
				if calls := executor.requests(); len(calls) != 0 {
					t.Fatalf("cached regeneration reached provider execution: %#v", calls)
				}
				if second.StudyID != first.StudyID || second.Experiments[0].Identity != first.Experiments[0].Identity {
					t.Fatalf("cached identity changed: first=%#v second=%#v", first, second)
				}
				if second.Completed != 2 || second.Missing != 0 || second.JSONPath == "" {
					t.Fatalf("cached regeneration=%#v", second)
				}
				if raw := mustReadFile(t, second.JSONPath); strings.Contains(string(raw), authPreflightSecret) {
					t.Fatalf("regenerated report leaked credential: %s", raw)
				}
				report := mustReadStudyJSON[StudyReport](t, second.JSONPath)
				if report.StudyID != first.StudyID || len(report.Experiments) != 1 || report.Experiments[0].CompletedCells != 2 {
					t.Fatalf("regenerated report=%#v", report)
				}
				// Only the prior Codex report holds provenance to carry forward.
				preflight := report.Experiments[0].AuthenticationPreflight
				if model.Adapter == adapterCodex && !manifestOnly {
					if preflight == nil || preflight.AuthenticationMethod != codexAuthMethodChatGPT {
						t.Fatalf("cached regeneration lost authentication provenance: %#v", preflight)
					}
				} else if preflight != nil {
					t.Fatalf("cached report invented authentication provenance: %#v", preflight)
				}
			})
		})
	}
}

// eachCachedReportState runs a cached-study test with the published report
// retained and with only the immutable manifest left to recover from.
func eachCachedReportState(t *testing.T, run func(t *testing.T, manifestOnly bool)) {
	t.Helper()
	t.Run("with report", func(t *testing.T) { run(t, false) })
	t.Run("manifest only", func(t *testing.T) { run(t, true) })
}

// seedCachedStudy completes a bare luna:low study and returns its root,
// outcome, and task-preparation counter.
func seedCachedStudy(t *testing.T, manifestOnly bool) (string, StudyOutcome, *int) {
	t.Helper()
	root := t.TempDir()
	writeParsedBareStudy(t, root, "luna:low")
	checks, preparedCalls := stubStudyInfrastructure(t, root)
	first := mustRunTestStudy(t, checks, root)
	if manifestOnly {
		removeStudyReport(t, root, first.StudyID)
	}
	return root, first, preparedCalls
}

func studyManifestPath(root, studyID string) string {
	return deepSWEStatePath(root, "studies", studyID, "study-manifest.json")
}

func firstArmStatePath(t *testing.T, root, studyID string) string {
	t.Helper()
	manifest := mustReadStudyJSON[immutableStudyManifest](t, studyManifestPath(root, studyID))
	return deepSWEStatePath(root, "studies", studyID, "arms", manifest.Arms[0].ID)
}

func TestRunStudyRejectsCorruptCachedEvidenceWithoutTaskSetup(t *testing.T) {
	eachCachedReportState(t, func(t *testing.T, manifestOnly bool) {
		root, first, preparedCalls := seedCachedStudy(t, manifestOnly)
		mustWriteFile(t, armResultPath(firstArmStatePath(t, root, first.StudyID), "first-task", 1), []byte("not-json"), 0o600)

		if _, err := runTestStudy(t, blockStudyPreparation(t), root); err == nil || !strings.Contains(err.Error(), "inspect immutable study cell") {
			t.Fatalf("corrupt cached error=%v", err)
		}
		if *preparedCalls != 1 {
			t.Fatalf("corrupt cached evidence prepared tasks %d times", *preparedCalls)
		}
	})
}

func TestRunStudyRejectsMissingAndConflictingCachedArmManifests(t *testing.T) {
	for _, test := range []struct {
		name, want string
		mutate     func(*testing.T, string)
	}{
		{"missing", "missing its immutable manifest", mustRemove},
		{"conflicting", "conflicts with its immutable manifest", func(t *testing.T, path string) {
			t.Helper()
			manifest := mustReadStudyJSON[studyArmManifest](t, path)
			manifest.SelectionID = "conflicting-selection"
			mustWriteJSON(t, path, manifest)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, first, preparedCalls := seedCachedStudy(t, false)
			manifests, err := filepath.Glob(deepSWEStatePath(root, "studies", first.StudyID, "arms", "*", "manifest.json"))
			if err != nil || len(manifests) != 1 {
				t.Fatalf("arm manifests=%v err=%v", manifests, err)
			}
			manifestPath := manifests[0]
			test.mutate(t, manifestPath)
			_, statErr := os.Stat(manifestPath)

			if _, err := runTestStudy(t, blockStudyPreparation(t), root); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error=%v", err)
			}
			if *preparedCalls != 1 {
				t.Fatalf("task preparation ran %d times", *preparedCalls)
			}
			if _, err := os.Stat(manifestPath); (err == nil) != (statErr == nil) {
				t.Fatalf("arm manifest existence changed: before=%v after=%v", statErr, err)
			}
		})
	}
}

func TestRunStudyIgnoresUnrelatedMalformedStateDuringCachedRecovery(t *testing.T) {
	eachCachedReportState(t, func(t *testing.T, manifestOnly bool) {
		root, first, preparedCalls := seedCachedStudy(t, manifestOnly)
		unrelated := deepSWEStatePath(root, "studies", "unrelated")
		mustWriteFile(t, filepath.Join(unrelated, "report", "report.json"), []byte("not-json"), 0o600)
		mustWriteFile(t, filepath.Join(unrelated, "study-manifest.json"), []byte("also-not-json"), 0o600)

		second := mustRunTestStudy(t, blockStudyPreparation(t), root)
		if *preparedCalls != 1 {
			t.Fatalf("task preparation ran %d times", *preparedCalls)
		}
		if second.StudyID != first.StudyID || second.Completed != 2 || second.JSONPath == "" {
			t.Fatalf("cached regeneration=%#v", second)
		}
	})
}

func TestRunStudyRejectsUnboundedHistoricalStudyInspection(t *testing.T) {
	root := t.TempDir()
	writeParsedBareStudy(t, root, "luna:low")
	checks, preparedCalls := stubStudyInfrastructure(t, root)
	studies := deepSWEStatePath(root, "studies")
	for i := 0; i < maxHistoricalStudyDirectories+1; i++ {
		mustMkdirAll(t, filepath.Join(studies, fmt.Sprintf("%04d", i)))
	}
	checks.validateAuthentication = func(context.Context, string, []parsedSelection) (map[string]AuthenticationPreflight, error) {
		return nil, fmt.Errorf("unbounded inspection reached authentication")
	}
	_, err := runTestStudy(t, checks, root)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("exceeded %d historical study directories", maxHistoricalStudyDirectories)) {
		t.Fatalf("error=%v", err)
	}
	if !strings.Contains(err.Error(), studies) || !strings.Contains(err.Error(), "remove unused study state") {
		t.Fatalf("error was not actionable: %v", err)
	}
	if *preparedCalls != 0 {
		t.Fatalf("task preparation ran %d times", *preparedCalls)
	}
}

func TestRunStudyAuthenticatesBeforeTreatmentBundleStagingWhenNoCachedCandidate(t *testing.T) {
	root := t.TempDir()
	writeParsedTreatmentStudy(t, root, "luna:low")
	checks, preparedCalls := stubStudyInfrastructure(t, root)
	checks.validateAuthentication = validateAuthentication
	checks.stageBundles = func(string, *preparedStudy) ([]*TreatmentBundle, error) {
		return nil, fmt.Errorf("bundle staging reached before authentication")
	}
	_, err := runTestStudy(t, checks, root)
	if err == nil || !strings.Contains(err.Error(), "must be a non-empty JSON file") {
		t.Fatalf("error=%v", err)
	}
	if strings.Contains(err.Error(), "bundle staging") {
		t.Fatalf("staged before authentication: %v", err)
	}
	if *preparedCalls != 0 {
		t.Fatalf("task preparation ran %d times", *preparedCalls)
	}
}

func TestRunStudyStagesTreatmentBundlesAfterAuthenticationForMissingWork(t *testing.T) {
	for _, test := range []struct {
		name         string
		seedManifest bool
		wantPrepared int
	}{{"no prior study", false, 0}, {"incomplete study without report", true, 1}} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			writeParsedTreatmentStudy(t, root, "luna:low")
			checks, preparedCalls := stubStudyInfrastructure(t, root)
			if test.seedManifest {
				checks.stageBundles = stageTestBundles(fakeStudyTreatmentBundle())
				if _, err := checks.runStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), DryRun: true}, &studyWorkflowExecutor{}); err != nil {
					t.Fatal(err)
				}
			}

			order := []string{}
			checks.validateAuthentication = func(context.Context, string, []parsedSelection) (map[string]AuthenticationPreflight, error) {
				order = append(order, "auth")
				return map[string]AuthenticationPreflight{
					adapterCodex: {Provider: adapterCodex, Check: codexLoginStatusCheck, AuthenticationMethod: codexAuthMethodChatGPT, VerifiedAt: time.Now().UTC()},
				}, nil
			}
			checks.stageBundles = func(string, *preparedStudy) ([]*TreatmentBundle, error) {
				order = append(order, "stage")
				return nil, fmt.Errorf("stop after staging observation")
			}
			_, err := runTestStudy(t, checks, root)
			if err == nil || !strings.Contains(err.Error(), "stop after staging observation") {
				t.Fatalf("error=%v", err)
			}
			if strings.Join(order, ",") != "auth,stage" {
				t.Fatalf("order=%q", order)
			}
			if *preparedCalls != test.wantPrepared {
				t.Fatalf("task preparation ran %d times", *preparedCalls)
			}
		})
	}
}

func TestRunStudyRequiresCompleteReportAndManifestForCachedPath(t *testing.T) {
	const reachedAuthentication = "unusable cached candidate reached authentication"
	for _, test := range []struct {
		name, want string
		completed  int
	}{
		{"incomplete", reachedAuthentication, 0},
		{"complete-without-manifest", "missing its immutable manifest", 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			writeParsedBareStudy(t, root, "luna:low")
			checks, preparedCalls := stubStudyInfrastructure(t, root)
			prepared, err := prepareStudy(StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml")})
			if err != nil {
				t.Fatal(err)
			}
			prepared.cleanupInputs()
			writeMatchingStudyReport(t, root, test.name, prepared, test.completed, 2)

			checks.validateAuthentication = failAuthentication(reachedAuthentication)
			if _, err := runTestStudy(t, checks, root); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error=%v", err)
			}
			if *preparedCalls != 0 {
				t.Fatalf("task preparation ran %d times", *preparedCalls)
			}
		})
	}
}

func failAuthentication(message string) func(context.Context, string, []parsedSelection) (map[string]AuthenticationPreflight, error) {
	return func(context.Context, string, []parsedSelection) (map[string]AuthenticationPreflight, error) {
		return nil, errors.New(message)
	}
}

func TestRunStudyRetainsAuthenticationProvenanceFromIncompletePriorReport(t *testing.T) {
	root := t.TempDir()
	writeParsedBareStudy(t, root, "luna:low")
	checks, preparedCalls := stubStudyInfrastructure(t, root)
	checks.validateAuthentication = validateAuthentication
	writeJSONCredential(t, filepath.Join(root, ".codex", "auth.json"), []byte(`{"token":"`+authPreflightSecret+`"}`))
	installAuthCommandStubs(t, successfulCodexStatusScript(), "")
	first := mustRunTestStudy(t, checks, root)
	prior := mustReadStudyJSON[StudyReport](t, first.JSONPath)
	if len(prior.Experiments) != 1 || prior.Experiments[0].AuthenticationPreflight == nil {
		t.Fatalf("seeded report lacks authentication provenance: %#v", prior.Experiments)
	}
	prior.Experiments[0].CompletedCells--
	mustWriteJSON(t, first.JSONPath, prior)
	mustRemove(t, filepath.Join(root, ".codex", "auth.json"))

	second := mustRunTestStudy(t, blockStudyPreparation(t), root)
	if *preparedCalls != 1 || second.StudyID != first.StudyID || second.Completed != 2 {
		t.Fatalf("cached regeneration=%#v task preparation calls=%d", second, *preparedCalls)
	}
	regenerated := mustReadStudyJSON[StudyReport](t, second.JSONPath)
	if len(regenerated.Experiments) != 1 || regenerated.Experiments[0].AuthenticationPreflight == nil ||
		regenerated.Experiments[0].AuthenticationPreflight.AuthenticationMethod != codexAuthMethodChatGPT {
		t.Fatalf("regenerated report lost authentication provenance: %#v", regenerated.Experiments)
	}
}

func TestRunStudyRejectsAuthenticationProvenanceFromUnrelatedPriorReport(t *testing.T) {
	root := t.TempDir()
	writeParsedBareStudy(t, root, "luna:low")
	checks, _ := stubStudyInfrastructure(t, root)
	checks.validateAuthentication = validateAuthentication
	writeJSONCredential(t, filepath.Join(root, ".codex", "auth.json"), []byte(`{"token":"`+authPreflightSecret+`"}`))
	installAuthCommandStubs(t, successfulCodexStatusScript(), "")
	first := mustRunTestStudy(t, checks, root)
	prior := mustReadStudyJSON[StudyReport](t, first.JSONPath)
	prior.Experiments[0].Identity = "unrelated-experiment"
	prior.Experiments[0].CompletedCells--
	mustWriteJSON(t, first.JSONPath, prior)
	mustRemove(t, filepath.Join(root, ".codex", "auth.json"))

	_, err := runTestStudy(t, blockStudyPreparation(t), root)
	if err == nil || !strings.Contains(err.Error(), "report declaration does not match its immutable study") {
		t.Fatalf("error=%v", err)
	}
}

func TestConcurrentTreatmentStudiesStageAndReuseOnlyTheirOwnBundles(t *testing.T) {
	t.Run("with-report", func(t *testing.T) { testTreatmentStudyCache(t, "first-bundle", false) })
	t.Run("without-report", func(t *testing.T) { testTreatmentStudyCache(t, "second-bundle", true) })
}

func testTreatmentStudyCache(t *testing.T, hash string, withoutReport bool) {
	root := t.TempDir()
	writeParsedTreatmentStudy(t, root, "luna:low")
	checks, preparedCalls := stubStudyInfrastructure(t, root)
	bundle := fakeStudyTreatmentBundle()
	bundle.ManifestHash = hash
	bundle.TemplatesCommit = "current-templates"
	checks.preflight = func([]parsedSelection) error {
		t.Parallel() // Both studies enter preparation before either stages bundles.
		return nil
	}
	stageCalls := 0
	checks.stageBundles = func(gotRoot string, _ *preparedStudy) ([]*TreatmentBundle, error) {
		stageCalls++
		if gotRoot != root {
			return nil, fmt.Errorf("unexpected staging root %q", gotRoot)
		}
		return []*TreatmentBundle{bundle}, nil
	}
	options := StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml")}
	fresh := &studyWorkflowExecutor{}
	first, err := checks.runStudy(t.Context(), options, fresh)
	if err != nil {
		t.Fatal(err)
	}
	if first.Completed != 2 || first.Missing != 0 {
		t.Fatalf("seeded study=%#v", first)
	}
	calls := fresh.requests()
	if stageCalls != 1 || *preparedCalls != 1 || len(calls) != 2 {
		t.Fatalf("fresh study staged=%d prepared=%d provider calls=%d", stageCalls, *preparedCalls, len(calls))
	}
	for _, call := range calls {
		if got := bundleManifestHash(call.Bundle); got != hash {
			t.Fatalf("executed bundle %q, want %q", got, hash)
		}
	}
	if withoutReport {
		removeStudyReport(t, root, first.StudyID)
	}

	stageCalls = 0
	cached := blockStudyPreparation(t)
	cached.stageBundles = checks.stageBundles
	executor := &studyWorkflowExecutor{}
	second, err := cached.runStudy(t.Context(), options, executor)
	if err != nil {
		t.Fatal(err)
	}
	if stageCalls != 1 {
		t.Fatalf("treatment cache verification staged %d times", stageCalls)
	}
	if calls := executor.requests(); len(calls) != 0 {
		t.Fatalf("cached regeneration reached provider execution: %#v", calls)
	}
	if second.StudyID != first.StudyID || second.Completed != 2 || second.JSONPath == "" {
		t.Fatalf("cached regeneration=%#v", second)
	}
	report := mustReadStudyJSON[StudyReport](t, second.JSONPath)
	if len(report.Experiments) != 1 || report.Experiments[0].AuthenticationPreflight != nil {
		t.Fatalf("regenerated report invented authentication provenance: %#v", report.Experiments)
	}
	item := report.Experiments[0]
	if item.LinuxBinarySHA256 != bundle.LinuxBinarySHA256 || item.AdapterSHA256 != bundle.AdapterSHA256 ||
		item.SourceCommit != bundle.TemplatesCommit || item.BundleManifest == nil || item.BundleManifest.Mode != bundle.Manifest.Mode {
		t.Fatalf("regenerated report lost current staged bundle provenance: %#v", item)
	}
}

func TestRunStudyFallsThroughToAuthenticationWhenManifestOnlyCandidateIsUnusable(t *testing.T) {
	const reachedAuthentication = "unusable candidate reached authentication"
	failStaging := func(string, *preparedStudy) ([]*TreatmentBundle, error) {
		return nil, fmt.Errorf("unusable candidate reached bundle staging")
	}
	for _, test := range []struct {
		name      string
		treatment bool
		// invalidate makes the seeded study unusable and returns the staging
		// function for the second run.
		invalidate func(t *testing.T, root, studyID string) func(string, *preparedStudy) ([]*TreatmentBundle, error)
		forbidden  []string
	}{
		{
			"declaration-compatible sibling with different identity", true,
			func(t *testing.T, root, _ string) func(string, *preparedStudy) ([]*TreatmentBundle, error) {
				mustWriteFile(t, filepath.Join(root, "config.toml"), []byte("changed-config\n"), 0o600)
				return failStaging
			},
			[]string{"more than one historical state directory", "conflicts with its immutable manifest"},
		},
		{
			"current treatment pins do not match", true,
			func(*testing.T, string, string) func(string, *preparedStudy) ([]*TreatmentBundle, error) {
				mismatched := fakeStudyTreatmentBundle()
				mismatched.ManifestHash = "other-manifest-hash"
				return stageTestBundles(mismatched)
			},
			[]string{"execution receipt does not match", "inspect immutable study cell"},
		},
		{
			"cells are missing", false,
			func(t *testing.T, root, studyID string) func(string, *preparedStudy) ([]*TreatmentBundle, error) {
				mustRemove(t, armResultPath(firstArmStatePath(t, root, studyID), "first-task", 1))
				return failStaging
			},
			[]string{"missing required cell evidence"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			checks, preparedCalls := stubStudyInfrastructure(t, root)
			if !test.treatment {
				writeParsedBareStudy(t, root, "luna:low")
			} else {
				writeParsedTreatmentStudy(t, root, "luna:low")
				checks.stageBundles = stageTestBundles(fakeStudyTreatmentBundle())
			}
			first := mustRunTestStudy(t, checks, root)
			removeStudyReport(t, root, first.StudyID)

			checks.stageBundles = test.invalidate(t, root, first.StudyID)
			checks.validateAuthentication = failAuthentication(reachedAuthentication)
			_, err := runTestStudy(t, checks, root)
			if err == nil || !strings.Contains(err.Error(), reachedAuthentication) {
				t.Fatalf("error=%v", err)
			}
			for _, forbidden := range test.forbidden {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("unusable candidate was treated as corruption: %v", err)
				}
			}
			if *preparedCalls != 1 {
				t.Fatalf("task preparation ran %d times", *preparedCalls)
			}
		})
	}
}

func TestManifestOnlyCachedStudyCompleteDoesNotMutateCallerStudyID(t *testing.T) {
	root, first, _ := seedCachedStudy(t, true)
	studies := deepSWEStatePath(root, "studies")
	rejected := filepath.Join(studies, "rejected-identity")
	if err := os.Rename(filepath.Join(studies, first.StudyID), rejected); err != nil {
		t.Fatal(err)
	}

	prepared, err := prepareStudy(StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml")})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.cleanupInputs()
	prepared.studyID = "sentinel-study-id"
	tasks := make([]benchmarkPlanTask, len(prepared.selection.Tasks))
	for i, task := range prepared.selection.Tasks {
		tasks[i] = benchmarkPlanTask{ID: task.ID, RepetitionsPerArm: task.Repetitions}
	}
	complete, err := manifestOnlyCachedStudyComplete(root, &prepared, rejected, tasks, 1)
	if err != nil {
		t.Fatal(err)
	}
	if complete {
		t.Fatal("identity-mismatched candidate was treated as complete")
	}
	if prepared.studyID != "sentinel-study-id" {
		t.Fatalf("rejected probe mutated studyID to %q", prepared.studyID)
	}
}

func TestRecoveryOnlyRegeneratesCompletedHistoricalTreatmentReportWithoutRestagingCurrentInputs(t *testing.T) {
	fixture := setupCompletedHistoricalTreatmentStudyForRecovery(t)
	removeStudyReport(t, fixture.root, fixture.first.StudyID)

	recovered, err := blockStudyPreparation(t).runStudy(context.Background(), StudyOptions{
		RepoRoot: fixture.root, StudyPath: filepath.Join(fixture.root, "study.toml"), RecoveryOnly: true,
	}, PierExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if *fixture.stageCalls != 1 || *fixture.preparedCalls != 1 {
		t.Fatalf("historical report regeneration restaged inputs: stage=%d tasks=%d", *fixture.stageCalls, *fixture.preparedCalls)
	}
	if recovered.StudyID != fixture.first.StudyID || recovered.Completed != recovered.Required || recovered.Missing != 0 || recovered.JSONPath == "" || recovered.HTMLPath == "" {
		t.Fatalf("recovered outcome = %#v", recovered)
	}
	for _, path := range []string{recovered.JSONPath, recovered.HTMLPath} {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("regenerated report %q: info=%v err=%v", path, info, err)
		}
	}
	recoveredReport := mustReadStudyJSON[StudyReport](t, recovered.JSONPath)
	want, got := fixture.originalReport.Experiments[0], recoveredReport.Experiments[0]
	if got.BundleManifest == nil || got.BundleManifest.SchemaVersion != want.BundleManifest.SchemaVersion ||
		len(got.BundleManifest.Files) != 1 || got.BundleManifest.Files[0] != want.BundleManifest.Files[0] ||
		got.SourceCommit != want.SourceCommit || got.LinuxBinarySHA256 != want.LinuxBinarySHA256 {
		t.Fatalf("regenerated report lost immutable treatment provenance: want=%#v got=%#v", want, got)
	}
}

func TestRecoveryOnlyRejectsPinTemplateProvenanceThatConflictsWithStudyContract(t *testing.T) {
	fixture := setupCompletedHistoricalTreatmentStudyForRecovery(t)
	pin := mustReadStudyJSON[studyTreatmentPin](t, filepath.Join(studyTreatmentPinRoot(fixture.root, BenchmarkSourceDeepSWE, fixture.bundle.ManifestHash), "pin.json"))
	pin.TemplatesCommit = strings.Repeat("d", 40)
	mustWriteJSON(t, filepath.Join(studyTreatmentPinRoot(fixture.root, BenchmarkSourceDeepSWE, fixture.bundle.ManifestHash), "pin.json"), pin)
	removeStudyReport(t, fixture.root, fixture.first.StudyID)

	_, err := RunStudy(context.Background(), StudyOptions{
		RepoRoot: fixture.root, StudyPath: filepath.Join(fixture.root, "study.toml"), RecoveryOnly: true,
	})
	if err == nil || !strings.Contains(err.Error(), "conflicts with its immutable arm contract") {
		t.Fatalf("conflicting pin template provenance = %v", err)
	}
}

func TestRecoveryOnlyOmitsUnauthenticatedLegacyTemplateProvenance(t *testing.T) {
	fixture := setupCompletedHistoricalTreatmentStudyForRecovery(t)
	hash := fixture.bundle.ManifestHash
	manifestPath := studyManifestPath(fixture.root, fixture.first.StudyID)
	manifest := mustReadStudyJSON[immutableStudyManifest](t, manifestPath)
	for i := range manifest.Arms {
		manifest.Arms[i].TemplatesCommit = ""
		manifest.Arms[i].TemplatesDirty = false
	}
	mustWriteJSON(t, manifestPath, manifest)
	pin := mustReadStudyJSON[studyTreatmentPin](t, filepath.Join(studyTreatmentPinRoot(fixture.root, BenchmarkSourceDeepSWE, hash), "pin.json"))
	pin.TemplatesCommit = strings.Repeat("e", 40)
	pin.TemplatesDirty = true
	mustWriteJSON(t, filepath.Join(studyTreatmentPinRoot(fixture.root, BenchmarkSourceDeepSWE, hash), "pin.json"), pin)
	removeStudyReport(t, fixture.root, fixture.first.StudyID)

	recovered, err := RunStudy(context.Background(), StudyOptions{
		RepoRoot: fixture.root, StudyPath: filepath.Join(fixture.root, "study.toml"), RecoveryOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	recoveredReport := mustReadStudyJSON[StudyReport](t, recovered.JSONPath)
	if recoveredReport.Experiments[0].SourceCommit != "" || recoveredReport.Experiments[0].SourceDirty {
		t.Fatalf("legacy recovery published unauthenticated template provenance: %#v", recoveredReport.Experiments[0])
	}
}

func TestRunStudyRejectsMultipleCompleteManifestOnlyMatches(t *testing.T) {
	root := t.TempDir()
	writeParsedBareStudy(t, root, "luna:low")
	checks, preparedCalls := stubStudyInfrastructure(t, root)
	tag := "one"
	checks.prepareTasks = func(_ context.Context, gotRoot string, _ benchmarkTarget, tasks []benchmarkPlanTask) (map[string]string, map[string]string, error) {
		*preparedCalls++
		if gotRoot != root {
			return nil, nil, fmt.Errorf("unexpected task preparation root %q", gotRoot)
		}
		checksums := make(map[string]string, len(tasks))
		environments := make(map[string]string, len(tasks))
		for _, task := range tasks {
			checksums[task.ID] = task.ID + "-checksum-" + tag
			environments[task.ID] = task.ID + "-env-" + tag
		}
		return checksums, environments, nil
	}
	first := mustRunTestStudy(t, checks, root)
	studies := deepSWEStatePath(root, "studies")
	hidden := filepath.Join(t.TempDir(), first.StudyID)
	if err := os.Rename(filepath.Join(studies, first.StudyID), hidden); err != nil {
		t.Fatal(err)
	}
	tag = "two"
	second := mustRunTestStudy(t, checks, root)
	if second.StudyID == first.StudyID {
		t.Fatalf("second study reused first identity: %#v", second)
	}
	if err := os.Rename(hidden, filepath.Join(studies, first.StudyID)); err != nil {
		t.Fatal(err)
	}
	removeStudyReport(t, root, first.StudyID)
	removeStudyReport(t, root, second.StudyID)

	if _, err := runTestStudy(t, blockStudyPreparation(t), root); err == nil || !strings.Contains(err.Error(), "matches more than one historical state directory") {
		t.Fatalf("error=%v", err)
	}
	if *preparedCalls != 2 {
		t.Fatalf("task preparation ran %d times", *preparedCalls)
	}
}

func TestListPlausibleCompletedCachedStudiesDeduplicatesReportAndManifest(t *testing.T) {
	root, first, _ := seedCachedStudy(t, false)
	prepared, err := prepareStudy(StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml")})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.cleanupInputs()
	candidates, err := listPlausibleCompletedCachedStudies(root, &prepared)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || !candidates[0].reportClaimedComplete || filepath.Base(candidates[0].stateDir) != first.StudyID {
		t.Fatalf("report+manifest candidates=%#v", candidates)
	}

	executor := &studyWorkflowExecutor{}
	second, err := blockStudyPreparation(t).runStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml")}, executor)
	if err != nil {
		t.Fatal(err)
	}
	if second.StudyID != first.StudyID || second.Completed != 2 || len(executor.requests()) != 0 {
		t.Fatalf("deduplicated regeneration=%#v calls=%#v", second, executor.requests())
	}

	removeStudyReport(t, root, first.StudyID)
	candidates, err = listPlausibleCompletedCachedStudies(root, &prepared)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].reportClaimedComplete || filepath.Base(candidates[0].stateDir) != first.StudyID {
		t.Fatalf("manifest-only candidates=%#v", candidates)
	}
}

func TestStudyReportOmitsAuthenticationPreflightWhenAbsent(t *testing.T) {
	item := StudyExperimentReport{Name: "Bare"}
	data := mustMarshalJSON(t, item)
	if strings.Contains(string(data), "authentication_preflight") {
		t.Fatalf("optional field serialized: %s", data)
	}
}

func TestStudyReportNormalizesCachedAuthenticationTimestampToUTC(t *testing.T) {
	model, effort := mustParseModel(t, "luna:low")
	offset := time.FixedZone("offset", 2*3600)
	verified := time.Date(2026, 8, 20, 12, 0, 0, 0, offset)
	item, err := buildStudyExperimentReport(
		preparedStudyExperiment{studyExperiment: studyExperiment{Name: "Bare"}, model: model, effort: effort},
		matrixArm{},
		matrixSelection{},
		matrixPreparation{authentication: map[string]AuthenticationPreflight{
			adapterCodex: {Provider: adapterCodex, Check: codexLoginStatusCheck, AuthenticationMethod: codexAuthMethodChatGPT, VerifiedAt: verified},
		}},
		1,
	)
	if err != nil {
		t.Fatal(err)
	}
	if item.AuthenticationPreflight == nil {
		t.Fatal("missing authentication_preflight")
	}
	got := item.AuthenticationPreflight.VerifiedAt
	if got.Location() != time.UTC {
		t.Fatalf("verified_at location=%v", got.Location())
	}
	if !got.Equal(verified) {
		t.Fatalf("verified_at instant changed: got=%v want=%v", got, verified)
	}
	payload := mustMarshalJSON(t, item.AuthenticationPreflight)
	if strings.Contains(string(payload), "+02:00") {
		t.Fatalf("regenerated report kept offset timestamp: %s", payload)
	}
}

func TestCachedAuthenticationPreflightRejectsExperimentCountMismatch(t *testing.T) {
	stateDir := t.TempDir()
	verified := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	report := cachedStudyReportDeclaration{
		Experiments: []cachedStudyExperimentDeclaration{{
			Name: "Bare",
			AuthenticationPreflight: &AuthenticationPreflight{
				Provider: adapterCodex, Check: codexLoginStatusCheck, AuthenticationMethod: codexAuthMethodChatGPT, VerifiedAt: verified,
			},
		}},
	}
	mustWriteJSON(t, filepath.Join(stateDir, "report", "report.json"), report)
	_, err := cachedAuthenticationPreflight(stateDir, &preparedStudy{})
	if err == nil || !strings.Contains(err.Error(), "report declaration does not match its immutable study") {
		t.Fatalf("error=%v", err)
	}
}

func TestRequireJSONCredentialFileRejectsNamedPipeWithoutBlocking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Skipf("named pipes unavailable: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- requireJSONCredentialFile(path, adapterCodex)
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "must be a non-empty JSON file") {
			t.Fatalf("error=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("credential check blocked on a named pipe")
	}
}

func writeParsedTreatmentStudy(t *testing.T, root, selection string) {
	t.Helper()
	model, effort := mustParseModel(t, selection)
	selectionData := mustMarshalJSON(t, matrixSelectionFixture())
	writeStudyInputFixture(t, root, "selection.json", string(selectionData))
	writeStudyTreatmentConfig(t, root)
	writeStudyInputFixture(t, root, "study.toml", "selection = \"selection.json\"\n[[experiments]]\nname = \"Treatment\"\nmodel = \""+model.Name+"\"\nreasoning = \""+effort+"\"\nconfig = \"config.toml\"\n")
}

func stageTestBundles(bundles ...*TreatmentBundle) func(string, *preparedStudy) ([]*TreatmentBundle, error) {
	return func(string, *preparedStudy) ([]*TreatmentBundle, error) { return bundles, nil }
}

func fakeStudyTreatmentBundle() *TreatmentBundle {
	return &TreatmentBundle{
		ManifestHash:      "treatment-manifest-hash",
		AdapterSHA256:     "adapter-hash",
		LinuxBinarySHA256: "runtime-hash",
		RuntimeSourceKind: treatmentRuntimeSourceRelease,
		RuntimeVersion:    "test",
		Manifest:          TreatmentManifest{Mode: TreatmentInstructionsOnly, AgentTimeoutMultiplier: skillsAgentTimeoutFactor},
	}
}

type completedHistoricalTreatmentRecoveryFixture struct {
	root           string
	first          StudyOutcome
	originalReport StudyReport
	bundle         *TreatmentBundle
	stageCalls     *int
	preparedCalls  *int
}

func setupCompletedHistoricalTreatmentStudyForRecovery(t *testing.T) completedHistoricalTreatmentRecoveryFixture {
	t.Helper()
	root := t.TempDir()
	selectionData := mustMarshalJSON(t, matrixSelectionFixture())
	writeStudyInputFixture(t, root, "selection.json", string(selectionData))
	writeStudyTreatmentConfig(t, root)
	writeStudyInputFixture(t, filepath.Join(root, "instructions"), "01_prime_directive.md", "Read CONTEXT.md before starting.\n")
	writeStudyInputFixture(t, root, "study.toml", "selection = \"selection.json\"\n[[experiments]]\nname = \"Treatment\"\nmodel = \"luna\"\nreasoning = \"low\"\nconfig = \"config.toml\"\ninstructions = \"instructions\"\n")
	if err := validateTreatmentInstructionDependencies(filepath.Join(root, "instructions")); err == nil {
		t.Fatal("test instructions must be rejected by current treatment staging")
	}

	checks, preparedCalls := stubStudyInfrastructure(t, root)
	stageCalls := 0
	manifest := TreatmentManifest{
		SchemaVersion: TreatmentSchemaVersion,
		Mode:          TreatmentInstructionsOnly,
		Files:         []TreatmentFile{{Path: "AGENTS.md", SHA256: strings.Repeat("a", 64)}},
	}
	manifestHash, err := hashCanonical(manifest)
	if err != nil {
		t.Fatal(err)
	}
	bundle := &TreatmentBundle{
		Manifest: manifest, ManifestHash: manifestHash, LinuxArchitecture: benchmarkTaskContainerArchitecture,
		AdapterSHA256: "adapter-hash", LinuxBinarySHA256: "runtime-hash", TemplatesCommit: strings.Repeat("c", 40),
		RuntimeSourceKind: treatmentRuntimeSourceRelease, RuntimeVersion: "test",
	}
	checks.stageBundles = func(string, *preparedStudy) ([]*TreatmentBundle, error) {
		stageCalls++
		return []*TreatmentBundle{bundle}, nil
	}

	first := mustRunTestStudy(t, checks, root)
	originalReport := mustReadStudyJSON[StudyReport](t, first.JSONPath)
	pinRoot := studyTreatmentPinRoot(root, BenchmarkSourceDeepSWE, bundle.ManifestHash)
	pin := studyTreatmentPin{
		SchemaVersion: studyTreatmentPinSchema, PinID: bundle.ManifestHash, Architecture: bundle.LinuxArchitecture,
		ManifestHash: bundle.ManifestHash, Manifest: bundle.Manifest, LinuxBinarySHA256: bundle.LinuxBinarySHA256,
		AdapterSHA256: bundle.AdapterSHA256, TemplatesCommit: bundle.TemplatesCommit, TemplatesDirty: bundle.TemplatesDirty,
		RuntimeSourceKind: bundle.RuntimeSourceKind, RuntimeVersion: bundle.RuntimeVersion,
	}
	mustWriteJSON(t, filepath.Join(pinRoot, "pin.json"), pin)
	return completedHistoricalTreatmentRecoveryFixture{
		root: root, first: first, originalReport: originalReport, bundle: bundle,
		stageCalls: &stageCalls, preparedCalls: preparedCalls,
	}
}

func removeStudyReport(t *testing.T, root, studyID string) {
	t.Helper()
	path := deepSWEStatePath(root, "studies", studyID, "report", "report.json")
	mustRemove(t, path)
}

func blockStudyPreparation(t *testing.T) studyChecks {
	t.Helper()
	return studyChecks{
		datasets:         defaultPinnedDatasets(),
		diskCapacity:     unexpectedDiskCapacity,
		hostArchitecture: func(context.Context) (string, error) { return "", fmt.Errorf("unexpected Docker architecture check") },
		preflight:        func([]parsedSelection) error { return fmt.Errorf("unexpected prerequisite discovery") },
		verifyPier:       func(context.Context) error { return fmt.Errorf("unexpected Pier verification") },
		validateAuthentication: func(context.Context, string, []parsedSelection) (map[string]AuthenticationPreflight, error) {
			return nil, fmt.Errorf("unexpected authentication")
		},
		stageBundles: func(string, *preparedStudy) ([]*TreatmentBundle, error) {
			return nil, fmt.Errorf("unexpected treatment staging")
		},
		prepareTasks: func(context.Context, string, benchmarkTarget, []benchmarkPlanTask) (map[string]string, map[string]string, error) {
			return nil, nil, fmt.Errorf("unexpected task preparation")
		},
		preflightRuntime: func(context.Context, ExecutionRequest) error {
			return fmt.Errorf("unexpected treatment runtime preflight")
		},
	}
}

func writeMatchingStudyReport(t *testing.T, root, studyID string, prepared preparedStudy, completed, required int) {
	t.Helper()
	report := cachedStudyReportDeclaration{
		SchemaVersion: studyReportSchema,
		StudyID:       studyID,
		SelectionID:   prepared.selectionID,
	}
	for _, experiment := range prepared.experiments {
		report.Experiments = append(report.Experiments, cachedStudyExperimentDeclaration{
			Name: experiment.Name, Identity: experiment.identity,
			Model: experiment.model.PublishedIdentifier, Reasoning: experiment.effort,
			CompletedCells: completed, RequiredCells: required,
		})
	}
	mustWriteJSON(t, deepSWEStatePath(root, "studies", studyID, "report", "report.json"), report)
}

func writeParsedBareStudy(t *testing.T, root, selection string) {
	t.Helper()
	model, effort := mustParseModel(t, selection)
	writeBareStudy(t, root, model.Name, effort)
}

func writeBareStudy(t *testing.T, root, model, reasoning string) {
	t.Helper()
	selectionData := mustMarshalJSON(t, matrixSelectionFixture())
	writeStudyInputFixture(t, root, "selection.json", string(selectionData))
	writeStudyInputFixture(t, root, "study.toml", "selection = \"selection.json\"\n[[experiments]]\nname = \"Bare\"\nmodel = \""+model+"\"\nreasoning = \""+reasoning+"\"\n")
}

func TestBareCustomProviderDryRunPreflightsAndRecordsAdapter(t *testing.T) {
	root := t.TempDir()
	writeBareStudy(t, root, modelGrok45, "minimal")
	checks, _ := stubStudyInfrastructure(t, root)

	checks.validateAuthentication = func(context.Context, string, []parsedSelection) (map[string]AuthenticationPreflight, error) {
		return map[string]AuthenticationPreflight{adapterGrok: {
			Provider: adapterGrok, Check: authCheckJSONFilePresence, AuthenticationMethod: authMethodJSONFile, VerifiedAt: time.Now().UTC(),
		}}, nil
	}
	var preflights []ExecutionRequest
	checks.preflightRuntime = func(_ context.Context, request ExecutionRequest) error {
		preflights = append(preflights, request)
		return nil
	}

	dryExecutor := &studyWorkflowExecutor{}
	dry, err := checks.runStudy(context.Background(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), DryRun: true}, dryExecutor)
	if err != nil {
		t.Fatal(err)
	}
	if len(dryExecutor.requests()) != 0 {
		t.Fatalf("dry run reached inference: %#v", dryExecutor.requests())
	}
	if len(preflights) != 2 {
		t.Fatalf("bare custom runtime preflights = %d, want one per task environment", len(preflights))
	}
	for _, request := range preflights {
		if request.Arm != ArmBaseline || request.Bundle != nil || request.Model.Adapter != adapterGrok || request.Task == "" || request.EnvironmentIdentity == "" {
			t.Fatalf("bare custom runtime preflight = %#v", request)
		}
	}

	wantAdapter, err := embeddedPierAdapterSHA256()
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := studyManifestPath(root, dry.StudyID)
	manifest := mustReadStudyJSON[immutableStudyManifest](t, manifestPath)
	if len(manifest.Arms) != 1 || manifest.Arms[0].Adapter != wantAdapter || manifest.Arms[0].Bundle != "" || manifest.Arms[0].Runtime != "" {
		t.Fatalf("bare custom study manifest = %#v", manifest.Arms)
	}
	armManifest := mustReadStudyJSON[studyArmManifest](t, filepath.Join(filepath.Dir(manifestPath), "arms", manifest.Arms[0].ID, "manifest.json"))
	if armManifest.AdapterSHA256 != wantAdapter || armManifest.TreatmentHash != "" || armManifest.Mode != ArmBaseline {
		t.Fatalf("bare custom arm manifest = %#v", armManifest)
	}

	paid := mustRunTestStudy(t, checks, root)
	report := mustReadStudyJSON[StudyReport](t, paid.JSONPath)
	if len(report.Experiments) != 1 || report.Experiments[0].AdapterSHA256 != wantAdapter || report.Experiments[0].BundleManifest != nil || report.Experiments[0].LinuxBinarySHA256 != "" {
		t.Fatalf("bare custom experiment report = %#v", report.Experiments)
	}
}

func stubStudyInfrastructure(t *testing.T, root string) (studyChecks, *int) {
	t.Helper()
	preparedCalls := 0
	checks := studyChecks{datasets: defaultPinnedDatasets(), stageBundles: stageStudyExperimentBundles}
	checks.diskCapacity = unexpectedDiskCapacity
	checks.hostArchitecture = func(context.Context) (string, error) { return "amd64", nil }
	checks.preflight = func([]parsedSelection) error { return nil }
	checks.verifyPier = func(context.Context) error { return nil }
	checks.validateAuthentication = func(context.Context, string, []parsedSelection) (map[string]AuthenticationPreflight, error) {
		return map[string]AuthenticationPreflight{}, nil
	}
	checks.prepareTasks = func(_ context.Context, gotRoot string, _ benchmarkTarget, tasks []benchmarkPlanTask) (map[string]string, map[string]string, error) {
		preparedCalls++
		if gotRoot != root {
			return nil, nil, fmt.Errorf("unexpected task preparation root %q", gotRoot)
		}
		checksums := make(map[string]string, len(tasks))
		environments := make(map[string]string, len(tasks))
		for _, task := range tasks {
			checksums[task.ID] = task.ID + "-checksum"
			environments[task.ID] = task.ID + "-env"
		}
		return checksums, environments, nil
	}
	checks.preflightRuntime = func(context.Context, ExecutionRequest) error { return nil }
	return checks, &preparedCalls
}

func writeJSONCredential(t *testing.T, path string, contents []byte) string {
	t.Helper()
	mustWriteFile(t, path, contents, 0o600)
	return path
}

func successfulCodexStatusScript() string {
	return "printf 'Logged in using ChatGPT\\n' >&2\nexit 0\n"
}

func installAuthCommandStubs(t *testing.T, codexScript, claudeScript string) string {
	t.Helper()
	logDir := t.TempDir()
	bin := t.TempDir()
	codexBody := "#!/bin/sh\n" +
		"logdir=" + shellQuote(logDir) + "\n" +
		"printf '%s\\n' \"$@\" > \"$logdir/args\"\n" +
		"printf '%s\\n' \"$CODEX_HOME\" > \"$logdir/codex_home\"\n" +
		"echo invoked >> \"$logdir/calls\"\n" +
		codexScript
	writeExecutable(t, filepath.Join(bin, adapterCodex), codexBody)
	if claudeScript == "" {
		claudeScript = "printf 'unexpected claude invocation\\n' >&2\nexit 1\n"
	}
	claudeBody := "#!/bin/sh\necho invoked >> " + shellQuote(filepath.Join(logDir, "claude-calls")) + "\n" + claudeScript
	writeExecutable(t, filepath.Join(bin, providerClaude), claudeBody)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logDir
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	mustWriteFile(t, path, []byte(body), 0o600)
	if err := os.Chmod(path, 0o700); err != nil { // #nosec G302 -- executable test stub.
		t.Fatal(err)
	}
}

func readStubFile(t *testing.T, dir, name string) string {
	t.Helper()
	data := mustReadFile(t, filepath.Join(dir, name))
	return string(data)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}
