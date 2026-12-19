// sudoapi: Preserve inference retries across verified native admission refusals.

package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestManagedClaudeAdmissionLeavesAnInferenceAttemptForTheNextChannel(t *testing.T) {
	const (
		origin = "https://native.test"
		name   = "claude-fable-fixture"
	)
	previousRetries, previousCache, previousRedis := common.RetryTimes, common.MemoryCacheEnabled, common.RedisEnabled
	previousDB, previousLogDB := model.DB, model.LOG_DB
	mainDB, logDB := common.MainDatabaseType(), common.LogDatabaseType()
	common.RetryTimes, common.MemoryCacheEnabled, common.RedisEnabled = 3, false, false
	t.Cleanup(func() {
		common.RetryTimes, common.MemoryCacheEnabled, common.RedisEnabled = previousRetries, previousCache, previousRedis
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(mainDB, logDB)
	})
	db := setupModelListControllerTestDB(t)
	t.Setenv("SUDOAPI_CAPACITY_COOLDOWN_ORIGINS", origin)
	for _, id := range []int{51, 52, 53, 54, 55, 56} {
		group := "team"
		priority := int64(100 - id)
		if id == 56 {
			group, priority = "different-team", 100
		}
		require.NoError(t, db.Create(&model.Channel{
			Id: id, Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled,
			Name: fmt.Sprintf("channel-%d", id), Key: "fixture-key",
			Models: name, Group: group, Priority: &priority, BaseURL: common.GetPointer(origin),
		}).Error)
		require.NoError(t, db.Create(&model.Ability{
			ChannelId: id, Group: group, Model: name, Enabled: true, Priority: &priority, Weight: 100,
		}).Error)
	}

	for _, test := range []struct {
		name       string
		allow      string
		want       []int
		wantBudget []int
	}{
		{"managed origin reaches the available fifth channel", origin, []int{51, 52, 53, 54, 55}, []int{0, 1, 1, 2, 3}},
		{"unmanaged origin retains the four-attempt cap", "https://other.test", []int{51, 52, 53, 54}, []int{0, 1, 2, 3}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("SUDOAPI_CAPACITY_COOLDOWN_ORIGINS", test.allow)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			common.TrackSSEPrelude(c)
			helper.SetEventStreamHeaders(c)
			require.NoError(t, helper.PingData(c))
			p := &service.RetryParam{Ctx: c, TokenGroup: "team", ModelName: name, RequestPath: c.Request.URL.Path}
			info := &relaycommon.RelayInfo{OriginModelName: name, ChannelMeta: &relaycommon.ChannelMeta{}}
			var attempts, budget, dispatchIndices []int
			for ; p.GetRetry() <= common.RetryTimes; p.IncreaseRetry() {
				channel, _, failure := channelWithNativeCapacity(c, info, p)
				require.Nil(t, failure)
				require.NotNil(t, channel)
				attempts = append(attempts, channel.Id)
				budget = append(budget, p.GetRetry())
				dispatchIndices = append(dispatchIndices, p.RelayRetryIndex())
				if channel.Id == 55 { // This fixture's sole available model account.
					break
				}
				switch channel.Id {
				case 51:
					failure = types.WithClaudeError(types.ClaudeError{Type: "upstream_access_denied"}, http.StatusForbidden)
				case 52:
					failure = types.WithClaudeError(types.ClaudeError{
						Type: "no_available_accounts", Message: "No available accounts: no schedulable capacity",
					}, http.StatusServiceUnavailable)
				default:
					failure = types.WithClaudeError(types.ClaudeError{Type: "upstream_rate_limit"}, http.StatusTooManyRequests)
				}
				info.LastError = failure
				if !retryAfterRelayFailure(c, p, failure, channel.Id) {
					break
				}
			}
			require.Equal(t, test.want, attempts)
			require.Equal(t, test.wantBudget, budget)
			for i, dispatch := range dispatchIndices {
				require.Equal(t, i, dispatch)
			}
		})
	}
}

func TestManagedClaudeAdmissionKeepsRetryBoundary(t *testing.T) {
	prior := common.RetryTimes
	t.Cleanup(func() { common.RetryTimes = prior })
	t.Setenv("SUDOAPI_CAPACITY_COOLDOWN_ORIGINS", "https://native.test")
	failure := types.WithClaudeError(types.ClaudeError{
		Type: "no_available_accounts", Message: "No available accounts: no schedulable capacity",
	}, http.StatusServiceUnavailable)
	for _, test := range []struct {
		name       string
		limit      int
		pin        bool
		wroteModel bool
		oldChannel bool
		group      string
		want       bool
	}{
		{name: "fresh native capacity refusal", limit: 3, group: "team", want: true},
		{name: "explicit retry disabled", limit: 0, group: "team"},
		{name: "already exhausted channel", limit: 3, group: "team", oldChannel: true},
		{name: "selected channel pinned", limit: 3, group: "team", pin: true},
		{name: "cross-group counter", limit: 3, group: "auto"},
		{name: "model response already started", limit: 3, group: "team", wroteModel: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			common.RetryTimes = test.limit
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			c.Set("channel_type", constant.ChannelTypeAnthropic)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://native.test")
			if test.pin {
				c.Set("specific_channel_id", 51)
			}
			if test.wroteModel {
				common.TrackSSEPrelude(c)
				helper.SetEventStreamHeaders(c)
				helper.ClaudeChunkData(c, dto.ClaudeResponse{Type: "message_start"}, `{"type":"message_start"}`)
			}
			p := &service.RetryParam{Ctx: c, TokenGroup: test.group, ModelName: "claude-fixture", RequestPath: c.Request.URL.Path}
			p.SetRetry(test.limit)
			if test.oldChannel {
				p.ExhaustedChannels = []int{51}
			}
			require.Equal(t, test.want, retryAfterRelayFailure(c, p, failure, 51))
			if test.want {
				require.Equal(t, []int{51}, p.ExhaustedChannels)
				p.IncreaseRetry()
				require.Equal(t, test.limit, p.GetRetry())
			}
		})
	}
}
