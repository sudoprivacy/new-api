// sudoapi: Preserve terminal Claude privacy policy failures.

package service

import (
	"net/http"

	"github.com/QuantumNous/new-api/relaykit/types"
)

// IsClaudePrivacyPolicyError identifies a worker's fail-closed decision. A
// different route can apply a different privacy policy to the same request.
func IsClaudePrivacyPolicyError(err *types.NewAPIError) bool {
	if err == nil || err.GetErrorType() != types.ErrorTypeClaudeError {
		return false
	}
	switch err.GetErrorCode() {
	case "privacy_rejected":
		return err.StatusCode == http.StatusUnprocessableEntity
	case "privacy_unavailable":
		return err.StatusCode == http.StatusServiceUnavailable
	default:
		return false
	}
}
