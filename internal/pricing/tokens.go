package pricing

import "encoding/json"

// Tokens holds provider counts without guessing at fields the provider omitted.
type Tokens struct {
	InputTokens         *int `json:"input_tokens,omitempty"`
	CachedInputTokens   *int `json:"cached_input_tokens,omitempty"`
	CacheCreationTokens *int `json:"cache_creation_tokens,omitempty"`
	OutputTokens        *int `json:"output_tokens,omitempty"`
	ThinkingTokens      *int `json:"thinking_tokens,omitempty"`
}

// CodexTokens is the token_count representation in a Codex rollout.
type CodexTokens struct {
	InputTokens           *int `json:"input_tokens"`
	CachedInputTokens     *int `json:"cached_input_tokens"`
	CacheWriteInputTokens *int `json:"cache_write_input_tokens"`
	OutputTokens          *int `json:"output_tokens"`
	ReasoningOutputTokens *int `json:"reasoning_output_tokens"`
}

// CodexTokenCount holds the last request and cumulative session counters.
type CodexTokenCount struct {
	Last  *CodexTokens `json:"last_token_usage"`
	Total *CodexTokens `json:"total_token_usage"`
}

// Tokens exposes the recorded Codex counts using the dispatch field names.
func (t CodexTokens) Tokens() Tokens {
	return Tokens{
		InputTokens: nonnegativeToken(t.InputTokens), CachedInputTokens: nonnegativeToken(t.CachedInputTokens),
		CacheCreationTokens: nonnegativeToken(t.CacheWriteInputTokens), OutputTokens: nonnegativeToken(t.OutputTokens),
		ThinkingTokens: nonnegativeToken(t.ReasoningOutputTokens),
	}
}

// RequestKey identifies repeated snapshots of the same cumulative usage.
func (t CodexTokens) RequestKey() [2]int {
	return [2]int{tokenValue(t.InputTokens), tokenValue(t.OutputTokens)}
}

func tokenValue(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}

// Tokens exposes the recorded stream counts using the dispatch field names.
func (u StreamUsage) Tokens() Tokens {
	return Tokens{
		InputTokens: nonnegativeToken(u.InputTokens), CachedInputTokens: nonnegativeToken(u.CacheReadInputTokens),
		CacheCreationTokens: nonnegativeToken(u.CacheCreationTokens), OutputTokens: nonnegativeToken(u.OutputTokens),
		ThinkingTokens: nonnegativeToken(u.ReasoningTokens),
	}
}

// ACPUsage describes the usage payload used by the ACP prompt response.
type ACPUsage struct {
	InputTokens         *int            `json:"inputTokens"`
	OutputTokens        *int            `json:"outputTokens"`
	CachedReadTokens    *int            `json:"cachedReadTokens"`
	CacheCreationTokens *int            `json:"cacheCreationTokens"`
	CachedWriteTokens   *int            `json:"cachedWriteTokens"`
	ReasoningTokens     *int            `json:"reasoningTokens"`
	ThoughtTokens       *int            `json:"thoughtTokens"`
	CostUSDTicks        *int64          `json:"costUsdTicks"`
	ModelCalls          json.RawMessage `json:"modelCalls"`
}

// StreamUsage normalizes ACP token fields and cache accounting for pricing.
func (u ACPUsage) StreamUsage(provider string) StreamUsage {
	creation, reasoning := u.CacheCreationTokens, u.ReasoningTokens
	if creation == nil {
		creation = u.CachedWriteTokens
	}
	if reasoning == nil {
		reasoning = u.ThoughtTokens
	}
	// A malformed optional count must leave the other usage fields readable.
	var modelCalls int
	aggregated := json.Unmarshal(u.ModelCalls, &modelCalls) == nil && modelCalls > 1
	return StreamUsage{
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
		CacheReadInputTokens: u.CachedReadTokens, CacheCreationTokens: creation,
		ReasoningTokens: reasoning,
		// Antigravity ACP reports ordinary input and cache reads separately.
		InputIncludesCacheRead: provider != "antigravity",
		Aggregated:             aggregated,
	}
}

// ReportedCost converts the optional provider cost from ticks to USD.
func (u ACPUsage) ReportedCost() *float64 {
	if u.CostUSDTicks == nil {
		return nil
	}
	return new(float64(*u.CostUSDTicks) / 1e10)
}

func nonnegativeToken(count *int) *int {
	if count != nil && *count < 0 {
		return nil
	}
	return count
}

// WithFallback fills missing or invalid counters from the same response's secondary layout.
func (u StreamUsage) WithFallback(other StreamUsage) StreamUsage {
	fill := func(primary **int, secondary *int) {
		if nonnegativeToken(*primary) == nil {
			*primary = nonnegativeToken(secondary)
		}
	}
	fill(&u.InputTokens, other.InputTokens)
	fill(&u.OutputTokens, other.OutputTokens)
	fill(&u.CacheReadInputTokens, other.CacheReadInputTokens)
	fill(&u.CacheCreationTokens, other.CacheCreationTokens)
	fill(&u.ReasoningTokens, other.ReasoningTokens)
	u.Aggregated = u.Aggregated || other.Aggregated
	return u
}
