// sudoapi: Select around cooling channels within an open Claude stream.

package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
)

func TestClaudePreludeCapacityRetrySkipsCoolingChannel(t *testing.T) {
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousRedis, previousRedisEnabled := common.RDB, common.RedisEnabled
	previousMemoryCache := common.MemoryCacheEnabled
	mainDB, logDB := common.MainDatabaseType(), common.LogDatabaseType()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.RDB, common.RedisEnabled = previousRedis, previousRedisEnabled
		common.MemoryCacheEnabled = previousMemoryCache
		common.SetDatabaseTypes(mainDB, logDB)
	})
	db := setupModelListControllerTestDB(t)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	common.RDB, common.RedisEnabled, common.MemoryCacheEnabled = rdb, true, false

	const (
		origin    = "https://native.test"
		modelName = "claude-fixture"
		path      = "/v1/messages"
	)
	t.Setenv("SUDOAPI_CAPACITY_COOLDOWN_ORIGINS", origin)
	empty := types.WithClaudeError(types.ClaudeError{
		Type: "no_available_accounts", Message: "No available accounts: no schedulable capacity",
	}, http.StatusServiceUnavailable)
	addChannel := func(id int, group string, priority int64, cooldown bool) {
		t.Helper()
		channel := &model.Channel{
			Id: id, Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled,
			Name: fmt.Sprintf("channel-%d", id), Key: fmt.Sprintf("key-%d", id),
			Models: modelName, Group: group, Priority: &priority, BaseURL: common.GetPointer(origin),
		}
		require.NoError(t, db.Create(channel).Error)
		require.NoError(t, db.Create(&model.Ability{
			ChannelId: id, Group: group, Model: modelName, Enabled: true, Priority: &priority, Weight: 100,
		}).Error)
		if cooldown {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, path, nil)
			require.Nil(t, middleware.SetupContextForSelectedChannel(c, channel, modelName))
			attempt, allowed := service.BeginNativeCapacityAttempt(c, modelName)
			require.True(t, allowed)
			require.NotNil(t, attempt)
			attempt.Finish(empty, false, true)
		}
	}
	addChannel(31, "team", 10, true)
	addChannel(32, "team", 5, false)
	addChannel(33, "other", 15, false)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, path, nil)
	common.TrackSSEPrelude(c)
	helper.SetEventStreamHeaders(c)
	require.NoError(t, helper.PingData(c))
	rate := types.WithClaudeError(types.ClaudeError{Type: "upstream_rate_limit"}, http.StatusTooManyRequests)
	p := &service.RetryParam{Ctx: c, ModelName: modelName, TokenGroup: "team", RequestPath: path, ExhaustedChannels: []int{30}}
	info := &relaycommon.RelayInfo{OriginModelName: modelName, ChannelMeta: &relaycommon.ChannelMeta{}, LastError: rate}

	channel, attempt, failure := channelWithNativeCapacity(c, info, p)
	require.Nil(t, failure)
	require.NotNil(t, channel)
	require.Equal(t, 32, channel.Id)
	require.NotNil(t, attempt)
	attempt.Finish(empty, false, true)

	channel, attempt, failure = channelWithNativeCapacity(c, info, p)
	require.Nil(t, channel)
	require.Nil(t, attempt)
	require.Same(t, rate, failure)
}
