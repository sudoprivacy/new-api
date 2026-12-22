// sudoapi: Protocol-specific OpenAI usage serialization.

package dto

import (
	"encoding/json"

	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
)

// DecodeOpenAIInputUsage reads the Responses and Images usage shape without
// adding its fields to Chat Completions output or changing embedded Usage DTOs.
func DecodeOpenAIInputUsage(data []byte) (*Usage, error) {
	type usageAlias Usage
	var wire *struct {
		usageAlias
		InputTokens         int                 `json:"input_tokens"`
		OutputTokens        int                 `json:"output_tokens"`
		InputTokensDetails  *InputTokenDetails  `json:"input_tokens_details"`
		OutputTokensDetails *OutputTokenDetails `json:"output_tokens_details"`
	}
	if err := kitutil.Unmarshal(data, &wire); err != nil {
		return nil, err
	}
	if wire == nil {
		return nil, nil
	}
	usage := Usage(wire.usageAlias)
	usage.InputTokens = wire.InputTokens
	usage.OutputTokens = wire.OutputTokens
	usage.InputTokensDetails = wire.InputTokensDetails
	if wire.OutputTokensDetails != nil {
		usage.CompletionTokenDetails = *wire.OutputTokensDetails
	}
	return &usage, nil
}

func (r *OpenAIResponsesResponse) UnmarshalJSON(data []byte) error {
	type responseAlias OpenAIResponsesResponse
	var wire struct {
		responseAlias
		Usage json.RawMessage `json:"usage"`
	}
	if err := kitutil.Unmarshal(data, &wire); err != nil {
		return err
	}
	if len(wire.Usage) > 0 {
		usage, err := DecodeOpenAIInputUsage(wire.Usage)
		if err != nil {
			return err
		}
		wire.responseAlias.Usage = usage
	}
	*r = OpenAIResponsesResponse(wire.responseAlias)
	return nil
}

func (r OpenAIResponsesResponse) MarshalJSON() ([]byte, error) {
	type responseAlias OpenAIResponsesResponse
	type responseUsage struct {
		InputTokens         int                `json:"input_tokens"`
		OutputTokens        int                `json:"output_tokens"`
		TotalTokens         int                `json:"total_tokens"`
		InputTokensDetails  *InputTokenDetails `json:"input_tokens_details"`
		OutputTokensDetails OutputTokenDetails `json:"output_tokens_details"`
	}
	var usage *responseUsage
	if r.Usage != nil {
		usage = &responseUsage{
			InputTokens:         r.Usage.InputTokens,
			OutputTokens:        r.Usage.OutputTokens,
			TotalTokens:         r.Usage.TotalTokens,
			InputTokensDetails:  r.Usage.InputTokensDetails,
			OutputTokensDetails: r.Usage.CompletionTokenDetails,
		}
		if usage.InputTokens == 0 {
			usage.InputTokens = r.Usage.PromptTokens
		}
		if usage.OutputTokens == 0 {
			usage.OutputTokens = r.Usage.CompletionTokens
		}
		if usage.InputTokensDetails == nil && r.Usage.PromptTokensDetails != (InputTokenDetails{}) {
			details := r.Usage.PromptTokensDetails
			usage.InputTokensDetails = &details
		}
	}
	return kitutil.Marshal(struct {
		responseAlias
		Usage *responseUsage `json:"usage"`
	}{responseAlias(r), usage})
}

func (usage BillingUsage) MarshalJSON() ([]byte, error) {
	type Alias BillingUsage
	type OpenAIUsage struct {
		PromptTokens         int    `json:"prompt_tokens"`
		CompletionTokens     int    `json:"completion_tokens"`
		TotalTokens          int    `json:"total_tokens"`
		PromptCacheHitTokens int    `json:"prompt_cache_hit_tokens,omitempty"`
		UsageSemantic        string `json:"usage_semantic,omitempty"`
		UsageSource          string `json:"usage_source,omitempty"`

		PromptTokensDetails    InputTokenDetails  `json:"prompt_tokens_details"`
		CompletionTokenDetails OutputTokenDetails `json:"completion_tokens_details"`

		InputTokens        int                `json:"input_tokens,omitempty"`
		OutputTokens       int                `json:"output_tokens,omitempty"`
		InputTokensDetails *InputTokenDetails `json:"input_tokens_details,omitempty"`

		// OpenRouter Params
		Cost any `json:"cost,omitempty"`
		// sudoapi: Quota in chat completions usage for sudowork.
		Quota int `json:"quota,omitempty"`
	}
	var oaiUsage *OpenAIUsage
	if usage.OpenAIUsage != nil {
		oaiUsage = &OpenAIUsage{
			PromptTokens:           usage.OpenAIUsage.PromptTokens,
			CompletionTokens:       usage.OpenAIUsage.CompletionTokens,
			TotalTokens:            usage.OpenAIUsage.TotalTokens,
			PromptCacheHitTokens:   usage.OpenAIUsage.PromptCacheHitTokens,
			UsageSemantic:          usage.OpenAIUsage.UsageSemantic,
			UsageSource:            usage.OpenAIUsage.UsageSource,
			PromptTokensDetails:    usage.OpenAIUsage.PromptTokensDetails,
			CompletionTokenDetails: usage.OpenAIUsage.CompletionTokenDetails,
			InputTokens:            usage.OpenAIUsage.InputTokens,
			OutputTokens:           usage.OpenAIUsage.OutputTokens,
			InputTokensDetails:     usage.OpenAIUsage.InputTokensDetails,
			Cost:                   usage.OpenAIUsage.Cost,
			Quota:                  usage.OpenAIUsage.Quota,
		}
	}

	return kitutil.Marshal(struct {
		Alias
		OpenAIUsage *OpenAIUsage `json:"openai_usage,omitempty"`
	}{Alias(usage), oaiUsage})
}
