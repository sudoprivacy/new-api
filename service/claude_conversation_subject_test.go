package service

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestClaudeConversationSubjectIsBoundToCallerAndChannel(t *testing.T) {
	t.Parallel()
	now := time.Unix(1796900000, 0)
	signer := &claudeConversationFederation{key: bytes.Repeat([]byte{7}, 32), channels: map[int]bool{11: true, 12: true}}
	request := func(method, address string) *http.Request {
		r, err := http.NewRequest(method, address, nil)
		require.NoError(t, err)
		r.Header.Set(claudeConversationSubjectHeader, "untrusted caller field")
		r.Header.Set(claudeConversationParentHeader, "untrusted parent field")
		r.Header.Set(claudeSessionAffinityHeader, "untrusted header override")
		r.Header.Set(claudeConversationAccountingModeHeader, claudeConversationAccountingMode)
		return r
	}
	first := request(http.MethodPost, "https://first.invalid/v1/messages")
	first.Header.Set("X-Api-Key", "fixture-channel-one")
	caller := http.Header{"X-Session-Id": {"client-conversation"}}
	caller.Set(claudeSessionAffinityHeader, `{"device_id":"client-device","account_uuid":"client-account","session_id":"parent-conversation"}`)
	require.NoError(t, signer.stamp(first, caller, 11, 19, false, now, claudeConversationMetadata{}))
	const expected = "v1.56e4d2ae8ed94def51c270b704997b79367ed9f3f3bef2c009738dd7985fbf31.1796900060.113ba5120cb4d55e9106c8e2ea528e773ebac17727bf99138f8e2d448fff929d"
	require.Equal(t, expected, first.Header.Get(claudeConversationSubjectHeader))
	require.Equal(t, claudeConversationAccountingMode, first.Header.Get(claudeConversationAccountingModeHeader))
	require.Equal(t, "client-conversation", first.Header.Get("X-Session-ID"))
	require.Equal(t, "parent-conversation", first.Header.Get(claudeConversationParentHeader))
	require.Empty(t, first.Header.Get(claudeSessionAffinityHeader))

	second := request(http.MethodPost, "https://second.invalid/v1/messages")
	second.Header.Set("Authorization", "Bearer fixture-channel-two")
	second.Header.Set("X-Api-Key", "unused")
	second.Header.Set("X-Session-ID", "channel-conversation")
	require.NoError(t, signer.stamp(second, caller, 12, 19, false, now, claudeConversationMetadata{}))
	require.Equal(t, "client-conversation", second.Header.Get("X-Session-ID"))
	require.Equal(t, "parent-conversation", second.Header.Get(claudeConversationParentHeader))
	assertion := strings.Split(second.Header.Get(claudeConversationSubjectHeader), ".")
	require.Equal(t, strings.Split(expected, ".")[1], assertion[1])
	require.NotEqual(t, strings.Split(expected, ".")[3], assertion[3])
	require.NoError(t, signer.stamp(second, caller, 12, 29, false, now, claudeConversationMetadata{}))
	require.NotEqual(t, assertion[1], strings.Split(second.Header.Get(claudeConversationSubjectHeader), ".")[1])

	// Keep conflicting inputs visible to sudoapi's validation.
	caller.Add("X-Session-ID", "second-value")
	caller.Add(claudeSessionAffinityHeader, `{"session_id":"another-parent"}`)
	require.NoError(t, signer.stamp(second, caller, 12, 19, false, now, claudeConversationMetadata{}))
	require.Equal(t, []string{"client-conversation", "second-value"}, second.Header.Values("X-Session-ID"))
	require.Equal(t, []string{"client-conversation"}, first.Header.Values("X-Session-ID"))
	require.Empty(t, second.Header.Get(claudeConversationParentHeader))

	for _, config := range []*claudeConversationFederation{nil, signer} {
		third := request(http.MethodPost, "https://third.invalid/v1/messages")
		require.NoError(t, config.stamp(third, caller, 99, 19, false, now, claudeConversationMetadata{}))
		require.Empty(t, third.Header.Get(claudeConversationSubjectHeader))
		require.Empty(t, third.Header.Get(claudeConversationAccountingModeHeader))
		require.Empty(t, third.Header.Get("X-Session-ID"))
		require.Empty(t, third.Header.Get(claudeConversationParentHeader))
		require.Empty(t, third.Header.Get(claudeSessionAffinityHeader))
	}
	invalid := request(http.MethodPost, "http://third.invalid/v1/messages")
	require.Error(t, signer.stamp(invalid, caller, 11, 19, false, now, claudeConversationMetadata{}))
	require.Empty(t, invalid.Header.Get(claudeConversationSubjectHeader))
	require.Empty(t, invalid.Header.Get(claudeConversationAccountingModeHeader))
}

