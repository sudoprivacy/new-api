// sudoapi: Translate OpenAI reasoning effort to Claude Messages.

package claude

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
)

// ApplyOpenAIReasoningEffort translates the shared effort values. Older models
// still receive the existing approximation with a fixed token budget.
func ApplyOpenAIReasoningEffort(request *dto.ClaudeRequest, effort string) {
	var budget int
	switch effort {
	case "low":
		budget = 1280
	case "medium":
		budget = 2048
	case "high":
		budget = 4096
	default:
		return
	}

	if usesAdaptiveEffort(request.Model) {
		if request.Thinking == nil || request.Thinking.Type != "adaptive" {
			request.Thinking = &dto.Thinking{Type: "adaptive"}
		}
		request.OutputConfig = fmt.Appendf(nil, `{"effort":%q}`, effort)
		return
	}

	request.Thinking = &dto.Thinking{
		Type:         "enabled",
		BudgetTokens: kitutil.GetPointer(budget),
	}
}

func usesAdaptiveEffort(model string) bool {
	model = strings.TrimPrefix(model, "anthropic/")
	for _, family := range []string{
		"claude-opus-4-7", "claude-opus-4-8", "claude-opus-5", "claude-sonnet-5",
		"claude-haiku-5", "claude-fable-5", "claude-mythos-5",
	} {
		if model == family || strings.HasPrefix(model, family+"-") {
			return true
		}
	}
	return model == "claude-mythos-preview"
}
