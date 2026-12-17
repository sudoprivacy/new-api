package service

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestStatefulClaudeKeepsSharedCheckpointRoutingAcrossFailures(t *testing.T) {
	for _, memory := range []bool{true, false} {
		name := "database"
		if memory {
			name = "cache"
		}
		t.Run(name, func(t *testing.T) {
			db := setupChannelSelectAutoGroupsTest(t)
			common.MemoryCacheEnabled = memory
			const modelName = "claude-shared-history-fixture"
			for _, id := range []int{801, 802, 803, 804} {
				createChannelSelectAutoGroupsChannel(t, db, id, "team", modelName)
			}
			createChannelSelectAutoGroupsChannel(t, db, 805, "independent", modelName)
			// An unsigned channel is the default winner when no session exists.
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 804).Update("priority", 20).Error)
			require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", 804).Update("priority", 20).Error)
			model.InitChannelCache()
			previous := claudeConversationSubjects
			t.Cleanup(func() { claudeConversationSubjects = previous })
			claudeConversationSubjects = &claudeConversationFederation{
				channels: map[int]bool{801: true}, headerSessionChannels: map[int]bool{802: true},
			}

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			c.Request.Header.Set(claudeSessionIDHeader, "same-session")
			PrepareClaudeConversationRouting(c, nil)
			require.False(t, AllowsClaudeConversationAffinity(c, "team", modelName, 804))
			first, _, err := CacheGetRandomSatisfiedChannel(&RetryParam{Ctx: c, ModelName: modelName,
				TokenGroup: "team", RequestPath: c.Request.URL.Path})
			require.NoError(t, err)
			require.NotNil(t, first)
			require.Contains(t, []int{801, 802}, first.Id)

			// The relay uses a different RetryParam from the distributor.
			p := &RetryParam{Ctx: c, ModelName: modelName, TokenGroup: "team", RequestPath: c.Request.URL.Path}
			rate := types.WithClaudeError(types.ClaudeError{Type: "upstream_rate_limit"}, http.StatusTooManyRequests)
			p.RecordChannelFailure(c, rate, first.Id)
			next, _, err := CacheGetRandomSatisfiedChannel(p)
			require.NoError(t, err)
			require.NotNil(t, next)
			require.Contains(t, []int{801, 802}, next.Id)
			require.NotEqual(t, first.Id, next.Id)
			var owners []string
			for _, selected := range []*model.Channel{first, next} {
				upstream := httptest.NewRequest(http.MethodPost, "https://example.invalid/v1/messages", nil)
				upstream.Header.Set("X-Api-Key", "fixture-"+selected.Name)
				require.NoError(t, StampClaudeConversationSubject(c, upstream, selected.Id, 19, &dto.ClaudeRequest{}))
				fields := strings.Split(upstream.Header.Get(claudeConversationSubjectHeader), ".")
				require.Len(t, fields, 4)
				owners = append(owners, fields[1])
				require.Equal(t, "same-session", upstream.Header.Get(claudeSessionIDHeader))
			}
			require.Equal(t, owners[0], owners[1])
			p.RecordChannelFailure(c, rate, next.Id)
			next, _, err = CacheGetRandomSatisfiedChannel(p)
			require.NoError(t, err)
			require.Nil(t, next)
			require.Same(t, rate, p.TerminalError)

			direct, _ := gin.CreateTestContext(httptest.NewRecorder())
			direct.Request = c.Request.Clone(c.Request.Context())
			PrepareClaudeConversationRouting(direct, nil)
			require.True(t, AllowsClaudeConversationAffinity(direct, "independent", modelName, 805))
			local, _, err := CacheGetRandomSatisfiedChannel(&RetryParam{Ctx: direct, ModelName: modelName,
				TokenGroup: "independent", RequestPath: direct.Request.URL.Path})
			require.NoError(t, err)
			require.NotNil(t, local)
			require.Equal(t, 805, local.Id)
			require.False(t, requiresSignedClaudeChannel(direct))

			stateless, _ := gin.CreateTestContext(httptest.NewRecorder())
			stateless.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			PrepareClaudeConversationRouting(stateless, nil)
			picked, _, err := CacheGetRandomSatisfiedChannel(&RetryParam{Ctx: stateless, ModelName: modelName,
				TokenGroup: "team", RequestPath: stateless.Request.URL.Path})
			require.NoError(t, err)
			require.NotNil(t, picked)
			require.Equal(t, 804, picked.Id)
		})
	}
}

func TestClaudeConversationRoutingUsesTheSigningIdentityRules(t *testing.T) {
	previous := claudeConversationSubjects
	t.Cleanup(func() { claudeConversationSubjects = previous })
	claudeConversationSubjects = &claudeConversationFederation{
		channels: map[int]bool{801: true}, headerSessionChannels: map[int]bool{802: true},
	}
	for _, tc := range []struct {
		name, header, value, metadata string
		channels                      []int
	}{
		{name: "OpenCode affinity", header: "X-OpenCode-Session", value: "session-2", channels: []int{801, 802}},
		{name: "Claude metadata", metadata: `{"user_id":"17359b35-cccc-4444-bbbb-161616161616"}`, channels: []int{801}},
		{name: "caller label", metadata: `{"user_id":"label"}`},
		{name: "only child id", header: "X-OpenCode-Session-ID", value: "child-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			if tc.header != "" {
				c.Request.Header.Set(tc.header, tc.value)
			}
			PrepareClaudeConversationRouting(c, []byte(tc.metadata))
			routing := conversationRouting(c)
			if len(tc.channels) == 0 {
				require.Nil(t, routing)
				return
			}
			require.NotNil(t, routing)
			require.ElementsMatch(t, tc.channels, routing.channels)
			require.False(t, routing.required)
		})
	}
}
