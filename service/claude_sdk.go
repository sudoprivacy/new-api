// sudoapi: Claude SDK channel compatibility.

package service

import (
	"crypto/sha256"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

const claudeSDKSessionKey = "claude_sdk_session"

var claudeSDKSessionAliases = []string{
	"Session-Id", "Session_Id", "X-Claude-Code-Session-Id",
	"X-Magpie-Session", "X-Conversation-ID", "Conversation_Id",
}

func currentClaudeSDKSession(c *gin.Context) string {
	return c.GetString(claudeSDKSessionKey)
}

// PrepareClaudeSDKConversation resolves the caller's identity once for every
// retry of this relay request. When the caller does not name a conversation,
// SudoAPI can answer from the supplied history in a request-local checkpoint.
// The same opening text or tool list can occur in independent conversations.
func PrepareClaudeSDKConversation(c *gin.Context, info *relaycommon.RelayInfo) error {
	if _, prepared := c.Get(claudeSDKSessionKey); prepared {
		return nil
	}
	var metadata claudeConversationMetadata
	if request, ok := info.Request.(*dto.ClaudeRequest); ok {
		if scope := claudeOpenCodeTitleScope(c, request); scope != "" {
			c.Set(claudeSDKSessionKey, scope)
			return nil
		}
		metadata = parseClaudeConversationMetadata(request.Metadata)
	}
	callerIDs := claudeCallerSessionIDs(c.Request.Header)
	root, err := resolveClaudeConversationID(callerIDs, metadata)
	if err != nil {
		return err
	}
	id := canonicalClaudeConversationID(metadata.id, metadata.explicit)
	headerOnly := id == "" && len(callerIDs) != 0
	if root != "" && claudeConversationSubjects.applies(http.MethodPost, "/v1/messages", info.GetChannelID(), headerOnly) {
		id, err = openCodeCheckpointID(c.Request.Header, root)
		if err != nil {
			return err
		}
	} else if id == "" && root != "" {
		checkpoint, err := openCodeCheckpointID(c.Request.Header, root)
		if err != nil {
			return err
		}
		id = scopedClaudeSDKHeader(info, checkpoint)
	} else if id == "" && !info.IsChannelTest {
		id, err = claudeSDKSessionAlias(c, info)
		if err != nil {
			return err
		}
	}
	c.Set(claudeSDKSessionKey, id)
	return nil
}

func claudeSDKSessionAlias(c *gin.Context, info *relaycommon.RelayInfo) (string, error) {
	for _, name := range claudeSDKSessionAliases {
		values := c.Request.Header.Values(name)
		if len(values) == 0 {
			continue
		}
		id, err := resolveClaudeConversationID(values, claudeConversationMetadata{})
		if err != nil {
			return "", err
		}
		return scopedClaudeSDKHeader(info, id), nil
	}
	return "", nil
}

func scopedClaudeSDKHeader(info *relaycommon.RelayInfo, id string) string {
	scope := fmt.Sprintf("claude-sdk:v1:%d:%d:header:", info.UserId, info.TokenId)
	return uuid.NewHash(sha256.New(), uuid.NameSpaceURL, []byte(scope+id), 8).String()
}
