package pricing

import "cmp"

// Tokens holds disjoint input counts and output counts that include reasoning.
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

// Tokens converts the recorded Codex counts to dispatch usage.
func (t CodexTokens) Tokens() Tokens {
	cacheCreation := t.CacheWriteInputTokens
	if tokenValue(cacheCreation) <= 0 {
		cacheCreation = nil
	}
	return Tokens{
		InputTokens:         CodexUncachedInput(t.InputTokens, t.CachedInputTokens, cacheCreation),
		CachedInputTokens:   t.CachedInputTokens,
		CacheCreationTokens: cacheCreation, OutputTokens: t.OutputTokens,
		ThinkingTokens: t.ReasoningOutputTokens,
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

// cacheWrites counts separately billed writes for arithmetic only. Muse
// includes automatic writes in ordinary input and reports no write counter.
func (u StreamUsage) cacheWrites(provider string) *int {
	if provider == "muse" && u.CacheCreationTokens == nil {
		return new(0)
	}
	return u.CacheCreationTokens
}

// Tokens converts the raw stream counts to dispatch usage.
func (u StreamUsage) Tokens(provider string) Tokens {
	input := u.InputTokens
	if u.InputIncludesCacheRead {
		input = UncachedInput(input, u.CacheReadInputTokens, u.cacheWrites(provider))
	} else if input != nil && *input < 0 {
		input = nil
	}
	return Tokens{
		InputTokens: input, CachedInputTokens: u.CacheReadInputTokens,
		CacheCreationTokens: u.CacheCreationTokens, OutputTokens: u.OutputTokens,
		ThinkingTokens: u.ReasoningTokens,
	}
}

// CodexUncachedInput subtracts cache reads and any populated cache-write count.
func CodexUncachedInput(input, read, written *int) *int {
	if tokenValue(written) <= 0 {
		written = new(0)
	}
	return UncachedInput(input, read, written)
}

// UncachedInput subtracts both cache counts from an inclusive input total.
// Missing or inconsistent counters leave the uncached count unknown.
func UncachedInput(input, read, written *int) *int {
	if input == nil || read == nil || written == nil ||
		*read < 0 || *written < 0 || *read > *input || *written > *input-*read {
		return nil
	}
	return new(*input - *read - *written)
}

// ACPUsage is the usage payload of an ACP prompt response. Grok reports it
// under _meta.usage and Antigravity under usage, with different field names
// for cache writes and reasoning.
type ACPUsage struct {
	InputTokens         *int   `json:"inputTokens"`
	OutputTokens        *int   `json:"outputTokens"`
	CachedReadTokens    *int   `json:"cachedReadTokens"`
	CacheCreationTokens *int   `json:"cacheCreationTokens"`
	CachedWriteTokens   *int   `json:"cachedWriteTokens"`
	ReasoningTokens     *int   `json:"reasoningTokens"`
	ThoughtTokens       *int   `json:"thoughtTokens"`
	CostUSDTicks        *int64 `json:"costUsdTicks"`
	ModelCalls          int    `json:"modelCalls"`
}

// StreamUsage normalizes ACP token fields and cache accounting for pricing.
func (u ACPUsage) StreamUsage(provider string) StreamUsage {
	return StreamUsage{
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
		CacheReadInputTokens: u.CachedReadTokens,
		CacheCreationTokens:  cmp.Or(u.CacheCreationTokens, u.CachedWriteTokens),
		ReasoningTokens:      cmp.Or(u.ReasoningTokens, u.ThoughtTokens),
		// Antigravity ACP reports ordinary input and cache reads separately.
		InputIncludesCacheRead: provider != "antigravity",
		Aggregated:             u.ModelCalls > 1,
	}
}

// ReportedCost converts the optional provider cost from ticks to USD.
func (u ACPUsage) ReportedCost() *float64 {
	if u.CostUSDTicks == nil {
		return nil
	}
	return new(float64(*u.CostUSDTicks) / 1e10)
}