func TestClaudeHeaderSessionAliases(t *testing.T) {
	t.Parallel()
	now := time.Unix(1796900000, 0)
	signer := &claudeConversationFederation{
		key: bytes.Repeat([]byte{7}, 32), channels: map[int]bool{11: true},
		headerSessionChannels: map[int]bool{12: true, 13: true},
	}
	caller := http.Header{"X-Session-Id": {"ses_open_code_fixture"}}
	stamp := func(channel, user int, headers http.Header, headerOnly bool, path string) *http.Request {
		t.Helper()
		r, err := http.NewRequest(http.MethodPost, "https://fixture.invalid"+path, nil)
		require.NoError(t, err)
		r.Header.Set("X-Api-Key", "upstream-key")
		r.Header.Set(claudeConversationSubjectHeader, "injected")
		require.NoError(t, signer.stamp(r, headers, channel, user, headerOnly, now, claudeConversationMetadata{}))
		return r
	}
	primary := stamp(12, 19, caller, true, "/v1/messages")
	require.Equal(t, caller.Get(claudeSessionIDHeader), primary.Header.Get(claudeSessionIDHeader))
	require.NotEmpty(t, primary.Header.Get(claudeConversationSubjectHeader))
	require.Equal(t, primary.Header.Get(claudeConversationSubjectHeader),
		stamp(13, 19, caller, true, "/v1/messages").Header.Get(claudeConversationSubjectHeader))
	require.NotEqual(t, primary.Header.Get(claudeConversationSubjectHeader),
		stamp(12, 20, caller, true, "/v1/messages").Header.Get(claudeConversationSubjectHeader))
	for _, denied := range []*http.Request{
		stamp(12, 19, caller, false, "/v1/messages"),
		stamp(12, 19, nil, true, "/v1/messages"),
		stamp(12, 19, caller, true, "/v1/messages/count_tokens"),
		stamp(14, 19, caller, true, "/v1/messages"),
	} {
		require.Empty(t, denied.Header.Get(claudeConversationSubjectHeader))
		require.Empty(t, denied.Header.Get(claudeSessionIDHeader))
	}
	caller.Add(claudeSessionIDHeader, "different-session")
	require.Equal(t, caller.Values(claudeSessionIDHeader),
		stamp(12, 19, caller, true, "/v1/messages").Header.Values(claudeSessionIDHeader))
}

func TestClaudeConversationSubjectForwardsAgentIdentityOnEnrolledHops(t *testing.T) {
	t.Parallel()
	now := time.Unix(1796900000, 0)
	signer := &claudeConversationFederation{key: bytes.Repeat([]byte{7}, 32), channels: map[int]bool{11: true, 12: true}}
	caller := http.Header{}
	caller.Set("X-Claude-Code-Agent-Id", "agent-alpha")
	caller.Set("X-Claude-Code-Parent-Agent-Id", "agent-parent")
	for _, channel := range []int{11, 12, 99} {
		upstream, err := http.NewRequest(http.MethodPost, "https://fixture.invalid/v1/messages", nil)
		require.NoError(t, err)
		upstream.Header.Set("X-Api-Key", "fixture-channel")
		if channel != 99 {
			upstream.Header.Set("X-Claude-Code-Agent-Id", "stale-channel-id")
		}
		require.NoError(t, signer.stamp(upstream, caller, channel, 19, false, now, claudeConversationMetadata{}))
		if channel == 99 {
			require.Empty(t, upstream.Header.Get("X-Claude-Code-Agent-Id"))
			require.Empty(t, upstream.Header.Get("X-Claude-Code-Parent-Agent-Id"))
			continue
		}
		require.Equal(t, "agent-alpha", upstream.Header.Get("X-Claude-Code-Agent-Id"))
		require.Equal(t, "agent-parent", upstream.Header.Get("X-Claude-Code-Parent-Agent-Id"))
		require.NoError(t, signer.stamp(upstream, nil, channel, 19, false, now, claudeConversationMetadata{}))
		require.Empty(t, upstream.Header.Get("X-Claude-Code-Agent-Id"))
		require.Empty(t, upstream.Header.Get("X-Claude-Code-Parent-Agent-Id"))
	}
}
