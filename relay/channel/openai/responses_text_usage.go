// sudoapi: Preserve token usage reported by Responses terminal events.

package openai

import "github.com/QuantumNous/new-api/relaykit/dto"

func responsesTextUsage(reported *dto.Usage) dto.Usage {
	if reported == nil {
		return dto.Usage{}
	}
	usage := dto.Usage{
		PromptTokens:     reported.InputTokens,
		CompletionTokens: reported.OutputTokens,
		TotalTokens:      reported.TotalTokens,
	}
	if reported.InputTokensDetails != nil {
		usage.PromptTokensDetails.CachedTokens = reported.InputTokensDetails.CachedTokens
		usage.PromptTokensDetails.CacheWriteTokens = reported.InputTokensDetails.CacheWriteTokens
	}
	return usage
}
