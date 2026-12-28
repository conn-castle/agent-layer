package agentdispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"sync"

	"github.com/conn-castle/agent-layer/internal/agentoptions"
	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/pricing"
	"github.com/conn-castle/agent-layer/internal/providertrust"
	"github.com/conn-castle/agent-layer/internal/quota"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
)

// OptionsResponse describes the agents available for dispatch start.
type OptionsResponse struct {
	ApprovalsMode string        `json:"approvals_mode"`
	Agents        []AgentOption `json:"agents"`
	// Reservations describes CLI reservation features supported by this binary.
	// It is omitted on MCP responses because reservations are CLI-only.
	Reservations *ReservationOptions `json:"reservations,omitempty"`
	// Sandboxes describes the CLI sandbox modes supported on this host. It is
	// omitted on MCP responses because sandbox selection is CLI-only.
	Sandboxes *SandboxOptions `json:"sandboxes,omitempty"`
	// Server is present only on MCP responses, describing the long-lived process.
	Server *ServerCode `json:"server,omitempty"`
}

// SandboxOptions describes the CLI sandbox modes supported on this host.
type SandboxOptions struct {
	Host     CapabilityOption `json:"host"`
	Isolated CapabilityOption `json:"isolated"`
}

// ReservationOptions describes the CLI reservation modes supported by this binary.
type ReservationOptions struct {
	Start    bool `json:"start"`
	Continue bool `json:"continue"`
}

// ServerCode identifies the code serving MCP requests, independently of providers.
type ServerCode struct {
	Version     string           `json:"version"`
	SHA256      string           `json:"sha256"`
	Snapshot    bool             `json:"snapshot"`
	Development *DevelopmentCode `json:"development,omitempty"`
}

// DevelopmentCode reports whether the selected executable's file identity changed since startup.
type DevelopmentCode struct {
	Executable string `json:"executable"`
	Replaced   bool   `json:"replaced"`
	Notice     string `json:"notice,omitempty"`
}

// CapabilityOption reports whether an agent supports an optional dispatch capability.
type CapabilityOption struct {
	Supported bool   `json:"supported"`
	Reason    string `json:"reason,omitempty"`
}

// ReadinessOption describes a prerequisite and how to satisfy it.
type ReadinessOption struct {
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
	Fix    string `json:"fix,omitempty"`
}

// IsolatedCapabilities reports per-provider isolated lifecycle support derived
// from pinned isolated provider releases rather than host CLI versions.
type IsolatedCapabilities struct {
	Continue CapabilityOption `json:"continue"`
	Fork     CapabilityOption `json:"fork"`
}

// AgentOption describes one selectable provider and its optional overrides.
type AgentOption struct {
	Fork              CapabilityOption     `json:"fork"`
	Isolated          IsolatedCapabilities `json:"isolated"`
	Agent             string               `json:"agent"`
	Available         bool                 `json:"available"`
	UnavailableReason string               `json:"unavailable_reason,omitempty"`
	Model             FieldOption          `json:"model"`
	ReasoningEffort   FieldOption          `json:"reasoning_effort"`
	SessionMCPServers CapabilityOption     `json:"session_mcp_servers"`
	SessionSkills     CapabilityOption     `json:"session_skills"`
	SubscriptionQuota CapabilityOption     `json:"subscription_quota"`
	Pricing           PricingOption        `json:"pricing"`
	// LinkedWorktreeTrust is present only for enabled Codex.
	LinkedWorktreeTrust *ReadinessOption `json:"linked_worktree_trust,omitempty"`
}

// CostUnavailable is used only in options when neither cost source is available.
const CostUnavailable CostKind = "unavailable"

// PricingOption describes cost coverage independently of model discovery.
type PricingOption struct {
	Kind             CostKind `json:"kind"`
	ProviderReported bool     `json:"provider_reported"`
	Models           []string `json:"models"`
	Reason           string   `json:"reason,omitempty"`
}

