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
	if usage == nil || (usage.Tokens == (pricing.Tokens{}) && usage.ProviderCostUSD == nil && usage.EstimatedCostUSD == nil) {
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

const claudeResultUsageKey = "model_usage_since_last_result"
const claudeCumulativeUsageKey = "modelUsage"

func claudeUsage(fields map[string]any, model string) (usage, cumulative *Usage, fallback bool) {
	cumulative = claudeModelUsage(fields, claudeCumulativeUsageKey, model)
	if reported := usageCost(fields, "total_cost_usd"); reported != nil {
		if cumulative == nil {
			cumulative = &Usage{Model: model}
		}
		cumulative.ProviderCostUSD = reported
	}
	if scoped := claudeModelUsage(fields, claudeResultUsageKey, model); scoped != nil {
		return scoped, cumulative, false
	}
	raw, _ := mapValueV013(fields, jsonUsageKey)
	details, _ := mapValueV013(raw, "output_tokens_details")
	return &Usage{
		Tokens: pricing.Tokens{
			InputTokens:         usageInteger(raw, usageInputTokenKey),
			OutputTokens:        usageInteger(raw, usageOutputTokenKey),
			CachedInputTokens:   usageInteger(raw, "cache_read_input_tokens"),
			CacheCreationTokens: usageInteger(raw, "cache_creation_input_tokens"),
			ThinkingTokens:      usageInteger(details, "thinking_tokens"),
		},
		Model: model,
	}, cumulative, true
}

func claudeModelUsage(fields map[string]any, key, model string) *Usage {
	models, _ := mapValueV013(fields, key)
	var total *Usage
	for _, value := range models {
		item, _ := value.(map[string]any)
		total = addUsage(total, &Usage{
			Tokens: pricing.Tokens{
				InputTokens:         usageInteger(item, "inputTokens"),
				CachedInputTokens:   usageInteger(item, "cacheReadInputTokens"),
				CacheCreationTokens: usageInteger(item, "cacheCreationInputTokens"),
				OutputTokens:        usageInteger(item, "outputTokens"),
				ThinkingTokens:      usageInteger(item, "thinkingTokens"),
			},
			Model:           model,
			ProviderCostUSD: usageCost(item, "costUSD"),
		})
	}
	return total
}

func usageCost(fields map[string]any, key string) *float64 {
	if number, ok := fields[key].(json.Number); ok {
		if value, err := number.Float64(); err == nil {
			return validReportedCost(&value)
		}
	}
	return nil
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

type invocationUsage struct {
	observed         *Usage
	claudeCumulative *Usage
	museRuns         map[string]*Usage
	museOrder        []string
}

func (u *invocationUsage) record(provider, mode string, event providerEvent) {
	if event.Usage == nil {
		return
	}
	switch provider {
	case AgentMuse:
		runID := event.UsageRunID
		if u.museRuns == nil {
			u.museRuns = make(map[string]*Usage)
		}
		if _, ok := u.museRuns[runID]; !ok {
			u.museOrder = append(u.museOrder, runID)
		}
		u.museRuns[runID] = event.Usage
	case AgentClaude:
		u.recordClaude(mode, event)
	default:
		u.observed = event.Usage
	}
}

func (u *invocationUsage) recordClaude(mode string, event providerEvent) {
	before, after := u.claudeCumulative, event.claudeCumulativeUsage
	u.claudeCumulative = after
	if !event.claudeUsageFallback {
		u.observed = addUsage(u.observed, event.Usage)
		return
	}

	// Claude uses top-level usage for both query-local and cumulative counts.
	// Use its explicit modelUsage totals to account for overlapping results.
	turn := Usage{Model: event.Usage.Model}
	if mode == dispatchModeFresh {
		if after != nil {
			turn = *after
		}
		if u.observed == nil {
			turn.InputTokens = firstReported(turn.InputTokens, event.Usage.InputTokens)
			turn.CachedInputTokens = firstReported(turn.CachedInputTokens, event.Usage.CachedInputTokens)
			turn.CacheCreationTokens = firstReported(turn.CacheCreationTokens, event.Usage.CacheCreationTokens)
			turn.OutputTokens = firstReported(turn.OutputTokens, event.Usage.OutputTokens)
			turn.ThinkingTokens = firstReported(turn.ThinkingTokens, event.Usage.ThinkingTokens)
		}
		u.observed = &turn
		return
	}
	if before != nil && after != nil {
		turn.InputTokens = countDelta(before.InputTokens, after.InputTokens)
		turn.CachedInputTokens = countDelta(before.CachedInputTokens, after.CachedInputTokens)
		turn.CacheCreationTokens = countDelta(before.CacheCreationTokens, after.CacheCreationTokens)
		turn.OutputTokens = countDelta(before.OutputTokens, after.OutputTokens)
		turn.ThinkingTokens = countDelta(before.ThinkingTokens, after.ThinkingTokens)
		turn.ProviderCostUSD = countDelta(before.ProviderCostUSD, after.ProviderCostUSD)
	}
	u.observed = addUsage(u.observed, &turn)
}

func (u *invocationUsage) total() *Usage {
	total := u.observed
	for _, id := range u.museOrder {
		total = addUsage(total, u.museRuns[id])
	}
	return total
}

// addUsage combines distinct turns. Each field is a total only when both
// turns report it. Copy the summary so aggregating cannot alter a snapshot.
func addUsage(left, right *Usage) *Usage {
	if left == nil {
		summary := *right
		return &summary
	}
	model := right.Model
	if model == "" {
		model = left.Model
	}
	return &Usage{
		Tokens: pricing.Tokens{
			InputTokens:         addReported(left.InputTokens, right.InputTokens),
			CachedInputTokens:   addReported(left.CachedInputTokens, right.CachedInputTokens),
			CacheCreationTokens: addReported(left.CacheCreationTokens, right.CacheCreationTokens),
			OutputTokens:        addReported(left.OutputTokens, right.OutputTokens),
			ThinkingTokens:      addReported(left.ThinkingTokens, right.ThinkingTokens),
		},
		Model:            model,
		ProviderCostUSD:  addReported(left.ProviderCostUSD, right.ProviderCostUSD),
		EstimatedCostUSD: addReported(left.EstimatedCostUSD, right.EstimatedCostUSD),
	}
}

func addReported[T int | float64](left, right *T) *T {
	if left == nil || right == nil {
		return nil
	}
	sum := *left + *right
	if sum < *left || math.IsInf(float64(sum), 0) {
		return nil
	}
	return &sum
}

func countDelta[T int | float64](before, after *T) *T {
	if before == nil || after == nil || *before < 0 || *after < *before {
		return nil
	}
	return new(*after - *before)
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
		usage := streamUsage(AgentMuse, model, tokens, nil)
		if usage == nil {
			usage = &Usage{Model: model}
		}
		total = addUsage(total, usage)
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

func firstReported[T any](preferred, other *T) *T {
	if preferred != nil {
		return preferred
	}
	return other
}

func (observed museRunUsage) summary() *Usage {
	model := observed.model
	meta := observed.terminalUsage.StreamUsage(AgentMuse)
	reported := firstReported(validReportedCost(observed.terminalUsage.ReportedCost()), observed.reportedCost)
	native := observed.usage
	if native != nil {
		if model == "" {
			model = native.Model
		}
		counts := pricing.StreamUsage{
			InputTokens: native.InputTokens, OutputTokens: native.OutputTokens,
			CacheReadInputTokens: native.CachedInputTokens, CacheCreationTokens: native.CacheCreationTokens,
			ReasoningTokens: native.ThinkingTokens, InputIncludesCacheRead: true,
		}
		merged := counts.WithFallback(meta)
		reported = firstReported(reported, native.ProviderCostUSD)
		if merged.Tokens() == counts.Tokens() && (merged.Aggregated == counts.Aggregated || native.Model == "") {
			usage := *native
			usage.Model, usage.ProviderCostUSD = model, reported
			return &usage
		}
		// A multi-model native summary cannot be repriced at one model's rate.
		meta = merged
		if native.Model == "" {
			return &Usage{Tokens: meta.Tokens(), Model: model, ProviderCostUSD: reported}
		}
		if usage := streamUsage(AgentMuse, native.Model, meta, reported); usage != nil {
			usage.Model = model
			return usage
		}
	} else if usage := streamUsage(AgentMuse, model, meta, reported); usage != nil {
		return usage
	}
	// A validated turn with no telemetry still contributes unknown counters.
	return &Usage{Model: model}
}
