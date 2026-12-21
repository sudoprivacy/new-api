// sudoapi: Check the public Responses route when a provider omits its terminal event.

package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIResponsesTerminationThroughPublicRelay(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.Option{},
		&model.UserSubscription{}, &model.SubscriptionPlan{}))
	oldMemory, oldLog, oldRetries := common.MemoryCacheEnabled, common.LogConsumeEnabled, common.RetryTimes
	common.MemoryCacheEnabled, common.LogConsumeEnabled, common.RetryTimes = true, true, 3
	t.Cleanup(func() {
		common.MemoryCacheEnabled, common.LogConsumeEnabled, common.RetryTimes = oldMemory, oldLog, oldRetries
	})
	initialRatios := ratio_setting.ModelRatio2JSONString()
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"gpt-4o":1.5}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(initialRatios)) })
	service.InitHttpClient()
	service.InitTokenEncoders()

	const delta = `{"type":"response.output_text.delta","delta":"Visible partial fixture."}`
	const terminal = `{"type":"response.completed","response":{"id":"resp_fixture","status":"completed","usage":{"input_tokens":9,"output_tokens":6,"total_tokens":15}}}`
	const limited = `{"type":"response.incomplete","response":{"id":"resp_fixture","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":23,"output_tokens":37,"total_tokens":60,"input_tokens_details":{"cached_tokens":7,"cache_write_tokens":3},"output_tokens_details":{"reasoning_tokens":25}}}}`
	var calls atomic.Int32
	var fallbacks atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req struct {
			Input string `json:"input"`
		}
		if err := common.DecodeJson(r.Body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if req.Input != "empty" {
			_, _ = fmt.Fprintf(w, "event: response.output_text.delta\ndata: %s\n\n", delta)
		}
		switch req.Input {
		case "complete":
			_, _ = fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", terminal)
		case "limited":
			_, _ = fmt.Fprintf(w, "event: response.incomplete\ndata: %s\n\n", limited)
		}
	}))
	defer upstream.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbacks.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer fallback.Close()
	first, second := int64(200), int64(100)
	require.NoError(t, model.BatchInsertChannels([]model.Channel{
		{Id: 281, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Key: "fixture",
			BaseURL: &upstream.URL, Models: "gpt-4o", Group: "default", Priority: &first},
		{Id: 282, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Key: "fixture",
			BaseURL: &fallback.URL, Models: "gpt-4o", Group: "default", Priority: &second},
	}))
	model.InitChannelCache()
	user := model.User{Username: "responses-terminal-fixture", Status: common.UserStatusEnabled, Group: "default", Quota: 10000000}
	require.NoError(t, model.DB.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "responseswirefixture", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
	require.NoError(t, model.DB.Create(&token).Error)
	engine := gin.New()
	engine.Use(func(c *gin.Context) { c.Set(common.RequestIdKey, c.GetHeader("X-Fixture-Request-Id")) })
	SetRelayRouter(engine)

	for _, trial := range []struct {
		name       string
		status     int
		chargeRows int
		failed     bool
	}{
		{"complete", http.StatusOK, 1, false},
		{"limited", http.StatusOK, 1, false},
		{"truncated", http.StatusOK, 1, true},
		{"empty", http.StatusBadGateway, 0, true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(
				fmt.Sprintf(`{"model":"gpt-4o","input":%q,"stream":true}`, trial.name)))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer responseswirefixture")
			request.Header.Set("X-Fixture-Request-Id", trial.name)
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)
			require.Equal(t, trial.status, recorder.Code, recorder.Body.String())
			if trial.name != "empty" {
				require.Contains(t, recorder.Body.String(), "Visible partial fixture.")
			}
			if trial.failed {
				require.Contains(t, recorder.Body.String(), `"code":"upstream_stream_interrupted"`)
				require.NotContains(t, recorder.Body.String(), "response.completed")
			} else if trial.name == "limited" {
				require.Contains(t, recorder.Body.String(), limited)
				require.NotContains(t, recorder.Body.String(), "response.completed")
			} else {
				require.Contains(t, recorder.Body.String(), "response.completed")
			}

			var charges []model.Log
			require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", trial.name, model.LogTypeConsume).Find(&charges).Error)
			require.Len(t, charges, trial.chargeRows)
			if len(charges) == 0 {
				return
			}
			require.Positive(t, charges[0].CompletionTokens)
			var other struct {
				CacheTokens      int  `json:"cache_tokens"`
				CacheWriteTokens int  `json:"cache_write_tokens"`
				UsagePartial     bool `json:"usage_partial"`
				StreamStatus     struct {
					Status string `json:"status"`
				} `json:"stream_status"`
			}
			require.NoError(t, common.UnmarshalJsonStr(charges[0].Other, &other))
			if trial.failed {
				require.Equal(t, "error", other.StreamStatus.Status)
				require.True(t, other.UsagePartial)
				return
			}
			require.Equal(t, "ok", other.StreamStatus.Status)
			require.False(t, other.UsagePartial)
			if trial.name == "limited" {
				require.Equal(t, 23, charges[0].PromptTokens)
				require.Equal(t, 37, charges[0].CompletionTokens)
				require.Equal(t, 7, other.CacheTokens)
				require.Equal(t, 3, other.CacheWriteTokens)
			} else {
				require.Equal(t, 9, charges[0].PromptTokens)
				require.Equal(t, 6, charges[0].CompletionTokens)
			}
		})
	}
	require.EqualValues(t, 4, calls.Load())
	require.Zero(t, fallbacks.Load())
}
