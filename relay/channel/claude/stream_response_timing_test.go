// sudoapi: Measure Claude response timing from model content.

package claude

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const historyProgressFrame = "data: {\"type\":\"ping\",\"sudoapi_history\":{\"phase\":\"replaying\",\"completed_turns\":1,\"total_turns\":2}}\n\n"

type streamFlushRecorder struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
}

func (w *streamFlushRecorder) Flush() {
	w.ResponseRecorder.Flush()
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}

func TestClaudeFirstResponseTiming(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	t.Run("history progress and rate limit report no model response", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		common.TrackSSEPrelude(c)
		info := relaycommon.GenRelayInfoClaude(c, &dto.ClaudeRequest{Stream: common.GetPointer(true)})
		info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "claude-fixture"}
		info.DisablePing = true
		body := historyProgressFrame + "data: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"fixture limit\"}}\n\n"
		usage, failure := ClaudeStreamHandler(c, &http.Response{Body: io.NopCloser(strings.NewReader(body))}, info)
		require.Nil(t, usage)
		require.NotNil(t, failure)
		require.Equal(t, http.StatusTooManyRequests, failure.StatusCode)
		require.True(t, common.HasOnlySSEPrelude(c))
		require.Contains(t, w.Body.String(), "sudoapi_history")
		require.False(t, info.HasSendResponse())
	})

	t.Run("content sets the first response after progress and empty opening events", func(t *testing.T) {
		w := &streamFlushRecorder{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 3)}
		c, _ := gin.CreateTestContext(w)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
		common.TrackSSEPrelude(c)
		info := relaycommon.GenRelayInfoClaude(c, &dto.ClaudeRequest{Stream: common.GetPointer(true)})
		info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "claude-fixture"}
		info.DisablePing = true
		stream, origin := io.Pipe()
		defer stream.Close()
		modelStarts := make(chan time.Time, 1)
		go func() {
			defer origin.Close()
			const opening = `data: {"type":"message_start","message":{"id":"fixture","model":"claude-fixture","usage":{"input_tokens":12,"output_tokens":0}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

`
			if _, err := io.WriteString(origin, historyProgressFrame+opening); err != nil {
				return
			}
			for range 3 {
				select {
				case <-w.flushed:
				case <-ctx.Done():
					return
				}
			}
			modelStarts <- time.Now()
			_, _ = io.WriteString(origin, `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"model output"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}

data: {"type":"message_stop"}

`)
		}()
		usage, failure := ClaudeStreamHandler(c, &http.Response{Body: stream}, info)
		require.Nil(t, failure)
		require.NotNil(t, usage)
		require.Equal(t, 3, usage.CompletionTokens)
		require.Contains(t, w.Body.String(), "model output")
		require.True(t, info.HasSendResponse())
		require.False(t, info.FirstResponseTime.Before(<-modelStarts), "empty opening events are not model content")
	})
}

func TestClaudeModelContentFrames(t *testing.T) {
	for _, test := range []struct {
		name, frame string
		want        bool
	}{
		{"empty thinking start", `{"type":"content_block_start","content_block":{"type":"thinking","thinking":""}}`, false},
		{"thinking", `{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"first content"}}`, true},
		{"text in a start", `{"type":"content_block_start","content_block":{"type":"text","text":"first content"}}`, true},
		{"whitespace text", `{"type":"content_block_delta","delta":{"type":"text_delta","text":" "}}`, true},
		{"opaque reasoning", `{"type":"content_block_start","content_block":{"type":"redacted_thinking","data":"fixture"}}`, true},
		{"tool call", `{"type":"content_block_start","content_block":{"type":"tool_use","id":"fixture","name":"lookup"}}`, true},
		{"server tool call", `{"type":"content_block_start","content_block":{"type":"server_tool_use","id":"fixture","name":"lookup"}}`, true},
		{"tool arguments", `{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{"}}`, true},
		{"only a reasoning signature", `{"type":"content_block_delta","delta":{"type":"signature_delta","signature":"fixture"}}`, false},
		{"private accounting marker", `{"type":"sudoapi_committed_reply"}`, false},
		{"usage", `{"type":"message_delta","usage":{"output_tokens":3}}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, claudeFrameHasModelContent(test.frame))
		})
	}
}
