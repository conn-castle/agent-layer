// Package pricing normalizes provider token usage and estimates API-equivalent costs.
package pricing

import (
	_ "embed"
	"fmt"
	"math"
	"strings"
	"sync"

	"go.yaml.in/yaml/v3"
)

const (
	shortContextBand = "short_context"
	longContextBand  = "long_context"
)

//go:embed pricing.yaml
var embeddedPricing []byte

// Load reads the embedded API-equivalent pricing table.
func Load() (Table, error) { return load() }

var load = sync.OnceValues(func() (Table, error) { return Parse(embeddedPricing) })

// Has reports whether the table covers the provider model.
func (table Table) Has(provider, model string) bool {
	_, ok := table.Providers[provider][pricingModelKey(provider, model)]
	return ok
}

// CostRange bounds the USD estimate when telemetry leaves a pricing detail unknown.
type CostRange struct {
	Minimum float64
	Maximum float64
}

// Midpoint returns the mean of the cost bounds.
func (cost CostRange) Midpoint() float64 { return (cost.Minimum + cost.Maximum) / 2 }

// Add sums independent cost bounds.
func (cost *CostRange) Add(other CostRange) {
	cost.Minimum += other.Minimum
	cost.Maximum += other.Maximum
}

// StreamUsage describes token counters and their cache accounting in a provider response.
type StreamUsage struct {
	InputTokens            *int `json:"input_tokens"`
	OutputTokens           *int `json:"output_tokens"`
	CacheReadInputTokens   *int `json:"cache_read_input_tokens"`
	CacheCreationTokens    *int `json:"cache_creation_input_tokens"`
	ReasoningTokens        *int `json:"reasoning_tokens"`
	InputIncludesCacheRead bool `json:"-"`
	Aggregated             bool `json:"-"`
}

// PriceStream estimates cost from one provider usage summary.
func (table Table) PriceStream(label, provider, model string, usage StreamUsage) (CostRange, error) {
	entry, ok := table.Providers[provider][pricingModelKey(provider, model)]
	if !ok {
		return CostRange{}, fmt.Errorf("%s usage %s has no pricing for model %q", provider, label, model)
	}
	if usage.InputTokens == nil || usage.OutputTokens == nil || *usage.InputTokens < 0 || *usage.OutputTokens < 0 {
		return CostRange{}, fmt.Errorf("%s usage %s has incomplete request-level token evidence", provider, label)
	}
	cacheRead, creation, contextKnown := 0, 0, true
	if usage.CacheReadInputTokens == nil {
		contextKnown = false
	} else {
		cacheRead = *usage.CacheReadInputTokens
	}
	if usage.CacheCreationTokens == nil {
		contextKnown = false
	} else {
		creation = *usage.CacheCreationTokens
	}
	if cacheRead < 0 || creation < 0 {
		return CostRange{}, fmt.Errorf("%s usage %s has invalid cache token counts", provider, label)
	}
	if usage.ReasoningTokens != nil && (*usage.ReasoningTokens < 0 || *usage.ReasoningTokens > *usage.OutputTokens) {
		return CostRange{}, fmt.Errorf("%s usage %s has invalid reasoning tokens", provider, label)
	}
	ordinaryInput := *usage.InputTokens
	if usage.InputIncludesCacheRead {
		contextKnown = true
		if cacheRead > ordinaryInput {
			return CostRange{}, fmt.Errorf("%s usage %s has more cached than total input tokens", provider, label)
		}
		ordinaryInput -= cacheRead
		if creation > ordinaryInput {
			return CostRange{}, fmt.Errorf("%s usage %s has more cached than total input tokens", provider, label)
		}
		ordinaryInput -= creation
	}
	// A multi-request total above the threshold can span both price bands.
	if usage.Aggregated && ordinaryInput+cacheRead+creation > entry.LongContextThresholdTokens {
		contextKnown = false
	}
	return priceUsageBands(provider, label, entry, usage, ordinaryInput, cacheRead, creation, contextKnown, table.UnitTokens)
}

