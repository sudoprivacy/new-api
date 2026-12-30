// sudoapi: Reject Claude streams without an upstream message before billing.

package claude

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeStreamWithoutMessageDoesNotReturnBillableUsage(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	for _, body := range []string{"", ": ping\n\n", "data: {\"type\":\"ping\"}\n\n", "data: {\"type\":\"message_stop\"}\n\n"} {
		t.Run(body, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "claude-opus-5"}}
			info.SetEstimatePromptTokens(2881267)
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
			usage, err := ClaudeStreamHandler(c, resp, info)
			require.NotNil(t, err)
			assert.Nil(t, usage, "no upstream message must not become estimated billable input")
			assert.Equal(t, types.ErrorCodeEmptyResponse, err.GetErrorCode())
		})
	}
}

func TestClaudeInterruptedStreamPreservesReportedUsage(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "claude-opus-5"}}
	body := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_test\",\"model\":\"claude-opus-5\",\"usage\":{\"input_tokens\":2,\"output_tokens\":1,\"cache_read_input_tokens\":500}}}\n\n"
	resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
	usage, err := ClaudeStreamHandler(c, resp, info)
	require.NotNil(t, err)
	require.Equal(t, http.StatusBadGateway, err.StatusCode)
	require.True(t, types.IsSkipRetryError(err))
	require.NotNil(t, usage)
	assert.True(t, usage.Partial)
	assert.Equal(t, 1, usage.CompletionTokens)
	assert.False(t, usage.BillingUsage.Estimated)
	assert.Equal(t, 2, usage.PromptTokens)
	assert.Equal(t, 500, usage.PromptTokensDetails.CachedTokens)
	require.True(t, info.StreamStatus.HasErrors())
}

func TestClaudeTerminalStreamFailure(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	for _, tc := range []struct {
		name, frames string
		status       int
		started      bool
	}{
		{"numeric", `{"type":"error","error":{"type":"custom_error","code":418,"message":"test"}}`, 418, false},
		{"rate limit without numeric status", `{"type":"error","error":{"type":"upstream_rate_limit","message":"test"}}`, 429, false},
		{"invalid numeric status", `{"type":"error","error":{"type":"provider_error","code":200,"message":"test"}}`, 500, false},
		{"fractional status", `{"type":"error","error":{"type":"provider_error","code":429.5,"message":"test"}}`, 500, false},
		{"after message start", `{"type":"error","error":{"type":"upstream_overloaded","code":503,"message":"test"}}`, 503, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{}}
			body := "data: {\"type\":\"ping\"}\n\n"
			if tc.started {
				body += "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg\",\"usage\":{\"input_tokens\":2}}}\n\n"
			}
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body + "data: " + tc.frames + "\n\n"))}
			usage, err := ClaudeStreamHandler(c, resp, info)
			require.NotNil(t, err)
			require.Nil(t, usage)
			require.Equal(t, tc.status, err.StatusCode)
			require.Equal(t, tc.started, types.IsSkipRetryError(err))
		})
	}
}

