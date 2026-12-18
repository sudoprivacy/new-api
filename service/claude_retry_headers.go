// sudoapi: Preserve retry guidance on the final Claude HTTP error.

package service

import (
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

const claudeRetryHeadersContext = "claude_upstream_retry_headers"

type claudeRetryHeaders struct {
	retryAfter  string
	shouldRetry string
}

// DecodeClaudeHTTPError keeps upstream retry guidance attached to this
// attempt. The router may ultimately expose a different attempt or succeed.
func DecodeClaudeHTTPError(c *gin.Context, response *http.Response, statusMapping string) *types.NewAPIError {
	apiError := RelayErrorHandler(c.Request.Context(), response, false)
	RecordClaudeAdmissionRefusal(c, response, apiError)
	ResetStatusCode(apiError, statusMapping)
	if response.StatusCode != apiError.StatusCode || response.StatusCode < 400 || response.StatusCode >= 600 {
		return apiError
	}

	var hints claudeRetryHeaders
	if values := response.Header.Values("X-Should-Retry"); len(values) == 1 && (values[0] == "true" || values[0] == "false") {
		hints.shouldRetry = values[0]
	}
	if values := response.Header.Values("Retry-After"); len(values) == 1 {
		hints.retryAfter = values[0]
	}
	if hints == (claudeRetryHeaders{}) {
		return apiError
	}
	value, _ := c.Get(claudeRetryHeadersContext)
	recorded, _ := value.(map[*types.NewAPIError]claudeRetryHeaders)
	if recorded == nil {
		recorded = make(map[*types.NewAPIError]claudeRetryHeaders)
		c.Set(claudeRetryHeadersContext, recorded)
	}
	recorded[apiError] = hints
	return apiError
}

// WriteClaudeRetryHeaders forwards guidance only with its original HTTP error.
func WriteClaudeRetryHeaders(c *gin.Context, apiError *types.NewAPIError) {
	if c.Writer.Written() {
		return
	}
	value, _ := c.Get(claudeRetryHeadersContext)
	recorded, _ := value.(map[*types.NewAPIError]claudeRetryHeaders)
	hints := recorded[apiError]
	if hints.retryAfter != "" {
		if _, err := strconv.ParseUint(hints.retryAfter, 10, 64); err == nil {
			c.Header("Retry-After", hints.retryAfter)
		} else if retryAt, err := http.ParseTime(hints.retryAfter); err == nil {
			// Claude Code requires seconds. Convert the absolute date when
			// writing so time spent on other attempts is not added to the wait.
			seconds := max(0, retryAt.Unix()-time.Now().Unix())
			c.Header("Retry-After", strconv.FormatInt(seconds, 10))
		}
	}
	if hints.shouldRetry != "" {
		c.Header("X-Should-Retry", hints.shouldRetry)
	}
}