func priceUsageBands(provider, label string, entry pricingModel, usage StreamUsage, ordinaryInput, cached, creation int, contextKnown bool, unit int) (CostRange, error) {
	bands := []string{shortContextBand}
	if entry.LongContextThresholdTokens > 0 {
		if !contextKnown {
			bands = []string{shortContextBand, longContextBand}
		} else if ordinaryInput+cached+creation > entry.LongContextThresholdTokens {
			bands = []string{longContextBand}
		}
	}
	result := CostRange{Minimum: math.Inf(1), Maximum: math.Inf(-1)}
	for _, band := range bands {
		rates, ok := extractPricingBandRates(entry.Rates[band])
		if !ok {
			return CostRange{}, fmt.Errorf("%s usage %s has incomplete %s pricing", provider, label, band)
		}
		minRate, maxRate := rates.uncachedInput, rates.uncachedInput
		// Any inclusive input left after the known cache split could fall
		// into any unreported cache category.
		if usage.InputIncludesCacheRead && usage.CacheReadInputTokens == nil {
			minRate, maxRate = math.Min(minRate, rates.cacheRead), math.Max(maxRate, rates.cacheRead)
		}
		if usage.InputIncludesCacheRead && usage.CacheCreationTokens == nil {
			minRate, maxRate = math.Min(minRate, rates.cacheCreation), math.Max(maxRate, rates.cacheCreation)
		}
		fixed := float64(cached)*rates.cacheRead + float64(creation)*rates.cacheCreation + float64(*usage.OutputTokens)*rates.output
		result.Minimum = math.Min(result.Minimum, (float64(ordinaryInput)*minRate+fixed)/float64(unit))
		result.Maximum = math.Max(result.Maximum, (float64(ordinaryInput)*maxRate+fixed)/float64(unit))
	}
	return result, nil
}

// Table contains provider prices in USD per configured token unit.
type Table struct {
	UnitTokens int                                `yaml:"unit_tokens"`
	Providers  map[string]map[string]pricingModel `yaml:"providers"`
}

type pricingModel struct {
	EffectiveFrom              string                        `yaml:"effective_from"`
	SourceURL                  string                        `yaml:"source_url"`
	ReasoningOutput            string                        `yaml:"reasoning_output"`
	LongContextThresholdTokens int                           `yaml:"long_context_threshold_tokens"`
	Rates                      map[string]map[string]float64 `yaml:"rates"`
}

type pricingBandRates struct {
	uncachedInput float64
	cacheCreation float64
	cacheRead     float64
	output        float64
}

func extractPricingBandRates(rates map[string]float64) (pricingBandRates, bool) {
	uncached, uncachedOK := rates["uncached_input_tokens"]
	creation, creationOK := rates["cache_creation_input_tokens"]
	cacheRead, cacheReadOK := rates["cache_read_input_tokens"]
	output, outputOK := rates["output_tokens"]
	if !uncachedOK || !creationOK || !cacheReadOK || !outputOK {
		return pricingBandRates{}, false
	}
	for _, value := range []float64{uncached, creation, cacheRead, output} {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return pricingBandRates{}, false
		}
	}
	return pricingBandRates{
		uncachedInput: uncached,
		cacheCreation: creation,
		cacheRead:     cacheRead,
		output:        output,
	}, true
}

func validatePricingEntryRates(provider, model string, entry pricingModel) error {
	if entry.LongContextThresholdTokens < 0 {
		return fmt.Errorf("pricing %s/%s has negative long_context_threshold_tokens", provider, model)
	}
	requiredBands := []string{shortContextBand}
	if entry.LongContextThresholdTokens > 0 {
		requiredBands = append(requiredBands, longContextBand)
	}
	for _, band := range requiredBands {
		if _, ok := extractPricingBandRates(entry.Rates[band]); !ok {
			return fmt.Errorf("pricing %s/%s has incomplete %s rates", provider, model, band)
		}
	}
	return nil
}

func pricingModelKey(provider, model string) string {
	if provider == "codex" {
		return strings.TrimPrefix(model, "openai/")
	}
	return model
}

