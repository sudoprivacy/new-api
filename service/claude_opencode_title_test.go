// sudoapi: Isolate stock OpenCode title generation from its conversation.

package service

import (
	"crypto/ed25519"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestOpenCodeTitleUsesIndependentSignedHopScope(t *testing.T) {
	previous := claudeConversationSubjects
	t.Cleanup(func() { claudeConversationSubjects = previous })
	claudeConversationSubjects = &claudeConversationFederation{
		key: make([]byte, 32), proofKey: ed25519.NewKeyFromSeed(make([]byte, 32)),
		delegatedChannels: map[int]bool{41: true, 42: true},
	}
	const title = `{"model":"claude-sonnet-5-5","max_tokens":32000,"stream":true,
		"system":[{"type":"text","text":"You name conversations so the user can find them later in a list of past sessions.\n\nYou will receive the first message of a conversation."}],
		"messages":[{"role":"user","content":[{"type":"text","text":"Here is the first message of the conversation:\n\n<message>\nHello\n</message>\n\nReply with only the title."}]}]}`
	const declared = `"metadata":{"user_id":"{\"device_id\":\"fixture\",\"session_id\":\"ses_parent\"}"},`
	var previousTitle string
	for _, tc := range []struct {
		name, body string
		standalone bool
	}{
		{"initial title", title, true},
		{"another title request on the same branch", title, true},
		{"title with matching companion metadata", strings.Replace(title, `"stream":true,`, `"stream":true,`+declared, 1), true},
		{"title with empty metadata", strings.Replace(title, `"stream":true,`, `"stream":true,"metadata":{},`, 1), true},
		{"tool-free primary", strings.Replace(title, "Reply with only the title.", "Continue this conversation.", 1), false},
		{"request using another feature", strings.Replace(title, `"stream":true`, `"stream":true,"safeguards":[]`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var payload dto.ClaudeRequest
			require.NoError(t, common.Unmarshal([]byte(tc.body), &payload))
			caller, _ := gin.CreateTestContext(httptest.NewRecorder())
			caller.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			headers := caller.Request.Header
			headers.Set("User-Agent", "opencode/local/2.6.7/cli")
			headers.Set("X-OpenCode-Client", "cli")
			headers.Set("X-Session-ID", "ses_parent")
			headers.Set("X-Session-Affinity", "ses_parent")
			headers.Set("X-OpenCode-Session", "ses_parent")
			headers.Set("X-OpenCode-Session-ID", "ses_child")
			headers.Set("X-OpenCode-Parent-Session-ID", "ses_parent")
			before := headers.Clone()
			var first string
			for index, kind := range []int{constant.ChannelTypeAnthropic, constant.ChannelTypeClaudeSDK} {
				caller.Set("channel_type", kind)
				info := &relaycommon.RelayInfo{UserId: 7, TokenId: 9, Request: &payload}
				info.ChannelMeta = &relaycommon.ChannelMeta{ChannelId: 41 + index, ChannelType: kind}
				if kind == constant.ChannelTypeClaudeSDK {
					require.NoError(t, PrepareClaudeSDKConversation(caller, info))
				}
				hop, err := http.NewRequest(http.MethodPost, "https://fixture.invalid/v1/messages", strings.NewReader(tc.body))
				require.NoError(t, err)
				hop.Header = before.Clone()
				hop.Header.Set("X-Api-Key", "fixture")
				require.NoError(t, StampClaudeConversationSubject(caller, hop, 41+index, 7, &payload))
				require.NotEmpty(t, hop.Header.Get(claudeConversationSubjectHeader))
				require.Equal(t, claudeConversationAccountingMode, hop.Header.Get(claudeConversationAccountingModeHeader))
				scope := hop.Header.Get("X-Session-ID")
				if tc.standalone {
					_, err := uuid.Parse(scope)
					require.NoError(t, err)
					require.Empty(t, hop.Header.Get("X-OpenCode-Session-ID"))
					require.Empty(t, hop.Header.Get(claudeConversationParentHeader))
					wire, err := io.ReadAll(hop.Body)
					require.NoError(t, err)
					var outbound dto.ClaudeRequest
					require.NoError(t, common.Unmarshal(wire, &outbound))
					if parseClaudeConversationMetadata(payload.Metadata).id != "" {
						require.Equal(t, scope, parseClaudeConversationMetadata(outbound.Metadata).id)
						require.Contains(t, string(outbound.Metadata), "device_id")
					} else {
						require.Equal(t, payload.Metadata, outbound.Metadata)
					}
					require.Equal(t, payload.Messages, outbound.Messages)
				} else {
					require.Equal(t, "ses_child", scope)
				}
				if index == 0 {
					first = scope
				} else {
					require.Equal(t, first, scope, "inner retry keeps the same request-local identity")
				}
			}
			if tc.standalone {
				require.NotEqual(t, previousTitle, first, "another title must not append to the previous title checkpoint")
				previousTitle = first
			}
			require.Equal(t, before, headers, "router affinity still sees the caller's original headers")
		})
	}
}
