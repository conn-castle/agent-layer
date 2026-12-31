package agentdispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/pricing"
)

func TestOptionsCancellationStopsVersionProbes(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binary := filepath.Join(t.TempDir(), "slow-provider")
	writeExecutable(t, binary, "#!/bin/sh\nexec sleep 30\n")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	options, err := BuildOptions(OptionsRequest{
		Root: root, Context: ctx, Env: []string{},
		LookPath: func(string) (string, error) { return binary, nil },
	})
	if !errors.Is(err, context.DeadlineExceeded) || options != nil {
		t.Fatalf("cancelled options request returned options=%+v err=%v", options, err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("version probes outlived request cancellation: %v", elapsed)
	}
}

func TestOptionsExposeSelectionFactsAndQuotaCapability(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	options, err := BuildOptions(OptionsRequest{
		Root: root,
		Env:  []string{},
		LookPath: func(name string) (string, error) {
			if name == "claude" {
				return "/mock/claude", nil
			}
			return "", exec.ErrNotFound
		},
		VersionLookup: supportedVersionsLookup,
	})
	if err != nil {
		t.Fatalf("BuildOptions: %v", err)
	}
	for _, target := range options.Agents {
		if !target.Available && (target.Fork.Supported || target.Fork.Reason == "") {
			t.Errorf("unavailable provider should explain why it cannot fork: %+v", target)
		}
		if !target.SubscriptionQuota.Supported {
			t.Errorf("quota capability missing from %s", target.Agent)
		}
	}
	raw, err := json.Marshal(options)
	if err != nil {
		t.Fatalf("marshal options: %v", err)
	}
	for _, legacy := range []string{"caller", "random", "capabilities", "fresh", "resume", "inspect", "dispatch_capable", "streaming"} {
		if bytes.Contains(raw, []byte(legacy)) {
			t.Fatalf("v1 field %q leaked into options: %s", legacy, raw)
		}
	}
	if !bytes.Contains(raw, []byte(`"available"`)) || !bytes.Contains(raw, []byte(`"reasoning_effort"`)) || !bytes.Contains(raw, []byte(`"subscription_quota":{"supported":true}`)) {
		t.Fatalf("selection facts absent: %s", raw)
	}
}

func TestOptionsReportExactUnsupportedInstalledVersion(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binary := filepath.Join(t.TempDir(), "claude")
	writeExecutable(t, binary, "#!/bin/sh\necho 1.0.0\n")
	options, err := BuildOptions(OptionsRequest{
		Root: root,
		Env:  []string{},
		LookPath: func(name string) (string, error) {
			if name == "claude" {
				return binary, nil
			}
			return "", exec.ErrNotFound
		},
	})
	if err != nil {
		t.Fatalf("BuildOptions: %v", err)
	}
	for _, target := range options.Agents {
		if target.Agent != AgentClaude {
			continue
		}
		want := "unsupported provider version; install " + supportedProviderVersions[AgentClaude]
		if target.Available || target.UnavailableReason != want {
			t.Fatalf("availability = %#v", target)
		}
		return
	}
	t.Fatal("claude target missing from options")
}

func TestOptionsReportUnavailableProviderReasons(t *testing.T) {
	const unverified = "provider version could not be verified"
	found := func(string) (string, error) { return "/mock/codex", nil }
	unexpectedLookup := func(string, string) (string, error) {
		t.Error("version lookup called without a provider binary")
		return "", nil
	}
	for _, tc := range []struct {
		name     string
		lookPath func(string) (string, error)
		lookup   func(string, string) (string, error)
		want     string
	}{
		{"missing binary", func(string) (string, error) { return "", exec.ErrNotFound }, unexpectedLookup, "`codex` not found on PATH"},
		{"relative PATH entry", func(string) (string, error) { return "bin/codex", &exec.Error{Name: "codex", Err: exec.ErrDot} }, unexpectedLookup, "the first `codex` found (\"bin/codex\") is relative to the current directory, which is refused; remove the relative or empty PATH entry that matched it, or put an absolute directory containing the intended `codex` earlier on the PATH of the process that starts Agent Layer"},
		{"version error", found, func(string, string) (string, error) { return "1.0.0", errors.New("probe failed") }, unverified},
		{"empty version", found, func(string, string) (string, error) { return "", nil }, unverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := buildTargetOptions(dispatchTestConfig(AgentCodex), agentoptions.DiscoveryRequest{LookPath: tc.lookPath}, tc.lookup)
			for _, option := range options {
				if option.Agent != AgentCodex {
					continue
				}
				if option.Available || option.UnavailableReason != tc.want {
					t.Fatalf("availability = %#v, want reason %q", option, tc.want)
				}
				return
			}
			t.Fatal("codex target missing from options")
		})
	}
}