// Parse decodes and validates a pricing table.
func Parse(data []byte) (Table, error) {
	var table Table
	if err := yaml.Unmarshal(data, &table); err != nil {
		return Table{}, fmt.Errorf("decode embedded API pricing: %w", err)
	}
	if table.UnitTokens != 1_000_000 || len(table.Providers["codex"]) == 0 ||
		len(table.Providers["grok"]) == 0 || len(table.Providers["antigravity"]) == 0 {
		return Table{}, fmt.Errorf("embedded API pricing is incomplete")
	}
	for provider, models := range table.Providers {
		for model, entry := range models {
			if entry.EffectiveFrom == "" || entry.SourceURL == "" || entry.ReasoningOutput != "included_in_output" {
				return Table{}, fmt.Errorf("embedded API pricing %s/%s is missing source or reasoning provenance", provider, model)
			}
			if err := validatePricingEntryRates(provider, model, entry); err != nil {
				return Table{}, err
			}
		}
	}
	return table, nil
}

// PriceCodexRequest returns cache-write cost bounds and an exact-token estimate when the required telemetry is present.
func (table Table) PriceCodexRequest(label, model string, usage CodexTokens) (CostRange, *float64, error) {
	input, cached, output := tokenValue(usage.InputTokens), tokenValue(usage.CachedInputTokens), tokenValue(usage.OutputTokens)
	if input < cached || input < 0 ||
		cached < 0 || output < 0 {
		return CostRange{}, nil, fmt.Errorf("codex usage %s has invalid token usage", label)
	}
	key := pricingModelKey("codex", model)
	entry, ok := table.Providers["codex"][key]
	if !ok {
		return CostRange{}, nil, fmt.Errorf("codex usage %s has no pricing for model %q", label, key)
	}
	band := shortContextBand
	if entry.LongContextThresholdTokens > 0 && input > entry.LongContextThresholdTokens {
		band = longContextBand
	}
	rates, ok := extractPricingBandRates(entry.Rates[band])
	if !ok {
		return CostRange{}, nil, fmt.Errorf("codex usage %s has incomplete %s pricing for model %q", label, band, key)
	}
	uncached := input - cached
	fixed := float64(cached)*rates.cacheRead +
		float64(output)*rates.output
	cost := CostRange{
		Minimum: (float64(uncached)*math.Min(rates.uncachedInput, rates.cacheCreation) + fixed) / float64(table.UnitTokens),
		Maximum: (float64(uncached)*math.Max(rates.uncachedInput, rates.cacheCreation) + fixed) / float64(table.UnitTokens),
	}
	if usage.CacheWriteInputTokens == nil || *usage.CacheWriteInputTokens < 0 ||
		input-cached < *usage.CacheWriteInputTokens {
		return cost, nil, nil
	}
	ordinaryInput := input - cached - *usage.CacheWriteInputTokens
	exact := (float64(ordinaryInput)*rates.uncachedInput +
		float64(*usage.CacheWriteInputTokens)*rates.cacheCreation + fixed) /
		float64(table.UnitTokens)
	return cost, &exact, nil
}

// CodexCost accumulates request costs. Some Codex versions emit zero cache
// writes for every request as a placeholder. Retain the cost range unless
// cache-write telemetry is populated and available throughout.
type CodexCost struct {
	bounds      CostRange
	exact       float64
	incomplete  bool
	cacheWrites int
}

// AddRequest prices a Codex request and adds it to the total.
func (cost *CodexCost) AddRequest(table Table, label, model string, usage CodexTokens) error {
	bounds, exact, err := table.PriceCodexRequest(label, model, usage)
	if err != nil {
		return err
	}
	cost.bounds.Add(bounds)
	if exact == nil {
		cost.incomplete = true
	} else {
		cost.exact += *exact
		cost.cacheWrites += *usage.CacheWriteInputTokens
	}
	return nil
}

// ExactCacheWrites returns the cache-write evidence used when Range uses exact pricing.
func (cost CodexCost) ExactCacheWrites() (int, bool) {
	return cost.cacheWrites, !cost.incomplete && cost.cacheWrites > 0
}

// Range returns the best bounds supported by telemetry across all requests.
func (cost CodexCost) Range() CostRange {
	if _, exact := cost.ExactCacheWrites(); exact {
		return CostRange{Minimum: cost.exact, Maximum: cost.exact}
	}
	return cost.CacheWriteBounds()
}

// CacheWriteBounds gives the bounds when the cache-write split cannot be verified.
func (cost CodexCost) CacheWriteBounds() CostRange { return cost.bounds }
