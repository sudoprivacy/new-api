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

type claudeConversationMetadata struct {
	id       string
	explicit bool
}

func parseClaudeConversationMetadata(metadata []byte) claudeConversationMetadata {
	if len(metadata) == 0 {
		return claudeConversationMetadata{}
	}
	var envelope struct {
		UserID string `json:"user_id"`
	}
	if common.Unmarshal(metadata, &envelope) != nil || envelope.UserID == "" {
		return claudeConversationMetadata{}
	}
	if id := canonicalClaudeConversationID(envelope.UserID, false); id != "" {
		return claudeConversationMetadata{id: id}
	}
	userID := strings.TrimSpace(envelope.UserID)
	if strings.HasPrefix(userID, "{") {
		var identity struct {
			DeviceID  string `json:"device_id"`
			AccountID string `json:"account_uuid"`
			SessionID string `json:"session_id"`
		}
		if common.UnmarshalJsonStr(userID, &identity) == nil && identity.DeviceID != "" && identity.SessionID != "" {
			return claudeConversationMetadata{id: identity.SessionID, explicit: true}
		}
	}
	if claudeLegacyConversationMetadata.MatchString(userID) {
		return claudeConversationMetadata{id: userID[len(userID)-36:], explicit: true}
	}
	return claudeConversationMetadata{}
}

// A metadata envelope can contain a user label without naming a conversation.
func hasClaudeConversationMetadata(metadata []byte) bool {
	return parseClaudeConversationMetadata(metadata).id != ""
}

func canonicalClaudeConversationID(value string, explicit bool) string {
	if id, err := uuid.Parse(value); err == nil {
		if id == uuid.Nil {
			return ""
		}
		return id.String()
	}
	if !explicit || value == "" || len(value) > 256 {
		return ""
	}
	for _, ch := range value {
		if ch < 0x21 || ch > 0x7e {
			return ""
		}
	}
	return value
}
