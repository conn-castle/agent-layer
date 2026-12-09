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

// UnmarshalJSON decodes each optional field independently so a malformed
// counter or cost does not discard the rest of the telemetry.
func (u *ACPUsage) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*u = ACPUsage{
		InputTokens:         acpInteger[int](fields["inputTokens"]),
		OutputTokens:        acpInteger[int](fields["outputTokens"]),
		CachedReadTokens:    acpInteger[int](fields["cachedReadTokens"]),
		CacheCreationTokens: acpInteger[int](fields["cacheCreationTokens"]),
		CachedWriteTokens:   acpInteger[int](fields["cachedWriteTokens"]),
		ReasoningTokens:     acpInteger[int](fields["reasoningTokens"]),
		ThoughtTokens:       acpInteger[int](fields["thoughtTokens"]),
		CostUSDTicks:        acpInteger[int64](fields["costUsdTicks"]),
		ModelCalls:          tokenValue(acpInteger[int](fields["modelCalls"])),
	}
	return nil
}

func acpInteger[T int | int64](raw json.RawMessage) *T {
	var value *T
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return nil
	}
	return value
}

// StreamUsage normalizes ACP token fields and cache accounting for pricing.
func (u ACPUsage) StreamUsage(provider string) StreamUsage {
	return StreamUsage{
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
		CacheReadInputTokens: u.CachedReadTokens,
		CacheCreationTokens:  firstNonnegativeToken(u.CacheCreationTokens, u.CachedWriteTokens),
		ReasoningTokens:      firstNonnegativeToken(u.ReasoningTokens, u.ThoughtTokens),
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

func nonnegativeToken(count *int) *int {
	if count != nil && *count < 0 {
		return nil
	}
	return count
}

func firstNonnegativeToken(primary, secondary *int) *int {
	if valid := nonnegativeToken(primary); valid != nil {
		return valid
	}
	return nonnegativeToken(secondary)
}

// WithFallback fills missing or invalid counters from the same response's secondary layout.
func (u StreamUsage) WithFallback(other StreamUsage) StreamUsage {
	u.InputTokens = firstNonnegativeToken(u.InputTokens, other.InputTokens)
	u.OutputTokens = firstNonnegativeToken(u.OutputTokens, other.OutputTokens)
	u.CacheReadInputTokens = firstNonnegativeToken(u.CacheReadInputTokens, other.CacheReadInputTokens)
	u.CacheCreationTokens = firstNonnegativeToken(u.CacheCreationTokens, other.CacheCreationTokens)
	u.ReasoningTokens = firstNonnegativeToken(u.ReasoningTokens, other.ReasoningTokens)
	u.Aggregated = u.Aggregated || other.Aggregated
	return u
}
