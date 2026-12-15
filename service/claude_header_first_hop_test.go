// sudoapi: Retry header-only Claude sessions on signed routes.

package service

import (
	"net/http"
	"net/http/httptest"
	"testing"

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
		errorType     string
		metadata      bool
		pinned        bool
		written       bool
		noFederation  bool
		allowFallback bool
	}{
		{name: "first hop lost the caller header", header: []string{"session-1"}, allowFallback: true},
		{name: "no caller session", header: nil},
		{name: "ambiguous caller session", header: []string{"s1", "s2"}},
		{name: "empty session", header: []string{" "}},
		{name: "existing Claude metadata", header: []string{"session-1"}, metadata: true},
		{name: "already signed", channel: 42, header: []string{"session-1"}},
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
			if tc.pinned {
				c.Set("specific_channel_id", channel)
			}
			if tc.written {
				c.Writer.WriteHeaderNow()
			}
			hop := httptest.NewRequest(http.MethodPost, "https://example.invalid/v1/messages", nil)
			hop.Header.Set("x-api-key", "fixture")
			require.NoError(t, StampClaudeConversationSubject(c, hop, channel, 19, !tc.metadata))
			errorType := tc.errorType
			if errorType == "" {
				errorType = "session_id_required"
			}
			failure := types.WithClaudeError(types.ClaudeError{Type: errorType}, http.StatusBadRequest)
			retry := &RetryParam{Ctx: c, RequestPath: "/v1/messages"}
			assert.Equal(t, tc.allowFallback, retry.RecordChannelFailure(c, failure, channel))
			if tc.allowFallback {
				assert.ElementsMatch(t, []int{41, 42}, retry.conversationChannels)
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
