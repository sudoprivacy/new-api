package service

import (
	"crypto/ed25519"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenCodeForkCheckpointKeepsParentAndChildSeparate(t *testing.T) {
	previous := claudeConversationSubjects
	t.Cleanup(func() { claudeConversationSubjects = previous })
	claudeConversationSubjects = &claudeConversationFederation{
		key: make([]byte, 32), proofKey: ed25519.NewKeyFromSeed(make([]byte, 32)),
		delegatedChannels: map[int]bool{41: true, 42: true},
	}
	const parent = "ses_parent"
	const child = "ses_fork"
	const metadata = `{"user_id":"{\"device_id\":\"fixture\",\"session_id\":\"ses_parent\"}","other":"preserve"}`
	for _, first := range []int{constant.ChannelTypeAnthropic, constant.ChannelTypeClaudeSDK} {
		for _, session := range []string{parent, child, parent, child} {
			for _, declared := range []string{"", metadata} {
				caller, _ := gin.CreateTestContext(httptest.NewRecorder())
				caller.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				caller.Request.Header.Set("X-Session-ID", parent)
				caller.Request.Header.Set("X-OpenCode-Session", parent)
				caller.Request.Header.Set("X-OpenCode-Session-ID", session)
				caller.Request.Header.Set("X-Session-Affinity", parent)
				request := &dto.ClaudeRequest{Metadata: []byte(declared)}
				info := &relaycommon.RelayInfo{UserId: 7, TokenId: 9, Request: request}
				second := constant.ChannelTypeAnthropic
				if first == constant.ChannelTypeAnthropic {
					second = constant.ChannelTypeClaudeSDK
				}
				for attempt, kind := range []int{first, second} {
					channel := 41 + attempt
					caller.Set("channel_type", kind)
					info.ChannelMeta = &relaycommon.ChannelMeta{ChannelId: channel, ChannelType: kind}
					if kind == constant.ChannelTypeClaudeSDK {
						require.NoError(t, PrepareClaudeSDKConversation(caller, info))
					}
					body := "{}"
					if declared != "" {
						body = `{"metadata":` + declared + `,"messages":[{"role":"user","content":"fixture"}]}`
					}
					hop, err := http.NewRequest(http.MethodPost, "https://fixture.invalid/v1/messages", strings.NewReader(body))
					require.NoError(t, err)
					hop.Header.Set("X-Api-Key", "fixture")
					require.NoError(t, StampClaudeConversationSubject(caller, hop, channel, info.UserId, request))
					require.Equal(t, session, hop.Header.Get("X-Session-ID"), "SDK and Messages retries must use the same leaf")
					require.Empty(t, hop.Header.Get(claudeConversationParentHeader), "routing affinity does not name the immediate parent")
					actual, err := io.ReadAll(hop.Body)
					require.NoError(t, err)
					if declared != "" && session == child {
						require.JSONEq(t, `{"metadata":{"user_id":"{\"device_id\":\"fixture\",\"session_id\":\"ses_fork\"}","other":"preserve"},"messages":[{"role":"user","content":"fixture"}]}`, string(actual))
						require.Equal(t, int64(len(actual)), hop.ContentLength)
						replay, err := hop.GetBody()
						require.NoError(t, err)
						again, err := io.ReadAll(replay)
						require.NoError(t, err)
						require.NoError(t, replay.Close())
						require.Equal(t, actual, again)
					} else {
						require.Equal(t, body, string(actual))
					}
				}
				require.Equal(t, parent, caller.Request.Header.Get("X-Session-ID"))
				require.Equal(t, parent, caller.Request.Header.Get("X-Session-Affinity"))
				require.Equal(t, declared, string(request.Metadata))
			}
		}
	}
}

func TestOpenCodeCheckpointIDRequiresCoherentAffinity(t *testing.T) {
	for _, tc := range []struct {
		name, root, alias, agent, expected string
		branches                           []string
		invalid                            bool
	}{
		{name: "non-fork keeps existing checkpoint", root: "ses_parent", alias: "ses_parent", branches: []string{"ses_parent"}, expected: "ses_parent"},
		{name: "matching affinity selects branch", root: "ses_parent", alias: "ses_parent", branches: []string{"ses_fork"}, expected: "ses_fork"},
		{name: "conflicting root keeps explicit identity", root: "canonical-session", alias: "ses_parent", branches: []string{"ses_fork"}, expected: "canonical-session"},
		{name: "child header alone cannot establish an identity", branches: []string{"ses_fork"}},
		{name: "Claude Code agent keeps original session", root: "ses_parent", alias: "ses_parent", agent: "agent-1", branches: []string{"ses_fork"}, expected: "ses_parent"},
		{name: "repeated branch is rejected", root: "ses_parent", alias: "ses_parent", branches: []string{"ses_fork", "ses_fork"}, invalid: true},
		{name: "combined branch is rejected", root: "ses_parent", alias: "ses_parent", branches: []string{"ses_fork,ses_other"}, invalid: true},
		{name: "empty branch is rejected", root: "ses_parent", alias: "ses_parent", branches: []string{""}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := make(http.Header)
			if tc.alias != "" {
				h.Set("X-OpenCode-Session", tc.alias)
			}
			if tc.agent != "" {
				h.Set("X-Claude-Code-Agent-Id", tc.agent)
			}
			for _, branch := range tc.branches {
				h.Add("X-OpenCode-Session-ID", branch)
			}
			resolved, err := openCodeCheckpointID(h, tc.root)
			if tc.invalid {
				require.ErrorContains(t, err, "Provide one valid OpenCode branch ID")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.expected, resolved)
		})
	}
}
