package benchmark

import (
	"bytes"
	"context"
	"encoding/base64"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/pricing"

	"github.com/stretchr/testify/require"
)

func TestProviderCatalogParsesProviderSpecificSelections(t *testing.T) {
	for _, test := range []struct {
		selection string
		adapter   string
		wantErr   string
	}{
		{"luna:low", adapterCodex, ""},
		{"gemini-3.5-flash-low:low", adapterAntigravity, ""},
		{"gemini-3.5-flash-low:medium", "", "requires reasoning effort"},
		{"grok-4.5:minimal", adapterGrok, ""},
		{"grok-4.5:invalid", "", "unsupported Grok reasoning effort"},
		{"not-a-selection", "", "must be in the form"},
		{"historic:low", "", "unsupported model"},
		{"luna:invalid", "", "unsupported reasoning effort"},
	} {
		t.Run(test.selection, func(t *testing.T) {
			model, _, err := ParseModelSelection(test.selection)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("ParseModelSelection(%q) error = %v", test.selection, err)
				}
				return
			}
			if err != nil || model.Adapter != test.adapter {
				t.Fatalf("ParseModelSelection(%q) = %#v, %v", test.selection, model, err)
			}
		})
	}
}

func TestExplicitModelSelectionDoesNotRequireCatalogUpdates(t *testing.T) {
	for _, provider := range []string{providerClaude, adapterCodex, adapterGrok, adapterAntigravity} {
		model, effort, err := ParseModelSelection(provider + "/future-model:future-effort")
		if err != nil {
			t.Fatal(err)
		}
		if dispatchAgent(model) != provider || dispatchModel(model) != "future-model" || effort != "future-effort" {
			t.Fatalf("incorrect explicit selection: %+v %q", model, effort)
		}
	}
}

func TestGPT6LunaUsesPinnedCodexAndStandardRequestPricing(t *testing.T) {
	model, _, err := ParseModelSelection("codex/gpt-6-luna:high")
	require.NoError(t, err)
	require.Equal(t, "0.171.0", model.ProviderClientVersion)
	table, err := pricing.Load()
	require.NoError(t, err)
	for _, test := range []struct {
		input int
		cost  float64
	}{
		{272000, 0.0237},
		{272001, 0.0449002},
	} {
		cacheWrites := 20000
		_, cost, err := table.PriceCodexRequest("fixture", dispatchModel(model), pricing.CodexTokens{
			InputTokens: new(test.input), CachedInputTokens: new(100000), CacheWriteInputTokens: &cacheWrites, OutputTokens: new(10000),
		})
		require.NoError(t, err)
		require.NotNil(t, cost)
		require.InDelta(t, test.cost, *cost, 1e-10)
	}
}

func TestProviderCatalogPreservesSlugAndPublishedIdentityCompatibility(t *testing.T) {
	for _, test := range []struct {
		slug string
		want string
		ok   bool
	}{
		{"gemini-3.5-flash-low", effortLow, true},
		{"gemini-3.5-flash-medium", effortMedium, true},
		{"gemini-3.5-flash-high", effortHigh, true},
		{"gemini-3.5-flash", "", false},
	} {
		if effort, ok := antigravitySlugEffort(test.slug); effort != test.want || ok != test.ok {
			t.Fatalf("antigravitySlugEffort(%q) = %q, %t; want %q, %t", test.slug, effort, ok, test.want, test.ok)
		}
	}
	if modelNameForPublished(publishedLuna) != "luna" || modelNameForPublished("historic-provider-model") != "historic-provider-model" {
		t.Fatal("published model identity compatibility changed")
	}
	for task, valid := range map[string]bool{"task-123": true, "Task-123": false, "": false, strings.Repeat("a", 161): false} {
		if got := validTaskName(BenchmarkSourceDeepSWE, task); got != valid {
			t.Fatalf("validTaskName(%q) = %t, want %t", task, got, valid)
		}
	}
	// The published catalog is static, but malformed future catalog entries
	// must still fail as configuration errors instead of silently accepting a
	// model with an unprovable thinking tier.
	original := historicalModels
	historicalModels = append(append([]Model(nil), original...), Model{Name: "invalid-gemini", RuntimeIdentifier: "gemini-3.5-flash", Adapter: adapterAntigravity})
	t.Cleanup(func() { historicalModels = original })
	if _, _, err := ParseModelSelection("invalid-gemini:low"); err == nil || !strings.Contains(err.Error(), "must be an exact Gemini slug") {
		t.Fatalf("malformed Antigravity catalog entry was accepted: %v", err)
	}
}

func TestCachedAuthenticationPreflightAcceptsOnlyKnownProviderEvidence(t *testing.T) {
	now := time.Now().UTC()
	for _, test := range []struct {
		adapter  string
		evidence AuthenticationPreflight
		valid    bool
	}{
		{adapterCodex, AuthenticationPreflight{Provider: adapterCodex, Check: codexLoginStatusCheck, AuthenticationMethod: codexAuthMethodChatGPT, VerifiedAt: now}, true},
		{adapterAntigravity, AuthenticationPreflight{Provider: adapterAntigravity, Check: authCheckOAuthProfilePresence, AuthenticationMethod: authMethodGoogleOAuth, VerifiedAt: now}, true},
		{adapterGrok, AuthenticationPreflight{Provider: adapterGrok, Check: authCheckJSONFilePresence, AuthenticationMethod: authMethodJSONFile, VerifiedAt: now}, true},
		{adapterGrok, AuthenticationPreflight{Provider: adapterGrok, Check: authCheckEnvironmentPresence, AuthenticationMethod: authMethodJSONFile, VerifiedAt: now}, false},
		{adapterAntigravity, AuthenticationPreflight{Provider: adapterGrok, Check: authCheckOAuthProfilePresence, AuthenticationMethod: authMethodGoogleOAuth, VerifiedAt: now}, false},
		{"unknown", AuthenticationPreflight{Provider: "unknown", Check: "presence", AuthenticationMethod: "unknown", VerifiedAt: now}, false},
	} {
		if got := validCachedAuthenticationPreflight(test.adapter, test.evidence); got != test.valid {
			t.Fatalf("validCachedAuthenticationPreflight(%q, %#v) = %t, want %t", test.adapter, test.evidence, got, test.valid)
		}
	}
}