func TestNewerProviderVersionsRemainDispatchable(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	parts := strings.Split(supportedProviderVersions[AgentCodex], ".")
	patch, err := strconv.Atoi(parts[2])
	if err != nil {
		t.Fatalf("parse supported codex patch version: %v", err)
	}
	newerVersion := fmt.Sprintf("%s.%s.%d", parts[0], parts[1], patch+2)
	newerLookup := func(_ string, agent string) (string, error) {
		if agent == AgentCodex {
			return newerVersion, nil
		}
		return supportedProviderVersions[agent], nil
	}
	options, err := BuildOptions(OptionsRequest{
		Root:          root,
		Env:           []string{},
		LookPath:      alwaysFound,
		VersionLookup: newerLookup,
	})
	if err != nil {
		t.Fatalf("BuildOptions: %v", err)
	}
	found := false
	for _, target := range options.Agents {
		if target.Agent != AgentCodex {
			continue
		}
		found = true
		if !target.Available || target.UnavailableReason != "" {
			t.Fatalf("newer-than-tested provider version must stay available: %#v", target)
		}
	}
	if !found {
		t.Fatal("codex target missing from options")
	}
	version, err := requireSupportedVersion("/mock/codex", AgentCodex, newerLookup)
	if err != nil {
		t.Fatalf("dispatch gate rejected newer-than-tested provider version: %v", err)
	}
	if version != newerVersion {
		t.Fatalf("dispatch gate version = %q, want %q", version, newerVersion)
	}
	if _, err := requireSupportedVersion("/mock/codex", AgentCodex, func(string, string) (string, error) { return "0.0.1", nil }); err == nil {
		t.Fatal("dispatch gate accepted an older-than-tested provider version")
	}
	_, err = requireSupportedVersion("/mock/codex", AgentCodex, func(string, string) (string, error) { return "0.144", nil })
	requireDispatchExitCode(t, err, ExitUnavailable)
}

func TestNewerProviderVersionDispatchWarnsOnStderrOnly(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	binDir := t.TempDir()
	writeDispatchStub(t, binDir, "codex", `printf '{"type":"item.completed","item":{"type":"agent_message","text":"done"}}\n'`)
	newerVersion := "999.0.0"
	var stdout, stderr bytes.Buffer
	err := executeFreshDispatch(dispatchExecRequest{
		Root:          root,
		Agent:         AgentCodex,
		Prompt:        "Review",
		Stdout:        &stdout,
		Stderr:        &stderr,
		Env:           []string{"PATH=" + testPath(binDir), "AL_TEST_LOG=" + filepath.Join(t.TempDir(), "codex.log")},
		LookPath:      mockLookPath(binDir),
		VersionLookup: func(string, string) (string, error) { return newerVersion, nil },
	})
	if err != nil {
		t.Fatalf("dispatch to a newer-than-tested provider version must be attempted: %v", err)
	}
	if !strings.Contains(stderr.String(), newerVersion) || !strings.Contains(stderr.String(), supportedProviderVersions[AgentCodex]) {
		t.Fatalf("stderr must carry the compatibility warning with both versions, got %q", stderr.String())
	}
	if strings.Contains(stdout.String(), "warning") {
		t.Fatalf("compatibility warning leaked into the final-answer stdout: %q", stdout.String())
	}
}

