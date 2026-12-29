// sudoapi: Keep the Claude gateway hop alive until the first application write.

package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeGatewayProgressScope(t *testing.T) {
	orig := claudeProgressChannels
	t.Cleanup(func() { claudeProgressChannels = orig })
	t.Setenv("SUDOAPI_BUFFERED_MESSAGES_CHANNELS", "1,bad")
	require.Error(t, InitClaudeGatewayTransport())
	t.Setenv("SUDOAPI_BUFFERED_MESSAGES_CHANNELS", "17,19")
	require.NoError(t, InitClaudeGatewayTransport())
	for _, tc := range []struct {
		name, method, url string
		id, kind          int
		stream, expected  bool
	}{
		{"native", "POST", "https://upstream.test/v1/messages", 17, constant.ChannelTypeAnthropic, false, true},
		{"sdk", "POST", "https://upstream.test/team/v1/messages", 19, constant.ChannelTypeClaudeSDK, false, true},
		{"not enrolled", "POST", "https://upstream.test/v1/messages", 20, constant.ChannelTypeClaudeSDK, false, false},
		{"count tokens", "POST", "https://upstream.test/v1/messages/count_tokens", 17, constant.ChannelTypeAnthropic, false, false},
		{"stream", "POST", "https://upstream.test/v1/messages", 17, constant.ChannelTypeAnthropic, true, true},
		{"other", "POST", "https://upstream.test/v1/messages", 17, constant.ChannelTypeOpenAI, false, false},
		{"http", "POST", "http://upstream.test/v1/messages", 17, constant.ChannelTypeAnthropic, false, false},
		{"get", "GET", "https://upstream.test/v1/messages", 17, constant.ChannelTypeAnthropic, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.url, nil)
			req.Header.Add("X-Sudoapi-Response-Transport", "injected")
			req.Header["x-sudoapi-response-transport"] = []string{"buffered-v1"}
			assert.Equal(t, tc.expected, OfferClaudeGatewayProgress(req, tc.id, tc.kind, true, tc.stream) != "")
			assert.NotContains(t, req.Header, "x-sudoapi-response-transport")
			assert.Empty(t, req.Header.Get(claudeConversationSubjectHeader))
			assert.Empty(t, req.Header.Get(claudeConversationAccountingModeHeader))
			if tc.expected && tc.stream {
				assert.Equal(t, []string{"sse-v1"}, req.Header.Values(gatewayProgressHeader))
			} else if tc.expected {
				assert.Equal(t, []string{"buffered-v1"}, req.Header.Values(gatewayProgressHeader))
			} else {
				assert.Empty(t, req.Header.Values(gatewayProgressHeader))
			}
		})
	}
}

func TestClaudeGatewayProgressRestoresReply(t *testing.T) {
	const progress = "{\"type\":\"progress\"}\n"
	const body = `{"error":{"type":"overloaded_error","message":"capacity"}}`
	prefix := `{"type":"response","status":503,"headers":{"Content-Type":["application/json; charset=utf-8"],"Retry-After":["12"],"X-Should-Retry":["false"],"X-Client-Request-Id":["billing"],"X-Sudoapi-Accounting-Source":["admission_refused"]}}` + "\n"
	for _, count := range []int{1, 3, 90} {
		resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {gatewayProgressType}, "Content-Length": {"1"}}, Body: io.NopCloser(strings.NewReader(strings.Repeat(progress, count) + prefix + body))}
		require.NoError(t, ReadClaudeGatewayResponse(resp, bufferedProgress))
		assert.False(t, ClaudeGatewayCompleted(resp))
		assert.Equal(t, 503, resp.StatusCode)
		assert.Equal(t, "503 Service Unavailable", resp.Status)
		assert.Equal(t, "12", resp.Header.Get("Retry-After"))
		assert.Equal(t, "false", resp.Header.Get("X-Should-Retry"))
		assert.Equal(t, "billing", resp.Header.Get("X-Client-Request-ID"))
		assert.Equal(t, "admission_refused", resp.Header.Get("X-Sudoapi-Accounting-Source"))
		assert.Empty(t, resp.Header.Get("Content-Length"))
		assert.Equal(t, int64(-1), resp.ContentLength)
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, body, string(data))
		require.NoError(t, resp.Body.Close())
	}
	ordinary := &http.Response{StatusCode: 409, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
	require.NoError(t, ReadClaudeGatewayResponse(ordinary, bufferedProgress))
	assert.Equal(t, 409, ordinary.StatusCode)
	data, err := io.ReadAll(ordinary.Body)
	require.NoError(t, err)
	assert.Equal(t, body, string(data))
}