func TestClaudeJSONFailureUsesHTTPStatusWhenAvailable(t *testing.T) {
	const data = `{"type":"error","error":{"type":"upstream_rate_limit","code":503,"message":"limit"}}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	for _, tc := range []struct{ transport, want int }{{200, 503}, {429, 429}} {
		err := HandleClaudeResponseData(c, nil, nil, &http.Response{StatusCode: tc.transport}, []byte(data))
		require.NotNil(t, err)
		require.Equal(t, tc.want, err.StatusCode)
		require.Equal(t, "upstream_rate_limit", err.ToClaudeError().Type)
	}
}

func TestClaudeStreamDeliveryAndReceipt(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	const start = `data: {"type":"message_start","message":{"id":"fixture","model":"claude-example","usage":{"input_tokens":4,"cache_creation_input_tokens":1000,"cache_creation":{"ephemeral_1h_input_tokens":1000},"output_tokens":1}}}`
	const noCounters = `data: {"type":"message_start","message":{"id":"fixture","model":"claude-example"}}`
	const text = `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial response"}}`
	const delta = `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`
	const noOutput = `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{}}`
	const stop = `data: {"type":"message_stop"}`
	for _, tc := range []struct {
		name                                   string
		frames                                 []string
		reset, interrupted, partial, estimated bool
	}{
		{"reader reset", []string{start, text}, true, true, true, false},
		{"EOF after final receipt", []string{start, text, delta}, false, true, false, false},
		{"EOF after interim counters", []string{start, text, `data: {"type":"message_delta","usage":{"output_tokens":2}}`}, false, true, true, false},
		{"full receipt", []string{start, text, delta, stop}, false, false, false, false},
		{"missing final receipt", []string{start, text, stop}, false, false, true, false},
		{"empty final receipt", []string{start, text, noOutput, stop}, false, false, true, false},
		{"missing input receipt", []string{noCounters, text, delta, stop}, false, false, true, false},
		{"local estimate", []string{noCounters, text}, false, true, true, true},
	} {
		for _, format := range []types.RelayFormat{types.RelayFormatClaude, types.RelayFormatOpenAI} {
			t.Run(tc.name+"/"+string(format), func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				info := &relaycommon.RelayInfo{RelayFormat: format, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "claude-example"}, ShouldIncludeUsage: true}
				info.SetEstimatePromptTokens(42)
				var reader io.Reader = strings.NewReader(strings.Join(tc.frames, "\n\n") + "\n\n")
				if tc.reset {
					reader = io.MultiReader(reader, iotest.ErrReader(errors.New("internal transport detail")))
				}
				usage, failure := ClaudeStreamHandler(c, &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(reader)}, info)
				require.NotNil(t, usage)
				require.Equal(t, tc.partial, usage.Partial)
				require.NotNil(t, usage.BillingUsage)
				assert.Equal(t, tc.estimated, usage.BillingUsage.Estimated)
				if tc.frames[0] == start {
					assert.Equal(t, 1000, usage.BillingUsage.ClaudeUsage.GetCacheCreation1hTokens())
				}
				if tc.reset {
					assert.Equal(t, relaycommon.StreamEndReasonScannerErr, info.StreamStatus.EndReason)
				}
				if tc.interrupted {
					require.NotNil(t, failure)
					assert.Equal(t, http.StatusBadGateway, failure.StatusCode)
					assert.True(t, types.IsSkipRetryError(failure))
					assert.NotContains(t, failure.ToClaudeError().Message, "internal transport detail")
					assert.NotContains(t, w.Body.String(), "[DONE]")
				} else {
					require.Nil(t, failure)
					assert.Equal(t, relaycommon.StreamEndReasonDone, info.StreamStatus.EndReason)
					if format == types.RelayFormatOpenAI {
						assert.Contains(t, w.Body.String(), "[DONE]")
					}
				}
			})
		}
	}
}

func TestIncompleteClaudeStreamReason(t *testing.T) {
	for _, tc := range []struct {
		reason relaycommon.StreamEndReason
		cancel bool
		code   int
	}{
		{relaycommon.StreamEndReasonTimeout, false, http.StatusGatewayTimeout},
		{relaycommon.StreamEndReasonClientGone, false, 499},
		{relaycommon.StreamEndReasonScannerErr, true, 499},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx, cancel := context.WithCancel(context.Background())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
		if tc.cancel {
			cancel()
		}
		status := relaycommon.NewStreamStatus()
		status.SetEndReason(tc.reason, nil)
		err := incompleteClaudeStreamError(c, status)
		cancel()
		assert.Equal(t, tc.code, err.StatusCode)
		assert.True(t, types.IsSkipRetryError(err))
	}
}

func TestIncidentBeforeFirstMessageReason(t *testing.T) {
	old := constant.StreamingTimeout
	t.Cleanup(func() { constant.StreamingTimeout = old })
	for _, tc := range []struct {
		name string
		why  relaycommon.StreamEndReason
	}{
		{"caller_cancel", relaycommon.StreamEndReasonClientGone},
		{"read_deadline", relaycommon.StreamEndReasonTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			constant.StreamingTimeout = 1
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
			r, w := io.Pipe()
			defer w.Close()
			if tc.why == relaycommon.StreamEndReasonClientGone {
				cancel()
			}
			ri := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "fixture"}, DisablePing: true}
			usage, err := ClaudeStreamHandler(c, &http.Response{StatusCode: 200, Header: make(http.Header), Body: r}, ri)
			require.NotNil(t, err)
			require.Nil(t, usage)
			require.Equal(t, tc.why, ri.StreamStatus.EndReason)
			if tc.why == relaycommon.StreamEndReasonClientGone {
				require.Equal(t, 499, err.StatusCode)
				require.Equal(t, "client_disconnected", string(err.GetErrorCode()))
			} else {
				require.Equal(t, http.StatusGatewayTimeout, err.StatusCode)
				require.Equal(t, "upstream_stream_timeout", string(err.GetErrorCode()))
			}
			require.True(t, types.IsSkipRetryError(err))
			t.Logf("observed=%s reported=%d/%s usage=nil", ri.StreamStatus.EndReason, err.StatusCode, err.GetErrorCode())
		})
	}
}

