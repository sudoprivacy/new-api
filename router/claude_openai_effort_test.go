// sudoapi: Translate OpenAI reasoning effort to Claude Messages.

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
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeAdaptiveEffortAcrossAnthropicChannels(t *testing.T) {
	for _, tc := range []struct {
		name, path  string
		channelType int
		stream      bool
	}{
		{"chat", "/v1/chat/completions", constant.ChannelTypeAnthropic, false},
		{"chat", "/v1/chat/completions", constant.ChannelTypeAnthropic, true},
		{"responses", "/v1/responses", constant.ChannelTypeAnthropic, false},
		{"responses", "/v1/responses", constant.ChannelTypeAnthropic, true},
		{"responses-sdk", "/v1/responses", constant.ChannelTypeClaudeSDK, false},
		{"responses-sdk", "/v1/responses", constant.ChannelTypeClaudeSDK, true},
	} {
		stream := tc.stream
		t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
			modelName := "claude-fable-5"
			if tc.path == "/v1/responses" {
				modelName = "claude-opus-5-5"
			}
			setupRelayRouterTestDB(t)
			require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.Option{}, &model.UserSubscription{}, &model.SubscriptionPlan{}))
			oldMemory, oldLog, oldRetry := common.MemoryCacheEnabled, common.LogConsumeEnabled, common.RetryTimes
			t.Cleanup(func() {
				common.MemoryCacheEnabled, common.LogConsumeEnabled, common.RetryTimes = oldMemory, oldLog, oldRetry
			})
			common.MemoryCacheEnabled, common.LogConsumeEnabled, common.RetryTimes = true, true, 7
			service.InitHttpClient()
			oldRatios := ratio_setting.ModelRatio2JSONString()
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(fmt.Sprintf(`{%q:1.5}`, modelName)))
			t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(oldRatios)) })

			var primaryCalls, fallbackCalls atomic.Int32
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				primaryCalls.Add(1)
				assert.Equal(t, "/v1/messages", r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","code":"model_not_found","message":"Model unavailable on this channel."}}`)
			}))
			defer primary.Close()
			fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fallbackCalls.Add(1)
				assert.Equal(t, "/v1/messages", r.URL.Path)
				input := struct {
					Model     string `json:"model"`
					MaxTokens int    `json:"max_tokens"`
					Messages  []struct {
						Role    string `json:"role"`
						Content any    `json:"content"`
					} `json:"messages"`
					Thinking struct {
						Type   string `json:"type"`
						Budget *int   `json:"budget_tokens"`
					} `json:"thinking"`
					OutputConfig struct {
						Effort string `json:"effort"`
					} `json:"output_config"`
				}{}
				if err := common.DecodeJson(r.Body, &input); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, modelName, input.Model)
				assert.Equal(t, 512, input.MaxTokens)
				if assert.Len(t, input.Messages, 1) {
					assert.Equal(t, "user", input.Messages[0].Role)
					content, err := common.Marshal(input.Messages[0].Content)
					assert.NoError(t, err)
					assert.Contains(t, string(content), "Fixture task")
				}
				if input.Thinking.Type != "adaptive" || input.Thinking.Budget != nil || input.OutputConfig.Effort != "high" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"Fixture requires adaptive thinking and high effort."}}`)
					return
				}
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "event: message_start\ndata: "+`{"type":"message_start","message":{"id":"msg_adaptive","type":"message","role":"assistant","model":%q,"content":[],"usage":{"input_tokens":2,"output_tokens":0}}}`+"\n\n", modelName)
					_, _ = io.WriteString(w, "event: content_block_delta\ndata: "+`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Adaptive reply"}}`+"\n\n")
					_, _ = io.WriteString(w, "event: message_delta\ndata: "+`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`+"\n\n")
					_, _ = io.WriteString(w, "event: message_stop\ndata: "+`{"type":"message_stop"}`+"\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"id":"msg_adaptive","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":"Adaptive "},{"type":"text","text":"reply"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`, modelName)
			}))
			defer fallback.Close()

			primaryPriority, fallbackPriority := int64(210), int64(200)
			channels := []model.Channel{
				{Id: 99, Type: tc.channelType, Status: common.ChannelStatusEnabled, Key: "primary-fixture", BaseURL: &primary.URL, Models: modelName, Group: "default", Priority: &primaryPriority},
				{Id: 142, Type: tc.channelType, Status: common.ChannelStatusEnabled, Key: "fallback-fixture", BaseURL: &fallback.URL, Models: modelName, Group: "default", Priority: &fallbackPriority},
			}
			if tc.channelType == constant.ChannelTypeClaudeSDK {
				channels[1].SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
			}
			require.NoError(t, model.BatchInsertChannels(channels))
			model.InitChannelCache()
			user := model.User{Username: "adaptive-fixture", Status: common.UserStatusEnabled, Group: "default", Quota: 10000000}
			require.NoError(t, model.DB.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: "adaptivefixturekey", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
			require.NoError(t, model.DB.Create(&token).Error)

			engine := gin.New()
			SetRelayRouter(engine)
			body := fmt.Sprintf(`{"model":%q,"stream":%t,"reasoning_effort":"high","max_tokens":512,"messages":[{"role":"user","content":"Fixture task"}]}`, modelName, stream)
			if tc.path == "/v1/responses" {
				body = fmt.Sprintf(`{"model":%q,"stream":%t,"reasoning":{"effort":"high"},"max_output_tokens":512,"input":"Fixture task"}`, modelName, stream)
			}
			request := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer sk-adaptivefixturekey")
			request.Header.Set("X-Session-ID", "fixture-session")
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), "Adaptive reply")
			switch {
			case tc.path == "/v1/responses" && stream:
				require.Equal(t, 1, strings.Count(response.Body.String(), "event: response.completed\n"))
				require.Contains(t, response.Body.String(), "event: response.output_text.delta\n")
				require.Contains(t, response.Body.String(), `"output_tokens":1`)
			case tc.path == "/v1/responses":
				var payload dto.OpenAIResponsesResponse
				require.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload))
				require.Equal(t, "response", payload.Object)
				require.Equal(t, modelName, payload.Model)
				require.JSONEq(t, `"completed"`, string(payload.Status))
				require.NotNil(t, payload.Usage)
				require.Equal(t, 1, payload.Usage.OutputTokens)
			case stream:
				require.Equal(t, 1, strings.Count(response.Body.String(), "[DONE]"))
			}
			if tc.path == "/v1/responses" && !stream {
				unsupported := httptest.NewRequest(http.MethodPost, tc.path,
					strings.NewReader(fmt.Sprintf(`{"model":%q,"input":"Fixture task","previous_response_id":"resp_fixture"}`, modelName)))
				unsupported.Header.Set("Content-Type", "application/json")
				unsupported.Header.Set("Authorization", "Bearer sk-adaptivefixturekey")
				rejected := httptest.NewRecorder()
				engine.ServeHTTP(rejected, unsupported)
				require.Equal(t, http.StatusBadRequest, rejected.Code, rejected.Body.String())
				require.Contains(t, rejected.Body.String(), "previous_response_id")
			}
			require.EqualValues(t, 1, primaryCalls.Load())
			require.EqualValues(t, 1, fallbackCalls.Load())

			var consumes []model.Log
			require.NoError(t, model.DB.Where("type = ?", model.LogTypeConsume).Find(&consumes).Error)
			require.Len(t, consumes, 1)
			require.Equal(t, 142, consumes[0].ChannelId)
			require.Equal(t, 1, consumes[0].CompletionTokens)
		})
	}
}
