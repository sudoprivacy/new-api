// sudoapi: Trace Claude safeguards negotiation failures without recording request headers.

package service

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const claudeSafeguardsBeta = "dangerous-tool-use-2026-09-03"
const claudeAutoModeRetiredCode = "auto_mode_gateway_check_retired"
const claudeAutoModeRetiredMessage = "Claude has retired this Auto mode fallback check (" + claudeAutoModeRetiredCode + ")."
const claudeSDKAutoModeUnavailable = "This SDK route cannot perform standalone Auto Mode checks (" + claudeAutoModeRetiredCode + ")."

func decodeClaudeAutoModeTerminalError(status int, body []byte) *types.NewAPIError {
	if status != http.StatusBadRequest {
		return nil
	}
	kind := gjson.GetBytes(body, "type").String()
	// Claude Code recognizes the documented identifier in the message. The
	// SDK's own capability refusal keeps a distinct type and explanation.
	var message string
	switch kind {
	case "invalid_request_error":
		if gjson.GetBytes(body, "details.error_code").String() != claudeAutoModeRetiredCode {
			return nil
		}
		message = claudeAutoModeRetiredMessage
	case "backend_unsupported_request":
		if gjson.GetBytes(body, "message").String() != claudeSDKAutoModeUnavailable {
			return nil
		}
		message = claudeSDKAutoModeUnavailable
	default:
		return nil
	}
	return types.WithClaudeError(types.ClaudeError{Type: kind, Message: message}, status, types.ErrOptionWithSkipRetry())
}

func isClaudeAutoModeTerminalError(err *types.NewAPIError) bool {
	if err == nil || err.StatusCode != http.StatusBadRequest || err.GetErrorType() != types.ErrorTypeClaudeError {
		return false
	}
	switch err.GetErrorCode() {
	case "invalid_request_error":
		return strings.HasPrefix(err.Error(), claudeAutoModeRetiredMessage)
	case "backend_unsupported_request":
		return strings.HasPrefix(err.Error(), claudeSDKAutoModeUnavailable)
	default:
		return false
	}
}

func logClaudeSafeguardsNegotiation(c *gin.Context, response *http.Response, apiError *types.NewAPIError) {
	if response.StatusCode != http.StatusBadRequest || response.Request == nil {
		return
	}
	detail := apiError.ToClaudeError()
	if detail.Type != "backend_unsupported_request" ||
		detail.Message != "safeguards requires the "+claudeSafeguardsBeta+" beta header on the SDK backend" {
		return
	}
	// The response keeps the request after the selected channel's header overrides.
	// Log only the bit for this capability on each side of the router.
	logger.LogWarn(c, fmt.Sprintf("claude_safeguards_beta_rejected ingress_present=%t outbound_present=%t",
		claudeSafeguardsBetaPresent(c.Request.Header), claudeSafeguardsBetaPresent(response.Request.Header)))
}

func claudeSafeguardsBetaPresent(header http.Header) bool {
	for _, line := range header.Values("Anthropic-Beta") {
		for _, beta := range strings.Split(line, ",") {
			if strings.TrimSpace(beta) == claudeSafeguardsBeta {
				return true
			}
		}
	}
	return false
}
