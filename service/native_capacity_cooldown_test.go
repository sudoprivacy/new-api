// sudoapi: Cool down confirmed native capacity failures on real traffic.

package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestNativeCapacityCooldownRealDemand(t *testing.T) {
	server, _, _, _ := useIndependentAuthSessionRedis(t)
	now := time.Now()
	server.SetTime(now)
	t.Setenv("SUDOAPI_CAPACITY_COOLDOWN_ORIGINS", "https://native.test")
	take := func(model, key string) (*NativeCapacityAttempt, bool) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
		c.Set("channel_id", 110)
		c.Set("channel_type", constant.ChannelTypeAnthropic)
		common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://native.test")
		common.SetContextKey(c, constant.ContextKeyChannelKey, key)
		return BeginNativeCapacityAttempt(c, model)
	}
	poolEmpty := types.WithOpenAIError(types.OpenAIError{Type: "api_error", Code: "native_pool_empty", Message: "No available accounts: no available accounts"}, http.StatusServiceUnavailable)
	modelUnavailable := types.WithOpenAIError(types.OpenAIError{Type: "model_not_found", Code: "native_model_unavailable", Message: "unsupported model"}, http.StatusNotFound)
	shared, _ := take("m", "k")
	require.NotNil(t, shared)
	shared.Finish(modelUnavailable, false, true)
	_, allowed := take("another", "k")
	require.True(t, allowed)
	_, allowed = take("m", "k")
	require.False(t, allowed)
	for _, seconds := range []int{30, 60, 120, 240, 300, 300} {
		server.SetTime(now.Add(time.Duration(seconds)*time.Second - time.Millisecond))
		_, allowed = take("m", "k")
		require.False(t, allowed)
		now = now.Add(time.Duration(seconds) * time.Second)
		server.SetTime(now)
		var wg sync.WaitGroup
		var winners atomic.Int32
		results := make(chan *NativeCapacityAttempt, 12)
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				a, ok := take("m", "k")
				if ok {
					winners.Add(1)
					results <- a
				}
			}()
		}
		wg.Wait()
		require.EqualValues(t, 1, winners.Load())
		winner := <-results
		winner.Finish(modelUnavailable, false, true)
	}
	now = now.Add(5 * time.Minute)
	server.SetTime(now)
	recovered, ok := take("m", "k")
	require.True(t, ok)
	recovered.Finish(nil, true, true)
	again, ok := take("m", "k")
	require.True(t, ok)
	again.Finish(poolEmpty, false, true)
	for i := 0; i < 3; i++ {
		_, allowed = take(fmt.Sprint(i), "k")
		require.False(t, allowed)
		_, allowed = take(fmt.Sprint(i), "other")
		require.True(t, allowed)
	}
	// No traffic overnight. Redis advances both its clock and its TTLs.
	server.FastForward(12 * time.Hour)
	now = now.Add(12 * time.Hour)
	server.SetTime(now)
	half, ok := take("another", "k")
	require.True(t, ok)
	require.True(t, half.trial)
	_, ok = take("m", "k")
	require.False(t, ok)
	half.Finish(modelUnavailable, false, true)
	_, ok = take("another", "k")
	require.False(t, ok, "the refused model keeps its own cooldown")
	a, ok := take("m", "k")
	require.True(t, ok)
	a.Finish(poolEmpty, true, true)
	_, ok = take("m", "k")
	require.True(t, ok)
	require.Empty(t, nativeCapacityScope(types.WithClaudeError(types.ClaudeError{Type: "api_error", Message: "No available accounts: no schedulable capacity"}, http.StatusServiceUnavailable)))
}

func TestNativeCapacityRequiresMatchingHTTPStatusAndType(t *testing.T) {
	for _, tc := range []struct {
		status            int
		kind, code, scope string
	}{
		{503, "api_error", "native_model_unavailable", "2"}, {404, "model_not_found", "native_model_unavailable", "2"},
		{503, "api_error", "native_pool_empty", "1"}, {429, "rate_limit_error", "native_pool_empty", ""},
		{404, "model_not_found", "native_pool_empty", ""}, {503, "model_not_found", "native_pool_empty", ""},
		{503, "api_error", "", ""}, {404, "model_not_found", "", ""},
	} {
		err := types.WithOpenAIError(types.OpenAIError{Type: tc.kind, Code: tc.code, Message: "upstream diagnostic"}, tc.status)
		require.Equal(t, tc.scope, nativeCapacityScope(err))
	}
}

func TestNativeCapacityDoesNotPermanentlyDisableTheChannel(t *testing.T) {
	oldEnabled, oldKeywords := common.AutomaticDisableChannelEnabled, operation_setting.AutomaticDisableKeywords
	t.Cleanup(func() {
		common.AutomaticDisableChannelEnabled, operation_setting.AutomaticDisableKeywords = oldEnabled, oldKeywords
	})
	common.AutomaticDisableChannelEnabled, operation_setting.AutomaticDisableKeywords = true, []string{"admission"}
	t.Setenv("SUDOAPI_CAPACITY_COOLDOWN_ORIGINS", "https://native.test")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	c.Set("channel_id", 110)
	c.Set("channel_type", constant.ChannelTypeAnthropic)
	common.SetContextKey(c, constant.ContextKeyChannelKey, "fixture")
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://native.test")
	err := types.WithOpenAIError(types.OpenAIError{Message: "admission", Type: "api_error", Code: "native_pool_empty"}, 503)
	require.True(t, ShouldDisableChannel(err))
	require.False(t, ShouldDisableRelayChannel(c, err))
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://unconfigured.test")
	require.True(t, ShouldDisableRelayChannel(c, err))
}
