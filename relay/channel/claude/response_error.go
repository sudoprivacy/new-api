// sudoapi: Preserve Claude failure status across HTTP and server-sent events.
package claude

import (
	"net/http"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
)

func claudeResponseError(frame *dto.ClaudeResponse, resp *http.Response) *types.NewAPIError {
	detail := frame.GetClaudeError()
	if detail == nil || detail.Type == "" {
		return nil
	}
	if resp != nil && resp.StatusCode >= 400 && resp.StatusCode <= 599 {
		return types.WithClaudeError(*detail, resp.StatusCode)
	}
	fields, _ := frame.Error.(map[string]any)
	if code, ok := fields["code"].(float64); ok && code >= 400 && code <= 599 && code == float64(int(code)) {
		return types.WithClaudeError(*detail, int(code))
	}
	status := http.StatusInternalServerError
	switch detail.Type {
	case "upstream_rate_limit", "rate_limit_error", "backend_busy":
		status = http.StatusTooManyRequests
	case "upstream_overloaded", "no_available_accounts", "checkpoints_disabled", "privacy_unavailable":
		status = http.StatusServiceUnavailable
	case "privacy_rejected":
		status = http.StatusUnprocessableEntity
	case "checkpoint_mismatch", "unknown_session", "conversation_in_progress", "session_backend_conflict":
		status = http.StatusConflict
	}
	return types.WithClaudeError(*detail, status)
}
