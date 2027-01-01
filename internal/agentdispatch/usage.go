package agentdispatch

import (
	"cmp"
	"encoding/json"
	"math"
	"slices"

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

func summarizeUsage(usage *Usage) *Usage {
	if usage == nil || (usage.Tokens == (pricing.Tokens{}) && usage.ProviderCostUSD == nil && usage.EstimatedCostUSD == nil) {
		return nil
	}
	switch {
	case usage.ProviderCostUSD != nil:
		usage.CostUSD, usage.CostKind = usage.ProviderCostUSD, CostProviderReported
	case usage.EstimatedCostUSD != nil:
		usage.CostUSD, usage.CostKind = usage.EstimatedCostUSD, CostEstimatedAPIEquivalent
	}
	return usage
}

func (record *RunRecord) setUsage(usage *Usage) {
	record.Usage = usage
	record.UsageNormalized = usage != nil
}

// invocationUsage also handles records written before their usage was normalized.
func (record RunRecord) invocationUsage() *Usage {
	if record.Usage == nil || record.UsageNormalized {
		return record.Usage
	}
	usage := *record.Usage
	switch record.Agent {
	case AgentCodex:
		usage.Tokens = (pricing.CodexTokens{
			InputTokens: usage.InputTokens, CachedInputTokens: usage.CachedInputTokens,
			CacheWriteInputTokens: usage.CacheCreationTokens, OutputTokens: usage.OutputTokens,
			ReasoningOutputTokens: usage.ThinkingTokens,
		}).Tokens()
	case AgentGrok, AgentMuse:
		usage.InputTokens = (pricing.StreamUsage{
			InputTokens: usage.InputTokens, CacheReadInputTokens: usage.CachedInputTokens,
			CacheCreationTokens: usage.CacheCreationTokens, InputIncludesCacheRead: true,
		}).Tokens(record.Agent).InputTokens
	}
	switch record.Agent {
	case AgentClaude, AgentCodex, AgentMuse:
		// The old label could describe just one of the models in the total.
		usage.Model = ""
	}
	return summarizeUsage(&usage)
}

func streamUsage(provider, model string, tokens pricing.StreamUsage, reported *float64) *Usage {
	normalized := tokens.Tokens(provider)
	if normalized == (pricing.Tokens{}) && reported == nil {
		return nil
	}
	usage := &Usage{Tokens: normalized, Model: model, ProviderCostUSD: reported}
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
func claudeUsage(fields map[string]any) (usage *Usage, sessionTotal bool) {
	if _, scoped := fields[claudeResultUsageKey]; scoped {
		return claudeModelUsage(fields, claudeResultUsageKey), false
	}
	return claudeModelUsage(fields, claudeSessionUsageKey), true
}

func claudeModelUsage(fields map[string]any, key string) *Usage {
	models, _ := mapValue(fields, key)
	var total *Usage
	for model, value := range models {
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
	model := left.Model
	if model != right.Model {
		model = ""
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
	return new(*left + *right)
}

func countDelta(before, after *int) *int {
	if before == nil || after == nil || *after < *before {
		return nil
	}
	return new(*after - *before)
}

// museRootUsage totals the turns that answer one Muse invocation.
type museRootUsage struct {
	roots []string
	runs  map[string]*Usage // also holds runs that are not roots
}

func (u *museRootUsage) addRoot(id string) {
	if !slices.Contains(u.roots, id) {
		u.roots = append(u.roots, id)
	}
}

func (u *museRootUsage) set(id string, usage *Usage) {
	if u.runs == nil {
		u.runs = make(map[string]*Usage)
	}
	u.runs[id] = usage
}

// total covers every root. A root without telemetry leaves the totals unknown,
// which an empty Usage reports.
func (u *museRootUsage) total() *Usage {
	var total *Usage
	for _, id := range u.roots {
		run := u.runs[id]
		if run == nil {
			return &Usage{}
		}
		total = addUsage(total, run)
	}
	return total
}

// museModelUsage reads the counters of one model. Muse reports inclusive input
// without a cache-write count.
func museModelUsage(model string, tokens pricing.StreamUsage) *Usage {
	tokens.InputIncludesCacheRead = true
	if usage := streamUsage(AgentMuse, model, tokens, nil); usage != nil {
		return usage
	}
	return &Usage{Model: model}
}

// museUsage totals the per-model counters in one Muse run.usage payload.
func museUsage(payload map[string]any) *Usage {
	models, _ := payload[museModelsKey].([]map[string]any)
	calls := usageInteger(payload, "calls")
	// Each model accounts for at least one call. Only equal totals prove
	// that every model's input came from a single request.
	aggregated := calls == nil || *calls != len(models)
	var total *Usage
	for _, item := range models {
		raw, _ := mapValue(item, jsonPayloadKey)
		raw, _ = mapValue(raw, museModelsKey)
		model, _ := raw[modelParameter].(string)
		total = addUsage(total, museModelUsage(model, pricing.StreamUsage{
			InputTokens:          usageInteger(raw, usageInputTokenKey),
			OutputTokens:         usageInteger(raw, usageOutputTokenKey),
			CacheReadInputTokens: usageInteger(raw, "cached_tokens"),
			ReasoningTokens:      usageInteger(raw, "reasoning_tokens"),
			Aggregated:           aggregated,
		}))
	}
	return total
}
