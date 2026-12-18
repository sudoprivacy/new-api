// sudoapi: Preserve retry guidance on the final Claude HTTP error.

package controller

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestClaudeTerminalHTTPErrorPreservesSelectedRetryHeaders(t *testing.T) {
	const retryDate = "Fri, 18 Dec 2026 03:20:00 GMT"
	for _, tc := range []struct {
		name          string
		headers       http.Header
		statusMapping string
		format        types.RelayFormat
		committed     bool
		keepEarlier   bool
		status        int
		retryAfter    string
		shouldRetry   string
	}{
		{
			name: "final upstream hint", format: types.RelayFormatClaude,
			headers: http.Header{"Retry-After": {"17"}, "X-Should-Retry": {"false"}},
			status:  http.StatusServiceUnavailable, retryAfter: "17", shouldRetry: "false",
		},
		{
			name: "earlier attempt selected as terminal", format: types.RelayFormatClaude,
			headers:     http.Header{"Retry-After": {"17"}, "X-Should-Retry": {"false"}},
			keepEarlier: true, status: http.StatusTooManyRequests, retryAfter: retryDate, shouldRetry: "true",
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
			headers: http.Header{"Retry-After": {"17"}, "X-Should-Retry": {"false"}},
			status:  http.StatusOK,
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
				http.Header{"Retry-After": {retryDate}, "X-Should-Retry": {"true"}}), "")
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
			writeRelayError(c, tc.format, final)

			response := out.Result()
			defer response.Body.Close()
			require.Equal(t, tc.status, response.StatusCode)
			require.Equal(t, tc.retryAfter, response.Header.Get("Retry-After"))
			require.Equal(t, tc.shouldRetry, response.Header.Get("X-Should-Retry"))
			require.Empty(t, response.Header.Get("Set-Cookie"))
			require.Contains(t, out.Body.String(), "fixture failure")
		})
	}
}
