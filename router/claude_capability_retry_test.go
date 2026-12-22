// sudoapi: Avoid repeating failed attempts within authorized channels.

package router

import (
	"fmt"
	"io"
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

func TestClaudeCapabilityRefusalChatCompletion(t *testing.T) {
	for _, memory := range []bool{true, false} {
		for _, test := range []struct {
			name           string
			sameGroup      bool
			upstreamStatus int
			code           string
			wantStatus     int
		}{
			{"try another authorized channel", true, http.StatusServiceUnavailable, "backend_capability_unavailable", http.StatusOK},
			{"one attempt without an authorized alternative", false, http.StatusServiceUnavailable, "backend_capability_unavailable", http.StatusServiceUnavailable},
			{"unavailable model uses another authorized channel", true, http.StatusServiceUnavailable, "model_not_found", http.StatusOK},
			{"unavailable model is tried once without an alternate", false, http.StatusServiceUnavailable, "model_not_found", http.StatusServiceUnavailable},
			{"not found uses another authorized channel when retryable", true, http.StatusNotFound, "model_not_found", http.StatusOK},
			{"not found is preserved without an alternate", false, http.StatusNotFound, "model_not_found", http.StatusNotFound},
			{"preserve provider validation errors", true, http.StatusBadRequest, "invalid_request_error", http.StatusBadRequest},
		} {
			t.Run(fmt.Sprintf("memory_%t/%s", memory, test.name), func(t *testing.T) {
				setupRelayRouterTestDB(t)
				require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.Option{}, &model.UserSubscription{}, &model.SubscriptionPlan{}))
				oldMemory, oldLog, oldRetry := common.MemoryCacheEnabled, common.LogConsumeEnabled, common.RetryTimes
				t.Cleanup(func() {
					common.MemoryCacheEnabled, common.LogConsumeEnabled, common.RetryTimes = oldMemory, oldLog, oldRetry
				})
				common.MemoryCacheEnabled, common.LogConsumeEnabled, common.RetryTimes = memory, true, 7
				service.InitHttpClient()
				oldRatios := ratio_setting.ModelRatio2JSONString()
				require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"claude-haiku-5-5":1.5}`))
				t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(oldRatios)) })

				var primaryCalls, fallbackCalls atomic.Int32
				primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					primaryCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(test.upstreamStatus)
					_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":"api_error","code":%q,"message":"Synthetic origin rejection."}}`, test.code)
				}))
				defer primary.Close()
				fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					fallbackCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"chatcmpl-fixture","object":"chat.completion","created":1,"model":"claude-haiku-5-5","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"Fallback completed."}}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
				}))
				defer fallback.Close()

				primaryPriority, fallbackPriority := int64(210), int64(200)
				fallbackGroup := "other-owner"
				if test.sameGroup {
					fallbackGroup = "default"
				}
				require.NoError(t, model.BatchInsertChannels([]model.Channel{
					{Id: 133, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Key: "primary-fixture", BaseURL: &primary.URL, Models: "claude-haiku-5-5", Group: "default", Priority: &primaryPriority},
					{Id: 137, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Key: "fallback-fixture", BaseURL: &fallback.URL, Models: "claude-haiku-5-5", Group: fallbackGroup, Priority: &fallbackPriority},
				}))
				model.InitChannelCache()
				user := model.User{Username: "haiku-fixture", Status: common.UserStatusEnabled, Group: "default", Quota: 10000000}
				require.NoError(t, model.DB.Create(&user).Error)
				token := model.Token{UserId: user.Id, Key: "haikufixturekey", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
				require.NoError(t, model.DB.Create(&token).Error)

				engine := gin.New()
				SetRelayRouter(engine)
				request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"claude-haiku-5-5","stream":false,"messages":[{"role":"user","content":"Fixture task"}]}`))
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Authorization", "Bearer sk-haikufixturekey")
				response := httptest.NewRecorder()
				engine.ServeHTTP(response, request)
				require.Equal(t, test.wantStatus, response.Code, response.Body.String())
				require.EqualValues(t, 1, primaryCalls.Load(), "a definitive rejection should exhaust this channel for the request")

				var consumes []model.Log
				require.NoError(t, model.DB.Where("type = ?", model.LogTypeConsume).Find(&consumes).Error)
				if test.wantStatus == http.StatusOK {
					require.Contains(t, response.Body.String(), "Fallback completed.")
					require.EqualValues(t, 1, fallbackCalls.Load())
					require.Len(t, consumes, 1)
					require.Equal(t, 137, consumes[0].ChannelId)
					require.Equal(t, 1, consumes[0].CompletionTokens)
				} else {
					require.Contains(t, response.Body.String(), test.code)
					require.Zero(t, fallbackCalls.Load())
					require.Empty(t, consumes)
				}
			})
		}
	}
}