func TestClaudeCommittedReplyUsesOnlyTrustedHopMetadata(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	const marker = "X-Sudoapi-Accounting-Source"
	const start = `data: {"type":"message_start","message":{"id":"replayed","model":"claude-example","usage":{"input_tokens":0,"output_tokens":0}}}`
	const text = `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"original saved reply"}}`
	const stop = `data: {"type":"message_stop"}`
	for _, tc := range []struct {
		name     string
		hop      string
		stamped  bool
		complete bool
		replay   bool
	}{
		{"signed relay", "https://site.test/v1/messages", true, true, true},
		{"signed relay interrupted before terminal usage", "https://site.test/v1/messages", true, false, true},
		{"other upstream", "https://site.test/v1/messages", false, true, false},
		{"non-TLS hop", "http://site.test/v1/messages", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(out)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			c.Request.Header.Set(marker, "committed_reply")
			upstream := httptest.NewRequest(http.MethodPost, tc.hop, nil)
			if tc.stamped {
				upstream.Header.Set("X-Sudorouter-Conversation-Subject", "fixture from the outgoing relay")
			}
			info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "claude-example"}}
			info.SetEstimatePromptTokens(42)
			events := []string{start, text}
			if tc.complete {
				events = append(events, `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":0}}`, stop)
			}
			response := &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{marker: {"committed_reply"}}, Request: upstream,
				Body: io.NopCloser(strings.NewReader(strings.Join(events, "\n\n") + "\n\n")),
			}
			usage, failure := ClaudeStreamHandler(c, response, info)
			require.NotNil(t, usage)
			require.Equal(t, tc.complete, failure == nil)
			require.Equal(t, tc.replay, usage.CommittedReply)
			require.Contains(t, out.Body.String(), "original saved reply")
			require.Empty(t, out.Result().Header.Get(marker))
			if tc.replay {
				require.Zero(t, usage.TotalTokens)
				require.False(t, usage.Partial)
			} else {
				require.Greater(t, usage.TotalTokens, 0)
			}
		})
	}
}

func TestClaudeCommittedReplyRejectsRetryBeforeMessageStart(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	for _, stamped := range []bool{false, true} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		upstream := httptest.NewRequest(http.MethodPost, "https://site.test/v1/messages", nil)
		if stamped {
			upstream.Header.Set("X-Sudorouter-Conversation-Subject", "fixture from the outgoing relay")
		}
		response := &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"X-Sudoapi-Accounting-Source": {"committed_reply"}}, Request: upstream,
			Body: io.NopCloser(strings.NewReader("data: {\"type\":\"ping\"}\n\ndata: {\"type\":\"error\",\"error\":{\"type\":\"upstream_rate_limit\",\"message\":\"rate limited\"}}\n\n")),
		}
		info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "claude-example"}}
		usage, failure := ClaudeStreamHandler(c, response, info)
		require.Nil(t, usage)
		require.NotNil(t, failure)
		require.Equal(t, http.StatusTooManyRequests, failure.StatusCode)
		require.Equal(t, stamped, types.IsSkipRetryError(failure))
	}
}

func TestClaudeCommittedReplyEventAfterProgress(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	const progress = `data: {"type":"ping","sudoapi_history":{"phase":"replaying","completed_turns":1,"total_turns":1}}`
	const disposition = `data: {"type":"sudoapi_committed_reply"}`
	const start = `data: {"type":"message_start","message":{"id":"msg_saved","model":"claude-example","usage":{"input_tokens":0,"output_tokens":0}}}`
	for _, tc := range []struct {
		name, hop, mode string
		frames          []string
		signed, valid   bool
	}{
		{"negotiated signed hop", "https", "sse-v1", []string{disposition, start}, true, true},
		{"unnegotiated hop", "https", "", []string{disposition, start}, true, false},
		{"unsigned hop", "https", "sse-v1", []string{disposition, start}, false, false},
		{"plaintext hop", "http", "sse-v1", []string{disposition, start}, true, false},
		{"model content already sent", "https", "sse-v1", []string{`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"unexpected content"}}`, disposition, start}, true, false},
		{"late disposition", "https", "sse-v1", []string{start, disposition}, true, false},
		{"duplicate disposition", "https", "sse-v1", []string{disposition, disposition, start}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(out)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			common.TrackSSEPrelude(c)
			upstream := httptest.NewRequest(http.MethodPost, tc.hop+"://site.test/v1/messages", nil)
			upstream.Header.Set("X-Sudoapi-Accounting-Mode", tc.mode)
			if tc.signed {
				upstream.Header.Set("X-Sudorouter-Conversation-Subject", "fixture signed by the relay")
			}
			frames := append([]string{progress}, tc.frames...)
			frames = append(frames, `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"saved reply"}}`,
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":0}}`, `data: {"type":"message_stop"}`)
			response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: upstream,
				Body: io.NopCloser(strings.NewReader(strings.Join(frames, "\n\n") + "\n\n"))}
			info := &relaycommon.RelayInfo{DisablePing: true, RelayFormat: types.RelayFormatClaude,
				ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "claude-example"}}
			info.SetEstimatePromptTokens(42)
			usage, failure := ClaudeStreamHandler(c, response, info)
			require.NotContains(t, out.Body.String(), "sudoapi_committed_reply")
			if !tc.valid {
				require.NotNil(t, failure)
				require.Nil(t, usage)
				return
			}
			require.Nil(t, failure)
			require.True(t, usage.CommittedReply)
			require.Zero(t, usage.TotalTokens)
			require.Contains(t, out.Body.String(), "saved reply")
		})
	}
}

