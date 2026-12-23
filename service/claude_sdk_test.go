// sudoapi: Claude SDK channel compatibility.

package service

import (
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

func TestClaudeSDKSessionReuse(t *testing.T) {
	server := miniredis.RunT(t)
	previous, enabled := common.RDB, common.RedisEnabled
	common.RDB = redis.NewClient(&redis.Options{Addr: server.Addr()})
	common.RedisEnabled = true
	t.Cleanup(func() {
		require.NoError(t, common.RDB.Close())
		common.RDB, common.RedisEnabled = previous, enabled
	})
	info := &relaycommon.RelayInfo{UserId: 7, TokenId: 9}
	first := []byte(`{"role":"user","content":"hello"}`)
	turn := func(c *gin.Context, initial bool, names ...string) string {
		t.Helper()
		if c == nil {
			c, _ = gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		}
		raw, err := ClaudeSDKMetadata(c, info, []byte(`{"extra":true}`), names, first, initial)
		require.NoError(t, err)
		assert.True(t, gjson.GetBytes(raw, "extra").Bool())
		id := parseClaudeConversationMetadata(raw).id
		require.NoError(t, uuid.Validate(id))
		return id
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	initial := turn(c, true, "read", "write")
	assert.Equal(t, initial, turn(c, true, "read", "write"))
	server.FastForward(90 * time.Minute)
	assert.Equal(t, initial, turn(nil, false, "read", "write"))
	server.FastForward(90 * time.Minute)
	assert.Equal(t, initial, turn(nil, false, "read", "write"))
	assert.NotEqual(t, initial, turn(nil, false, "write", "read"))
	fresh := turn(nil, true, "read", "write")
	assert.NotEqual(t, initial, fresh)
	assert.Equal(t, fresh, turn(nil, false, "read", "write"))
	server.FastForward(121 * time.Minute)
	fallback := turn(nil, false, "read", "write")
	assert.NotEqual(t, fresh, fallback)
	common.RedisEnabled = false
	assert.Equal(t, fallback, turn(nil, true, "read", "write"))
	assert.Equal(t, fallback, turn(nil, false, "read", "write"))
	info.TokenId++
	assert.NotEqual(t, fallback, turn(nil, false, "read", "write"))
}

func TestClaudeSDKDelegatedSession(t *testing.T) {
	old := claudeConversationSubjects
	t.Cleanup(func() { claudeConversationSubjects = old })
	claudeConversationSubjects = &claudeConversationFederation{
		key: make([]byte, 32), proofKey: ed25519.NewKeyFromSeed(make([]byte, 32)), delegatedChannels: map[int]bool{12: true},
	}
	resolve := func(user, token int, header string) string {
		t.Helper()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		c.Request.Header.Set(header, "client-session")
		c.Request.Header.Set("Conversation_Id", "lower-priority")
		c.Set("channel_type", constant.ChannelTypeClaudeSDK)
		info := &relaycommon.RelayInfo{UserId: user, TokenId: token}
		raw, err := ClaudeSDKMetadata(c, info, nil, nil, []byte(`{"role":"user","content":"hello"}`), true)
		require.NoError(t, err)
		id := parseClaudeConversationMetadata(raw).id
		require.NoError(t, uuid.Validate(id))
		req := httptest.NewRequest(http.MethodPost, "https://fixture.invalid/v1/messages", nil)
		req.Header.Set("X-Api-Key", "test-fixture")
		require.NoError(t, StampClaudeConversationSubject(c, req, 12, user, &dto.ClaudeRequest{}))
		assert.Equal(t, id, req.Header.Get("X-Session-ID"))
		assert.Equal(t, "client-session", c.Request.Header.Get(header))
		proof := strings.Split(req.Header.Get(claudeConversationSubjectHeader), ".")
		require.Len(t, proof, 3)
		payload, err := base64.RawURLEncoding.DecodeString(proof[1])
		require.NoError(t, err)
		assert.Equal(t, id, gjson.GetBytes(payload, "3").String())
		return id
	}
	session := resolve(1, 2, "X-Session-ID")
	assert.Equal(t, session, resolve(1, 2, "X-Conversation-ID"))
	assert.NotEqual(t, session, resolve(1, 3, "X-Session-ID"))
	assert.NotEqual(t, session, resolve(2, 2, "X-Session-ID"))
}