func TestAuthenticationPreflightEqualityIncludesEveryRecordedField(t *testing.T) {
	when := time.Date(2026, 8, 26, 4, 0, 0, 0, time.UTC)
	base := AuthenticationPreflight{Provider: adapterGrok, Check: authCheckJSONFilePresence, AuthenticationMethod: authMethodJSONFile, VerifiedAt: when}
	if !sameAuthenticationPreflight(base, base) {
		t.Fatal("identical authentication provenance differs")
	}
	for _, changed := range []AuthenticationPreflight{
		{Provider: adapterAntigravity, Check: base.Check, AuthenticationMethod: base.AuthenticationMethod, VerifiedAt: base.VerifiedAt},
		{Provider: base.Provider, Check: authCheckEnvironmentPresence, AuthenticationMethod: base.AuthenticationMethod, VerifiedAt: base.VerifiedAt},
		{Provider: base.Provider, Check: base.Check, AuthenticationMethod: authMethodGoogleOAuth, VerifiedAt: base.VerifiedAt},
		{Provider: base.Provider, Check: base.Check, AuthenticationMethod: base.AuthenticationMethod, VerifiedAt: base.VerifiedAt.Add(time.Second)},
	} {
		if sameAuthenticationPreflight(base, changed) {
			t.Fatalf("different authentication provenance compared equal: %#v", changed)
		}
	}
}

// scriptedKeyring returns Linux authentication settings whose keyring utility runs script.
func scriptedKeyring(script string) benchmarkAuthentication {
	authentication := defaultBenchmarkAuthentication()
	authentication.hostOS = platformLinux
	authentication.keyringCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", script, name}, args...)...) // #nosec G204 -- test-owned script.
	}
	return authentication
}

func TestProviderAuthenticationPreflightUsesMinimalProviderBoundariesOnce(t *testing.T) {
	t.Parallel()
	repository := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repository, ".grok-config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repository, ".grok-config", "auth.json"), []byte(`{"token":"test-only"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	authentication := scriptedKeyring(`echo '{"auth_method":"oauth","token":{"access_token":"test-access","refresh_token":"test-refresh"}}'`)
	reads, command := 0, authentication.keyringCommand
	authentication.keyringCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		reads++
		return command(ctx, name, args...)
	}
	evidence, err := authentication.validate(t.Context(), repository, []parsedSelection{
		{model: Model{Adapter: adapterAntigravity}},
		{model: Model{Adapter: adapterGrok}},
		{model: Model{Adapter: adapterGrok}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(evidence) != 2 || reads != 1 || evidence[adapterAntigravity].Check != authCheckOAuthProfilePresence || evidence[adapterGrok].Check != authCheckJSONFilePresence {
		t.Fatalf("provider authentication evidence = %#v", evidence)
	}
	if _, err := authentication.validateProvider(t.Context(), repository, "unsupported"); err == nil || !strings.Contains(err.Error(), "unsupported benchmark provider") {
		t.Fatalf("unsupported provider authentication error = %v", err)
	}
}

func TestAntigravityOAuthCredentialUsesRepoFileThenSystemKeyring(t *testing.T) {
	t.Parallel()
	repository := t.TempDir()
	credentialPath := filepath.Join(repository, antigravityOAuthRelativePath)
	if err := os.MkdirAll(filepath.Dir(credentialPath), 0o700); err != nil {
		t.Fatal(err)
	}
	fileCredential := []byte(`{"auth_method":"oauth","token":{"access_token":"file-access","refresh_token":"file-refresh"}}`)
	if err := os.WriteFile(credentialPath, fileCredential, 0o600); err != nil {
		t.Fatal(err)
	}
	fileOnly := benchmarkAuthentication{hostOS: platformLinux, keyringCommand: func(context.Context, string, ...string) *exec.Cmd {
		t.Fatal("system keyring read despite repo-local OAuth profile")
		return nil
	}}
	credential, err := fileOnly.antigravityOAuthCredential(t.Context(), repository)
	if err != nil || !strings.Contains(string(credential), "file-refresh") {
		t.Fatalf("repo-local Antigravity OAuth profile = %q, %v", credential, err)
	}
	unifiedPath := credentialPath + "-unified"
	mustWriteFile(t, unifiedPath, []byte(`{"auth_method":"consumer","unified":true,"token":{"access_token":"unified-access","refresh_token":"unified-refresh"}}`), 0o600)
	// The unified profile wins while both exist and still loads once the legacy file is gone.
	for _, remove := range []string{credentialPath, unifiedPath} {
		credential, err = fileOnly.antigravityOAuthCredential(t.Context(), repository)
		if err != nil || !strings.Contains(string(credential), "unified-refresh") {
			t.Fatalf("unified Antigravity OAuth profile = %q, %v", credential, err)
		}
		if err := os.Remove(remove); err != nil {
			t.Fatal(err)
		}
	}
	wrapped := "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(`{"auth_method":"oauth","token":{"access_token":"keyring-access","refresh_token":"keyring-refresh"}}`))
	credential, err = scriptedKeyring("echo "+wrapped).antigravityOAuthCredential(t.Context(), repository)
	if err != nil || !strings.Contains(string(credential), "keyring-refresh") {
		t.Fatalf("system Antigravity OAuth profile = %q, %v", credential, err)
	}
	if _, err := scriptedKeyring("echo invalid").antigravityOAuthCredential(t.Context(), repository); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("malformed Antigravity OAuth profile error = %v", err)
	}
	if err := os.Mkdir(credentialPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := fileOnly.antigravityOAuthCredential(t.Context(), repository); err == nil || !strings.Contains(err.Error(), "read Antigravity OAuth profile") {
		t.Fatalf("unreadable repo-local Antigravity OAuth profile error = %v", err)
	}
	if _, err := normalizeAntigravityOAuthCredential([]byte("go-keyring-base64:not-base64")); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("malformed Antigravity keyring encoding error = %v", err)
	}
}

func TestSystemAntigravityOAuthCredentialUsesNativeKeyringWithoutLeakingOutput(t *testing.T) {
	t.Parallel()
	const keychain, keyring, signIn = "/usr/bin/security", "/usr/bin/secret-tool", "sign in with `al antigravity`"
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, test := range []struct {
		name, hostOS, binary, script, want, wantErr string
		ctx                                         context.Context
		timeout                                     time.Duration
	}{
		{name: "macOS unified", hostOS: platformDarwin, binary: keychain, script: `echo "$5"`, want: "antigravity-unified"},
		{name: "macOS legacy", hostOS: platformDarwin, binary: keychain, script: `[ "$5" = antigravity-unified ] && exit 44; echo "$5"`, want: "antigravity"},
		{name: "macOS denied", hostOS: platformDarwin, binary: keychain, script: `[ "$5" = antigravity-unified ] && { echo must-not-leak >&2; exit 51; }; echo "$5"`, wantErr: signIn},
		{name: "Linux", hostOS: platformLinux, binary: keyring, script: `echo "$5"`, want: "antigravity"},
		{name: "Linux absent", hostOS: platformLinux, binary: keyring, script: `echo must-not-leak >&2; exit 1`, wantErr: signIn},
		{name: "expired", hostOS: platformLinux, binary: keyring, script: `exec sleep 5`, wantErr: "lookup interrupted: context deadline exceeded", ctx: expired},
		{name: "canceled", hostOS: platformLinux, binary: keyring, script: `exec sleep 5`, wantErr: "lookup interrupted: context canceled", ctx: canceled},
		// The background child keeps stdout open after the utility is killed.
		{name: "timeout", hostOS: platformLinux, binary: keyring, script: `sleep 5 & wait`, wantErr: "credential store lookup timed out", timeout: 200 * time.Millisecond},
		{name: "unsupported", hostOS: "unsupported", wantErr: "not supported"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel() // Every lookup keeps its own platform, command, and timeout.
			authentication := scriptedKeyring(test.script)
			authentication.hostOS = test.hostOS
			command := authentication.keyringCommand
			authentication.keyringCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
				require.Equal(t, test.binary, name)
				return command(ctx, name, args...)
			}
			if test.timeout > 0 {
				authentication.timeout = test.timeout
			}
			ctx := test.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			started := time.Now()
			got, err := authentication.readSystemAntigravityOAuthCredential(ctx)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				require.NotContains(t, err.Error(), "must-not-leak")
				require.Less(t, time.Since(started), 4*time.Second)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, string(got))
		})
	}
	missing := filepath.Join(t.TempDir(), "secret-tool")
	authentication := scriptedKeyring("")
	authentication.keyringCommand = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, missing, args...) // #nosec G204 -- test-owned missing path.
	}
	_, err := authentication.readSystemAntigravityOAuthCredential(t.Context())
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, missing)
	require.NotContains(t, err.Error(), signIn)
}

