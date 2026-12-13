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
		r.Header.Set(claudeConversationAccountingModeHeader, claudeConversationAccountingMode)
		return r
	}
	first := request(http.MethodPost, "https://first.invalid/v1/messages")
	first.Header.Set("X-Api-Key", "fixture-channel-one")
	require.NoError(t, signer.stamp(first, 11, 19, now))
	const expected = "v1.56e4d2ae8ed94def51c270b704997b79367ed9f3f3bef2c009738dd7985fbf31.1796900060.113ba5120cb4d55e9106c8e2ea528e773ebac17727bf99138f8e2d448fff929d"
	require.Equal(t, expected, first.Header.Get(claudeConversationSubjectHeader))
	require.Equal(t, claudeConversationAccountingMode, first.Header.Get(claudeConversationAccountingModeHeader))

	second := request(http.MethodPost, "https://second.invalid/v1/messages")
	second.Header.Set("Authorization", "Bearer fixture-channel-two")
	second.Header.Set("X-Api-Key", "unused")
	require.NoError(t, signer.stamp(second, 12, 19, now))
	assertion := strings.Split(second.Header.Get(claudeConversationSubjectHeader), ".")
	require.Equal(t, strings.Split(expected, ".")[1], assertion[1])
	require.NotEqual(t, strings.Split(expected, ".")[3], assertion[3])
	require.NoError(t, signer.stamp(second, 12, 29, now))
	require.NotEqual(t, assertion[1], strings.Split(second.Header.Get(claudeConversationSubjectHeader), ".")[1])

	for _, config := range []*claudeConversationFederation{nil, signer} {
		third := request(http.MethodPost, "https://third.invalid/v1/messages")
		require.NoError(t, config.stamp(third, 99, 19, now))
		require.Empty(t, third.Header.Get(claudeConversationSubjectHeader))
		require.Empty(t, third.Header.Get(claudeConversationAccountingModeHeader))
	}
	invalid := request(http.MethodPost, "http://third.invalid/v1/messages")
	require.Error(t, signer.stamp(invalid, 11, 19, now))
	require.Empty(t, invalid.Header.Get(claudeConversationSubjectHeader))
	require.Empty(t, invalid.Header.Get(claudeConversationAccountingModeHeader))
}
