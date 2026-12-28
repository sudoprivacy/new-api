// sudoapi: Verify that Claude affinity survives without durable identity hints.

package service

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestClaudeAffinityPrivateLogsPreserveRoutingAndStats(t *testing.T) {
	const group = "example"
	rule := operation_setting.ChannelAffinityRule{
		Name: t.Name(), ModelRegex: []string{"^claude-test$"},
		KeySources: []operation_setting.ChannelAffinityKeySource{{Type: "gjson", Path: "metadata.user_id"}},
		TTLSeconds: 600, IncludeRuleName: true, IncludeUsingGroup: true,
		ParamOverrideTemplate: map[string]any{"temperature": 0.2},
	}
	setting := operation_setting.GetChannelAffinitySetting()
	original := *setting
	t.Cleanup(func() { *setting = original })
	setting.Enabled = true
	setting.Rules = []operation_setting.ChannelAffinityRule{rule}
	for name, value := range map[string]string{
		"short": "a@b.test",
		"long":  "test-device-abc-session-1234",
	} {
		t.Run(name, func(t *testing.T) {
			fp := affinityFingerprint(value)
			body, err := common.Marshal(map[string]any{"metadata": map[string]string{"user_id": value}})
			require.NoError(t, err)
			t.Cleanup(func() {
				_, _ = getChannelAffinityCache().DeleteMany([]string{buildChannelAffinityCacheKeySuffix(rule, "claude-test", group, value)})
				_, _ = getChannelAffinityUsageCacheStatsCache().DeleteMany([]string{channelAffinityUsageCacheEntryKey(rule.Name, group, fp)})
			})
			var refs []string
			for i := 0; i < 2; i++ {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
				t.Cleanup(func() { common.CleanupBodyStorage(c) })
				id, found := GetPreferredChannelByAffinity(c, "claude-test", group)
				if i == 0 {
					require.False(t, found)
					RecordChannelAffinity(c, 42)
				} else {
					require.True(t, found)
					require.Equal(t, 42, id)
					MarkChannelAffinityUsed(c, group, id)
				}
				_, applied := ApplyChannelAffinityOverrideTemplate(c, nil)
				require.True(t, applied)
				admin := map[string]any{}
				AppendChannelAffinityAdminInfo(c, admin)
				info := admin["channel_affinity"].(map[string]any)
				require.NotContains(t, info, "key_hint")
				require.Contains(t, info, "override_template")
				require.Equal(t, "metadata.user_id", info["key_path"])
				if found {
					require.Equal(t, 42, info["channel_id"])
				}
				ref, ok := info["key_fp"].(string)
				require.True(t, ok)
				require.NotEmpty(t, ref)
				require.NotEqual(t, fp, ref)
				refs = append(refs, ref)
				encoded, err := common.Marshal(admin)
				require.NoError(t, err)
				require.NotContains(t, string(encoded), buildChannelAffinityKeyHint(value))
				require.NotContains(t, string(encoded), value)
				storage, err := common.GetBodyStorage(c)
				require.NoError(t, err)
				originalBody, err := storage.Bytes()
				require.NoError(t, err)
				require.Equal(t, body, originalBody)
				ObserveChannelAffinityUsageCacheByRelayFormat(c, &dto.Usage{
					PromptTokens: 10, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 3},
				}, types.RelayFormatClaude)
			}
			require.NotEqual(t, refs[0], refs[1])
			// The same caller can have valid counters in unrelated scopes.
			for _, other := range [][2]string{{rule.Name, "wrong"}, {"wrong", group}} {
				c := buildChannelAffinityStatsContextForTest(t, other[0], other[1], fp)
				ObserveChannelAffinityUsageCacheByRelayFormat(c, &dto.Usage{PromptTokens: 5}, types.RelayFormatClaude)
				require.EqualValues(t, 1, GetChannelAffinityUsageCacheStats(other[0], other[1], fp).Total)
			}
			for _, ref := range refs {
				stats := GetChannelAffinityUsageCacheStats(rule.Name, group, ref)
				require.Equal(t, ref, stats.KeyFingerprint)
				require.EqualValues(t, 2, stats.Total)
				require.EqualValues(t, 2, stats.Hit)
				require.EqualValues(t, 6, stats.CachedTokens)
				require.Zero(t, GetChannelAffinityUsageCacheStats(rule.Name, "wrong", ref).Total)
				require.Zero(t, GetChannelAffinityUsageCacheStats("wrong", group, ref).Total)
				require.True(t, affinityStatsRefs().Delete(ref))
				require.Zero(t, GetChannelAffinityUsageCacheStats(rule.Name, group, ref).Total)
			}
			require.EqualValues(t, 2, GetChannelAffinityUsageCacheStats(rule.Name, group, fp).Total)
		})
	}
}

func TestClaudeAffinityLogScope(t *testing.T) {
	for _, tc := range []struct {
		path, source string
		private      bool
	}{
		{"/v1/messages", "header", true},
		{"/v1/messages/count_tokens", "header", true},
		{"/custom/path", "metadata.user_id", true},
		{"/v1/responses", "prompt_cache_key", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			c := buildChannelAffinityTemplateContextForTest(channelAffinityMeta{
				RequestPath: tc.path, KeySourcePath: tc.source, RuleName: "test",
				KeyHint: "private", KeyFingerprint: "abc12345",
			})
			MarkChannelAffinityUsed(c, "test", 42)
			admin := map[string]any{}
			AppendChannelAffinityAdminInfo(c, admin)
			info := admin["channel_affinity"].(map[string]any)
			if tc.private {
				require.NotContains(t, info, "key_hint")
				require.NotContains(t, info, "key_fp")
			} else {
				require.Equal(t, "private", info["key_hint"])
				require.Equal(t, "abc12345", info["key_fp"])
			}
		})
	}
}

func TestClaudeAffinityCacheFailureOmitsCause(t *testing.T) {
	err := errors.New("cannot read key with caller-id")
	for _, op := range []string{"get", "set", "delete current", "delete many", "list keys"} {
		got := affinityCacheFailure(op, err)
		require.Contains(t, got, op)
		require.NotContains(t, got, "caller-id")
	}
}
