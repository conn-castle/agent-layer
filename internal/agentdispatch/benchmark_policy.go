package agentdispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/clients"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/messages"
)

// Benchmark containers pin every dispatch to a locked set of execution targets
// so treatment arms stay comparable. The root-owned CLI gate loads the policy
// from /etc/agent-layer-benchmark-dispatch.json and exports it through this
// variable so CLI and MCP invocations share one Go enforcement path.
const benchmarkPolicyTargetsEnv = "AL_BENCHMARK_DISPATCH_TARGETS"

// benchmarkPolicy is the locked execution target set for benchmark dispatches.
// A zero value means no policy is in force and dispatch behaves normally.
type benchmarkPolicy struct {
	active  bool
	targets []benchmarkPolicyTarget
}

type benchmarkPolicyTarget struct {
	Agent  string `json:"agent"`
	Model  string `json:"model"`
	Effort string `json:"reasoning_effort"`
}

// loadBenchmarkPolicy reads the locked execution targets from the environment.
// A malformed or empty exported value is a benchmark installation defect and
// fails loudly rather than silently permitting arbitrary model overrides.
func loadBenchmarkPolicy(env []string) (benchmarkPolicy, error) {
	encodedTargets, hasTargets := clients.GetEnv(env, benchmarkPolicyTargetsEnv)
	if !hasTargets {
		return benchmarkPolicy{}, nil
	}
	encodedTargets = strings.TrimSpace(encodedTargets)
	var targets []benchmarkPolicyTarget
	if encodedTargets == "" || json.Unmarshal([]byte(encodedTargets), &targets) != nil || len(targets) == 0 {
		return benchmarkPolicy{}, exitError(ExitConfig, "benchmark dispatch target policy must be a non-empty JSON array")
	}
	seen := make(map[benchmarkPolicyTarget]bool, len(targets))
	for i := range targets {
		target := targets[i]
		target.Agent = strings.TrimSpace(target.Agent)
		target.Model = strings.TrimSpace(target.Model)
		target.Effort = strings.TrimSpace(target.Effort)
		if target.Agent == "" || target.Model == "" || target.Effort == "" {
			return benchmarkPolicy{}, exitError(ExitConfig, "benchmark dispatch target policy contains an incomplete target")
		}
		meta, ok := lookupTarget(target.Agent)
		if !ok {
			return benchmarkPolicy{}, exitError(ExitConfig, fmt.Sprintf("benchmark dispatch target policy contains unknown agent %q", target.Agent))
		}
		target.Agent = meta.Name
		if seen[target] {
			return benchmarkPolicy{}, exitError(ExitConfig, "benchmark dispatch target policy contains a duplicate target")
		}
		seen[target] = true
		targets[i] = target
	}
	return benchmarkPolicy{active: true, targets: targets}, nil
}

// buildTargetOptions checks only binary and version compatibility for the
// policy-allowed agents (avoiding full live discovery probes across all
// enabled providers) while preserving real availability and capability fields.
func (p benchmarkPolicy) buildTargetOptions(ctx context.Context, cfg config.Config, lookPath func(string) (string, error), lookup func(string, string) (string, error)) []AgentOption {
	var agents []string
	for _, target := range p.targets {
		if !slices.Contains(agents, target.Agent) {
			agents = append(agents, target.Agent)
		}
	}
	result := make([]AgentOption, len(agents))
	var workers sync.WaitGroup
	for i, agent := range agents {
		workers.Go(func() {
			var models, efforts []string
			for _, target := range p.targets {
				if target.Agent != agent {
					continue
				}
				if !slices.Contains(models, target.Model) {
					models = append(models, target.Model)
				}
				if !slices.Contains(efforts, target.Effort) {
					efforts = append(efforts, target.Effort)
				}
			}
			available, reason := false, "disabled in config"
			var sessionMCP, sessionSkills CapabilityOption
			if targetMeta, ok := lookupTarget(agent); !ok {
				reason = fmt.Sprintf(messages.DispatchUnknownTargetFmt, agent)
			} else {
				sessionMCP = sessionMCPServersCapability(targetMeta)
				sessionSkills = sessionSkillsCapability(targetMeta)
				if targetEnabled(cfg, targetMeta.Name) {
					_, available, reason = discoverTarget(ctx, targetMeta, lookPath, lookup)
				}
			}
			modelMeta := agentoptions.Resolve(cfg, agent, agentoptions.KindModel, agentoptions.DiscoveryRequest{Live: false})
			effortMeta := agentoptions.Resolve(cfg, agent, agentoptions.KindReasoningEffort, agentoptions.DiscoveryRequest{Live: false})
			result[i] = AgentOption{
				Agent:             agent,
				Available:         available,
				UnavailableReason: reason,
				Model:             FieldOption{OverrideSupported: modelMeta.OverrideSupported, Configured: models[0], Suggestions: models},
				ReasoningEffort:   FieldOption{OverrideSupported: effortMeta.OverrideSupported, Configured: efforts[0], Suggestions: efforts},
				SessionMCPServers: sessionMCP,
				SessionSkills:     sessionSkills,
				SubscriptionQuota: subscriptionQuotaCapability(agent),
			}
		})
	}
	workers.Wait()
	return result
}

// constrainStart rejects any selection that departs from the locked execution
// target and injects the locked model and effort when they were omitted, so a
// benchmark dispatch records the exact treatment identity.
func (p benchmarkPolicy) constrainStart(agent string, model *string, effort *string) error {
	if !p.active {
		return nil
	}
	var matches []benchmarkPolicyTarget
	for _, target := range p.targets {
		if target.Agent == agent && (*model == "" || target.Model == *model) && (*effort == "" || target.Effort == *effort) {
			matches = append(matches, target)
		}
	}
	if len(matches) != 1 {
		return fmt.Errorf("benchmark dispatch constraint: selection must resolve to exactly one configured target")
	}
	*model = matches[0].Model
	*effort = matches[0].Effort
	return nil
}
