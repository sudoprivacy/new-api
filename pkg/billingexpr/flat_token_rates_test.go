// sudoapi: Expose exact flat token rates for expression-backed pricing.
package billingexpr

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFlatTokenRates(t *testing.T) {
	rates, ok := FlatTokenRates(`tier("base", p * 4 + c * 20 + cr * 0.2 + cc * 5 + cc1h * 8)`)
	require.True(t, ok)
	require.Equal(t, map[string]float64{"p": 4, "c": 20, "cr": 0.2, "cc": 5, "cc1h": 8}, rates)
	for _, expression := range []string{
		`len <= 200000 ? tier("short", p * 4 + c * 20) : tier("long", p * 8 + c * 40)`,
		`tier("base", p * 4 + c * 20) * (header("x") == "yes" ? 2 : 1)`,
		`p * 4 + c * 20 + cr * -1`,
		`p * 4 + c * 20 + p * 2`,
	} {
		_, ok := FlatTokenRates(expression)
		require.False(t, ok, expression)
	}
}
