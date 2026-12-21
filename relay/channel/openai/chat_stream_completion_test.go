package openai

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIChatStreamRequiresCompletionEvidence(t *testing.T) {
	chunk := func(index int, content, reasonJSON string) string {
		return fmt.Sprintf("data: {\"id\":\"chatcmpl-fixture\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":%d,\"delta\":{\"content\":%q},\"finish_reason\":%s}]}\n\n",
			index, content, reasonJSON)
	}
	first := chunk(0, "partial text", "null")
	firstDone := chunk(0, "", `"stop"`)
	secondDone := chunk(1, "another choice", `"length"`)
	reportedUsage := "data: {\"id\":\"chatcmpl-fixture\",\"model\":\"gpt-4o\",\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":7,\"total_tokens\":107}}\n\n"
	for _, trial := range []struct {
		name           string
		stream         string
		choices        int
		incomplete     bool
		withUsage      bool
		partialVisible bool
	}{
		{"transport EOF without terminal", first, 1, true, true, true},
		{"usage chunk is not a choice terminal", first + reportedUsage, 1, true, true, true},
		{"empty origin", "", 1, true, false, false},
		{"one of two expected choices missing", first + firstDone, 2, true, true, true},
		{"explicit terminal without DONE", first + firstDone + reportedUsage, 1, false, true, true},
		{"both choices explicitly terminal", first + secondDone + firstDone, 2, false, true, true},
		{"explicit upstream DONE", first + "data: [DONE]\n\n", 1, false, true, true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			output := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(output)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			info := &relaycommon.RelayInfo{
				RelayFormat: types.RelayFormatOpenAI,
				RelayMode:   relayconstant.RelayModeChatCompletions,
				Request:     &dto.GeneralOpenAIRequest{N: &trial.choices},
				ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
				DisablePing: true,
			}
			response := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(trial.stream)),
			}
			usage, failure := OaiStreamHandler(c, info, response)
			if trial.partialVisible {
				require.Contains(t, output.Body.String(), "partial text")
			}
			if trial.incomplete {
				require.NotNil(t, failure)
				require.Equal(t, http.StatusBadGateway, failure.StatusCode)
				require.Equal(t, "upstream_stream_interrupted", failure.ToOpenAIError().Type)
				require.True(t, types.IsSkipRetryError(failure))
				require.NotContains(t, output.Body.String(), "[DONE]")
			} else {
				require.Nil(t, failure)
				require.Contains(t, output.Body.String(), "[DONE]")
			}
			if trial.withUsage {
				require.NotNil(t, usage)
				require.Equal(t, trial.incomplete, usage.Partial)
			} else {
				require.Nil(t, usage)
			}
			if strings.Contains(trial.stream, reportedUsage) {
				require.Equal(t, 7, usage.CompletionTokens)
			}
		})
	}
}
