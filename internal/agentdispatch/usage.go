package agentdispatch

import (
	"cmp"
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
	if table, err := pricing.Load(); err == nil {
		if cost, err := table.PriceStream("dispatch", provider, model, tokens); err == nil {
			usage.EstimatedCostUSD = new(cost.Midpoint())
		}
	}
	return usage
}

// latestUsage keeps the most recent usage an event reports. Session totals
// from older Claude versions only match a fresh invocation.
func latestUsage(current *Usage, mode string, event providerEvent) *Usage {
	if event.Usage != nil && (!event.usageSessionTotal || mode == dispatchModeFresh) {
		return event.Usage
	}
	return current
}

const claudeResultUsageKey = "model_usage_since_last_result"
const claudeSessionUsageKey = "modelUsage"

// claudeUsage reads the usage in one Claude result. Claude Code 2.1.319
// scopes it to the result; 2.1.305 and earlier report only session totals.
func claudeUsage(fields map[string]any, model string) (usage *Usage, sessionTotal bool) {
	if _, scoped := fields[claudeResultUsageKey]; scoped {
		return claudeModelUsage(fields, claudeResultUsageKey, model), false
	}
	return claudeModelUsage(fields, claudeSessionUsageKey, model), true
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
		if value, err := number.Float64(); err == nil && value >= 0 {
			return &value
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

// addUsage combines distinct turns or models. A field is a total only when
// both sides report it. The result never aliases its inputs.
func addUsage(left, right *Usage) *Usage {
	if left == nil || right == nil {
		if left = cmp.Or(left, right); left == nil {
			return nil
		}
		summary := *left
		return &summary
	}
	return &Usage{
		Tokens: pricing.Tokens{
			InputTokens:         addReported(left.InputTokens, right.InputTokens),
			CachedInputTokens:   addReported(left.CachedInputTokens, right.CachedInputTokens),
			CacheCreationTokens: addReported(left.CacheCreationTokens, right.CacheCreationTokens),
			OutputTokens:        addReported(left.OutputTokens, right.OutputTokens),
			ThinkingTokens:      addReported(left.ThinkingTokens, right.ThinkingTokens),
		},
		Model:            cmp.Or(right.Model, left.Model),
		ProviderCostUSD:  addReported(left.ProviderCostUSD, right.ProviderCostUSD),
		EstimatedCostUSD: addReported(left.EstimatedCostUSD, right.EstimatedCostUSD),
	}
}

func addReported[T int | float64](left, right *T) *T {
	if left == nil || right == nil {
		return nil
	}
	return new(*left + *right)
}

func countDelta(before, after *int) *int {
	if before == nil || after == nil || *after < *before {
		return nil
	}
	return new(*after - *before)
}

// museUsage totals the per-model counters in one Muse run.usage payload.
func museUsage(payload map[string]any) *Usage {
	models, _ := payload[museModelsKey].([]map[string]any)
	var total *Usage
	for _, item := range models {
		raw, _ := mapValueV013(item, jsonPayloadKey)
		raw, _ = mapValueV013(raw, museModelsKey)
		model, _ := raw[modelParameter].(string)
		usage := streamUsage(AgentMuse, model, pricing.StreamUsage{
			InputTokens:            usageInteger(raw, usageInputTokenKey),
			OutputTokens:           usageInteger(raw, usageOutputTokenKey),
			CacheReadInputTokens:   usageInteger(raw, "cached_tokens"),
			ReasoningTokens:        usageInteger(raw, "reasoning_tokens"),
			InputIncludesCacheRead: true,
		}, nil)
		if usage != nil {
			total = addUsage(total, usage)
		}
	}
	if total != nil && len(models) > 1 {
		total.Model = ""
	}
	return total
}