func pricingOption(agent string) PricingOption {
	option := PricingOption{
		ProviderReported: agent == AgentClaude || agent == AgentGrok,
		Models:           []string{},
	}
	table, err := pricing.Load()
	models := table.Providers[agent]
	switch {
	case len(models) > 0:
		option.Kind = CostEstimatedAPIEquivalent
		option.Models = slices.Sorted(maps.Keys(models))
	case option.ProviderReported:
		option.Kind = CostProviderReported
	default:
		option.Kind = CostUnavailable
		option.Reason = "No provider-reported cost or embedded model prices."
	}
	if err != nil {
		option.Reason = err.Error()
	}
	return option
}

// FieldOption describes an optional start override.
type FieldOption struct {
	OverrideSupported bool     `json:"supported"`
	Configured        string   `json:"configured"`
	Suggestions       []string `json:"suggestions"`
	AllowCustom       bool     `json:"allow_custom"`
	Source            string   `json:"source,omitempty"`
	DiscoveryError    string   `json:"discovery_error,omitempty"`
}

// buildOptions loads strict project config and reports valid start selections.
func buildOptions(req OptionsRequest) (*OptionsResponse, error) {
	root := req.Root
	if root == "" {
		return nil, exitError(ExitConfig, "repository root is required")
	}
	env := req.Env
	if env == nil {
		env = os.Environ()
	}
	lookPath := req.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	ctx := req.Context
	if ctx == nil {
		ctx = context.Background()
	}
	workspaceRoot := effectiveWorkspaceRoot(root, req.WorkspaceRoot)
	project, err := config.LoadProjectConfigForWorkspace(root, workspaceRoot)
	if err != nil {
		return nil, exitError(ExitConfig, err.Error())
	}
	policy, err := loadBenchmarkPolicy(env)
	if err != nil {
		return nil, err
	}
	versionLookup := req.VersionLookup
	var isolated CapabilityOption
	var sandboxProbe sync.WaitGroup
	if !req.fromMCP {
		sandboxProbe.Go(func() { isolated = probeIsolatedSandbox(ctx, env) })
	}
	var agents []AgentOption
	if policy.active {
		agents = policy.buildTargetOptions(ctx, project.Config, lookPath, versionLookup)
	} else {
		agents = buildTargetOptions(
			project.Config,
			agentoptions.DiscoveryRequest{Context: ctx, Project: project, Env: env, LookPath: lookPath, Live: !req.NoLiveModels, Cleanup: req.Cleanup},
			versionLookup,
		)
	}
	for i, agent := range agents {
		if agent.Agent == AgentCodex && targetEnabled(project.Config, AgentCodex) {
			prereq := providertrust.CheckLinkedWorktreeCodexTrust(project, env, alsync.IsLinkedWorktreeSynced)
			agents[i].LinkedWorktreeTrust = &ReadinessOption{Ready: prereq == nil, Reason: prereq.Message(), Fix: prereq.Fix()}
		}
	}
	options := &OptionsResponse{
		ApprovalsMode: project.Config.Approvals.Mode,
		Agents:        agents,
	}
	sandboxProbe.Wait()
	if !req.fromMCP {
		options.Reservations = &ReservationOptions{Start: true, Continue: true}
		options.Sandboxes = &SandboxOptions{Host: CapabilityOption{Supported: true}, Isolated: isolated}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return options, nil
}

// WriteOptions renders the discovery contract as one JSON object.
func WriteOptions(req OptionsRequest) error {
	stdout := writerOrDiscard(req.Stdout)
	options, err := buildOptions(req)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(options)
}

func buildTargetOptions(cfg config.Config, discovery agentoptions.DiscoveryRequest, lookup func(string, string) (string, error)) []AgentOption {
	if discovery.Context == nil {
		discovery.Context = context.Background()
	}
	targets := targetRegistry()
	result := make([]AgentOption, len(targets))
	var workers sync.WaitGroup
	for i, target := range targets {
		workers.Go(func() {
			fieldDiscovery := discovery
			if target.Name == AgentClaude && discovery.Cleanup == nil {
				// This caller also waits out Claude's shutdown grace, so its
				// version check and lookup share one deadline to bound the total.
				ctx, cancel := context.WithTimeout(discovery.Context, agentoptions.DiscoveryTimeout)
				defer cancel()
				fieldDiscovery.Context = ctx
			}
			resolvedPath, installed, available, reason := "", "", false, "disabled in config"
			if targetEnabled(cfg, target.Name) {
				resolvedPath, installed, available, reason = discoverTarget(fieldDiscovery.Context, target, discovery.LookPath, lookup)
			}
			if !available {
				fieldDiscovery.Live = false
			} else {
				fieldDiscovery.LookPath = func(binary string) (string, error) {
					if binary == target.Binary {
						return resolvedPath, nil
					}
					return discovery.LookPath(binary)
				}
			}
			result[i] = AgentOption{
				Agent:             target.Name,
				Fork:              forkCapability(target.Name, installed),
				Isolated:          isolatedCapabilities(target.Name),
				Available:         available,
				UnavailableReason: reason,
				Model:             fieldOptionWithDiscovery(cfg, target, agentoptions.KindModel, fieldDiscovery),
				ReasoningEffort:   fieldOptionWithDiscovery(cfg, target, agentoptions.KindReasoningEffort, fieldDiscovery),
				SessionMCPServers: sessionMCPServersCapability(target),
				SessionSkills:     sessionSkillsCapability(target),
				SubscriptionQuota: subscriptionQuotaCapability(cfg, target.Name),
				Pricing:           pricingOption(target.Name),
			}
		})
	}
	workers.Wait()
	return result
}

// discoverTarget reports an enabled target's resolved binary path, version, availability,
// and unavailable reason.
func discoverTarget(ctx context.Context, target targetMeta, lookPath func(string) (string, error), lookup func(string, string) (string, error)) (string, string, bool, string) {
	path, err := lookPath(target.Binary)
	if errors.Is(err, exec.ErrDot) {
		return "", "", false, relativeProviderReason(target.Binary, path)
	}
	if err != nil {
		return "", "", false, fmt.Sprintf("`%s` not found on PATH", target.Binary)
	}
	if lookup == nil {
		lookup = func(path, agent string) (string, error) {
			return providerVersionWithContext(ctx, path, agent)
		}
	}
	installed, err := lookup(path, target.Name)
	if err == nil {
		if _, err = providerVersionCompatibility(target.Name, installed); err == nil {
			return path, installed, true, ""
		}
		if installed != "" {
			return path, "", false, "unsupported provider version; install " + supportedProviderVersions[target.Name]
		}
	}
	return path, "", false, "provider version could not be verified"
}

func fieldOptionWithDiscovery(cfg config.Config, target targetMeta, kind agentoptions.Kind, discovery agentoptions.DiscoveryRequest) FieldOption {
	resolved := agentoptions.Resolve(cfg, target.Name, kind, discovery)
	return FieldOption{OverrideSupported: resolved.OverrideSupported, Configured: resolved.Configured, Suggestions: resolved.Suggestions, AllowCustom: resolved.AllowCustom, Source: resolved.Source, DiscoveryError: resolved.DiscoveryError}
}

func sessionMCPServersCapability(target targetMeta) CapabilityOption {
	return CapabilityOption{
		Supported: target.SessionMCPServersSupported,
		Reason:    target.SessionMCPServersReason,
	}
}

func sessionSkillsCapability(target targetMeta) CapabilityOption {
	return CapabilityOption{
		Supported: target.SessionSkillsSupported,
		Reason:    target.SessionSkillsReason,
	}
}

func subscriptionQuotaCapability(cfg config.Config, agent string) CapabilityOption {
	if config.UsesAPIKeyAuth(cfg, agent) {
		return CapabilityOption{Reason: fmt.Sprintf("agent is configured with auth_method = %q", config.AuthMethodAPIKey)}
	}
	if quota.Supported(agent) {
		return CapabilityOption{Supported: true}
	}
	return CapabilityOption{Reason: "subscription quota is unavailable for this provider"}
}
