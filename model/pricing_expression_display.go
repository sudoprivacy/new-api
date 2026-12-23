// sudoapi: Expose exact flat token rates for expression-backed pricing.
package model

import "github.com/QuantumNous/new-api/pkg/billingexpr"

// Keep legacy price consumers consistent with the actual billing contract for
// a flat rate expression. The expression remains authoritative for settlement
// (including 1h cache writes, which the legacy ratio shape cannot represent).
func (pricing *Pricing) populateFlatExpressionRatios() {
	rates, ok := billingexpr.FlatTokenRates(pricing.BillingExpr)
	if !ok {
		return
	}
	for variable := range rates {
		switch variable {
		case "p", "c", "cr", "cc", "cc1h":
		default:
			return
		}
	}
	input, output := rates["p"], rates["c"]
	pricing.ModelRatio = input / 2
	pricing.CompletionRatio = output / input
	pricing.ModelPrice = 0
	pricing.QuotaType = 0
	// Unpriced input subcategories are included in p by billingexpr.
	cacheRead, cacheWrite := input, input
	if rate, ok := rates["cr"]; ok {
		cacheRead = rate
	}
	if rate, ok := rates["cc"]; ok {
		cacheWrite = rate
	}
	cacheRatio, createCacheRatio := cacheRead/input, cacheWrite/input
	pricing.CacheRatio = &cacheRatio
	pricing.CreateCacheRatio = &createCacheRatio
}
