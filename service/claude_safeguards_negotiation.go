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

func decodeClaudeAutoModeRetiredError(status int, body []byte) *types.NewAPIError {
	if status != http.StatusBadRequest ||
		gjson.GetBytes(body, "type").String() != "invalid_request_error" ||
		gjson.GetBytes(body, "details.error_code").String() != claudeAutoModeRetiredCode {
		return nil
	}
	// Claude Code also recognizes the documented identifier in the message.
	// This keeps the classifier signal within the existing public error schema.
	return types.WithClaudeError(types.ClaudeError{
		Type: "invalid_request_error", Message: claudeAutoModeRetiredMessage,
	}, status, types.ErrOptionWithSkipRetry())
}

func isClaudeAutoModeRetiredError(err *types.NewAPIError) bool {
	return err != nil && err.StatusCode == http.StatusBadRequest &&
		err.GetErrorType() == types.ErrorTypeClaudeError &&
		err.GetErrorCode() == "invalid_request_error" &&
		strings.HasPrefix(err.Error(), claudeAutoModeRetiredMessage)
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
