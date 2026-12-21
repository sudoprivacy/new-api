package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestRelayErrorAfterKeepalive(t *testing.T) {
	for _, format := range []types.RelayFormat{types.RelayFormatClaude, types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses, types.RelayFormatGemini} {
		t.Run(string(format), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			helper.SetEventStreamHeaders(c)
			require.NoError(t, helper.PingData(c))
			writeRelayError(c, format, types.NewErrorWithStatusCode(errors.New("controlled failure"), types.ErrorCodeBadResponseStatusCode, http.StatusBadRequest))
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
			body := recorder.Body.String()
			require.True(t, strings.HasPrefix(body, ": PING\n\n"), body)
			require.Contains(t, body, "controlled failure")
			require.Contains(t, body, "data:")
			require.True(t, strings.HasSuffix(body, "\n\n"), body)
			if format == types.RelayFormatClaude || format == types.RelayFormatOpenAIResponses {
				require.Contains(t, strings.ReplaceAll(body, ": ", ":"), "event:error\n")
				require.Contains(t, body, `"type":"error"`)
			}
			require.NotContains(t, body, "message_stop")
			require.NotContains(t, body, "[DONE]")
		})
	}
}

func TestRelayErrorBeforeFirstKeepalive(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	helper.SetEventStreamHeaders(c)
	writeRelayError(c, types.RelayFormatClaude, types.NewErrorWithStatusCode(errors.New("bad request"), types.ErrorCodeBadResponseStatusCode, http.StatusBadRequest))
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Equal(t, "application/json; charset=utf-8", recorder.Header().Get("Content-Type"))
	require.JSONEq(t, `{"type":"error","error":{"type":"new_api_error","message":"bad request"}}`, recorder.Body.String())
}

func TestRelayErrorAfterClientDisconnect(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	ctx, cancel := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
	helper.SetEventStreamHeaders(c)
	require.NoError(t, helper.PingData(c))
	before := recorder.Body.String()
	cancel()
	writeRelayError(c, types.RelayFormatClaude, types.NewErrorWithStatusCode(errors.New("failed"), types.ErrorCodeBadResponseStatusCode, http.StatusBadRequest))
	require.Equal(t, before, recorder.Body.String())
}