func TestAntigravityPierArgumentsUseOAuthProfilePath(t *testing.T) {
	repository := t.TempDir()
	model, effort, err := ParseModelSelection("gemini-3.5-flash-low:low")
	if err != nil {
		t.Fatal(err)
	}
	request := ExecutionRequest{
		RepoRoot: repository, Model: model, Effort: effort, Arm: ArmBaseline,
	}
	if _, err := treatmentPierArguments(request); err == nil || !strings.Contains(err.Error(), "benchmark execution requires a positive agent timeout multiplier") {
		t.Fatalf("bare Antigravity timeout error = %v", err)
	}
	request.AgentTimeoutMultiplier = 1
	if _, err := treatmentPierArguments(request); err == nil || !strings.Contains(err.Error(), "OAuth authentication is required") {
		t.Fatalf("missing Antigravity OAuth argument error = %v", err)
	}
	credentialPath := filepath.Join(repository, antigravityOAuthRelativePath)
	if err := os.MkdirAll(filepath.Dir(credentialPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentialPath, []byte(`{"auth_method":"oauth","token":{"access_token":"argument-access","refresh_token":"argument-refresh"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	arguments, err := treatmentPierArguments(request)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(arguments, " "), "antigravity_credentials_path="+credentialPath) {
		t.Fatalf("Antigravity Pier arguments omit OAuth profile: %v", arguments)
	}
}

func TestBareCustomProviderStagesEmbeddedPierAdapter(t *testing.T) {
	stage := t.TempDir()
	for _, adapter := range []string{adapterCodex, adapterClaudeCode, adapterGrok, adapterAntigravity} {
		path, err := stagePierAgentLayerAdapter(ExecutionRequest{
			Arm: ArmBaseline, Model: Model{Adapter: adapter},
		}, stage)
		if err != nil {
			t.Fatalf("stage bare %s adapter: %v", adapter, err)
		}
		if path != stage {
			t.Fatalf("bare %s adapter path = %q, want %q", adapter, path, stage)
		}
		actual, err := os.ReadFile(filepath.Join(path, "pier_agent_layer.py")) // #nosec G304 -- test-owned staging path.
		if err != nil {
			t.Fatal(err)
		}
		expected, err := treatmentAssets.ReadFile("assets/pier_agent_layer.py")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(actual, expected) {
			t.Fatalf("bare %s adapter differs from embedded release asset", adapter)
		}
	}
}

func TestPierAdapterStagingPreservesTreatmentAdapter(t *testing.T) {
	stage := t.TempDir()
	bundleRoot := t.TempDir()
	bundlePath := filepath.Join(bundleRoot, "adapter", "pier_agent_layer.py")
	path, err := stagePierAgentLayerAdapter(ExecutionRequest{
		Arm: ArmTreatment, Model: Model{Adapter: adapterCodex},
		Bundle: &TreatmentBundle{AdapterPath: bundlePath},
	}, stage)
	if err != nil || path != filepath.Dir(bundlePath) {
		t.Fatalf("treatment adapter path = %q, %v", path, err)
	}
}

func TestCredentialSecretValuesIncludesGrokJWTKey(t *testing.T) {
	jwt := "test-only-grok-jwt"
	email := "test-only@example.invalid"
	userID := "test-only-user-id"
	values := credentialSecretValues([]byte(`{"key":"` + jwt + `","email":"` + email + `","user_id":"` + userID + `","max_user_inference":"fixture"}`))
	found := map[string]bool{}
	for _, value := range values {
		found[string(value)] = true
	}
	if !found[jwt] || !found[email] || !found[userID] {
		t.Fatalf("Grok credential secrets were not collected for artifact redaction: %q", values)
	}
}

func TestBenchmarkProviderRegistryCoversEverySelectableModel(t *testing.T) {
	for _, model := range historicalModels {
		provider, err := benchmarkProvider(model.Adapter)
		if err != nil || provider.Binary == "" || provider.PierAgent == "" || provider.ClientVersion != model.ProviderClientVersion {
			t.Fatalf("model %#v provider = %#v, %v", model, provider, err)
		}
	}
}

func TestStreamCostUsesCachedInputAndDoesNotDoubleCountReasoning(t *testing.T) {
	table, err := pricing.Load()
	if err != nil {
		t.Fatal(err)
	}
	input, output, cached, creation := 100, 10, 20, 0
	cost, err := table.PriceStream("fixture", adapterGrok, "grok-4.5", pricing.StreamUsage{
		InputTokens: &input, OutputTokens: &output, CacheReadInputTokens: &cached, CacheCreationTokens: &creation,
	})
	if err != nil {
		t.Fatal(err)
	}
	// (100*$2 + 20*$0.30 + 10*$6) / 1M. Grok reports ordinary input and cache
	// reads separately. Reasoning is explicitly included in
	// output by the pricing asset and therefore never appears in this sum.
	want := 266.0 / 1_000_000
	if cost.Minimum != want || cost.Maximum != want {
		t.Fatalf("cost=%#v, want %g", cost, want)
	}
}

func TestStreamCostChargesCacheCreationOnceAndBoundsUnknownContextTier(t *testing.T) {
	table, err := pricing.Load()
	if err != nil {
		t.Fatal(err)
	}
	input, output, cached, creation, reasoning := 10, 5, 20, 30, 3
	cost, err := table.PriceStream("fixture", adapterGrok, modelGrok45, pricing.StreamUsage{
		InputTokens: &input, OutputTokens: &output, CacheReadInputTokens: &cached,
		CacheCreationTokens: &creation, ReasoningTokens: &reasoning,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Cache creation joins ordinary input once: (10+30)*$2 + 20*$0.30 + 5*$6.
	want := 116.0 / 1_000_000
	if cost.Minimum != want || cost.Maximum != want {
		t.Fatalf("exact cache-creation cost=%#v, want %g", cost, want)
	}
	// Without a cache field, total context is unknowable. The normalizer must
	// report short/long bounds instead of assuming the short tier.
	cost, err = table.PriceStream("fixture", adapterGrok, modelGrok45, pricing.StreamUsage{InputTokens: &input, OutputTokens: &output})
	if err != nil {
		t.Fatal(err)
	}
	if cost.Minimum >= cost.Maximum {
		t.Fatalf("missing context evidence did not retain a real price range: %#v", cost)
	}
	reasoning = output + 1
	if _, err := table.PriceStream("fixture", adapterGrok, modelGrok45, pricing.StreamUsage{
		InputTokens: &input, OutputTokens: &output, CacheReadInputTokens: &cached,
		CacheCreationTokens: &creation, ReasoningTokens: &reasoning,
	}); err == nil || !strings.Contains(err.Error(), "reasoning") {
		t.Fatalf("invalid reasoning usage accepted: %v", err)
	}
}

func TestStreamCostReconcilesOneCoordinatorAndEachCompletedChildExactlyOnce(t *testing.T) {
	stage := t.TempDir()
	coordinator := filepath.Join(stage, "jobs", "task", "agent", "grok.jsonl")
	child := filepath.Join(stage, "jobs", "task", "agent-layer-dispatch", "child.stdout")
	for path, session := range map[string]string{coordinator: "coordinator", child: "child"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		data := "{\"type\":\"usage\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"cache_read_input_tokens\":0,\"cache_creation_input_tokens\":0,\"reasoning_tokens\":0}}\n" +
			"{\"type\":\"end\",\"sessionId\":\"" + session + "\",\"stopReason\":\"end_turn\",\"total_cost_usd\":0.001}\n"
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	record := filepath.Join(stage, "jobs", "task", "agent-layer-dispatch", "child.json")
	if err := os.WriteFile(record, []byte(`{"provider_session_id":"child","state":"completed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		antigravityMCPPreflightEvidence: `{"mcpServers":{"agent-layer":{}}}`,
		grokMCPPreflightEvidence:        `[{"name":"agent-layer"}]`,
		dispatchOptionsPreflightFile:    `{"agents":[]}`,
	} {
		if err := os.WriteFile(filepath.Join(filepath.Dir(record), name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cost, err := streamProviderAttemptCost(stage, adapterGrok, modelGrok45)
	if err != nil {
		t.Fatal(err)
	}
	if cost.invocations != 2 || !cost.providerReported || cost.total.Minimum != 0.002 || cost.total.Minimum != cost.coordinator.Minimum+cost.child.Minimum || cost.child.Minimum == 0 || cost.coordinator.Minimum == 0 {
		t.Fatalf("stream cost did not reconcile coordinator and child exactly once: %#v", cost)
	}
	if err := os.WriteFile(filepath.Join(stage, "jobs", "task", "agent-layer-dispatch", "duplicate.json"), []byte(`{"provider_session_id":"child","state":"completed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := streamProviderAttemptCost(stage, adapterGrok, modelGrok45); err == nil || !strings.Contains(err.Error(), "expected exactly one") {
		t.Fatalf("duplicated child dispatch record was accepted: %v", err)
	}
}

func TestGrokStreamCostRejectsInvalidReportedTotalAndSupportsLegacyFallback(t *testing.T) {
	stage := t.TempDir()
	path := filepath.Join(stage, "jobs", "task", "agent", "grok.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	usage := `{"type":"usage","usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"reasoning_tokens":0}}` + "\n"
	if err := os.WriteFile(path, []byte(usage+`{"type":"end","sessionId":"coordinator","stopReason":"end_turn","total_cost_usd":-1}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := streamProviderAttemptCost(stage, adapterGrok, modelGrok45); err == nil || !strings.Contains(err.Error(), "invalid reported cost") {
		t.Fatalf("invalid Grok reported total accepted: %v", err)
	}
	if err := os.WriteFile(path, []byte(usage+`{"type":"end","sessionId":"coordinator","stopReason":"end_turn"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cost, err := streamProviderAttemptCost(stage, adapterGrok, modelGrok45)
	if err != nil {
		t.Fatal(err)
	}
	if cost.providerReported || cost.invocations != 1 || cost.total.Minimum <= 0 {
		t.Fatalf("legacy Grok token-pricing fallback = %#v", cost)
	}

	// Billing uses complete provider metadata even when direct usage is partial
	// or _meta.usage carries unrelated legacy-named extension fields.
	for _, tc := range []struct {
		direct, extra string
		wantReported  bool
		want          float64
	}{
		{`{"inputTokens":90,"outputTokens":10,"cachedReadTokens":0,"cacheCreationTokens":0}`, `,"costUsdTicks":500000000`, true, .05},
		{`{"inputTokens":90}`, "", false, (40*2 + 80*0.3 + 30*6) / 1e6},
		{`{}`, `,"input_tokens":"120"`, false, (40*2 + 80*0.3 + 30*6) / 1e6},
		{`null`, "", false, (40*2 + 80*0.3 + 30*6) / 1e6},
	} {
		stream := `{"jsonrpc":"2.0","result":{"sessionId":"coordinator","stopReason":"end_turn","usage":` + tc.direct +
			`,"_meta":{"usage":{"inputTokens":120,"outputTokens":30,"cachedReadTokens":80,"cacheCreationTokens":0,"reasoningTokens":10` + tc.extra + `}}}}`
		require.NoError(t, os.WriteFile(path, []byte(stream), 0o600))
		cost, err := streamProviderAttemptCost(stage, adapterGrok, modelGrok45)
		require.NoError(t, err)
		require.Equal(t, tc.wantReported, cost.providerReported)
		require.InDelta(t, tc.want, cost.total.Minimum, 1e-12)
		require.InDelta(t, tc.want, cost.total.Maximum, 1e-12)
	}
}

func TestStreamUsageParsingRejectsMalformedProviderEvidence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider.jsonl")
	for _, test := range []struct {
		name     string
		provider string
		stream   string
		want     string
	}{
		{"malformed ACP usage", adapterGrok, `{"jsonrpc":"2.0","result":{"stopReason":"end_turn","usage":"bad"}}`, "decode grok usage"},
		{"null ACP usage", adapterGrok, `{"jsonrpc":"2.0","result":{"stopReason":"end_turn","usage":null,"_meta":{"usage":null}}}`, "no single successful terminal"},
		{"malformed JSON", adapterGrok, "{not-json}\n", "decode grok usage"},
		{"abnormal Grok end", adapterGrok, `{"type":"usage","usage":{"input_tokens":1,"output_tokens":1}}` + "\n" + `{"type":"end","sessionId":"id","stopReason":"error"}` + "\n", "ended with"},
		{"usage after Grok end", adapterGrok, `{"type":"usage","usage":{"input_tokens":1,"output_tokens":1}}` + "\n" + `{"type":"end","sessionId":"id","stopReason":"end_turn"}` + "\n" + `{"type":"usage","usage":{"input_tokens":1,"output_tokens":1}}` + "\n", "records after the terminal end event"},
		{"failed Antigravity result", adapterAntigravity, `{"event":"result","result":{"conversation_id":"id","status":"ERROR","usage":{"input_tokens":1,"output_tokens":1,"cache_read_tokens":0}}}` + "\n", "ended with"},
		{"unsupported provider", "unsupported", "{}\n", "unsupported stream cost provider"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(test.stream), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := parseStreamProviderUsage(path, test.provider); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("provider stream error = %v, want %q", err, test.want)
			}
		})
	}
	if _, _, _, err := parseStreamProviderUsage(filepath.Join(t.TempDir(), "missing"), adapterGrok); err == nil {
		t.Fatal("missing provider stream was accepted")
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 16*1024*1024+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := parseStreamProviderUsage(path, adapterGrok); err == nil {
		t.Fatal("oversized provider stream line was accepted")
	}

	// Verify ACP JSON-RPC provider.stdout usage extraction for Grok and Antigravity.
	grokACP := `{"jsonrpc":"2.0","id":3,"result":{"sessionId":"11111111-1111-4111-8111-111111111111"}}` + "\n" +
		`{"jsonrpc":"2.0","id":4,"result":{"stopReason":"end_turn","_meta":{"sessionId":"11111111-1111-4111-8111-111111111111","usage":{"inputTokens":120,"outputTokens":30,"cachedReadTokens":80,"cacheCreationTokens":0,"reasoningTokens":10,"costUsdTicks":500000000}}}}` + "\n"
	if err := os.WriteFile(path, []byte(grokACP), 0o600); err != nil {
		t.Fatal(err)
	}
	gid, gUsage, gCost, err := parseStreamProviderUsage(path, adapterGrok)
	if err != nil || gid != "11111111-1111-4111-8111-111111111111" || len(gUsage) != 1 || *gUsage[0].InputTokens != 120 || *gUsage[0].OutputTokens != 30 || gCost == nil || *gCost != 0.05 {
		t.Fatalf("grok ACP usage = id=%q usage=%#v cost=%v err=%v", gid, gUsage, gCost, err)
	}

	agyACP := `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"22222222-2222-4222-8222-222222222222"}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn","usage":{"inputTokens":100,"outputTokens":30,"cachedReadTokens":800,"cachedWriteTokens":0,"thoughtTokens":10,"totalTokens":930}}}` + "\n"
	if err := os.WriteFile(path, []byte(agyACP), 0o600); err != nil {
		t.Fatal(err)
	}
	aid, aUsage, _, err := parseStreamProviderUsage(path, adapterAntigravity)
	if err != nil || aid != "22222222-2222-4222-8222-222222222222" || len(aUsage) != 1 || *aUsage[0].InputTokens != 100 || *aUsage[0].OutputTokens != 30 || *aUsage[0].CacheReadInputTokens != 800 || *aUsage[0].ReasoningTokens != 10 || aUsage[0].InputIncludesCacheRead {
		t.Fatalf("antigravity ACP usage = id=%q usage=%#v err=%v", aid, aUsage, err)
	}
	if !gUsage[0].InputIncludesCacheRead {
		t.Fatalf("grok ACP usage should mark InputIncludesCacheRead=true: %#v", gUsage[0])
	}

	// Resumed ACP stream where session/resume returned {} (no sessionId on stdout)
	// must succeed when fallback session ID is provided from the dispatch record.
	agyResumed := `{"jsonrpc":"2.0","id":2,"result":{}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn","usage":{"inputTokens":200,"outputTokens":40,"cachedReadTokens":100,"cachedWriteTokens":0,"thoughtTokens":12}}}` + "\n"
	if err := os.WriteFile(path, []byte(agyResumed), 0o600); err != nil {
		t.Fatal(err)
	}
	rid, rUsage, _, rIsACP, err := parseStreamProviderUsageWithFallback(path, adapterAntigravity, "33333333-3333-4333-8333-333333333333")
	if err != nil || !rIsACP || rid != "33333333-3333-4333-8333-333333333333" || len(rUsage) != 1 {
		t.Fatalf("resumed antigravity ACP fallback usage = id=%q isACP=%t usage=%#v err=%v", rid, rIsACP, rUsage, err)
	}

	// Grok ACP with result.usage (camelCase) and Antigravity ACP with _meta.usage both work.
	grokResultUsage := `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"44444444-4444-4444-8444-444444444444"}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn","usage":{"inputTokens":90,"outputTokens":10,"cachedReadTokens":20,"cachedWriteTokens":0,"thoughtTokens":5}}}` + "\n"
	if err := os.WriteFile(path, []byte(grokResultUsage), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, u, _, err := parseStreamProviderUsage(path, adapterGrok); err != nil || id != "44444444-4444-4444-8444-444444444444" || len(u) != 1 || *u[0].InputTokens != 90 {
		t.Fatalf("grok ACP result.usage = id=%q usage=%#v err=%v", id, u, err)
	}

	// Resumed ACP conversation (fresh + continue sharing one provider_session_id) sums both invocations.
	acpStage := t.TempDir()
	coordPath := filepath.Join(acpStage, "jobs", "task", "agent", "antigravity.jsonl")
	run1Out := filepath.Join(acpStage, "jobs", "task", "agent-layer-dispatch", "run1.stdout")
	run2Out := filepath.Join(acpStage, "jobs", "task", "agent-layer-dispatch", "run2.stdout")
	run1Rec := filepath.Join(acpStage, "jobs", "task", "agent-layer-dispatch", "run1.json")
	run2Rec := filepath.Join(acpStage, "jobs", "task", "agent-layer-dispatch", "run2.json")
	for _, p := range []string{coordPath, run1Out} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	coordStream := `{"event":"result","result":{"status":"SUCCESS","conversation_id":"coord-1","response":"ok","usage":{"input_tokens":10,"output_tokens":5,"thinking_tokens":0,"cache_read_tokens":2}}}` + "\n"
	childTurn1 := `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"shared-acp-sess"}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn","usage":{"inputTokens":100,"outputTokens":30,"cachedReadTokens":800,"cachedWriteTokens":0,"thoughtTokens":10,"totalTokens":930}}}` + "\n"
	childTurn2 := `{"jsonrpc":"2.0","id":2,"result":{}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn","_meta":{"usage":{"inputTokens":150,"outputTokens":30,"cachedReadTokens":1000,"cachedWriteTokens":0,"thoughtTokens":5,"totalTokens":1180}}}}` + "\n"
	for p, body := range map[string]string{
		coordPath: coordStream,
		run1Out:   childTurn1,
		run2Out:   childTurn2,
		run1Rec:   `{"id":"run1","provider_session_id":"shared-acp-sess","state":"completed"}`,
		run2Rec:   `{"id":"run2","provider_session_id":"shared-acp-sess","state":"completed"}`,
	} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	multiCost, err := streamProviderAttemptCost(acpStage, adapterAntigravity, modelGeminiFlashLow)
	if err != nil {
		t.Fatalf("streamProviderAttemptCost multi-turn ACP: %v", err)
	}
	require.Equal(t, 3, multiCost.invocations)
	// ACP charges ordinary input and cache reads separately in both response layouts.
	wantChild := ((100+150)*1.50 + (800+1000)*0.15 + (30+30)*9) / 1e6
	require.InDelta(t, wantChild, multiCost.child.Minimum, 1e-12)
	require.InDelta(t, wantChild, multiCost.child.Maximum, 1e-12)
	// The historical non-ACP coordinator includes cache reads in its input total.
	require.InDelta(t, ((10-2)*1.50+2*0.15+5*9)/1e6, multiCost.coordinator.Minimum, 1e-12)

	// Grok ACP fallback pricing must NOT double-count cachedReadTokens or cacheCreationTokens.
	table, err := pricing.Load()
	if err != nil {
		t.Fatal(err)
	}
	acpTotal, acpOut, acpCached, acpCreation := 120, 30, 80, 20
	acpWithCreation := pricing.StreamUsage{
		InputTokens:            &acpTotal,
		OutputTokens:           &acpOut,
		CacheReadInputTokens:   &acpCached,
		CacheCreationTokens:    &acpCreation,
		InputIncludesCacheRead: true,
	}
	acpCost, err := table.PriceStream("grok-acp", adapterGrok, modelGrok45, acpWithCreation)
	if err != nil {
		t.Fatalf("priceStreamRequest grok ACP: %v", err)
	}
	// Compare against equivalent legacy Grok CLI usage where uncached input = 120 - 80 - 20 = 20.
	uncached := 20
	legacyUsage := acpWithCreation
	legacyUsage.InputTokens = &uncached
	legacyUsage.InputIncludesCacheRead = false
	legacyCost, err := table.PriceStream("grok-cli", adapterGrok, modelGrok45, legacyUsage)
	if err != nil {
		t.Fatalf("priceStreamRequest grok legacy: %v", err)
	}
	if acpCost != legacyCost {
		t.Fatalf("grok ACP fallback cost %#v != legacy equivalent %#v (double-counted cache tokens)", acpCost, legacyCost)
	}
	// Reject ACP usage where cacheRead + cacheCreation > inputTokens (including int-overflow edge case).
	tooMuchCreation := 50
	badACP := acpWithCreation
	badACP.CacheCreationTokens = &tooMuchCreation
	if _, err := table.PriceStream("grok-acp-bad", adapterGrok, modelGrok45, badACP); err == nil {
		t.Fatal("expected error when cacheRead + cacheCreation exceeds ACP total inputTokens")
	}
	huge := math.MaxInt
	overflowACP := acpWithCreation
	overflowACP.CacheReadInputTokens = &huge
	overflowACP.CacheCreationTokens = &huge
	if _, err := table.PriceStream("grok-acp-overflow", adapterGrok, modelGrok45, overflowACP); err == nil {
		t.Fatal("expected error on overflowing cacheRead + cacheCreation counts")
	}

	// Reject mismatched ACP run ID (untracked .stdout with same sessionId).
	strayOut := filepath.Join(acpStage, "jobs", "task", "agent-layer-dispatch", "stray.stdout")
	if err := os.WriteFile(strayOut, []byte(childTurn1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := streamProviderAttemptCost(acpStage, adapterAntigravity, modelGeminiFlashLow); err == nil || !strings.Contains(err.Error(), "no matching dispatch run record") {
		t.Fatalf("expected unmatched ACP dispatch stream error, got %v", err)
	}
	_ = os.Remove(strayOut)

	// Reject differing duplicate ACP streams for the same runID.
	dupRun1 := filepath.Join(acpStage, "jobs", "task-dup", "agent-layer-dispatch", "run1.stdout")
	if err := os.MkdirAll(filepath.Dir(dupRun1), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dupRun1, []byte(childTurn2), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := streamProviderAttemptCost(acpStage, adapterAntigravity, modelGeminiFlashLow); err == nil || !strings.Contains(err.Error(), "duplicated with different usage") {
		t.Fatalf("expected differing duplicate ACP run error, got %v", err)
	}
}

func TestAntigravityPricingRejectsCacheBeyondTotalInput(t *testing.T) {
	table, err := pricing.Load()
	if err != nil {
		t.Fatal(err)
	}
	input, output, cached, creation := 1, 1, 2, 0
	if _, err := table.PriceStream("fixture", adapterAntigravity, modelGeminiFlashLow, pricing.StreamUsage{InputIncludesCacheRead: true,
		InputTokens: &input, OutputTokens: &output, CacheReadInputTokens: &cached, CacheCreationTokens: &creation,
	}); err == nil || !strings.Contains(err.Error(), "more cached than total") {
		t.Fatalf("impossible Antigravity cache usage accepted: %v", err)
	}
	negative := -1
	if _, err := table.PriceStream("fixture", adapterAntigravity, modelGeminiFlashLow, pricing.StreamUsage{InputIncludesCacheRead: true,
		InputTokens: &input, OutputTokens: &output, CacheReadInputTokens: &negative, CacheCreationTokens: &creation,
	}); err == nil || !strings.Contains(err.Error(), "invalid cache") {
		t.Fatalf("negative Antigravity cache usage accepted: %v", err)
	}
	if _, err := table.PriceStream("fixture", adapterAntigravity, modelGeminiFlashLow, pricing.StreamUsage{InputIncludesCacheRead: true, OutputTokens: &output}); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("incomplete Antigravity usage accepted: %v", err)
	}
}

func TestAntigravityStreamCostRequiresOneSuccessfulCoordinatorTerminal(t *testing.T) {
	stage := t.TempDir()
	path := filepath.Join(stage, "jobs", "task", "agent", "antigravity.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	stream := `{"event":"result","result":{"status":"SUCCESS","conversation_id":"coordinator","response":"answer","usage":{"input_tokens":10,"output_tokens":5,"thinking_tokens":0,"cache_read_tokens":2,"total_tokens":15}}}` + "\n"
	if err := os.WriteFile(path, []byte(stream), 0o600); err != nil {
		t.Fatal(err)
	}
	cost, err := streamProviderAttemptCost(stage, adapterAntigravity, modelGeminiFlashLow)
	if err != nil {
		t.Fatal(err)
	}
	want := 57.3 / 1_000_000 // (10 total - 2 cached)*$1.50 + 2*$0.15 + 5*$9.
	if cost.invocations != 1 || cost.providerReported || cost.coordinator.Minimum != want || cost.child.Minimum != 0 || cost.total != cost.coordinator {
		t.Fatalf("Antigravity coordinator cost = %#v", cost)
	}
	if err := os.WriteFile(path, []byte(stream+stream), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := streamProviderAttemptCost(stage, adapterAntigravity, modelGeminiFlashLow); err == nil || !strings.Contains(err.Error(), "no single successful terminal") {
		t.Fatalf("duplicated Antigravity terminal accepted: %v", err)
	}
}

func TestRunStudyPricingPreflightFailsFastBeforeExecution(t *testing.T) {
	for _, tc := range []struct {
		model, reasoning, provider, key string
		dryRun                          bool
	}{
		{"codex/gpt-99-missing", "high", adapterCodex, "gpt-99-missing", true},
		{"grok/grok-99-missing", "high", adapterGrok, "grok-99-missing", false},
		{"antigravity/gemini-99-high", "high", adapterAntigravity, "gemini-99-high", true},
	} {
		t.Run(tc.model, func(t *testing.T) {
			root := t.TempDir()
			checks, preparedCalls := stubStudyInfrastructure(t, root)
			checks.preflight = func([]parsedSelection) error {
				t.Fatal("preflight ran before pricing validation")
				return nil
			}
			writeBareStudy(t, root, tc.model, tc.reasoning)
			exec := &studyWorkflowExecutor{}
			_, err := checks.runStudy(t.Context(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), DryRun: tc.dryRun}, exec)
			require.Error(t, err)
			require.ErrorContains(t, err, `"Bare"`)
			require.ErrorContains(t, err, tc.provider)
			require.ErrorContains(t, err, tc.key)
			require.Zero(t, *preparedCalls)
			require.Empty(t, exec.requests())
		})
	}

	t.Run("recovery-only skips pricing preflight", func(t *testing.T) {
		root := t.TempDir()
		checks, preparedCalls := stubStudyInfrastructure(t, root)
		checks.preflight = func([]parsedSelection) error {
			t.Fatal("preflight ran in recovery-only mode")
			return nil
		}
		writeBareStudy(t, root, "codex/gpt-99-missing", "high")
		exec := &studyWorkflowExecutor{}
		_, err := checks.runStudy(t.Context(), StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml"), RecoveryOnly: true}, exec)
		require.ErrorContains(t, err, "recovery-only mode found no retained terminal verifier timeout or complete study to recover")
		require.NotContains(t, err.Error(), "pricing")
		require.Zero(t, *preparedCalls)
		require.Empty(t, exec.requests())
	})

	for _, okCase := range []struct{ model, reasoning string }{
		{"claude/claude-future-9", "high"},
		{"codex/gpt-6.2-sol", "high"},
		{"grok/grok-4.7-build-fast", "high"},
		{"antigravity/gemini-4-neon-xhigh", "xhigh"},
		{"antigravity/claude-opus-5-5-high", "high"},
	} {
		root := t.TempDir()
		writeBareStudy(t, root, okCase.model, okCase.reasoning)
		prepared, err := prepareStudy(StudyOptions{RepoRoot: root, StudyPath: filepath.Join(root, "study.toml")})
		require.NoError(t, err, okCase.model)
		require.NoError(t, validateStudyPricing(prepared), okCase.model)
		prepared.cleanupInputs()
	}
}

func TestPricingRateValidationAndCurrentModels(t *testing.T) {
	table, err := pricing.Load()
	require.NoError(t, err)

	// Spot-check newly added Codex, Grok, and Antigravity rates (short + long context).
	writes := 10000
	_, codexShort, err := table.PriceCodexRequest("fixture", "openai/gpt-6.2-sol", pricing.CodexTokens{
		InputTokens: new(272000), CachedInputTokens: new(100000), CacheWriteInputTokens: &writes, OutputTokens: new(10000),
	})
	require.NoError(t, err)
	require.InDelta(t, (162000*2.00+10000*2.50+100000*0.10+10000*10.00)/1e6, *codexShort, 1e-10)

	_, codexLong, err := table.PriceCodexRequest("fixture", "gpt-6.2-sol", pricing.CodexTokens{
		InputTokens: new(272001), CachedInputTokens: new(100000), CacheWriteInputTokens: &writes, OutputTokens: new(10000),
	})
	require.NoError(t, err)
	require.InDelta(t, (162001*4.00+10000*5.00+100000*0.20+10000*15.00)/1e6, *codexLong, 1e-10)

	in, out, cached, zero := 200001, 10000, 0, 0
	grokLong, err := table.PriceStream("fixture", adapterGrok, "grok-4.7-build-fast", pricing.StreamUsage{
		InputTokens: &in, OutputTokens: &out, CacheReadInputTokens: &cached, CacheCreationTokens: &zero,
	})
	require.NoError(t, err)
	require.InDelta(t, (200001*6.00+10000*18.00)/1e6, grokLong.Minimum, 1e-10)

	agIn, agCached := 100000, 20000
	agShort, err := table.PriceStream("fixture", adapterAntigravity, "gemini-4-neon-xhigh", pricing.StreamUsage{InputIncludesCacheRead: true,
		InputTokens: &agIn, OutputTokens: &out, CacheReadInputTokens: &agCached, CacheCreationTokens: &zero,
	})
	require.NoError(t, err)
	require.InDelta(t, (80000*3.00+20000*0.15+10000*15.00)/1e6, agShort.Minimum, 1e-10)

	// Malformed pricing entries fail at load time (missing short_context key or long_context band).
	missingShortKey := "unit_tokens: 1000000\nproviders:\n" +
		"  codex: {m: {effective_from: 2026-11-29, source_url: https://example.test, reasoning_output: included_in_output, long_context_threshold_tokens: 0, rates: {short_context: {uncached_input_tokens: 1, cache_creation_input_tokens: 1, cache_read_input_tokens: 0.1}}}}\n" +
		"  grok: &valid {m: {effective_from: 2026-11-29, source_url: https://example.test, reasoning_output: included_in_output, long_context_threshold_tokens: 0, rates: {short_context: {uncached_input_tokens: 1, cache_creation_input_tokens: 1, cache_read_input_tokens: 0.1, output_tokens: 2}}}}\n" +
		"  antigravity: *valid\n" +
		"  muse: *valid\n"
	_, err = pricing.Parse([]byte(strings.TrimSuffix(missingShortKey, "  muse: *valid\n")))
	require.ErrorContains(t, err, "embedded API pricing is incomplete")

	_, err = pricing.Parse([]byte(missingShortKey))
	require.ErrorContains(t, err, "incomplete short_context rates")

	missingLongBand := strings.Replace(missingShortKey, "cache_read_input_tokens: 0.1}}", "cache_read_input_tokens: 0.1, output_tokens: 2}}", 1)
	missingLongBand = strings.Replace(missingLongBand, "long_context_threshold_tokens: 0", "long_context_threshold_tokens: 200000", 1)
	_, err = pricing.Parse([]byte(missingLongBand))
	require.ErrorContains(t, err, "incomplete long_context rates")
}

func TestGrokACPAggregateUsageBoundsContextTier(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider.stdout")
	table, err := pricing.Load()
	require.NoError(t, err)
	long := (299920*4 + 80*.60 + 30*12) / 1e6
	for calls, wantMin := range map[string]float64{
		// One request above the threshold is priced in the long-context band.
		"1": long,
		// A total across several requests may not have crossed it in any one.
		"2": (299920*2 + 80*.30 + 30*6) / 1e6,
	} {
		stream := `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"test","stopReason":"end_turn","_meta":{"usage":{"inputTokens":300000,"cachedReadTokens":80,"cacheCreationTokens":0,"outputTokens":30,"modelCalls":` + calls + `}}}}` + "\n"
		require.NoError(t, os.WriteFile(path, []byte(stream), 0o600))
		_, usage, _, err := parseStreamProviderUsage(path, adapterGrok)
		require.NoError(t, err)
		require.Len(t, usage, 1)
		cost, err := table.PriceStream("fixture", adapterGrok, modelGrok45, usage[0])
		require.NoError(t, err)
		require.InDelta(t, wantMin, cost.Minimum, 1e-12, calls)
		require.InDelta(t, long, cost.Maximum, 1e-12, calls)
	}
}
