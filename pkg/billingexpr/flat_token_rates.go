// sudoapi: Expose exact flat token rates for expression-backed pricing.
package billingexpr

import (
	"math"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
)

// FlatTokenRates recognizes an unconditional sum of token prices, optionally
// wrapped in a single named tier. More expressive contracts have no single
// price per token and remain represented by the original billing expression.
func FlatTokenRates(expression string) (map[string]float64, bool) {
	_, body := ParseExprVersion(expression)
	tree, err := parser.Parse(body)
	if err != nil {
		return nil, false
	}
	node := tree.Node
	if call, ok := node.(*ast.CallNode); ok {
		function, named := call.Callee.(*ast.IdentifierNode)
		if !named || function.Value != "tier" || len(call.Arguments) != 2 {
			return nil, false
		}
		if _, ok := call.Arguments[0].(*ast.StringNode); !ok {
			return nil, false
		}
		node = call.Arguments[1]
	}
	rates := make(map[string]float64)
	if !collectFlatTokenRates(node, rates) || rates["p"] <= 0 {
		return nil, false
	}
	if _, hasOutput := rates["c"]; !hasOutput {
		return nil, false
	}
	return rates, true
}

func collectFlatTokenRates(node ast.Node, rates map[string]float64) bool {
	binary, ok := node.(*ast.BinaryNode)
	if !ok {
		return false
	}
	if binary.Operator == "+" {
		return collectFlatTokenRates(binary.Left, rates) && collectFlatTokenRates(binary.Right, rates)
	}
	if binary.Operator != "*" {
		return false
	}
	variable, ok := binary.Left.(*ast.IdentifierNode)
	if !ok {
		return false
	}
	switch variable.Value {
	case "p", "c", "cr", "cc", "cc1h", "img", "img_o", "ai", "ao":
	default:
		return false
	}
	rate, ok := requestRuleNumber(binary.Right)
	if !ok || rate < 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return false
	}
	if _, repeated := rates[variable.Value]; repeated {
		return false
	}
	rates[variable.Value] = rate
	return true
}
