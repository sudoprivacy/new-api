// sudoapi: Claude SDK channel compatibility.

package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
)

const claudeSDKSessionKey = "claude_sdk_session_id"
const claudeSDKSessionTTL = 2 * time.Hour

var claudeSDKSessionHeaders = []string{
	claudeSessionIDHeader, "Session-Id", "Session_Id", "X-Claude-Code-Session-Id",
	"X-Session-Affinity", "X-OpenCode-Session", "X-Magpie-Session", "X-Conversation-ID", "Conversation_Id",
}

// Refresh only the current binding. A continuation racing with a new first
// turn must never write the old session back over the new one.
var continueClaudeSDKSession = redis.NewScript(`
local id = redis.call('GET', KEYS[1])
if id then
    redis.call('EXPIRE', KEYS[1], ARGV[2])
    return id
end
redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
return ARGV[1]
`)

// ClaudeSDKMetadata runs after channel selection. Cache the ID on the request
// so a retry of the same first turn never creates another conversation.
func ClaudeSDKMetadata(c *gin.Context, info *relaycommon.RelayInfo, raw json.RawMessage, tools []string, first json.RawMessage, firstTurn bool) (json.RawMessage, error) {
	metadata := parseClaudeConversationMetadata(raw)
	id := canonicalClaudeConversationID(metadata.id, metadata.explicit)
	session := c.GetString(claudeSDKSessionKey)
	scope := fmt.Sprintf("claude-sdk:v1:%d:%d:", info.UserId, info.TokenId)
	if session == "" {
		session = id
		if session == "" {
			session = newClaudeSDKSession(c, scope, tools, first, firstTurn, info.IsChannelTest)
		}
		c.Set(claudeSDKSessionKey, session)
	}
	if session == id {
		return raw, nil
	}

	fields := make(map[string]json.RawMessage)
	if common.GetJsonType(raw) == "object" {
		if err := common.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
	}
	device := sha256.Sum256([]byte(scope + "device:" + session))
	identity, err := common.Marshal(map[string]string{
		"device_id":    hex.EncodeToString(device[:]),
		"account_uuid": "",
		"session_id":   session,
	})
	if err != nil {
		return nil, err
	}
	fields["user_id"], err = common.Marshal(string(identity))
	if err != nil {
		return nil, err
	}
	return common.Marshal(fields)
}

func newClaudeSDKSession(c *gin.Context, scope string, tools []string, first json.RawMessage, firstTurn, probe bool) string {
	if probe {
		return uuid.NewString()
	}
	for _, name := range claudeSDKSessionHeaders {
		for _, value := range c.Request.Header.Values(name) {
			if value = strings.TrimSpace(value); value != "" {
				return uuid.NewHash(sha256.New(), uuid.NameSpaceURL, []byte(scope+"header:"+value), 8).String()
			}
		}
	}
	fingerprint := sha256.New()
	fmt.Fprint(fingerprint, scope, "messages:")
	for _, name := range tools {
		fmt.Fprintf(fingerprint, "%d:%s", len(name), name)
	}
	fingerprint.Write(first)
	digest := fingerprint.Sum(nil)
	fallback := uuid.NewHash(sha256.New(), uuid.NameSpaceURL, digest, 8).String()
	if !common.RedisEnabled || common.RDB == nil {
		return fallback
	}
	key := "claude-sdk:session:v1:" + hex.EncodeToString(digest)
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
	defer cancel()
	if firstTurn {
		session := uuid.NewString()
		if common.RDB.Set(ctx, key, session, claudeSDKSessionTTL).Err() != nil {
			return fallback
		}
		return session
	}
	result, err := continueClaudeSDKSession.Run(ctx, common.RDB, []string{key}, fallback, int(claudeSDKSessionTTL/time.Second)).Text()
	if err != nil || uuid.Validate(result) != nil {
		return fallback
	}
	return result
}
