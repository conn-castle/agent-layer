package agentdispatch

import (
	"encoding/json"
	"math"

	"github.com/conn-castle/agent-layer/internal/pricing"
)

// Usage is the token and cost evidence for one dispatch invocation.
type Usage struct {
	pricing.Tokens
	Model            string   `json:"model,omitempty"`
	ProviderCostUSD  *float64 `json:"provider_cost_usd,omitempty"`
	EstimatedCostUSD *float64 `json:"estimated_cost_usd,omitempty"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
	CostKind         CostKind `json:"cost_kind,omitempty"`
}

// CostKind identifies the source of the preferred invocation cost.
type CostKind string

// The provider-reported cost takes precedence over an API-equivalent estimate.
const (
	CostProviderReported       CostKind = "provider_reported"
	CostEstimatedAPIEquivalent CostKind = "estimated_api_equivalent"
)

func summarizeUsage(usage *Usage, model string) *Usage {
	if usage == nil || (usage.Tokens == (pricing.Tokens{}) && usage.ProviderCostUSD == nil) {
		return nil
	}
	if usage.Model == "" {
		usage.Model = model
	}
	switch {
	case usage.ProviderCostUSD != nil:
		usage.CostUSD, usage.CostKind = usage.ProviderCostUSD, CostProviderReported
	case usage.EstimatedCostUSD != nil:
		usage.CostUSD, usage.CostKind = usage.EstimatedCostUSD, CostEstimatedAPIEquivalent
	}
	return usage
}

func streamUsage(provider, model string, tokens pricing.StreamUsage, reported *float64) *Usage {
	raw := tokens.Tokens()
	if raw == (pricing.Tokens{}) && reported == nil {
		return nil
	}
	usage := &Usage{Tokens: raw, Model: model, ProviderCostUSD: reported}
	if table, err := pricing.Load(); err == nil && table.Has(provider, model) {
		if cost, err := table.PriceStream("dispatch", provider, model, tokens); err == nil {
			usage.EstimatedCostUSD = new(cost.Midpoint())
		}
	}
	return usage
}

func claudeUsage(fields map[string]any, model string) *Usage {
	raw, _ := mapValueV013(fields, jsonUsageKey)
	details, _ := mapValueV013(raw, "output_tokens_details")
	tokens := pricing.StreamUsage{
		InputTokens:          usageInteger(raw, usageInputTokenKey),
		OutputTokens:         usageInteger(raw, usageOutputTokenKey),
		CacheReadInputTokens: usageInteger(raw, "cache_read_input_tokens"),
		CacheCreationTokens:  usageInteger(raw, "cache_creation_input_tokens"),
		ReasoningTokens:      usageInteger(details, "thinking_tokens"),
	}
	var cost *float64
	if number, ok := fields["total_cost_usd"].(json.Number); ok {
		if value, err := number.Float64(); err == nil && value >= 0 && !math.IsInf(value, 0) {
			cost = &value
		}
	}
	return streamUsage(AgentClaude, model, tokens, cost)
}

func usageInteger(fields map[string]any, key string) *int {
	number, ok := fields[key].(json.Number)
	if !ok {
		return nil
	}
	value, err := number.Int64()
	if err != nil || value < 0 || value > math.MaxInt {
		return nil
	}
	return new(int(value))
}

func accumulateUsage(provider string, current, observed *Usage) *Usage {
	if observed == nil {
		return current
	}
	if provider == AgentMuse {
		return addUsage(current, observed)
	}
	return observed
}

func addUsage(left, right *Usage) *Usage {
	if left == nil {
		return right
	}
	// Two Muse workflow turns can have their own usage summaries. Totals are
	// available only for counters reported by both summaries.
	left.InputTokens = addReported(left.InputTokens, right.InputTokens)
	left.CachedInputTokens = addReported(left.CachedInputTokens, right.CachedInputTokens)
	left.CacheCreationTokens = addReported(left.CacheCreationTokens, right.CacheCreationTokens)
	left.OutputTokens = addReported(left.OutputTokens, right.OutputTokens)
	left.ThinkingTokens = addReported(left.ThinkingTokens, right.ThinkingTokens)
	left.ProviderCostUSD = addReported(left.ProviderCostUSD, right.ProviderCostUSD)
	left.EstimatedCostUSD = addReported(left.EstimatedCostUSD, right.EstimatedCostUSD)
	if right.Model != "" {
		left.Model = right.Model
	}
	return left
}

func addReported[T int | float64](left, right *T) *T {
	if left == nil || right == nil || *left+*right < *left {
		return nil
	}
	return new(*left + *right)
}

func museUsage(payload map[string]any) *Usage {
	models, _ := payload["models"].([]map[string]any)
	var total *Usage
	for _, item := range models {
		raw, _ := mapValueV013(item, jsonPayloadKey)
		raw, _ = mapValueV013(raw, "models")
		model, _ := raw[modelParameter].(string)
		tokens := pricing.StreamUsage{
			InputTokens:            usageInteger(raw, usageInputTokenKey),
			OutputTokens:           usageInteger(raw, usageOutputTokenKey),
			CacheReadInputTokens:   usageInteger(raw, "cached_tokens"),
			ReasoningTokens:        usageInteger(raw, "reasoning_tokens"),
			InputIncludesCacheRead: true,
		}
		if usage := streamUsage(AgentMuse, model, tokens, nil); usage != nil {
			total = addUsage(total, usage)
		}
	}
	if total != nil && len(models) > 1 {
		total.Model = ""
	}
	return total
}

func acpUsageFromField(raw any) pricing.ACPUsage {
	var usage pricing.ACPUsage
	data, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(data, &usage) != nil {
		return pricing.ACPUsage{}
	}
	return usage
}

func validReportedCost(cost *float64) *float64 {
	if cost != nil && *cost >= 0 && !math.IsInf(*cost, 0) {
		return cost
	}
	return nil
}

func mergeStreamUsage(preferred, other pricing.StreamUsage) pricing.StreamUsage {
	preferred.InputTokens = firstReported(preferred.InputTokens, other.InputTokens)
	preferred.OutputTokens = firstReported(preferred.OutputTokens, other.OutputTokens)
	preferred.CacheReadInputTokens = firstReported(preferred.CacheReadInputTokens, other.CacheReadInputTokens)
	preferred.CacheCreationTokens = firstReported(preferred.CacheCreationTokens, other.CacheCreationTokens)
	preferred.ReasoningTokens = firstReported(preferred.ReasoningTokens, other.ReasoningTokens)
	return preferred
}

func firstReported[T any](preferred, other *T) *T {
	if preferred != nil {
		return preferred
	}
	return other
}
