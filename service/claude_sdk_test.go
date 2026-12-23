// sudoapi: Claude SDK channel compatibility.

package service

import (
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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

func TestClaudeSDKAnonymousMessagesUseRequestLocalHistory(t *testing.T) {
	server := miniredis.RunT(t)
	previous, enabled := common.RDB, common.RedisEnabled
	common.RDB = redis.NewClient(&redis.Options{Addr: server.Addr()})
	common.RedisEnabled = true
	t.Cleanup(func() {
		require.NoError(t, common.RDB.Close())
		common.RDB, common.RedisEnabled = previous, enabled
	})

	info := &relaycommon.RelayInfo{UserId: 7, TokenId: 9}
	for _, raw := range []string{"", `{"user_id":"customer-123","label":"client"}`, ""} {
		info.Request = &dto.ClaudeRequest{Metadata: []byte(raw)}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		c.Set("channel_type", constant.ChannelTypeClaudeSDK)
		require.NoError(t, PrepareClaudeSDKConversation(c, info))
		assert.Empty(t, currentClaudeSDKSession(c))
		req := httptest.NewRequest(http.MethodPost, "https://fixture.invalid/v1/messages", nil)
		require.NoError(t, StampClaudeConversationSubject(c, req, 12, info.UserId, nil))
		assert.Empty(t, req.Header.Get(claudeSessionIDHeader))
	}
	assert.Empty(t, server.Keys())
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
		require.NoError(t, PrepareClaudeSDKConversation(c, info))
		id := currentClaudeSDKSession(c)
		req := httptest.NewRequest(http.MethodPost, "https://fixture.invalid/v1/messages", nil)
		req.Header.Set("X-Api-Key", "test-fixture")
		require.NoError(t, StampClaudeConversationSubject(c, req, 12, user, &dto.ClaudeRequest{}))
		assert.Equal(t, id, req.Header.Get("X-Session-ID"))
		assert.Equal(t, "client-session", c.Request.Header.Get(header))
		return id
	}
	session := resolve(1, 2, "X-Session-ID")
	assert.Equal(t, session, resolve(1, 2, "X-OpenCode-Session"))
	require.NoError(t, uuid.Validate(session))
	assert.Equal(t, session, resolve(1, 2, "X-Conversation-ID"))
	assert.NotEqual(t, session, resolve(1, 3, "X-Conversation-ID"))
	assert.NotEqual(t, session, resolve(2, 2, "X-Conversation-ID"))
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
					require.NoError(t, PrepareClaudeSDKConversation(c, info))
					wireID = currentClaudeSDKSession(c)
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
