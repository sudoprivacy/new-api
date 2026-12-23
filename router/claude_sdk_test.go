// sudoapi: Claude SDK channel compatibility.

package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestClaudeSDKRelay(t *testing.T) {
	const modelName = "claude-sonnet-4-6"
	const body = `{
        "model":"claude-sonnet-4-6","max_tokens":2048,"temperature":0.4,"top_p":0.7,"top_k":3,
        "context_management":{"edits":[]},"thinking":{"type":"enabled","budget_tokens":1024},
        "tools":[{"name":"read","eager_input_streaming":true,"cache_control":{"type":"ephemeral"},"input_schema":{"type":"object","properties":{"cache_control":{"type":"string"}}}}],
        "system":[{"type":"text","text":"original","cache_control":{"type":"ephemeral"}}],
        "messages":[{"role":"system","content":"first"},{"role":"system","content":[{"type":"text","text":"second","cache_control":{"type":"ephemeral"}}]},
                    {"role":"user","content":[{"type":"text","text":"question","cache_control":{"type":"ephemeral"}}]}]}
    `
	const betas = "claude-code-20250219,unsupported, claude-code-20250219,dangerous-tool-use-2026-09-03"
	for _, tc := range []struct {
		name                                                      string
		passthrough, openAI, standardFallback, stream, identified bool
	}{
		{name: "messages"},
		{name: "passthrough_stream", passthrough: true, stream: true},
		{name: "claude_code_metadata", passthrough: true, stream: true, identified: true},
		{name: "openai_conversion", passthrough: true, openAI: true},
		{name: "retry_to_anthropic", passthrough: true, standardFallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupRelayRouterTestDB(t)
			require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.Option{}, &model.UserSubscription{}, &model.SubscriptionPlan{}))
			oldRetry, oldMemory, oldLog := common.RetryTimes, common.MemoryCacheEnabled, common.LogConsumeEnabled
			oldTimeout := constant.StreamingTimeout
			oldRatios := ratio_setting.ModelRatio2JSONString()
			t.Cleanup(func() {
				common.RetryTimes, common.MemoryCacheEnabled, common.LogConsumeEnabled = oldRetry, oldMemory, oldLog
				constant.StreamingTimeout = oldTimeout
				require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(oldRatios))
			})
			common.RetryTimes, common.MemoryCacheEnabled, common.LogConsumeEnabled = 2, true, true
			constant.StreamingTimeout = 30
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"claude-sonnet-4-6":1.5}`))
			service.InitHttpClient()
			type attempt struct {
				header http.Header
				body   gjson.Result
			}
			calls := make(chan attempt, 3)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/v1/messages", r.URL.Path)
				data, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				calls <- attempt{r.Header.Clone(), gjson.ParseBytes(data)}
				w.Header().Set("Content-Type", "application/json")
				if !tc.identified && r.Header.Get("X-Api-Key") == "primary" {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"No available accounts"}}`)
					return
				}
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, `event: message_start
data: {"type":"message_start","message":{"id":"msg_sdk","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":2,"output_tokens":0}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"RECOVERED"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}

event: message_stop
data: {"type":"message_stop"}

`)
					return
				}
				_, _ = io.WriteString(w, `{"id":"msg_sdk","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"RECOVERED"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`)
			}))
			defer upstream.Close()
			primary := model.Channel{Id: 51, Type: constant.ChannelTypeClaudeSDK, Status: common.ChannelStatusEnabled, Key: "primary", BaseURL: &upstream.URL, Models: modelName, Group: "default", Priority: common.GetPointer(int64(10))}
			primary.ParamOverride = common.GetPointer(`{"operations":[{"mode":"pass_headers","value":["Anthropic-Beta"]},{"mode":"set","path":"top_k","value":5}]}`)
			if tc.passthrough {
				primary.Setting = common.GetPointer(`{"pass_through_body_enabled":true}`)
			}
			fallback := primary
			fallback.Id, fallback.Key, fallback.Priority = 52, "fallback", common.GetPointer(int64(1))
			if tc.standardFallback {
				fallback.Type = constant.ChannelTypeAnthropic
			} else {
				fallback.HeaderOverride = common.GetPointer(`{"anthropic-beta":"admin-beta"}`)
				fallback.ParamOverride = nil
			}
			require.NoError(t, model.BatchInsertChannels([]model.Channel{primary, fallback}))
			model.InitChannelCache()
			user := model.User{Username: "sdk-user", Status: common.UserStatusEnabled, Group: "default", Quota: 10000000}
			require.NoError(t, model.DB.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: "sdkfixturekey", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 10000}
			require.NoError(t, model.DB.Create(&token).Error)
			engine := gin.New()
			SetRelayRouter(engine)
			path, input := "/v1/messages", body
			if tc.stream {
				input = strings.Replace(body, `"max_tokens"`, `"stream":true,"max_tokens"`, 1)
			}
			if tc.openAI {
				path = "/v1/chat/completions"
				input = `{"model":"claude-sonnet-4-6","max_tokens":256,"temperature":0.3,"messages":[{"role":"system","content":"instructions"},{"role":"user","content":"question"}]}`
			}
			const callerID = `{"device_id":"fixture-device","account_uuid":"","session_id":"fixture-session"}`
			if tc.identified {
				input = strings.Replace(input, `"model":`, `"metadata":{"user_id":"{\"device_id\":\"fixture-device\",\"account_uuid\":\"\",\"session_id\":\"fixture-session\"}"},"model":`, 1)
			}
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(input))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer sk-sdkfixturekey")
			request.Header.Set("Anthropic-Beta", betas)
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), "RECOVERED")
			if tc.identified {
				require.Len(t, calls, 1)
				first := <-calls
				assert.Equal(t, "fixture-session", first.header.Get("X-Session-ID"))
				assert.Equal(t, callerID, first.body.Get("metadata.user_id").String())
				return
			}
			require.Len(t, calls, 2)
			first, second := <-calls, <-calls
			assert.Equal(t, "primary", first.header.Get("X-Api-Key"))
			assert.Equal(t, "fallback", second.header.Get("X-Api-Key"))
			assert.Equal(t, "claude-code-20250219,dangerous-tool-use-2026-09-03", first.header.Get("Anthropic-Beta"))
			session := first.header.Get("X-Session-ID")
			assert.Empty(t, session)
			assert.False(t, first.body.Get("metadata.user_id").Exists())
			assert.False(t, second.body.Get("metadata.user_id").Exists())
			for _, path := range []string{"temperature", "top_p", "top_k", "context_management", "tools.0.cache_control", "tools.0.eager_input_streaming", "system.2.cache_control"} {
				assert.False(t, first.body.Get(path).Exists(), path)
			}
			assert.Equal(t, "user", first.body.Get("messages.0.role").String())
			if tc.openAI {
				assert.Contains(t, first.body.Get("system").String(), "instructions")
				assert.True(t, gjson.Get(response.Body.String(), "choices.0.message").Exists())
			} else {
				assert.JSONEq(t, `[{"type":"text","text":"original","cache_control":{"type":"ephemeral"}},{"type":"text","text":"first"},{"type":"text","text":"second"}]`, first.body.Get("system").Raw)
				assert.Equal(t, "ephemeral", first.body.Get("messages.0.content.0.cache_control.type").String())
				assert.Equal(t, "string", first.body.Get("tools.0.input_schema.properties.cache_control.type").String())
				assert.JSONEq(t, `{"type":"enabled","display":"summarized","budget_tokens":1024}`, first.body.Get("thinking").Raw)
			}
			if tc.standardFallback {
				assert.Empty(t, second.header.Get("X-Session-ID"))
				assert.Equal(t, betas, second.header.Get("Anthropic-Beta"))
				assert.JSONEq(t, input, second.body.Raw)
			} else {
				assert.Equal(t, "admin-beta", second.header.Get("Anthropic-Beta"))
				assert.Equal(t, session, second.header.Get("X-Session-ID"))
				assert.Equal(t, first.body.Get("metadata.user_id").String(), second.body.Get("metadata.user_id").String())
			}
			var consumes []model.Log
			require.NoError(t, model.DB.Where("type = ?", model.LogTypeConsume).Find(&consumes).Error)
			require.Len(t, consumes, 1)
			assert.Equal(t, 52, consumes[0].ChannelId)
			assert.Equal(t, 1, consumes[0].CompletionTokens)
			var billed model.User
			var charged model.Token
			require.NoError(t, model.DB.First(&billed, user.Id).Error)
			require.NoError(t, model.DB.First(&charged, token.Id).Error)
			assert.Positive(t, consumes[0].Quota)
			assert.Equal(t, consumes[0].Quota, user.Quota-billed.Quota)
			assert.Equal(t, consumes[0].Quota, token.RemainQuota-charged.RemainQuota)
			assert.Equal(t, consumes[0].Quota, charged.UsedQuota)
		})
	}
}
