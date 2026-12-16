// sudoapi: Resolve explicit Claude conversation identity at the router ingress.

package service

import (
	"net/http"
	"regexp"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/google/uuid"
)

func claudeCallerSessionIDs(headers http.Header) []string {
	if ids := headers.Values(claudeSessionIDHeader); len(ids) > 0 {
		return ids
	}
	// OpenCode sends this affinity ID alongside X-Session-ID. Its separate
	// X-OpenCode-Session-ID identifies the current child on a fork.
	return headers.Values("X-OpenCode-Session")
}

var claudeLegacyConversationMetadata = regexp.MustCompile(`^user_[a-fA-F0-9]{64}_account_[a-fA-F0-9-]*_session_[a-fA-F0-9-]{36}$`)

// A metadata envelope can contain a user label without naming a conversation.
// Detect SudoAPI's supported Claude metadata shapes to preserve channel policy.
// SudoAPI still validates the identifier and rejects conflicting inputs.
func hasClaudeConversationMetadata(metadata []byte) bool {
	if len(metadata) == 0 {
		return false
	}
	var envelope struct {
		UserID string `json:"user_id"`
	}
	if common.Unmarshal(metadata, &envelope) != nil || envelope.UserID == "" {
		return false
	}
	if id, err := uuid.Parse(envelope.UserID); err == nil {
		return id != uuid.Nil
	}
	userID := strings.TrimSpace(envelope.UserID)
	if strings.HasPrefix(userID, "{") {
		var identity struct {
			DeviceID  string `json:"device_id"`
			SessionID string `json:"session_id"`
		}
		return common.UnmarshalJsonStr(userID, &identity) == nil && identity.DeviceID != "" && identity.SessionID != ""
	}
	return claudeLegacyConversationMetadata.MatchString(userID)
}
