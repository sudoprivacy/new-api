// sudoapi: Retry header-only Claude sessions on signed routes.

package service

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMissingClaudeSessionHeaderFailsOverToSignedRoutes(t *testing.T) {
	previous := claudeConversationSubjects
	t.Cleanup(func() { claudeConversationSubjects = previous })
	for _, tc := range []struct {
		name          string
		channel       int
		header        []string
		openCode      []string
		child         string
		errorType     string
		metadata      string
		pinned        bool
		written       bool
		noFederation  bool
		allowFallback bool
		forwarded     []string
	}{
		{name: "first hop lost the caller header", header: []string{"session-1"}, allowFallback: true},
		{name: "empty metadata preserves caller header", metadata: `{}`, header: []string{"session-1"}, allowFallback: true},
		{name: "null metadata preserves caller header", metadata: `null`, header: []string{"session-1"}, allowFallback: true},
		{name: "OpenCode affinity alias survives first hop", openCode: []string{"session-1"}, child: "child-1", metadata: `{"user_id":"proxy-user"}`, allowFallback: true},
		{name: "enrolled alternate forwards the OpenCode branch", channel: 42, openCode: []string{"session-1"}, child: "child-1", forwarded: []string{"child-1"}},
		{name: "explicit header takes precedence over aliases", channel: 42, header: []string{"session-1"}, openCode: []string{"session-2"}, child: "child-1", forwarded: []string{"session-1"}},
		{name: "child header alone cannot name affinity", channel: 42, child: "child-1"},
		{name: "no caller session", header: nil},
		{name: "ambiguous caller session", header: []string{"s1", "s2"}},
		{name: "ambiguous alternate session", openCode: []string{"s1", "s2"}},
		{name: "empty session", header: []string{" "}},
		{name: "existing Claude metadata", header: []string{"session-1"}, metadata: `{"user_id":"{\"device_id\":\"fixture\",\"session_id\":\"session-2\"}"}`},
		{name: "legacy metadata remains in the original cohort", header: []string{"session-1"}, metadata: `{"user_id":"user_` + strings.Repeat("a", 64) + `_account__session_17359b35-cccc-4444-bbbb-161616161616"}`},
		{name: "UUID metadata remains in the original cohort", header: []string{"session-1"}, metadata: `{"user_id":"17359b35-cccc-4444-bbbb-161616161616"}`},
		{name: "signed channel preserves metadata and explicit conflict", channel: 41, header: []string{"session-1"}, metadata: `{"user_id":"17359b35-cccc-4444-bbbb-161616161616"}`, forwarded: []string{"session-1"}},
		{name: "already signed", channel: 42, header: []string{"session-1"}, forwarded: []string{"session-1"}},
		{name: "pinned request", header: []string{"session-1"}, pinned: true},
		{name: "committed response", header: []string{"session-1"}, written: true},
		{name: "unrelated invalid request", header: []string{"session-1"}, errorType: "invalid_request_error"},
		{name: "signing disabled", header: []string{"session-1"}, noFederation: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claudeConversationSubjects = nil
			if !tc.noFederation {
				claudeConversationSubjects = &claudeConversationFederation{
					key: make([]byte, 32), channels: map[int]bool{41: true}, headerSessionChannels: map[int]bool{42: true},
				}
			}
			channel := tc.channel
			if channel == 0 {
				channel = 40
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			for _, value := range tc.header {
				c.Request.Header.Add(claudeSessionIDHeader, value)
			}
			for _, value := range tc.openCode {
				c.Request.Header.Add("X-OpenCode-Session", value)
			}
			if tc.child != "" {
				c.Request.Header.Set("X-OpenCode-Session-ID", tc.child)
			}
			if tc.pinned {
				c.Set("specific_channel_id", channel)
			}
			if tc.written {
				c.Writer.WriteHeaderNow()
			}
			hop := httptest.NewRequest(http.MethodPost, "https://example.invalid/v1/messages", nil)
			hop.Header.Set("x-api-key", "fixture")
			require.NoError(t, StampClaudeConversationSubject(c, hop, channel, 19, &dto.ClaudeRequest{Metadata: []byte(tc.metadata)}))
			assert.Equal(t, tc.forwarded, hop.Header.Values(claudeSessionIDHeader))
			errorType := tc.errorType
			if errorType == "" {
				errorType = "session_id_required"
			}
			failure := types.WithClaudeError(types.ClaudeError{Type: errorType}, http.StatusBadRequest)
			retry := &RetryParam{Ctx: c, RequestPath: "/v1/messages"}
			assert.Equal(t, tc.allowFallback, retry.RecordChannelFailure(c, failure, channel))
			if tc.allowFallback {
				assert.ElementsMatch(t, []int{41, 42}, conversationRouting(c).channels)
				assert.Equal(t, []int{40}, retry.ExhaustedChannels)
			} else {
				assert.Empty(t, retry.ExhaustedChannels)
			}
			assert.Same(t, failure, retry.TerminalError)
			assert.True(t, retry.NonCapacityFailure)
			assert.Empty(t, retry.coordinatedBindings)
		})
	}
}
