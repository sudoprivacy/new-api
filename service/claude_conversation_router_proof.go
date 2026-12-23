package service

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/relaykit/types"
)

const claudeRouterProofDomain = "sudoapi-checkpoint-router\x00"

// The upstream may wait in both the user and sticky-account queues before the
// worker opens the checkpoint. The proof is consumed at that opening.
const claudeRouterProofLifetime = 5 * time.Minute

// The private proof names the exact session and optional prefix that the
// selected gateway may open. It carries neither a session key nor a transcript.
func signDelegatedClaudeConversation(key ed25519.PrivateKey, subject, hop string, expires int64, session, parent string) (string, error) {
	if len(key) != ed25519.PrivateKeySize {
		return "", errors.New("delegated conversation signer is unavailable")
	}
	var raw bytes.Buffer
	encode := json.NewEncoder(&raw)
	encode.SetEscapeHTML(false)
	if err := encode.Encode([]any{subject, hop, expires, session, parent}); err != nil {
		return "", err
	}
	unsigned := "v2." + base64.RawURLEncoding.EncodeToString(bytes.TrimSuffix(raw.Bytes(), []byte{'\n'}))
	signature := ed25519.Sign(key, []byte(claudeRouterProofDomain+unsigned))
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// Match the enrolled gateway's identity normalization. Agent IDs preserve
// their spelling because Claude Code identifies them separately from the root.
func delegatedClaudeConversation(headers http.Header, metadata claudeConversationMetadata) (session string, parent string, err error) {
	session, err = resolveClaudeConversationID(headers.Values(claudeSessionIDHeader), metadata)
	if err != nil {
		return "", "", err
	}
	agent := headers.Values("X-Claude-Code-Agent-Id")
	parentAgent := headers.Values("X-Claude-Code-Parent-Agent-Id")
	if len(agent) > 0 || len(parentAgent) > 0 {
		valid := func(values []string) bool {
			return len(values) == 1 && canonicalClaudeConversationID(values[0], true) != "" && !strings.Contains(values[0], ",")
		}
		if session == "" || !valid(agent) || len(parentAgent) != 0 && (!valid(parentAgent) || agent[0] == parentAgent[0]) {
			return "", "", types.WithClaudeError(types.ClaudeError{
				Type: "invalid_request_error", Message: "Provide one valid Claude Code agent ID and, for nested agents, a distinct parent agent ID.",
			}, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		parent = session
		if len(parentAgent) != 0 {
			parent += "\x00" + parentAgent[0]
		}
		return session + "\x00" + agent[0], parent, nil
	}
	if session != "" {
		if candidate := canonicalClaudeConversationID(headers.Get(claudeConversationParentHeader), true); candidate != session {
			parent = candidate
		}
	}
	return session, parent, nil
}

// Resolve the original root before adding SDK metadata or an agent suffix.
func resolveClaudeConversationID(explicit []string, metadata claudeConversationMetadata) (string, error) {
	id := canonicalClaudeConversationID(metadata.id, metadata.explicit)
	if len(explicit) == 0 {
		return id, nil
	}
	var session string
	if len(explicit) == 1 {
		session = canonicalClaudeConversationID(explicit[0], true)
	}
	if session == "" || session != id && (metadata.explicit || id != "") {
		return "", types.WithClaudeError(types.ClaudeError{
			Type: "session_id_required", Message: "Provide a stable conversation ID in X-Session-ID or Claude session metadata. If both are present they must agree.",
		}, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	return session, nil
}
