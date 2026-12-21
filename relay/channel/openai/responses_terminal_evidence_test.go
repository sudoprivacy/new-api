// sudoapi: Preserve the distinction between Responses terminal events and transport EOF.

package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIResponsesStreamRequiresTerminalEvent(t *testing.T) {
	service.InitTokenEncoders()
	const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Visible partial fixture.\"}\n\n"
	const outputDone = "data: {\"type\":\"response.output_text.done\",\"text\":\"Visible partial fixture.\"}\n\n"
	const completed = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"completed\",\"usage\":{\"input_tokens\":12,\"output_tokens\":8,\"total_tokens\":20}}}\n\n"
	const compatibleDone = "data: {\"type\":\"response.done\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"completed\"}}\n\n"
	const incomplete = "data: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n"
	const rejected = "data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"Fixture failure\"}}}\n\n"
	const explicitError = "data: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"Fixture failure\"}\n\n"
	const sentinel = "data: [DONE]\n\n"

	for _, trial := range []struct {
		name       string
		wire       string
		truncated  bool
		loggedFail bool
	}{
		{name: "no frames", truncated: true, loggedFail: true},
		{name: "transport EOF after partial output", wire: delta, truncated: true, loggedFail: true},
		{name: "text item done without response terminal", wire: delta + outputDone, truncated: true, loggedFail: true},
		{name: "legacy transport sentinel alone", wire: delta + sentinel, truncated: true, loggedFail: true},
		{name: "official completion then EOF", wire: delta + completed},
		{name: "compatible response done then EOF", wire: delta + compatibleDone},
		{name: "explicit incomplete after the output limit", wire: delta + incomplete},
		{name: "explicit failed response remains forwarded", wire: delta + rejected, loggedFail: true},
		{name: "explicit error remains forwarded", wire: delta + explicitError, loggedFail: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			info := &relaycommon.RelayInfo{
				RelayMode: relayconstant.RelayModeResponses, RelayFormat: types.RelayFormatOpenAIResponses,
				ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gpt-5.1"},
				DisablePing: true,
			}
			response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
				Body: io.NopCloser(strings.NewReader(trial.wire))}
			usage, err := OaiResponsesStreamHandler(c, info, response)

			if strings.Contains(trial.wire, delta) {
				require.Contains(t, recorder.Body.String(), "Visible partial fixture.")
			}
			if trial.truncated {
				require.NotNil(t, err, "transport shutdown cannot prove a Responses terminal event")
				require.Equal(t, http.StatusBadGateway, err.StatusCode)
				require.Equal(t, "upstream_stream_interrupted", err.ToOpenAIError().Type)
				require.True(t, types.IsSkipRetryError(err))
				require.NotContains(t, recorder.Body.String(), "response.completed")
				if trial.wire == "" {
					require.Nil(t, usage)
				} else {
					require.NotNil(t, usage)
					require.True(t, usage.Partial)
					require.Positive(t, usage.CompletionTokens)
				}
			} else {
				require.Nil(t, err)
				require.NotNil(t, usage)
				require.Contains(t, recorder.Body.String(), strings.TrimPrefix(trial.wire[strings.LastIndex(trial.wire, "data: "):], "data: "))
				if strings.Contains(trial.wire, completed) {
					require.Equal(t, 8, usage.CompletionTokens)
				}
			}
			require.Equal(t, trial.loggedFail, info.StreamStatus.HasErrors())
		})
	}
}
