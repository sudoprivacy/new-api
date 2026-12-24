// sudoapi: Preserve downstream Claude stream delivery failures.

package claude

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type failingStreamWriter struct {
	*httptest.ResponseRecorder
	match string
}

func (w *failingStreamWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.match) {
		return 0, errors.New("test downstream socket detail")
	}
	return w.ResponseRecorder.Write(p)
}

func (w *failingStreamWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

type failingFlushWriter struct{ *httptest.ResponseRecorder }

func (w *failingFlushWriter) FlushError() error { return errors.New("test flush detail") }

func TestClaudeStreamDownstreamWriteFailure(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const body = `data: {"type":"message_start","message":{"id":"msg","model":"fixture","usage":{"input_tokens":12,"output_tokens":1}}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"fixture-fragment"}}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}

data: {"type":"message_stop"}

`
	for _, tc := range []struct {
		name, match string
		format      types.RelayFormat
		full        bool
	}{
		{"messages_start", "event: message_start", types.RelayFormatClaude, false},
		{"messages_body", "fixture-fragment", types.RelayFormatClaude, false},
		{"chat_body", "fixture-fragment", types.RelayFormatOpenAI, false},
		{"responses_body", "fixture-fragment", types.RelayFormatOpenAIResponses, false},
		{"messages_terminal_usage", "event: message_delta", types.RelayFormatClaude, true},
		{"messages_stop", "event: message_stop", types.RelayFormatClaude, true},
		{"chat_done", "[DONE]", types.RelayFormatOpenAI, true},
		{"responses_done", "event: response.completed", types.RelayFormatOpenAIResponses, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &failingStreamWriter{httptest.NewRecorder(), tc.match}
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			info := &relaycommon.RelayInfo{RelayFormat: tc.format, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "fixture"}, DisablePing: true}
			usage, failure := ClaudeStreamHandler(c, &http.Response{Body: io.NopCloser(strings.NewReader(body))}, info)
			require.NotNil(t, failure)
			require.Equal(t, "downstream_write_error", string(failure.GetErrorCode()))
			require.True(t, types.IsSkipRetryError(failure))
			require.NotContains(t, failure.ToClaudeError().Message, "socket detail")
			require.NotNil(t, usage)
			require.Equal(t, !tc.full, usage.Partial)
			require.Equal(t, 12, usage.PromptTokens)
			if tc.full {
				require.Equal(t, 7, usage.CompletionTokens)
			}
			require.NotContains(t, w.Body.String(), "[DONE]")
		})
	}
}

func TestClaudeStreamDownstreamFlushFailure(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	c, _ := gin.CreateTestContext(&failingFlushWriter{httptest.NewRecorder()})
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "fixture"}, DisablePing: true}
	resp := &http.Response{Body: io.NopCloser(strings.NewReader("data: {\"type\":\"ping\"}\n\n"))}
	usage, failure := ClaudeStreamHandler(c, resp, info)
	require.Nil(t, usage)
	require.NotNil(t, failure)
	require.Equal(t, "downstream_write_error", string(failure.GetErrorCode()))
	require.True(t, types.IsSkipRetryError(failure))
	require.NotContains(t, failure.Error(), "test flush detail")
}

func TestClaudeLocalDeliveryErrorIdentity(t *testing.T) {
	failure := downstreamWriteError(context.Canceled)
	require.True(t, isStreamDeliveryFailure(failure))
	require.Equal(t, 499, failure.StatusCode)
	require.Equal(t, "client_disconnected", string(failure.GetErrorCode()))
	require.False(t, isStreamDeliveryFailure(types.WithClaudeError(types.ClaudeError{Type: "downstream_write_error", Message: "upstream error"}, http.StatusBadGateway)))
}

func TestClaudeStreamFailedKeepaliveStopsUpstream(t *testing.T) {
	s := operation_setting.GetGeneralSetting()
	oldEnabled, oldSeconds, oldTimeout := s.PingIntervalEnabled, s.PingIntervalSeconds, constant.StreamingTimeout
	s.PingIntervalEnabled, s.PingIntervalSeconds, constant.StreamingTimeout = true, 1, 30
	t.Cleanup(func() {
		s.PingIntervalEnabled, s.PingIntervalSeconds, constant.StreamingTimeout = oldEnabled, oldSeconds, oldTimeout
	})
	c, _ := gin.CreateTestContext(&failingStreamWriter{httptest.NewRecorder(), ": PING"})
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "fixture"}}
	r, w := io.Pipe()
	defer w.Close()
	finished := make(chan struct{})
	var failure *types.NewAPIError
	var hasUsage bool
	go func() {
		usage, err := ClaudeStreamHandler(c, &http.Response{Body: r}, info)
		failure, hasUsage = err, usage != nil
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		_ = w.Close()
		<-finished
		t.Fatal("upstream still open after downstream keepalive failed")
	}
	require.False(t, hasUsage)
	require.NotNil(t, failure)
	require.Equal(t, "downstream_write_error", string(failure.GetErrorCode()))
	require.Equal(t, relaycommon.StreamEndReasonPingFail, info.StreamStatus.EndReason)
	require.True(t, types.IsSkipRetryError(failure))
}