func TestBuildOptionsResolvesEachProviderBinaryOnce(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	replaceDispatchConfigText(t, root, "[agents.grok]\nenabled = false", "[agents.grok]\nenabled = true")
	replaceDispatchConfigText(t, root, "[agents.muse]\nenabled = false", "[agents.muse]\nenabled = true")
	lookups := map[string]int{}
	var mu sync.Mutex
	_, err := BuildOptions(OptionsRequest{
		Root: root,
		Env:  []string{},
		LookPath: func(binary string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			lookups[binary]++
			return "/mock/" + binary, nil
		},
		VersionLookup: func(_ string, agent string) (string, error) {
			return supportedProviderVersions[agent], nil
		},
	})
	if err != nil {
		t.Fatalf("BuildOptions: %v", err)
	}
	for _, target := range targetRegistry() {
		binary := target.Binary
		if lookups[binary] != 1 {
			t.Fatalf("LookPath(%q) calls = %d, want 1", binary, lookups[binary])
		}
	}
}

func TestOptionsVersionQueriesRunConcurrently(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	writeExecutable(t, filepath.Join(root, "docker"), "#!/bin/sh\n: > \"$0.probed\"\nexit 1\n")
	t.Setenv("PATH", testPath(root))
	replaceDispatchConfigText(t, root, "[agents.grok]\nenabled = false", "[agents.grok]\nenabled = true")
	started := make(chan string, 4)
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := BuildOptions(OptionsRequest{Root: root, Env: []string{"AL_NO_NETWORK=1"}, LookPath: alwaysFound,
			VersionLookup: func(_ string, agent string) (string, error) {
				started <- agent
				<-release
				return supportedProviderVersions[agent], nil
			}})
		done <- err
	}()
	for range 4 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			close(release)
			<-done
			t.Fatal("provider version queries were serialized")
		}
	}
	t.Run("sandbox", func(t *testing.T) { waitForTestPath(t, filepath.Join(root, "docker.probed")) })
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestOptionsSkipsDisabledProviderQueries(t *testing.T) {
	options := buildTargetOptions(dispatchTestConfig(AgentCodex), agentoptions.DiscoveryRequest{Live: true,
		LookPath: func(binary string) (string, error) {
			if binary != AgentCodex {
				t.Errorf("queried disabled provider %s", binary)
			}
			return "", os.ErrNotExist
		}}, nil)
	for _, option := range options {
		if option.Agent != AgentCodex && (option.Available || option.UnavailableReason != "disabled in config" || option.Model.Source != "not_requested" || len(option.Model.Suggestions) != 0) {
			t.Errorf("unexpected disabled provider metadata: %+v", option)
		}
	}
}

func TestStartRejectsUnknownTarget(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	err := Start(StartOptions{Root: root, Agent: "unknown", Prompt: "Review", Env: []string{}, LookPath: alwaysFound})
	requireDispatchExitCode(t, err, ExitUsage)
}

func TestStartPreflightStopsBeforeWorkerLaunch(t *testing.T) {
	root := writeDispatchRepo(t, dispatchRepoConfig{})
	launcher := refuseWorkerLaunch(t, "preflight failure launched a worker")
	err := Start(StartOptions{
		Root: root, Agent: AgentCodex, Prompt: "Review",
		Env: []string{"PATH=/missing"}, LookPath: func(string) (string, error) { return "", exec.ErrNotFound },
		launchWorker: launcher,
	})
	requireDispatchExitCode(t, err, ExitUnavailable)

	err = Start(StartOptions{
		Root: root, Agent: AgentAntigravity, ReasoningEffort: "high", Prompt: "Review",
		Env: []string{"PATH=/missing"}, LookPath: alwaysFound, launchWorker: launcher,
	})
	requireDispatchExitCode(t, err, ExitUsage)

	err = Start(StartOptions{
		Root: root, Agent: AgentAntigravity, Model: "gemini-3.5-flash-low", ReasoningEffort: "high", Prompt: "Review",
		Env: []string{"PATH=/missing"}, LookPath: alwaysFound, launchWorker: launcher,
	})
	requireDispatchExitCode(t, err, ExitUsage)

	err = Start(StartOptions{
		Root: root, Agent: AgentAntigravity, Model: "gemini-3.5-flash-low", ReasoningEffort: "low", Prompt: "Review",
		Env: []string{"PATH=/missing"}, LookPath: alwaysFound, launchWorker: launcher,
	})
	requireDispatchExitCode(t, err, ExitUnavailable)

	disableAgentInDispatchConfig(t, root, AgentCodex)
	err = Start(StartOptions{Root: root, Agent: AgentCodex, Prompt: "Review", Env: []string{}, LookPath: alwaysFound, launchWorker: launcher})
	requireDispatchExitCode(t, err, ExitConfig)
}