func TestClaudeGatewayProgressCommittedSuccessSurvivesMissingBody(t *testing.T) {
	const frame = `{"type":"response","status":200,"headers":{"Content-Type":["application/json"]}}` + "\n"
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {gatewayProgressType}}, Body: io.NopCloser(strings.NewReader(frame))}
	assert.False(t, ClaudeGatewayCompleted(nil))
	assert.False(t, ClaudeGatewayCompleted(resp))
	require.NoError(t, ReadClaudeGatewayResponse(resp, bufferedProgress))
	assert.True(t, ClaudeGatewayCompleted(resp))
	_, err := resp.Body.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
	require.NoError(t, resp.Body.Close())
}

func TestClaudeGatewayProgressBadReplyDoesNotRepeatTurn(t *testing.T) {
	const progress = "{\"type\":\"progress\"}\n"
	const frame = `{"type":"response","status":200,"headers":{"Content-Type":["application/json"]}}` + "\n"
	for _, tc := range []struct {
		name, frame string
		offered     bool
	}{
		{"truncated", progress, true}, {"invalid", "{\n", true}, {"unexpected", frame, false},
		{"large", strings.Repeat("x", 16385) + "\n", true}, {"unbounded", strings.Repeat(progress, 1025) + frame, true},
		{"bad status", strings.Replace(frame, "200", "199", 1), true},
		{"header injection", strings.Replace(frame, "application/json", `application/json\r\nSecret: value`, 1), true},
		{"spoof", strings.Replace(frame, "Content-Type", "Set-Cookie", 1), true},
		{"wrong type", strings.Replace(frame, "application/json", "text/event-stream", 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {gatewayProgressType}}, Body: io.NopCloser(strings.NewReader(tc.frame))}
			var e *types.NewAPIError
			offer := bufferedProgress
			if !tc.offered {
				offer = ""
			}
			require.ErrorAs(t, ReadClaudeGatewayResponse(resp, offer), &e)
			assert.Equal(t, 502, e.StatusCode)
			assert.True(t, types.IsSkipRetryError(e))
		})
	}
}

func TestClaudeGatewayProgressStreamingHandshake(t *testing.T) {
	const prefix = "{\"type\":\"progress\"}\n"
	const ok = `{"type":"response","status":200,"headers":{"Content-Type":["text/event-stream; charset=utf-8"],"X-Request-Id":["origin"]}}` + "\n"
	const refusal = `{"type":"response","status":409,"headers":{"Content-Type":["application/json"],"X-Should-Retry":["false"]}}` + "\n"
	const event = "event: ping\ndata: {\"type\":\"ping\"}\n\n"
	const message = `{"type":"error","error":{"type":"checkpoint_mismatch"}}`
	for _, tt := range []struct {
		name, frame, body string
		status            int
	}{
		{"prelude", ok, event, 200},
		{"admission", refusal, message, 409},
		{"unexpected JSON success", strings.Replace(ok, "text/event-stream", "application/json", 1), "", 0},
		{"unexpected streamed refusal", strings.Replace(refusal, "application/json", "text/event-stream", 1), "", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {gatewayProgressType}}, Body: io.NopCloser(strings.NewReader(prefix + tt.frame + tt.body))}
			err := ReadClaudeGatewayResponse(resp, streamProgress)
			if tt.status == 0 {
				var e *types.NewAPIError
				require.ErrorAs(t, err, &e)
				require.True(t, types.IsSkipRetryError(e))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.status, resp.StatusCode)
			require.False(t, ClaudeGatewayCompleted(resp))
			if tt.status == 409 {
				require.Equal(t, "false", resp.Header.Get("X-Should-Retry"))
			} else {
				require.Equal(t, "origin", resp.Header.Get("X-Request-ID"))
			}
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, tt.body, string(body))
			require.NoError(t, resp.Body.Close())
		})
	}
}