func TestClaudeUnusedRetryProofOnlyBeforeOutput(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	for _, tc := range []struct {
		name                                                                 string
		started, unsigned, committed, unmarked, wrongCode, retryDenied, want bool
	}{
		{name: "verified", want: true},
		{name: "unsigned", unsigned: true},
		{name: "after start", started: true},
		{name: "committed reply", committed: true},
		{name: "missing marker", unmarked: true},
		{name: "wrong code", wrongCode: true},
		{name: "no retry allowed", retryDenied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(out)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			common.TrackSSEPrelude(c)
			require.NoError(t, common.WriteSSEPrelude(c, ": PING\n\n"))
			upstream := httptest.NewRequest(http.MethodPost, "https://site.test/v1/messages", nil)
			upstream.Header.Set("X-Sudoapi-Accounting-Mode", "sse-v1")
			if !tc.unsigned {
				upstream.Header.Set("X-Sudorouter-Conversation-Subject", "signed fixture")
			}
			frames := []string{`data: {"type":"ping"}`}
			if tc.committed {
				frames = append(frames, `data: {"type":"sudoapi_committed_reply"}`)
			}
			if tc.started {
				frames = append(frames, `data: {"type":"message_start","message":{"id":"msg_example","model":"claude-example","usage":{"input_tokens":1,"output_tokens":0}}}`)
			}
			tail := `data: {"type":"error","sudoapi_retry_exhausted_without_usage":true,"error":{"type":"backend_execution_error","message":"failure","code":502}}`
			if tc.wrongCode {
				tail = strings.Replace(tail, "backend_execution_error", "unsupported_response", 1)
			}
			if tc.unmarked {
				tail = strings.Replace(tail, `"sudoapi_retry_exhausted_without_usage":true,`, "", 1)
			}
			frames = append(frames, tail)
			response := &http.Response{StatusCode: 200, Header: make(http.Header), Request: upstream, Body: io.NopCloser(strings.NewReader(strings.Join(frames, "\n\n") + "\n\n"))}
			if tc.retryDenied {
				response.Header.Set("X-Should-Retry", "false")
			}
			info := &relaycommon.RelayInfo{DisablePing: true, RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "claude-example"}}
			usage, failure := ClaudeStreamHandler(c, response, info)
			require.Nil(t, usage)
			require.NotNil(t, failure)
			assert.Equal(t, tc.want, service.CanRetryAfterClaudePrelude(c, failure))
			assert.NotContains(t, out.Body.String(), "sudoapi_retry_exhausted_without_usage")
		})
	}
}

func TestClaudeStoreAdmissionErrorPreservesStatusWithoutForwardingPrivateMetadata(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })

	for _, started := range []bool{false, true} {
		out := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(out)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		common.TrackSSEPrelude(c)
		upstream := httptest.NewRequest(http.MethodPost, "https://site.test/v1/messages", nil)
		upstream.Header.Set("X-Sudoapi-Accounting-Mode", "sse-v1")
		upstream.Header.Set("X-Sudorouter-Conversation-Subject", "fixture signed by the relay")
		frames := []string{`data: {"type":"ping"}`}
		if started {
			frames = append(frames, `data: {"type":"message_start","message":{"id":"msg_fixture","model":"claude-example","usage":{"input_tokens":4,"output_tokens":0}}}`)
		}
		frames = append(frames, `data: {"type":"error","sudoapi_admission_refused":true,"error":{"type":"conversation_store_unavailable","message":"checkpoint unavailable","code":503}}`)
		response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: upstream,
			Body: io.NopCloser(strings.NewReader(strings.Join(frames, "\n\n") + "\n\n"))}
		info := &relaycommon.RelayInfo{DisablePing: true, RelayFormat: types.RelayFormatClaude,
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "claude-example"}}
		usage, failure := ClaudeStreamHandler(c, response, info)
		require.Nil(t, usage)
		require.NotNil(t, failure)
		require.Equal(t, http.StatusServiceUnavailable, failure.StatusCode)
		require.Equal(t, started, types.IsSkipRetryError(failure))
		require.NotContains(t, out.Body.String(), "sudoapi_admission_refused")
	}
}