func TestFieldOptionsRejectUnknownTarget(t *testing.T) {
	option := fieldOptionWithDiscovery(dispatchTestConfig(AgentCodex), targetMeta{Name: "unknown"}, agentoptions.KindModel, agentoptions.DiscoveryRequest{})
	if option.OverrideSupported || option.AllowCustom || len(option.Suggestions) != 0 {
		t.Fatalf("unknown target option = %#v", option)
	}
	_, err := BuildOptions(OptionsRequest{Root: ""})
	requireDispatchExitCode(t, err, ExitConfig)
}

func checkOptionsPricing(t *testing.T, agents []AgentOption) {
	t.Helper()
	table, err := pricing.Load()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]CostKind{
		AgentClaude:      CostProviderReported,
		AgentMuse:        CostEstimatedAPIEquivalent,
		AgentCodex:       CostEstimatedAPIEquivalent,
		AgentAntigravity: CostEstimatedAPIEquivalent,
		AgentGrok:        CostEstimatedAPIEquivalent,
	}
	for _, agent := range agents {
		got := agent.Pricing
		kind, ok := want[agent.Agent]
		if !ok || got.Kind != kind || got.Models == nil || got.Reason != "" {
			t.Fatalf("%s pricing = %+v, want %q", agent.Agent, got, kind)
		}
		if got.ProviderReported != (agent.Agent == AgentClaude || agent.Agent == AgentGrok) {
			t.Errorf("%s pricing.provider_reported = %t", agent.Agent, got.ProviderReported)
		}
		delete(want, agent.Agent)
		if !slices.Equal(got.Models, slices.Sorted(maps.Keys(table.Providers[agent.Agent]))) {
			t.Fatalf("%s priced models = %v, want all table keys in order", agent.Agent, got.Models)
		}
		if agent.Agent == AgentMuse && !slices.Equal(got.Models, []string{
			"muse-ember-1.0", "muse-ember-1.1", "muse-spark-1.1", "muse-spark-1.2", "muse-spark-1.3", "muse-wonder-1.0",
		}) {
			t.Errorf("unexpected Muse pricing coverage: %v", got.Models)
		}
		if agent.Agent == AgentCodex && !slices.Contains(got.Models, "gpt-6.3-astra") {
			t.Error("missing canonical Codex price for gpt-6.3-astra")
		}
	}
	if len(want) != 0 {
		t.Errorf("missing providers: %v", want)
	}
}