// sudoapi: A committed Claude stream conveys the upstream status in its terminal event.
func TestClaudeTerminalErrorPreservesUpstreamHTTPFailure(t *testing.T) {
	for _, tc := range []struct {
		status int
		kind   string
	}{
		{429, "upstream_rate_limit"},
		{503, "no_available_accounts"},
		{409, "checkpoint_mismatch"},
		{409, "unknown_session"},
		{409, "conversation_in_progress"},
		{409, "session_backend_conflict"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			resp := &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(
				fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":"test failure"}}`, tc.kind)))}
			err := service.RelayErrorHandler(c, resp, false)
			if tc.kind == "conversation_in_progress" || tc.kind == "session_backend_conflict" {
				require.False(t, shouldRetry(c, err, 3, false))
			}
			helper.SetEventStreamHeaders(c)
			require.NoError(t, helper.PingData(c))
			if tc.kind == "unknown_session" {
				require.False(t, shouldRetry(c, err, 3, false))
			}
			writeRelayError(c, types.RelayFormatClaude, err)
			require.Equal(t, http.StatusOK, recorder.Code)
			_, data, ok := strings.Cut(recorder.Body.String(), "data:")
			require.True(t, ok)
			if tc.kind == "session_backend_conflict" {
				require.JSONEq(t, `{"type":"error","error":{"type":"session_backend_conflict","message":"test failure","code":409,"error_type":"invalid_request_error","should_retry":false}}`, data)
			} else {
				require.JSONEq(t, fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":"test failure","code":%d}}`, tc.kind, tc.status), data)
			}
		})
	}
}

func TestCommittedClaudeErrorCannotRequestChannelRetry(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	internal := types.NewError(errors.New("model mapping"), types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	require.True(t, shouldRetry(c, internal, 3, false))
	upstream := types.WithClaudeError(types.ClaudeError{Type: "channel:error"}, 503, types.ErrOptionWithSkipRetry())
	require.False(t, shouldRetry(c, upstream, 3, false))
}

func TestClaudeCapacityRetryAfterTransportPrelude(t *testing.T) {
	for _, tc := range []struct {
		name, kind, message                          string
		status, retries                              int
		untracked, canceled, pinned, skipRetry, want bool
	}{
		{name: "SDK rate limit", kind: "upstream_rate_limit", status: 429, retries: 1, want: true},
		{name: "provider rate limit", kind: "rate_limit_error", status: 429, retries: 1, want: true},
		{name: "native concurrency limit", kind: "gateway_concurrency_limit", status: 429, retries: 1, want: true},
		{name: "native queue full", kind: "gateway_queue_full", status: 429, retries: 1, want: true},
		{name: "billing quota", kind: "rate_limit_exceeded", status: 429, retries: 1},
		{name: "native admission", kind: "no_available_accounts", message: "No available accounts: no schedulable capacity", status: 503, retries: 1, want: true},
		{name: "native SDK worker unavailable", kind: "backend_unavailable", status: 503, retries: 1, want: true},
		{name: "native SDK worker unavailable with wrong status", kind: "backend_unavailable", status: 502, retries: 1},
		{name: "native SDK account access denied", kind: "upstream_access_denied", status: 403, retries: 1, want: true},
		{name: "native SDK account access denied with wrong status", kind: "upstream_access_denied", status: 502, retries: 1},
		{name: "caller permission denied", kind: "permission_error", status: 403, retries: 1},
		{name: "unknown 429", kind: "api_error", status: 429, retries: 1},
		{name: "upstream overload", kind: "upstream_overloaded", status: 503, retries: 1},
		{name: "untracked stream", kind: "upstream_rate_limit", status: 429, retries: 1, untracked: true},
		{name: "canceled client", kind: "upstream_rate_limit", status: 429, retries: 1, canceled: true},
		{name: "pinned channel", kind: "upstream_rate_limit", status: 429, retries: 1, pinned: true},
		{name: "explicit skip", kind: "upstream_rate_limit", status: 429, retries: 1, skipRetry: true},
		{name: "budget spent", kind: "upstream_rate_limit", status: 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(out)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
			if !tc.untracked {
				common.TrackSSEPrelude(c)
			}
			if tc.pinned {
				c.Set("specific_channel_id", 42)
			}
			helper.SetEventStreamHeaders(c)
			require.NoError(t, helper.PingData(c))
			helper.ClaudeChunkData(c, dto.ClaudeResponse{Type: "ping"}, `{"type":"ping","sudoapi_history":{"phase":"replaying","completed_turns":72,"total_turns":116}}`)
			require.Contains(t, out.Body.String(), `"completed_turns":72`)
			if tc.canceled {
				cancel()
			}
			failure := types.WithClaudeError(types.ClaudeError{Type: tc.kind, Message: tc.message}, tc.status)
			if tc.skipRetry {
				types.ErrOptionWithSkipRetry()(failure)
			}
			require.Equal(t, tc.want, shouldRetry(c, failure, tc.retries, false))
		})
	}
}

func TestClaudeRetryDoesNotResumeAfterUnclassifiedWrites(t *testing.T) {
	for _, frame := range []string{"message_start", "content_block_delta", "future_frame", "unclassified bytes"} {
		t.Run(frame, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			common.TrackSSEPrelude(c)
			helper.SetEventStreamHeaders(c)
			require.NoError(t, helper.PingData(c))
			if frame == "unclassified bytes" {
				_, err := c.Writer.WriteString("unclassified bytes")
				require.NoError(t, err)
			} else {
				helper.ClaudeChunkData(c, dto.ClaudeResponse{Type: frame}, fmt.Sprintf(`{"type":%q}`, frame))
			}
			require.NoError(t, helper.PingData(c))
			failure := types.WithClaudeError(types.ClaudeError{Type: "upstream_rate_limit"}, http.StatusTooManyRequests)
			require.False(t, shouldRetry(c, failure, 1, false))
			unavailable := types.WithClaudeError(types.ClaudeError{Type: "backend_unavailable"}, http.StatusServiceUnavailable)
			require.False(t, shouldRetry(c, unavailable, 1, false))
			denied := types.WithClaudeError(types.ClaudeError{Type: "upstream_access_denied"}, http.StatusForbidden)
			require.False(t, shouldRetry(c, denied, 1, false))
		})
	}
}
