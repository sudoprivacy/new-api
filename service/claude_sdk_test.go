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
	"github.com/QuantumNous/new-api/relaykit/types"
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
	commit := func(c *gin.Context, id string) {
		t.Helper()
		c.Set("channel_type", constant.ChannelTypeClaudeSDK)
		req := httptest.NewRequest(http.MethodPost, "https://fixture.invalid/v1/messages", nil)
		req.Header.Set("X-Session-ID", id)
		CommitClaudeSDKSession(c, &http.Response{Request: req, StatusCode: http.StatusOK})
	}
	turn := func(c *gin.Context, initial bool, names ...string) string {
		complete := c == nil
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
		if complete {
			commit(c, id)
		}
		return id
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	initial := turn(c, true, "read", "write")
	assert.Equal(t, initial, turn(c, true, "read", "write"))
	commit(c, initial)
	server.FastForward(90 * time.Minute)
	assert.Equal(t, initial, turn(nil, false, "read", "write"))
	server.FastForward(90 * time.Minute)
	assert.Equal(t, initial, turn(nil, false, "read", "write"))
	assert.NotEqual(t, initial, turn(nil, false, "write", "read"))
	// A delayed first turn and a delayed continuation must both lose to
	// a newer opening that has already completed.
	older, _ := gin.CreateTestContext(httptest.NewRecorder())
	older.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	late := turn(older, true, "read", "write")
	continuation, _ := gin.CreateTestContext(httptest.NewRecorder())
	continuation.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	assert.Equal(t, initial, turn(continuation, false, "read", "write"))
	fresh := turn(nil, true, "read", "write")
	commit(older, late)
	commit(continuation, initial)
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

func TestClaudeSDKScopedHeaderSession(t *testing.T) {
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
		return id
	}
	session := resolve(1, 2, "X-Session-ID")
	assert.Equal(t, session, resolve(1, 2, "X-Conversation-ID"))
	assert.NotEqual(t, session, resolve(1, 3, "X-Session-ID"))
	assert.NotEqual(t, session, resolve(2, 2, "X-Session-ID"))
}

func TestClaudeSDKSharedCheckpointAcrossSignedRetries(t *testing.T) {
	old := claudeConversationSubjects
	oldEnabled := common.RedisEnabled
	t.Cleanup(func() {
		claudeConversationSubjects = old
		common.RedisEnabled = oldEnabled
	})
	common.RedisEnabled = false
	claudeConversationSubjects = &claudeConversationFederation{
		key: make([]byte, 32), proofKey: ed25519.NewKeyFromSeed(make([]byte, 32)),
		delegatedChannels: map[int]bool{41: true, 42: true},
	}
	const sdk = constant.ChannelTypeClaudeSDK
	const native = constant.ChannelTypeAnthropic
	const root = "17359b35-cccc-4444-bbbb-161616161616"
	for _, tc := range []struct {
		name, header, metadata, want string
		kinds                        []int
	}{
		{name: "header", header: "X-Session-ID", want: "fixture-root", kinds: []int{sdk, native}},
		{name: "OpenCode reverse", header: "X-OpenCode-Session", want: "fixture-root", kinds: []int{native, sdk}},
		{name: "explicit metadata", metadata: `{"user_id":"` + root + `"}`, want: root, kinds: []int{sdk, native}},
		{name: "generated", kinds: []int{sdk, native}},
		{name: "SDK alias", header: "X-Conversation-ID", kinds: []int{sdk, native}},
		{name: "SDK retry", header: "X-Session-ID", want: "fixture-root", kinds: []int{sdk, sdk}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			if tc.header != "" {
				c.Request.Header.Set(tc.header, "fixture-root")
			}
			original := c.Request.Header.Clone()
			request := &dto.ClaudeRequest{Metadata: []byte(tc.metadata)}
			PrepareClaudeConversationRouting(c, request.Metadata)
			retry := &RetryParam{Ctx: c, RequestPath: c.Request.URL.Path}
			var firstSession, firstOwner, firstHop string
			for i, kind := range tc.kinds {
				channelID := 41 + i
				c.Set("channel_type", kind)
				var wireID string
				if kind == sdk {
					info := &relaycommon.RelayInfo{UserId: 19, TokenId: 7, Request: request, ChannelMeta: &relaycommon.ChannelMeta{ChannelId: channelID, ChannelType: kind}}
					body, err := ClaudeSDKMetadata(c, info, request.Metadata, nil, []byte(`{"role":"user","content":"hello"}`), true)
					require.NoError(t, err)
					wireID = parseClaudeConversationMetadata(body).id
					require.NotEmpty(t, wireID)
				}
				req := httptest.NewRequest(http.MethodPost, "https://fixture.invalid/v1/messages", nil)
				req.Header.Set("X-Api-Key", []string{"fixture-one", "fixture-two"}[i])
				require.NoError(t, StampClaudeConversationSubject(c, req, channelID, 19, request))
				proof := strings.Split(req.Header.Get(claudeConversationSubjectHeader), ".")
				require.Len(t, proof, 3)
				payload, err := base64.RawURLEncoding.DecodeString(proof[1])
				require.NoError(t, err)
				owner := gjson.GetBytes(payload, "0").String()
				hop := gjson.GetBytes(payload, "1").String()
				session := gjson.GetBytes(payload, "3").String()
				require.NotEmpty(t, session)
				if tc.want != "" {
					assert.Equal(t, tc.want, session)
				}
				if kind == sdk {
					assert.Equal(t, wireID, session)
					assert.Equal(t, session, req.Header.Get(claudeSessionIDHeader))
				}
				if i == 0 {
					firstSession, firstOwner, firstHop = session, owner, hop
					retry.RecordChannelFailure(c, types.WithClaudeError(types.ClaudeError{Type: "checkpoint_mismatch"}, http.StatusConflict), channelID)
					require.True(t, requiresSignedClaudeChannel(c))
					continue
				}
				assert.Equal(t, firstSession, session)
				assert.Equal(t, firstOwner, owner)
				assert.NotEqual(t, firstHop, hop)
				reply := &http.Response{Request: req, StatusCode: http.StatusOK, Header: http.Header{}}
				reply.Header.Set(claudeConversationAccountingHeader, "committed_reply")
				assert.True(t, AcceptsClaudeAccountingEvents(reply))
				assert.True(t, TakeClaudeCommittedReply(reply))
			}
			assert.Equal(t, original, c.Request.Header)
			assert.Equal(t, tc.metadata, string(request.Metadata))
		})
	}
}
