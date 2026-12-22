// sudoapi: Translate OpenAI reasoning effort to Claude Messages.

package relayconvert

import (
	"context"
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/stretchr/testify/require"
)

func TestClaudeOpenAIReasoningEffort(t *testing.T) {
	ctx := context.Background()
	meta := &convmeta.Values{}
	for _, protocol := range []string{"chat", "responses"} {
		for _, test := range []struct {
			model, effort, wantType string
			maxTokens               uint
			budget                  int
		}{
			{"claude-opus-5-5", "medium", "adaptive", 512, 0},
			{"claude-fable-5-2", "high", "adaptive", 512, 0},
			{"claude-fable-5", "low", "adaptive", 512, 0},
			{"claude-haiku-5-5", "low", "adaptive", 512, 0},
			{"claude-sonnet-5-5", "high", "adaptive", 512, 0},
			{"claude-opus-4-8", "medium", "adaptive", 512, 0},
			{"claude-haiku-4-5", "low", "enabled", 4096, 1280},
			{"claude-haiku-5-5", "", "", 512, 0},
		} {
			t.Run(protocol+"/"+test.model+"/"+test.effort, func(t *testing.T) {
				var got *dto.ClaudeRequest
				var err error
				switch protocol {
				case "chat":
					got, err = OpenAIChatRequestToClaudeMessages(ctx, meta, dto.GeneralOpenAIRequest{
						Model: test.model, ReasoningEffort: test.effort, MaxTokens: &test.maxTokens,
						Messages: []dto.Message{{Role: "user", Content: "hello"}},
					})
				case "responses":
					var request dto.OpenAIResponsesRequest
					raw := fmt.Sprintf(`{"model":%q,"reasoning":{"effort":%q},"input":"hello","max_output_tokens":%d}`,
						test.model, test.effort, test.maxTokens)
					require.NoError(t, kitutil.Unmarshal([]byte(raw), &request))
					got, err = OpenAIResponsesRequestToClaudeMessages(ctx, meta, &request)
				}
				require.NoError(t, err)
				require.Equal(t, test.model, got.Model)
				require.Equal(t, test.maxTokens, *got.MaxTokens)
				if test.wantType == "" {
					require.Nil(t, got.Thinking)
					require.Empty(t, got.OutputConfig)
					return
				}
				require.NotNil(t, got.Thinking)
				require.Equal(t, test.wantType, got.Thinking.Type)
				if test.wantType == "enabled" {
					require.Equal(t, test.budget, *got.Thinking.BudgetTokens)
					require.Empty(t, got.OutputConfig)
				} else {
					require.Nil(t, got.Thinking.BudgetTokens)
					require.JSONEq(t, fmt.Sprintf(`{"effort":%q}`, test.effort), string(got.OutputConfig))
				}
			})
		}
	}
}
