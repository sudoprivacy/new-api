// sudoapi: Claude SDK channel compatibility.

package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

const claudeSDKSessionKey = "claude_sdk_session"
const claudeSDKSessionTTL = 2 * time.Hour

var claudeSDKSessionHeaders = []string{
	claudeSessionIDHeader, "Session-Id", "Session_Id", "X-Claude-Code-Session-Id",
	"X-Session-Affinity", "X-OpenCode-Session", "X-Magpie-Session", "X-Conversation-ID", "Conversation_Id",
}

// Each relay request has one root, including all retries and reset replays.
type claudeSDKSession struct {
	id       string
	cacheKey string
	opening  int64 // zero for a continuation
}

func currentClaudeSDKSession(c *gin.Context) *claudeSDKSession {
	value, _ := c.Get(claudeSDKSessionKey)
	session, _ := value.(*claudeSDKSession)
	return session
}

// Order concurrent openings without changing the last successful binding.
var reserveClaudeSDKOpening = redis.NewScript(`
local seq = redis.call('HINCRBY', KEYS[1], 'next', 1)
redis.call('EXPIRE', KEYS[1], ARGV[1])
return seq
`)

// Only successful openings supersede older ones. Keep the v1 binding a UUID
// so existing conversations survive a rolling upgrade. A late continuation
// may refresh its own binding, but cannot replace a newer conversation.
var commitClaudeSDKBinding = redis.NewScript(`
local seq = tonumber(ARGV[2])
if seq > 0 then
    local committed = tonumber(redis.call('HGET', KEYS[2], 'committed') or '0')
    if seq <= committed or redis.call('EXISTS', KEYS[2]) == 0 then return 0 end
    redis.call('HSET', KEYS[2], 'committed', seq)
    redis.call('EXPIRE', KEYS[2], ARGV[3])
else
    local current = redis.call('GET', KEYS[1])
    if current and current ~= ARGV[1] then return 0 end
end
redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[3])
return 1
`)

// ClaudeSDKMetadata prefers the identity already used by the shared checkpoint
// domain. Unenrolled SDK channels keep their caller-scoped header mapping.
func ClaudeSDKMetadata(c *gin.Context, info *relaycommon.RelayInfo, raw json.RawMessage, tools []string, first json.RawMessage, firstTurn bool) (json.RawMessage, error) {
	metadata := parseClaudeConversationMetadata(raw)
	id := canonicalClaudeConversationID(metadata.id, metadata.explicit)
	scope := fmt.Sprintf("claude-sdk:v1:%d:%d:", info.UserId, info.TokenId)
	session := currentClaudeSDKSession(c)
	if session == nil {
		original := metadata
		if request, ok := info.Request.(*dto.ClaudeRequest); ok {
			original = parseClaudeConversationMetadata(request.Metadata)
		}
		ids := claudeCallerSessionIDs(c.Request.Header)
		root, err := resolveClaudeConversationID(ids, original)
		if err != nil {
			return nil, err
		}
		session = &claudeSDKSession{id: id}
		headerOnly := original.id == "" && len(ids) != 0
		if root != "" && claudeConversationSubjects.applies(http.MethodPost, "/v1/messages", info.GetChannelID(), headerOnly) {
			session.id = root
		}
		if session.id == "" {
			session = newClaudeSDKSession(c, scope, tools, first, firstTurn, info.IsChannelTest)
		}
		c.Set(claudeSDKSessionKey, session)
	}
	if session.id == id {
		return raw, nil
	}

	fields := make(map[string]json.RawMessage)
	if common.GetJsonType(raw) == "object" {
		if err := common.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
	}
	device := sha256.Sum256([]byte(scope + "device:" + session.id))
	identity, err := common.Marshal(map[string]string{
		"device_id":    hex.EncodeToString(device[:]),
		"account_uuid": "",
		"session_id":   session.id,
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

func newClaudeSDKSession(c *gin.Context, scope string, tools []string, first json.RawMessage, firstTurn, probe bool) *claudeSDKSession {
	if probe {
		return &claudeSDKSession{id: uuid.NewString()}
	}
	for _, name := range claudeSDKSessionHeaders {
		for _, value := range c.Request.Header.Values(name) {
			if value = strings.TrimSpace(value); value != "" {
				return &claudeSDKSession{id: uuid.NewHash(sha256.New(), uuid.NameSpaceURL, []byte(scope+"header:"+value), 8).String()}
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
	fallback := &claudeSDKSession{id: uuid.NewHash(sha256.New(), uuid.NameSpaceURL, digest, 8).String()}
	if !common.RedisEnabled || common.RDB == nil {
		return fallback
	}
	key := "claude-sdk:session:v1:" + hex.EncodeToString(digest)
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
	defer cancel()
	if firstTurn {
		seq, err := reserveClaudeSDKOpening.Run(ctx, common.RDB, []string{key + ":order"}, int(claudeSDKSessionTTL/time.Second)).Int64()
		if err != nil {
			return fallback
		}
		return &claudeSDKSession{id: uuid.NewString(), cacheKey: key, opening: seq}
	}
	id, err := common.RDB.Get(ctx, key).Result()
	if err == redis.Nil {
		fallback.cacheKey = key
		return fallback
	}
	if err != nil || uuid.Validate(id) != nil {
		return fallback
	}
	return &claudeSDKSession{id: id, cacheKey: key}
}

// CommitClaudeSDKSession runs after the Claude response has been accepted,
// including message_stop for SSE. An ordinary fallback never owns this ID.
func CommitClaudeSDKSession(c *gin.Context, resp *http.Response) {
	session := currentClaudeSDKSession(c)
	if session == nil || session.cacheKey == "" || !common.RedisEnabled || common.RDB == nil {
		return
	}
	if c.GetInt("channel_type") != constant.ChannelTypeClaudeSDK && !isAuthenticatedClaudeHop(resp) {
		return
	}
	if resp == nil || resp.StatusCode != http.StatusOK || resp.Request == nil ||
		c.Request.Context().Err() != nil || resp.Request.Header.Get(claudeSessionIDHeader) != session.id {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
	defer cancel()
	keys := []string{session.cacheKey, session.cacheKey + ":order"}
	if err := commitClaudeSDKBinding.Run(ctx, common.RDB, keys, session.id, session.opening, int(claudeSDKSessionTTL/time.Second)).Err(); err != nil {
		logger.LogWarn(c, "failed to save Claude SDK session binding: "+err.Error())
	}
}
