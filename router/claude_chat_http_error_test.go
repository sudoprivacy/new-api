// sudoapi: Preserve Messages failures for Chat Completions callers.

package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatHTTPErrorUsesUpstreamWireProtocol(t *testing.T) {
	const modelName = "claude-fable-5"
	for _, tc := range []struct {
		name          string
		channelType   int
		upstreamPath  string
		status        int
		body          string
		wantType      string
		wantCode      any
		wantRequestID bool
	}{
		{
			name: "Messages SDK rejection", channelType: constant.ChannelTypeClaudeSDK,
			upstreamPath: "/v1/messages", status: http.StatusBadRequest,
			body:     `{"type":"error","error":{"type":"invalid_request","message":"Fixture gateway rejected the SDK request"}}`,
			wantType: "invalid_request", wantCode: "invalid_request", wantRequestID: true,
		},
		{
			name: "native Messages output limit", channelType: constant.ChannelTypeAnthropic,
			upstreamPath: "/v1/messages", status: http.StatusBadRequest,
			body:     `{"type":"error","error":{"type":"upstream_output_limit","message":"Fixture gateway reached the output limit"}}`,
			wantType: "upstream_output_limit", wantCode: "upstream_output_limit", wantRequestID: true,
		},
		{
			name: "Messages explicit capacity code", channelType: constant.ChannelTypeAnthropic,
			upstreamPath: "/v1/messages", status: http.StatusServiceUnavailable,
			body:     `{"type":"error","error":{"type":"api_error","code":"native_pool_empty","message":"Fixture pool has no capacity"}}`,
			wantType: "api_error", wantCode: "native_pool_empty",
		},
		{
			name: "OpenAI error without code", channelType: constant.ChannelTypeOpenAI,
			upstreamPath: "/v1/chat/completions", status: http.StatusBadRequest,
			body:     `{"type":"error","error":{"type":"invalid_request_error","message":"Fixture gateway rejected the OpenAI request"}}`,
			wantType: "invalid_request_error",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupRelayRouterTestDB(t)
			require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.Option{}, &model.UserSubscription{}, &model.SubscriptionPlan{}))
			oldMemory, oldRetries := common.MemoryCacheEnabled, common.RetryTimes
			t.Cleanup(func() { common.MemoryCacheEnabled, common.RetryTimes = oldMemory, oldRetries })
			common.MemoryCacheEnabled, common.RetryTimes = true, 0
			service.InitHttpClient()
			oldRatios := ratio_setting.ModelRatio2JSONString()
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"claude-fable-5":1.5}`))
			t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(oldRatios)) })

			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, tc.upstreamPath, r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer upstream.Close()
			require.NoError(t, model.BatchInsertChannels([]model.Channel{{
				Id: 87, Type: tc.channelType, Status: common.ChannelStatusEnabled, Key: "fixture-upstream",
				BaseURL: &upstream.URL, Models: modelName, Group: "default",
			}}))
			model.InitChannelCache()
			user := model.User{Username: "wire-fixture", Status: common.UserStatusEnabled, Group: "default", Quota: 1000000}
			require.NoError(t, model.DB.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: "wirefixturetoken", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
			require.NoError(t, model.DB.Create(&token).Error)

			engine := gin.New()
			engine.Use(middleware.RequestId())
			SetRelayRouter(engine)
			body := `{"model":"` + modelName + `","messages":[{"role":"user","content":"Fixture input"}]}`
			request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer sk-"+token.Key)
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)

			require.EqualValues(t, 1, calls.Load())
			require.Equal(t, tc.status, response.Code, response.Body.String())
			var payload struct {
				Error struct {
					Type    string `json:"type"`
					Code    any    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload))
			require.Equal(t, tc.wantType, payload.Error.Type)
			require.Equal(t, tc.wantCode, payload.Error.Code)
			if tc.wantRequestID {
				receipt := response.Header().Get(common.RequestIdKey)
				require.NotEmpty(t, receipt)
				require.Contains(t, payload.Error.Message, receipt)
			}
		})
	}
}