// TestBenchmarkPolicyEnforcedInBuildOptionsAndStart proves AL_BENCHMARK_DISPATCH_TARGETS
// enforces real availability, preserves CLI capabilities, rejects malformed policies,
// and constrains both direct and reservation-backed Start calls (including normalized
// agent names and default injection).
func TestBenchmarkPolicyEnforcedInBuildOptionsAndStart(t *testing.T) {
	for _, raw := range []string{"", "not-json", "[]", `[{"agent":"codex","model":"m"}]`, `[{"agent":"unknown-agent","model":"m","reasoning_effort":"low"}]`} {
		if _, err := loadBenchmarkPolicy([]string{config.EnvBenchmarkDispatchTargets + "=" + raw}); err == nil {
			t.Fatalf("expected error for malformed policy %q", raw)
		} else {
			requireDispatchExitCode(t, err, ExitConfig)
		}
	}

	root := writeDispatchRepo(t, dispatchRepoConfig{})
	policyEnv := []string{
		config.EnvBenchmarkDispatchTargets + `=[{"agent":" codex ","model":" gpt-luna ","reasoning_effort":" high "},{"agent":"antigravity","model":"gemini-locked","reasoning_effort":"low"}]`,
	}
	var lookedUpMu sync.Mutex
	var lookedUp []string
	opts, err := BuildOptions(OptionsRequest{
		Root: root,
		Env:  policyEnv,
		LookPath: func(binary string) (string, error) {
			lookedUpMu.Lock()
			lookedUp = append(lookedUp, binary)
			lookedUpMu.Unlock()
			if binary == "codex" {
				return "/usr/bin/codex", nil
			}
			return "", errors.New("missing")
		},
		VersionLookup: supportedVersionsLookup,
	})
	if err != nil {
		t.Fatalf("BuildOptions: %v", err)
	}
	if opts.Reservations == nil || !opts.Reservations.Start || !opts.Reservations.Continue {
		t.Fatalf("CLI BuildOptions missing reservations: %#v", opts.Reservations)
	}
	if len(opts.Agents) != 2 || !opts.Agents[0].Available || opts.Agents[1].Available || opts.Agents[1].UnavailableReason == "" {
		t.Fatalf("BuildOptions real availability mismatch: %#v", opts.Agents)
	}
	if !opts.Agents[0].Model.OverrideSupported || !opts.Agents[0].ReasoningEffort.OverrideSupported ||
		!opts.Agents[1].Model.OverrideSupported || opts.Agents[1].ReasoningEffort.OverrideSupported {
		t.Fatalf("BuildOptions override support mismatch: %#v", opts.Agents)
	}
	table, err := pricing.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range opts.Agents {
		want := slices.Sorted(maps.Keys(table.Providers[agent.Agent]))
		if len(agent.Model.Suggestions) != 1 || agent.Pricing.Kind != CostEstimatedAPIEquivalent || !slices.Equal(agent.Pricing.Models, want) {
			t.Fatalf("locked %s suggestions = %v, pricing = %+v, want full table %v", agent.Agent, agent.Model.Suggestions, agent.Pricing, want)
		}
	}
	if slices.Contains(lookedUp, "grok") || slices.Contains(lookedUp, "claude") {
		t.Fatalf("BuildOptions probed non-policy binaries: %v", lookedUp)
	}

	singleTargetEnv := []string{
		config.EnvBenchmarkDispatchTargets + `=[{"agent":"codex","model":"gpt-locked","reasoning_effort":"high"}]`,
	}
	reserved := mustReserve(t, ReserveOptions{Root: root, Env: []string{}})
	launcher := fakeWorkerLauncher(nil)
	// Disallowed target under benchmark policy fails immediately before opening PromptFile.
	err = Start(StartOptions{
		Root: root, WorkDir: root, Agent: "claude", PromptFile: filepath.Join(root, "does-not-exist.txt"),
		Env: singleTargetEnv, LookPath: alwaysFound,
	})
	requireDispatchExitCode(t, err, ExitUsage)
	if !strings.Contains(err.Error(), "benchmark dispatch constraint") {
		t.Fatalf("disallowed target with missing prompt file returned %v, want benchmark dispatch constraint", err)
	}

	// Off-target model on a reservation is rejected before launching.
	err = Start(StartOptions{
		Root: root, WorkDir: root, Agent: "CODEX", Model: "other", Prompt: "hi",
		Reservation: &reserved.Handle, Env: singleTargetEnv, LookPath: alwaysFound,
		VersionLookup: supportedVersionsLookup,
		launchWorker:  launcher,
	})
	requireDispatchExitCode(t, err, ExitUsage)

	// Normalized uppercase agent with omitted model/effort injects locked defaults into the reserved session.
	var startBuf bytes.Buffer
	err = Start(StartOptions{
		Root: root, WorkDir: root, Agent: "CODEX", Prompt: "hi",
		Reservation: &reserved.Handle, Stdout: &startBuf, Env: singleTargetEnv, LookPath: alwaysFound,
		VersionLookup: supportedVersionsLookup,
		launchWorker:  launcher,
	})
	if err != nil {
		t.Fatalf("Start reservation under policy: %v", err)
	}
	session := mustLoadSession(t, root, reserved.Handle)
	if session.Model != "gpt-locked" || session.ReasoningEffort != "high" {
		t.Fatalf("injected reservation defaults = %q/%q, want gpt-locked/high", session.Model, session.ReasoningEffort)
	}
}
