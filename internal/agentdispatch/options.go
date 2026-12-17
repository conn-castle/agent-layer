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
	"github.com/conn-castle/agent-layer/internal/quota"
	alsync "github.com/conn-castle/agent-layer/internal/sync"
)

// OptionsResponse describes the agents and effective skills that may be
// selected by dispatch start.
type OptionsResponse struct {
	Agents []AgentOption `json:"agents"`
	Skills []SkillOption `json:"skills"`
	// Reservations describes CLI reservation features supported by this binary.
	// It is omitted on MCP responses because reservations are CLI-only.
	Reservations *ReservationOptions `json:"reservations,omitempty"`
	// Server is present only on MCP responses, describing the long-lived process.
	Server *ServerCode `json:"server,omitempty"`
}

// SkillOption describes one effective skill available to dispatch start
// (including --skill and --allow-skill) along with its scope and source origin.
type SkillOption struct {
	Name   string `json:"name"`
	Scope  string `json:"scope"`
	Source string `json:"source"`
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

// AgentOption describes one selectable provider and its optional overrides.
type AgentOption struct {
	Agent             string           `json:"agent"`
	Available         bool             `json:"available"`
	UnavailableReason string           `json:"unavailable_reason,omitempty"`
	Model             FieldOption      `json:"model"`
	ReasoningEffort   FieldOption      `json:"reasoning_effort"`
	SessionMCPServers CapabilityOption `json:"session_mcp_servers"`
	SessionSkills     CapabilityOption `json:"session_skills"`
	SubscriptionQuota CapabilityOption `json:"subscription_quota"`
	Pricing           PricingOption    `json:"pricing"`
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

// BuildOptions loads strict project config and reports valid start selections.
func BuildOptions(req OptionsRequest) (*OptionsResponse, error) {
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
	policy, err := loadBenchmarkPolicy(env)
	if err != nil {
		return nil, err
	}
	loadEnv := env
	if policy.active {
		loadEnv = append(slices.Clone(env), config.EnvNoUserConfig+"=1")
	}
	workspaceRoot := effectiveWorkspaceRoot(root, req.WorkspaceRoot)
	project, err := alsync.LoadLockedSourcesForWorkspaceWithEnv(ctx, alsync.RealSystem{}, root, workspaceRoot, loadEnv)
	if err != nil {
		return nil, exitError(ExitConfig, err.Error())
	}
	versionLookup := req.VersionLookup
	var agents []AgentOption
	if policy.active {
		agents = policy.buildTargetOptions(ctx, project.Config, lookPath, versionLookup)
	} else {
		agents = buildTargetOptions(
			project.Config,
			agentoptions.DiscoveryRequest{Context: ctx, Project: project, Env: env, LookPath: lookPath, Live: true, Cleanup: req.Cleanup},
			versionLookup,
		)
	}
	options := &OptionsResponse{
		Agents:       agents,
		Skills:       buildSkillOptions(project.Skills),
		Reservations: &ReservationOptions{Start: true, Continue: true},
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return options, nil
}

func buildSkillOptions(skills []config.Skill) []SkillOption {
	out := make([]SkillOption, 0, len(skills))
	for _, skill := range skills {
		source := "local"
		if skill.Imported {
			source = "imported"
		}
		out = append(out, SkillOption{
			Name:   skill.Name,
			Scope:  string(skill.EffectiveScope()),
			Source: source,
		})
	}
	slices.SortFunc(out, func(a, b SkillOption) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	return out
}

// WriteOptions renders the discovery contract as one JSON object.
func WriteOptions(req OptionsRequest) error {
	stdout := writerOrDiscard(req.Stdout)
	options, err := BuildOptions(req)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(options)
}

func buildTargetOptions(cfg config.Config, discovery agentoptions.DiscoveryRequest, lookup func(string, string) (string, error)) []AgentOption {
	targets := targetRegistry()
	result := make([]AgentOption, len(targets))
	var workers sync.WaitGroup
	for i, target := range targets {
		workers.Go(func() {
			resolvedPath, available, reason := "", false, "disabled in config"
			if targetEnabled(cfg, target.Name) {
				resolvedPath, available, reason = discoverTarget(discovery.Context, target, discovery.LookPath, lookup)
			}
			fieldDiscovery := discovery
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
				Available:         available,
				UnavailableReason: reason,
				Model:             fieldOptionWithDiscovery(cfg, target, agentoptions.KindModel, fieldDiscovery),
				ReasoningEffort:   fieldOptionWithDiscovery(cfg, target, agentoptions.KindReasoningEffort, fieldDiscovery),
				SessionMCPServers: sessionMCPServersCapability(target),
				SessionSkills:     sessionSkillsCapability(target),
				SubscriptionQuota: subscriptionQuotaCapability(target.Name),
				Pricing:           pricingOption(target.Name),
			}
		})
	}
	workers.Wait()
	return result
}

// discoverTarget reports an enabled target's resolved binary path, availability,
// and unavailable reason.
func discoverTarget(ctx context.Context, target targetMeta, lookPath func(string) (string, error), lookup func(string, string) (string, error)) (string, bool, string) {
	path, err := lookPath(target.Binary)
	if errors.Is(err, exec.ErrDot) {
		return "", false, relativeProviderReason(target.Binary, path)
	}
	if err != nil {
		return "", false, fmt.Sprintf("`%s` not found on PATH", target.Binary)
	}
	if lookup == nil {
		if ctx == nil {
			ctx = context.Background()
		}
		lookup = func(path, agent string) (string, error) {
			return providerVersionWithContext(ctx, path, agent)
		}
	}
	installed, err := lookup(path, target.Name)
	if err == nil {
		if _, err = providerVersionCompatibility(target.Name, installed); err == nil {
			return path, true, ""
		}
		if installed != "" {
			return path, false, "unsupported provider version; install " + supportedProviderVersions[target.Name]
		}
	}
	return path, false, "provider version could not be verified"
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

func subscriptionQuotaCapability(agent string) CapabilityOption {
	if quota.Supported(agent) {
		return CapabilityOption{Supported: true}
	}
	return CapabilityOption{Reason: "subscription quota is unavailable for this provider"}
}
