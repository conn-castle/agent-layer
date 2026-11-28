package benchmark

import "fmt"

const treatmentDispatchConfigSchema = "agent-layer-benchmark-dispatch-v2"

// TreatmentDispatchTarget is one exact Agent Dispatch execution identity.
type TreatmentDispatchTarget struct {
	Agent           string `toml:"agent" json:"agent"`
	Model           string `toml:"model" json:"model"`
	ReasoningEffort string `toml:"reasoning_effort" json:"reasoning_effort"`
}

// TreatmentDispatchConfig assigns exact execution targets to workflow roles.
type TreatmentDispatchConfig struct {
	Schema        string                    `toml:"schema" json:"schema"`
	PlanReviewers []TreatmentDispatchTarget `toml:"plan_reviewers" json:"plan_reviewers"`
	Implementer   TreatmentDispatchTarget   `toml:"implementer" json:"implementer"`
	CodeReviewer  TreatmentDispatchTarget   `toml:"code_reviewer" json:"code_reviewer"`
}

func defaultTreatmentDispatchConfig(model Model, effort string) TreatmentDispatchConfig {
	target := TreatmentDispatchTarget{
		Agent: dispatchAgent(model), Model: dispatchModel(model), ReasoningEffort: effort,
	}
	return TreatmentDispatchConfig{
		Schema: treatmentDispatchConfigSchema, PlanReviewers: []TreatmentDispatchTarget{target},
		Implementer: target, CodeReviewer: target,
	}
}

func dispatchTargetConfigured(target TreatmentDispatchTarget) bool {
	return target.Agent != "" && target.Model != "" && target.ReasoningEffort != ""
}

func configuredDispatchTargets(config TreatmentDispatchConfig) ([]TreatmentDispatchTarget, error) {
	candidates := make([]TreatmentDispatchTarget, 0, len(config.PlanReviewers)+2)
	candidates = append(candidates, config.PlanReviewers...)
	candidates = append(candidates, config.Implementer, config.CodeReviewer)
	var unique []TreatmentDispatchTarget
	seen := make(map[TreatmentDispatchTarget]bool, len(candidates))
	for _, target := range candidates {
		if !dispatchTargetConfigured(target) {
			return nil, fmt.Errorf("dispatch config contains an incomplete target")
		}
		if seen[target] {
			continue
		}
		seen[target] = true
		unique = append(unique, target)
	}
	if len(unique) == 0 {
		return nil, fmt.Errorf("dispatch config has no configured targets")
	}
	return unique, nil
}

type dispatchSlot struct {
	role   string
	target TreatmentDispatchTarget
}

func expectedDispatchSlots(roles []string, config TreatmentDispatchConfig) ([]dispatchSlot, error) {
	var slots []dispatchSlot
	for _, role := range roles {
		switch role {
		case requiredRolePlanReviewer:
			if len(config.PlanReviewers) == 0 {
				return nil, fmt.Errorf("required dispatch role %q has no configured plan-reviewer target", role)
			}
			for _, target := range config.PlanReviewers {
				if !dispatchTargetConfigured(target) {
					return nil, fmt.Errorf("required dispatch role %q has no configured plan-reviewer target", role)
				}
				slots = append(slots, dispatchSlot{role: role, target: target})
			}
		case requiredRoleImplementer:
			if !dispatchTargetConfigured(config.Implementer) {
				return nil, fmt.Errorf("required dispatch role %q has no configured implementer target", role)
			}
			slots = append(slots, dispatchSlot{role: role, target: config.Implementer})
		case requiredRoleCodeReviewer:
			if !dispatchTargetConfigured(config.CodeReviewer) {
				return nil, fmt.Errorf("required dispatch role %q has no configured code-reviewer target", role)
			}
			slots = append(slots, dispatchSlot{role: role, target: config.CodeReviewer})
		default:
			return nil, fmt.Errorf("unsupported required dispatch role %q", role)
		}
	}
	return slots, nil
}
