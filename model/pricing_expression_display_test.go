// sudoapi: Expose exact flat token rates for expression-backed pricing.
package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPricingFlatExpressionRatios(t *testing.T) {
	for _, model := range []struct {
		expr  string
		input float64
	}{
		{`tier("base", p * 4 + c * 20 + cr * 0.2 + cc * 5 + cc1h * 8)`, 4},
		{`tier("base", p * 2 + c * 10 + cr * 0.1 + cc * 2.5 + cc1h * 4)`, 2},
	} {
		pricing := Pricing{BillingExpr: model.expr, ModelRatio: 37.5, CompletionRatio: 1}
		pricing.populateFlatExpressionRatios()
		require.Equal(t, model.expr, pricing.BillingExpr)
		require.Equal(t, model.input/2, pricing.ModelRatio)
		require.Equal(t, 5.0, pricing.CompletionRatio)
		require.InDelta(t, 0.05, *pricing.CacheRatio, 1e-12)
		require.Equal(t, 1.25, *pricing.CreateCacheRatio)
	}
}
