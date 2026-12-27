// sudoapi: Preserve retry guidance on final Claude errors.

package controller

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestClaudeTerminalErrorPreservesSelectedRetryGuidance(t *testing.T) {
	const expiredRetryDate = "Sun, 06 Nov 1994 08:49:37 GMT"
	retryAt := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	for _, tc := range []struct {
		name          string
		headers       http.Header
		statusMapping string
		format        types.RelayFormat
		committed     bool
		keepEarlier   bool
		status        int
		retryAfter    string
		retryAt       time.Time
		shouldRetry   string
		streamError   string
	}{
		{
			name: "final upstream hint", format: types.RelayFormatClaude,
			headers: http.Header{"Retry-After": {"17"}, "X-Should-Retry": {"false"}},
			status:  http.StatusServiceUnavailable, retryAfter: "17", shouldRetry: "false",
		},
		{
			name: "earlier attempt selected as terminal", format: types.RelayFormatClaude,
			headers:     http.Header{"Retry-After": {"17"}, "X-Should-Retry": {"false"}},
			keepEarlier: true, status: http.StatusTooManyRequests, retryAfter: "0", shouldRetry: "true",
		},
		{
			name: "absolute deadline is returned as remaining seconds", format: types.RelayFormatClaude,
			headers: http.Header{"Retry-After": {retryAt.Format(http.TimeFormat)}},
			status:  http.StatusServiceUnavailable, retryAt: retryAt,
		},
		{
			name: "invalid delay does not suppress retry guidance", format: types.RelayFormatClaude,
			headers: http.Header{"Retry-After": {"garbage"}, "X-Should-Retry": {"false"}},
			status:  http.StatusServiceUnavailable, shouldRetry: "false",
		},
		{name: "different error has no hint", format: types.RelayFormatClaude, status: http.StatusServiceUnavailable},
		{
			name: "ambiguous and invalid hints", format: types.RelayFormatClaude,
			headers: http.Header{"Retry-After": {"17", "18"}, "X-Should-Retry": {"invalid"}},
			status:  http.StatusServiceUnavailable,
		},
		{
			name: "status override", format: types.RelayFormatClaude,
			headers:       http.Header{"Retry-After": {"17"}, "X-Should-Retry": {"false"}},
			statusMapping: `{"503":"400"}`, status: http.StatusBadRequest,
		},
		{
			name: "committed Claude stream", format: types.RelayFormatClaude, committed: true,
			headers:     http.Header{"Retry-After": {"17"}, "X-Should-Retry": {"false"}},
			status:      http.StatusOK,
			streamError: `{"type":"error","error":{"type":"api_error","message":"fixture failure","code":503,"retry_after":17,"should_retry":false}}`,
		},
		{
			name: "committed stream uses selected earlier attempt", format: types.RelayFormatClaude, committed: true,
			headers:     http.Header{"Retry-After": {"17"}, "X-Should-Retry": {"false"}},
			keepEarlier: true, status: http.StatusOK,
			streamError: `{"type":"error","error":{"type":"api_error","message":"fixture failure","code":429,"retry_after":0,"should_retry":true}}`,
		},
		{
			name: "committed stream status override", format: types.RelayFormatClaude, committed: true,
			headers:       http.Header{"Retry-After": {"17"}, "X-Should-Retry": {"false"}},
			statusMapping: `{"503":"400"}`, status: http.StatusOK,
			streamError: `{"type":"error","error":{"type":"api_error","message":"fixture failure","code":400}}`,
		},
		{
			name: "other downstream format", format: types.RelayFormatOpenAI,
			headers: http.Header{"Retry-After": {"17"}, "X-Should-Retry": {"false"}},
			status:  http.StatusServiceUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(out)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			upstream := func(status int, headers http.Header) *http.Response {
				if headers == nil {
					headers = make(http.Header)
				}
				headers.Set("Set-Cookie", "upstream-private=fixture")
				return &http.Response{
					StatusCode: status,
					Header:     headers,
					Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"api_error","message":"fixture failure"}}`)),
				}
			}
			earlier := service.DecodeClaudeHTTPError(c, upstream(http.StatusTooManyRequests,
				http.Header{"Retry-After": {expiredRetryDate}, "X-Should-Retry": {"true"}}), "")
			final := service.DecodeClaudeHTTPError(c, upstream(http.StatusServiceUnavailable, tc.headers), tc.statusMapping)
			if tc.keepEarlier {
				final = earlier
			}
			if tc.committed {
				helper.SetEventStreamHeaders(c)
				require.NoError(t, helper.PingData(c))
			}
			require.Empty(t, out.Header().Get("Retry-After"), "attempt hints must stay private until writing an error")
			require.Empty(t, out.Header().Get("X-Should-Retry"))
			beforeWrite := time.Now().Unix()
			writeRelayError(c, tc.format, final)
			afterWrite := time.Now().Unix()

			response := out.Result()
			defer response.Body.Close()
			require.Equal(t, tc.status, response.StatusCode)
			retryAfter := response.Header.Get("Retry-After")
			if tc.retryAt.IsZero() {
				require.Equal(t, tc.retryAfter, retryAfter)
			} else {
				seconds, err := strconv.ParseInt(retryAfter, 10, 64)
				require.NoError(t, err, "Claude Code requires integer seconds")
				require.GreaterOrEqual(t, seconds, max(0, tc.retryAt.Unix()-afterWrite))
				require.LessOrEqual(t, seconds, max(0, tc.retryAt.Unix()-beforeWrite))
			}
			require.Equal(t, tc.shouldRetry, response.Header.Get("X-Should-Retry"))
			require.Empty(t, response.Header.Get("Set-Cookie"))
			require.Contains(t, out.Body.String(), "fixture failure")
			if tc.committed {
				_, data, hasEvent := strings.Cut(out.Body.String(), "data:")
				require.True(t, hasEvent)
				require.JSONEq(t, tc.streamError, data)
			}
		})
	}
}

func TestClaudeBindingConflictDoesNotAskClientToRetry(t *testing.T) {
	for _, hint := range []struct {
		name  string
		value string
	}{
		{name: "no upstream hint"},
		{name: "upstream asks for retry", value: "true"},
	} {
		t.Run(hint.name, func(t *testing.T) {
			out := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(out)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			const body = `{"type":"error","error":{"type":"session_backend_conflict","message":"fixture binding conflict"}}`
			headers := http.Header{}
			if hint.value != "" {
				headers.Set("X-Should-Retry", hint.value)
				headers.Set("Retry-After", "17")
			}
			failure := service.DecodeClaudeHTTPError(c, &http.Response{
				StatusCode: http.StatusConflict,
				Header:     headers,
				Body:       io.NopCloser(strings.NewReader(body)),
			}, "")
			writeRelayError(c, types.RelayFormatClaude, failure)

			require.Equal(t, http.StatusConflict, out.Code)
			require.Equal(t, "false", out.Header().Get("X-Should-Retry"))
			require.Empty(t, out.Header().Get("Retry-After"))
			require.JSONEq(t, body, out.Body.String())
		})
	}
}

func TestClaudePrivacyRejectionIsTerminalBeforeAndAfterKeepalive(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		status int
	}{
		{"privacy_rejected", http.StatusUnprocessableEntity},
		{"privacy_unavailable", http.StatusServiceUnavailable},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			for _, committed := range []bool{false, true} {
				out := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(out)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				if committed {
					helper.SetEventStreamHeaders(c)
					c.SSEvent("ping", gin.H{"type": "ping"})
					c.Writer.WriteHeaderNow()
				}
				failure := service.DecodeClaudeHTTPError(c, &http.Response{
					StatusCode: tc.status,
					Header:     http.Header{"X-Should-Retry": {"true"}, "Retry-After": {"17"}},
					Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"` + tc.kind + `","message":"fixture failure"}}`)),
				}, `{"422":"502","503":"502"}`)
				require.Equal(t, tc.status, failure.StatusCode)
				require.False(t, shouldRetry(c, failure, 3, true))
				writeRelayError(c, types.RelayFormatClaude, failure)
				require.Contains(t, out.Body.String(), tc.kind)
				if committed {
					require.Contains(t, out.Body.String(), `"should_retry":false`)
					require.NotContains(t, out.Body.String(), "retry_after")
				} else {
					require.Equal(t, tc.status, out.Code)
					require.Equal(t, "false", out.Header().Get("X-Should-Retry"))
					require.Empty(t, out.Header().Get("Retry-After"))
				}
			}
		})
	}
	t.Run("ordinary capacity failures can still retry", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		failure := service.DecodeClaudeHTTPError(c, &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"no_available_accounts","message":"fixture failure"}}`)),
		}, "")
		require.True(t, shouldRetry(c, failure, 3, true))
	})
}

func TestClaudeAutoModeTerminalErrorSurvivesGateway(t *testing.T) {
	const retired = "{\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"Upstream fallback is unavailable.\",\"details\":{\"error_code\":\"auto_mode_gateway_check_retired\",\"organization\":\"private-fixture\"}}}"
	const managed = `{"type":"error","error":{"type":"backend_unsupported_request","message":"This SDK route cannot perform standalone Auto Mode checks (auto_mode_gateway_check_retired)."}}`
	for _, test := range []struct {
		name             string
		body             string
		statusMapping    string
		committed        bool
		wantTerminalType string
	}{
		{name: "Claude JSON keeps the retired signal", body: retired, wantTerminalType: "invalid_request_error"},
		{name: "an already committed stream keeps the retired signal", body: retired, committed: true, wantTerminalType: "invalid_request_error"},
		{name: "a status override cannot turn retirement into a transient error", body: retired, statusMapping: `{"400":"502"}`, wantTerminalType: "invalid_request_error"},
		{name: "managed SDK cannot run a standalone check", body: managed, statusMapping: `{"400":"502"}`, wantTerminalType: "backend_unsupported_request"},
		{name: "managed SDK status survives a committed stream", body: managed, committed: true, wantTerminalType: "backend_unsupported_request"},
		{name: "an SDK capability refusal stays distinct", body: `{"type":"error","error":{"type":"backend_unsupported_request","message":"auto mode fallback_check is unavailable on the Agent SDK backend"}}`},
		{name: "an unrelated detail stays private", body: strings.Replace(retired, "auto_mode_gateway_check_retired", "other_fixture_code", 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			out := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(out)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			if test.committed {
				helper.SetEventStreamHeaders(c)
				c.SSEvent("ping", gin.H{"type": "ping"})
			}
			failure := service.DecodeClaudeHTTPError(c, &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"X-Should-Retry": {"true"}, "Retry-After": {"17"}},
				Body:       io.NopCloser(strings.NewReader(test.body)),
			}, test.statusMapping)
			if test.wantTerminalType != "" {
				require.False(t, shouldRetry(c, failure, 3, true))
			}
			writeRelayError(c, types.RelayFormatClaude, failure)

			response := out.Body.String()
			require.NotContains(t, response, "private-fixture")
			require.NotContains(t, response, "other_fixture_code")
			require.Equal(t, http.StatusBadRequest, failure.StatusCode)
			if test.wantTerminalType == "" {
				require.Equal(t, http.StatusBadRequest, out.Code)
				require.NotContains(t, response, "auto_mode_gateway_check_retired")
				require.Equal(t, "true", out.Header().Get("X-Should-Retry"))
				return
			}
			require.Contains(t, response, "auto_mode_gateway_check_retired")
			require.Equal(t, test.wantTerminalType, failure.ToClaudeError().Type)
			if test.wantTerminalType == "backend_unsupported_request" {
				require.Contains(t, response, "This SDK route cannot perform standalone Auto Mode checks")
				require.NotContains(t, response, "Claude has retired")
			}
			if test.committed {
				require.Equal(t, http.StatusOK, out.Code)
				require.Contains(t, response, `"code":400`)
				require.Contains(t, response, `"should_retry":false`)
				require.NotContains(t, response, "retry_after")
			} else {
				require.Equal(t, http.StatusBadRequest, out.Code)
				require.Equal(t, "false", out.Header().Get("X-Should-Retry"))
				require.Empty(t, out.Header().Get("Retry-After"))
			}
		})
	}
}
