package service

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/require"
)

func TestDelegatedClaudeConversationKeepsOwnerAndBindsExactHop(t *testing.T) {
	t.Parallel()
	now := time.Unix(1796900000, 0)
	private := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{13}, ed25519.SeedSize))
	federation := &claudeConversationFederation{
		key: bytes.Repeat([]byte{7}, 32), proofKey: private,
		channels: map[int]bool{10: true}, headerSessionChannels: map[int]bool{11: true, 12: true},
		delegatedChannels: map[int]bool{12: true, 13: true},
	}
	require.ElementsMatch(t, []int{10, 12, 13}, federation.signingChannels(false))
	require.ElementsMatch(t, []int{10, 11, 12, 13}, federation.signingChannels(true))
	caller := http.Header{}
	caller.Set("X-OpenCode-Session", "fixture-session")
	caller.Set(claudeSessionAffinityHeader, `{"session_id":"fork-parent"}`)
	metadata := claudeConversationMetadata{}
	stamp := func(channel int, key string) *http.Request {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, "https://fixture.invalid/v1/messages", nil)
		require.NoError(t, err)
		req.Header.Set("X-Api-Key", key)
		req.Header.Set(claudeConversationSubjectHeader, "injected-assertion")
		require.NoError(t, federation.stamp(req, caller, channel, 19, true, now, metadata))
		return req
	}
	legacy := strings.Split(stamp(10, "fixture-old-channel").Header.Get(claudeConversationSubjectHeader), ".")
	req := stamp(12, "fixture-first-channel")
	require.Equal(t, "fixture-session", req.Header.Get(claudeSessionIDHeader))
	require.Equal(t, "fork-parent", req.Header.Get(claudeConversationParentHeader))
	require.Equal(t, claudeConversationAccountingMode, req.Header.Get(claudeConversationAccountingModeHeader))
	proof := req.Header.Get(claudeConversationSubjectHeader)
	parts := strings.Split(proof, ".")
	require.Len(t, parts, 3)
	require.Equal(t, "v2", parts[0])
	signed, err := base64.RawURLEncoding.DecodeString(parts[2])
	require.NoError(t, err)
	require.True(t, ed25519.Verify(private.Public().(ed25519.PublicKey), []byte(claudeRouterProofDomain+strings.Join(parts[:2], ".")), signed))
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var fields []any
	require.NoError(t, json.Unmarshal(payload, &fields))
	hop := sha256.Sum256([]byte("fixture-first-channel"))
	require.Equal(t, []any{legacy[1], hex.EncodeToString(hop[:]), float64(1796900300), "fixture-session", "fork-parent"}, fields)
	require.NotEqual(t, proof, stamp(13, "fixture-second-channel").Header.Get(claudeConversationSubjectHeader))

	caller.Set("X-Claude-Code-Agent-Id", "agent-2")
	caller.Set("X-Claude-Code-Parent-Agent-Id", "agent-1")
	const gatewayVector = "v2.WyI1NmU0ZDJhZThlZDk0ZGVmNTFjMjcwYjcwNDk5N2I3OTM2N2VkOWYzZjNiZWYyYzAwOTczOGRkNzk4NWZiZjMxIiwiZjNjMmE3MzM1ZTMwMzIyZDdlY2JiMDNiMjA3NTYwMjg2MzZkMmZjOGRlMjQxNDY0NWZkZGVlMDJmMmY4YzQ2NSIsMTc5NjkwMDMwMCwiZml4dHVyZS1zZXNzaW9uXHUwMDAwYWdlbnQtMiIsImZpeHR1cmUtc2Vzc2lvblx1MDAwMGFnZW50LTEiXQ.7O-cK0M90zO_yvkfdUBf6wWkJW41PlkszS-IARkqMEA92XHQd61x3fv8HkinkbS_yOzbLiKU9XhD--zkEt0ACw"
	require.Equal(t, gatewayVector, stamp(12, "fixture-first-channel").Header.Get(claudeConversationSubjectHeader))
}

func TestDelegatedClaudeConversationCoalescesClientIdentity(t *testing.T) {
	t.Parallel()
	const root = "17359b35-cccc-4444-bbbb-161616161616"
	for _, tc := range []struct {
		name, metadata, agent, parentAgent, wantSession, wantParent, kind string
		headers                                                           []string
	}{
		{name: "Claude Code casing and nested agent", headers: []string{strings.ToUpper(root)},
			metadata: `{"user_id":"{\"device_id\":\"fixture\",\"session_id\":\"` + root + `\"}"}`, agent: "child", parentAgent: "parent",
			wantSession: root + "\x00child", wantParent: root + "\x00parent"},
		{name: "legacy Claude Code metadata", metadata: `{"user_id":"user_` + strings.Repeat("a", 64) + `_account__session_` + root + `"}`,
			wantSession: root},
		{name: "explicit non-UUID", headers: []string{"fixture-session"}, metadata: `{"user_id":"ordinary-label"}`, wantSession: "fixture-session"},
		{name: "no conversation named", metadata: `{"user_id":"ordinary-label"}`},
		{name: "conflicting identity", headers: []string{"different-session"}, metadata: `{"user_id":"` + root + `"}`, kind: "session_id_required"},
		{name: "repeated header", headers: []string{"fixture-session", "fixture-session"}, kind: "session_id_required"},
		{name: "agent equals parent", headers: []string{"fixture-session"}, agent: "same", parentAgent: "same", kind: "invalid_request_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for _, id := range tc.headers {
				h.Add(claudeSessionIDHeader, id)
			}
			if tc.agent != "" {
				h.Set("X-Claude-Code-Agent-Id", tc.agent)
			}
			if tc.parentAgent != "" {
				h.Set("X-Claude-Code-Parent-Agent-Id", tc.parentAgent)
			}
			session, parent, err := delegatedClaudeConversation(h, parseClaudeConversationMetadata([]byte(tc.metadata)))
			if tc.kind != "" {
				var response *types.NewAPIError
				require.ErrorAs(t, err, &response)
				require.Equal(t, http.StatusBadRequest, response.StatusCode)
				require.Equal(t, tc.kind, response.ToClaudeError().Type)
				require.True(t, types.IsSkipRetryError(response))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantSession, session)
			require.Equal(t, tc.wantParent, parent)
		})
	}
}
