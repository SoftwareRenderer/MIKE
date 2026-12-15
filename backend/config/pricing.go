package config

import (
	"fmt"

	"mike/backend/types"
)

// ResolveProviderPricing returns the effective price per 1M tokens in USD for a provider and model.
// A model override wins over the provider default, and cache_write replaces input_price for non-cached
// input. An agent or unknown provider answers zero.
func ResolveProviderPricing(p *types.Provider, modelName string) (inputRate, cacheReadRate, outputRate float64) {
	if p == nil || p.EffectiveKind() != types.ProviderKindLLM {
		return 0, 0, 0
	}
	inputRate = p.InputPrice
	cacheReadRate = p.CacheReadPrice
	outputRate = p.OutputPrice
	cacheWrite := p.CacheWritePrice
	for i := range p.Models {
		m := &p.Models[i]
		if m.Name != modelName {
			continue
		}
		if m.InputPrice != nil {
			inputRate = *m.InputPrice
		}
		if m.CacheReadPrice != nil {
			cacheReadRate = *m.CacheReadPrice
		}
		if m.OutputPrice != nil {
			outputRate = *m.OutputPrice
		}
		if m.CacheWritePrice != nil {
			cacheWrite = *m.CacheWritePrice
		}
		break
	}
	if cacheWrite > 0 {
		inputRate = cacheWrite
	}
	return inputRate, cacheReadRate, outputRate
}

// EstimateCallCost returns the API cost in USD of one LLM call from its token usage. It answers 0 when
// the provider has no per-token pricing, is an agent provider (which reports its own cost), is unknown,
// or usage is nil.
func (cs *ConfigStore) EstimateCallCost(serverURL, modelName string, usage *types.ChatUsage) float64 {
	if usage == nil {
		return 0
	}
	inputRate, cacheReadRate, outputRate := ResolveProviderPricing(cs.ResolveProviderByURL(serverURL), modelName)
	if inputRate <= 0 && cacheReadRate <= 0 && outputRate <= 0 {
		return 0
	}
	cached := usage.PromptTokensDetails.CachedTokens
	nonCachedInput := max(usage.PromptTokens-cached, 0)
	return (float64(nonCachedInput)*inputRate +
		float64(cached)*cacheReadRate +
		float64(usage.CompletionTokens)*outputRate) / 1_000_000
}

// validateProviderPricing refuses a negative price, power or electricity figure rather than clamping it:
// a negative would subtract from a task's and a project's total, and the operator would learn that from a
// number instead of a message. It names the provider, the model and the field, because a model override is
// where the typo usually sits. An override nobody typed is nil and never refused.
func validateProviderPricing(providers []types.Provider) error {
	negative := func(row, field string, value float64) error {
		if value >= 0 {
			return nil
		}
		return fmt.Errorf("%w: %s: %s must be 0 or more, got %s", ErrInvalidConfig, row, field, trimNum(value))
	}
	for _, p := range providers {
		row := providerRowLabel(p, "")
		for _, f := range []struct {
			name  string
			value float64
		}{
			{"input_price", p.InputPrice},
			{"output_price", p.OutputPrice},
			{"cache_read_price", p.CacheReadPrice},
			{"cache_write_price", p.CacheWritePrice},
			{"power_consumption_w", p.PowerConsumptionW},
			{"electricity_cost_per_kwh", p.ElectricityCostPerKwh},
		} {
			if err := negative(row, f.name, f.value); err != nil {
				return err
			}
		}
		for _, m := range p.Models {
			modelRow := providerRowLabel(p, m.Name)
			for _, f := range []struct {
				name  string
				value *float64
			}{
				{"input_price", m.InputPrice},
				{"output_price", m.OutputPrice},
				{"cache_read_price", m.CacheReadPrice},
				{"cache_write_price", m.CacheWritePrice},
				{"power_consumption_w", m.PowerConsumptionW},
			} {
				if f.value == nil {
					continue
				}
				if err := negative(modelRow, f.name, *f.value); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
