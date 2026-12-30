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

func TestClaudeRelayErrorPreservesLocalRequestID(t *testing.T) {
	const requestID = "receipt-fixture-19"
	const originalMessage = "The SDK backend could not complete the request; inspect its private receipt"
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("streaming=%t", streaming), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			c.Request.Header.Set("Request-Id", "untrusted-caller-id")
			c.Set(common.RequestIdKey, requestID)
			if streaming {
				helper.SetEventStreamHeaders(c)
				require.NoError(t, helper.PingData(c))
			}
			failure := types.WithClaudeError(types.ClaudeError{
				Type: "backend_execution_error", Message: originalMessage,
			}, http.StatusBadGateway)
			failure.SetMessage(common.MessageWithRequestId(failure.Error(), requestID))
			writeRelayError(c, types.RelayFormatClaude, failure)
			body := recorder.Body.String()
			if streaming {
				require.Equal(t, http.StatusOK, recorder.Code)
				require.Contains(t, strings.ReplaceAll(body, ": ", ":"), "event:error\n")
				_, body, _ = strings.Cut(body, "data:")
			} else {
				require.Equal(t, http.StatusBadGateway, recorder.Code)
			}
			var envelope struct {
				RequestID string            `json:"request_id"`
				Error     types.ClaudeError `json:"error"`
			}
			require.NoError(t, common.UnmarshalJsonStr(strings.TrimSpace(body), &envelope))
			assertRequest := common.MessageWithRequestId(originalMessage, requestID)
			require.Equal(t, assertRequest, envelope.Error.Message)
			require.Equal(t, requestID, envelope.RequestID)
			require.Equal(t, "backend_execution_error", envelope.Error.Type)
			require.NotContains(t, body, "untrusted-caller-id")
		})
	}
}

func TestClaudeRelayPublishesStandardRequestIDHeader(t *testing.T) {
	const requestID = "receipt-fixture-20"
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("{"))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Request-Id", "untrusted-caller-id")
	c.Set(common.RequestIdKey, requestID)
	Relay(c, types.RelayFormatClaude)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Equal(t, requestID, recorder.Header().Get("Request-Id"))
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

func TestClaudeCodeRecognizesInterruptedThinkingStream(t *testing.T) {
	for _, tc := range []struct {
		name, userAgent, hint, wireType string
	}{
		{"Claude Code", "claude-cli/2.1.348 (external, cli)", "", "api_error"},
		{"SudoCode", "sudocode/0.2.48", "", "upstream_stream_interrupted"},
		{"No retry", "claude-cli/2.1.348 (external, cli)", "false", "upstream_stream_interrupted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			c.Request.Header.Set("User-Agent", tc.userAgent)
			response := &http.Response{
				StatusCode: http.StatusBadGateway,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"upstream_stream_interrupted","message":"The stream ended before completion."}}`)),
			}
			if tc.hint != "" {
				response.Header.Set("X-Should-Retry", tc.hint)
			}
			failure := service.DecodeClaudeHTTPError(c, response, "")
			helper.SetEventStreamHeaders(c)
			c.SSEvent("content_block_start", gin.H{"type": "content_block_start", "index": 0, "content_block": gin.H{"type": "thinking", "thinking": ""}})
			c.Writer.Flush()
			writeRelayError(c, types.RelayFormatClaude, failure)
			require.Equal(t, http.StatusOK, recorder.Code)
			body := recorder.Body.String()
			require.Contains(t, body, `"type":"thinking"`)
			_, terminal, ok := strings.Cut(strings.ReplaceAll(body, ": ", ":"), "event:error\ndata:")
			require.True(t, ok, body)
			// The original status and category remain visible to internal callers.
			require.Equal(t, http.StatusBadGateway, failure.StatusCode)
			require.Equal(t, "upstream_stream_interrupted", failure.ToClaudeError().Type)
			require.Contains(t, terminal, fmt.Sprintf(`"type":%q`, tc.wireType))
			require.Contains(t, terminal, `"code":502`)
			require.NotContains(t, terminal, "message_stop")
			if tc.hint == "false" {
				require.Contains(t, terminal, `"should_retry":false`)
			}
		})
	}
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

func TestClaudeUnusedRetryUsesOrdinaryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		remaining                      int
		pinned, canceled, optOut, want bool
	}{
		{name: "budget remains", remaining: 1, want: true},
		{name: "budget spent"},
		{name: "specific channel", remaining: 1, pinned: true},
		{name: "canceled", remaining: 1, canceled: true},
		{name: "skip retry", remaining: 1, optOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
			common.TrackSSEPrelude(c)
			helper.SetEventStreamHeaders(c)
			require.NoError(t, helper.PingData(c))
			upstream := httptest.NewRequest(http.MethodPost, "https://gateway.test/v1/messages", nil)
			upstream.Header.Set("X-Sudorouter-Conversation-Subject", "signed fixture")
			upstream.Header.Set("X-Sudoapi-Accounting-Mode", "sse-v1")
			resp := &http.Response{Request: upstream, Header: make(http.Header), StatusCode: http.StatusBadGateway,
				Body: io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"backend_execution_error","message":"fixture"}}`))}
			resp.Header.Set("X-Sudoapi-Accounting-Source", "retry_exhausted_without_usage")
			failure := service.DecodeClaudeHTTPError(c, resp, "")
			require.NotNil(t, failure)
			if tc.pinned {
				c.Set("specific_channel_id", 42)
			}
			if tc.canceled {
				cancel()
			}
			if tc.optOut {
				types.ErrOptionWithSkipRetry()(failure)
			}
			require.Equal(t, tc.want, shouldRetry(c, failure, tc.remaining, false))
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
