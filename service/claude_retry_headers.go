// sudoapi: Preserve retry guidance on final Claude errors.

package service

import (
	"net/http"
	"strconv"
	"strings"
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
	apiError := relayErrorHandler(c.Request.Context(), response, false, types.RelayFormatClaude)
	RecordClaudeAdmissionRefusal(c, response, apiError)
	logClaudeSafeguardsNegotiation(c, response, apiError)
	if isClaudeAutoModeTerminalError(apiError) || IsClaudePrivacyFailure(apiError) {
		return apiError
	}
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
	retryAfter, shouldRetry := claudeRetryGuidance(c, apiError)
	if retryAfter != nil {
		c.Header("Retry-After", strconv.FormatUint(*retryAfter, 10))
	}
	if shouldRetry != nil {
		c.Header("X-Should-Retry", strconv.FormatBool(*shouldRetry))
	}
}

// ClaudeTerminalStreamError carries the selected attempt's guidance after a
// keepalive has already committed the HTTP headers.
func ClaudeTerminalStreamError(c *gin.Context, apiError *types.NewAPIError) gin.H {
	detail := apiError.ToClaudeError()
	payload := gin.H{"type": detail.Type, "message": detail.Message, "code": apiError.StatusCode}
	if IsSessionBackendConflict(apiError) {
		// Once the SSE headers are committed, clients that classify errors by
		// failure category can still recognize a deterministic request rejection.
		payload["error_type"] = "invalid_request_error"
	}
	retryAfter, shouldRetry := claudeRetryGuidance(c, apiError)
	if detail.Type == "upstream_stream_interrupted" && apiError.StatusCode == http.StatusBadGateway &&
		strings.HasPrefix(c.GetHeader("User-Agent"), "claude-cli/") && (shouldRetry == nil || *shouldRetry) {
		// Claude Code retries its standard API error after Thinking. Keep the
		// internal failure category for accounting and other streaming clients.
		payload["type"] = "api_error"
	}
	if retryAfter != nil {
		payload["retry_after"] = *retryAfter
	}
	if shouldRetry != nil {
		payload["should_retry"] = *shouldRetry
	}
	return payload
}

func claudeRetryGuidance(c *gin.Context, apiError *types.NewAPIError) (*uint64, *bool) {
	if IsSessionBackendConflict(apiError) || isClaudeAutoModeTerminalError(apiError) || IsClaudePrivacyFailure(apiError) {
		shouldRetry := false
		return nil, &shouldRetry
	}
	value, _ := c.Get(claudeRetryHeadersContext)
	recorded, _ := value.(map[*types.NewAPIError]claudeRetryHeaders)
	hints := recorded[apiError]
	var retryAfter *uint64
	if seconds, err := strconv.ParseUint(hints.retryAfter, 10, 64); err == nil {
		retryAfter = &seconds
	} else if retryAt, err := http.ParseTime(hints.retryAfter); err == nil {
		// Convert the deadline at delivery to account for time on other channels.
		seconds := uint64(max(0, retryAt.Unix()-time.Now().Unix()))
		retryAfter = &seconds
	}
	var shouldRetry *bool
	if hints.shouldRetry != "" {
		retry := hints.shouldRetry == "true"
		shouldRetry = &retry
	}
	return retryAfter, shouldRetry
}

// IsSessionBackendConflict reports a binding rejection that an identical request cannot resolve.
func IsSessionBackendConflict(apiError *types.NewAPIError) bool {
	return apiError != nil && apiError.StatusCode == http.StatusConflict &&
		apiError.ToOpenAIError().Type == "session_backend_conflict"
}

// IsClaudePrivacyFailure keeps a refused payload on the original channel.
// A different worker may enforce a different policy.
func IsClaudePrivacyFailure(err *types.NewAPIError) bool {
	if err == nil || (err.StatusCode != http.StatusUnprocessableEntity && err.StatusCode != http.StatusServiceUnavailable) {
		return false
	}
	detail := err.ToOpenAIError()
	expected := "privacy_rejected"
	if err.StatusCode == http.StatusServiceUnavailable {
		expected = "privacy_unavailable"
	}
	return detail.Type == expected || detail.Code == expected
}
