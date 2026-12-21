// sudoapi: Require Responses terminal evidence before completing a translated reply.

package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestConvertedResponsesRejectMissingTerminalEvent(t *testing.T) {
	service.InitTokenEncoders()
	const created = "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"in_progress\"}}\n\n"
	const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Visible partial fixture.\",\"output_index\":0,\"content_index\":0}\n\n"
	const done = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"completed\",\"usage\":{\"input_tokens\":12,\"output_tokens\":8,\"total_tokens\":20}}}\n\n"
	for _, trial := range []struct {
		name    string
		format  types.RelayFormat
		handler func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
		stream  bool
	}{
		{"streaming chat", types.RelayFormatOpenAI, OaiResponsesToChatStreamHandler, true},
		{"streaming Claude", types.RelayFormatClaude, OaiResponsesToChatStreamHandler, true},
		{"buffered chat", types.RelayFormatOpenAI, OaiResponsesToChatBufferedStreamHandler, false},
		{"buffered Claude", types.RelayFormatClaude, OaiResponsesToChatBufferedStreamHandler, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			for _, complete := range []bool{false, true} {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				info := &relaycommon.RelayInfo{
					RelayFormat: trial.format, RelayMode: relayconstant.RelayModeResponses, DisablePing: true,
					ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
				}
				body := created + delta
				if complete {
					body += done
				}
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader(body))}
				usage, failure := trial.handler(c, info, resp)
				output := recorder.Body.String()
				if complete {
					require.Nil(t, failure)
					require.NotNil(t, usage)
					require.Equal(t, 8, usage.CompletionTokens)
					require.Contains(t, output, "Visible partial fixture.")
				} else {
					require.NotNil(t, failure, "the gateway cannot synthesize success after upstream EOF")
					require.Equal(t, "upstream_stream_interrupted", failure.ToOpenAIError().Type)
					require.True(t, types.IsSkipRetryError(failure))
					require.NotContains(t, output, "[DONE]")
					require.NotContains(t, output, "message_stop")
					if trial.stream {
						require.Contains(t, output, "Visible partial fixture.")
						require.NotNil(t, usage)
						require.True(t, usage.Partial)
					} else {
						require.Empty(t, output)
						require.Nil(t, usage)
					}
				}
			}
		})
	}
}
