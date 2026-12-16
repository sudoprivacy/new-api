// sudoapi: Fail over explicit pre-inference capacity failures within authorized channels.

package router

import (
	"crypto/tls"
	"crypto/x509"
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
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Exercise the real HTTP auth/distribution/adaptor/retry/billing path. Upstreams
// are local fixtures; these tests never log into or call a provider account.
func TestClaudeCapacityFailoverPreservesScopeAndAffinity(t *testing.T) {
	for _, memory := range []bool{true, false} {
		for _, test := range []struct {
			name                string
			pinned              int
			primaryFails        bool
			fallbackSucceeds    bool
			fallbackStatus      int
			primaryOtherGroup   bool
			skipRetry           bool
			samePriority        bool
			stream              bool
			interruptedStream   bool
			finalReceipt        bool
			terminalStreamError bool
			preludeFailure      string
			verifyCooldown      bool
			wantStatus          int
			wantPrimary         int32
			wantFallback        int32
		}{
			{name: "interrupted_after_final_receipt", stream: true, interruptedStream: true, finalReceipt: true, wantStatus: 200, wantPrimary: 1},
			{name: "interrupted_after_output", stream: true, interruptedStream: true, wantStatus: 200, wantPrimary: 1},
			{name: "rate_limited_after_output", stream: true, terminalStreamError: true, wantStatus: 200, wantPrimary: 1},
			{name: "rate_limited_after_history_progress", stream: true, pinned: 42, preludeFailure: "upstream_rate_limit", fallbackSucceeds: true, wantStatus: 200, wantPrimary: 1, wantFallback: 1},
			{name: "worker_busy_after_history_progress", stream: true, pinned: 42, preludeFailure: "backend_busy", fallbackSucceeds: true, wantStatus: 200, wantPrimary: 1, wantFallback: 1},
			{name: "native_capacity_after_history_progress", stream: true, pinned: 42, preludeFailure: "no_available_accounts", fallbackSucceeds: true, wantStatus: 200, wantPrimary: 1, wantFallback: 1},
			{name: "native_capacity_after_history_progress_cools_pool", stream: true, pinned: 42, preludeFailure: "no_available_accounts", verifyCooldown: true, fallbackSucceeds: true, wantStatus: 200, wantPrimary: 1, wantFallback: 1},
			{name: "rate_limited_after_progress_with_hard_affinity", stream: true, pinned: 42, preludeFailure: "upstream_rate_limit", skipRetry: true, wantStatus: 200, wantPrimary: 1},
			{name: "rate_limited_after_progress_with_no_remaining_capacity", stream: true, preludeFailure: "upstream_rate_limit", wantStatus: 200, wantPrimary: 1, wantFallback: 1},
			{name: "completed_stream_records_affinity", stream: true, wantStatus: 200, wantPrimary: 1},
			{name: "lower_priority_affinity", pinned: 74, wantStatus: 200, wantPrimary: 1, wantFallback: 1},
			{name: "lower_priority_stream", pinned: 74, stream: true, wantStatus: 200, wantPrimary: 1, wantFallback: 1},
			{name: "primary_to_healthy_fallback", pinned: 42, primaryFails: true, fallbackSucceeds: true, wantStatus: 200, wantPrimary: 1, wantFallback: 1},
			{name: "healthy_affinity_stays", pinned: 74, fallbackSucceeds: true, wantStatus: 200, wantFallback: 1},
			{name: "primary_exhausted", pinned: 42, primaryFails: true, wantStatus: 503, wantPrimary: 1, wantFallback: 1},
			{name: "admission_then_redirect", pinned: 42, primaryFails: true, fallbackStatus: 302, wantStatus: 302, wantPrimary: 1, wantFallback: 3},
			{name: "same_priority", pinned: 74, samePriority: true, wantStatus: 200, wantPrimary: 1, wantFallback: 1},
			{name: "unauthorized_primary", pinned: 74, primaryOtherGroup: true, wantStatus: 503, wantFallback: 1},
			{name: "explicit_no_retry", pinned: 74, skipRetry: true, wantStatus: 503, wantFallback: 1},
		} {
			t.Run(fmt.Sprintf("memory_%t/%s", memory, test.name), func(t *testing.T) {
				setupRelayRouterTestDB(t)
				require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.Option{}, &model.UserSubscription{}, &model.SubscriptionPlan{}))
				originalMemory, originalRetry, originalLog := common.MemoryCacheEnabled, common.RetryTimes, common.LogConsumeEnabled
				originalStreamTimeout := constant.StreamingTimeout
				constant.StreamingTimeout = 30
				t.Cleanup(func() { constant.StreamingTimeout = originalStreamTimeout })
				common.MemoryCacheEnabled, common.RetryTimes, common.LogConsumeEnabled = memory, 3, true
				t.Cleanup(func() {
					common.MemoryCacheEnabled, common.RetryTimes, common.LogConsumeEnabled = originalMemory, originalRetry, originalLog
				})
				originalRatios := ratio_setting.ModelRatio2JSONString()
				var ratios map[string]float64
				require.NoError(t, common.UnmarshalJsonStr(originalRatios, &ratios))
				ratios["claude-sonnet-4-6"] = 1.5
				configuredRatios, err := common.Marshal(ratios)
				require.NoError(t, err)
				require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(string(configuredRatios)))
				t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(originalRatios)) })
				affinity := operation_setting.GetChannelAffinitySetting()
				originalAffinity := *affinity
				*affinity = operation_setting.ChannelAffinitySetting{Enabled: !test.verifyCooldown, SwitchOnSuccess: true, DefaultTTLSeconds: 3600,
					Rules: []operation_setting.ChannelAffinityRule{{Name: "capacity-fixture", ModelRegex: []string{"^claude-"}, PathRegex: []string{"/v1/messages"},
						KeySources:         []operation_setting.ChannelAffinityKeySource{{Type: "gjson", Path: "metadata.user_id"}},
						SkipRetryOnFailure: test.skipRetry, IncludeRuleName: true, IncludeUsingGroup: true}}}
				t.Cleanup(func() {
					if !test.verifyCooldown {
						service.ClearChannelAffinityCacheAll()
					}
					*affinity = originalAffinity
				})
				var primaryCalls, fallbackCalls atomic.Int32
				newPeer := httptest.NewServer
				if test.verifyCooldown {
					newPeer = httptest.NewTLSServer
				}
				primary := newPeer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					primaryCalls.Add(1)
					assert.Equal(t, "primary", r.Header.Get("X-Fixture-Route"))
					assert.Empty(t, r.Header.Get("X-Fixture-Fallback"))
					w.Header().Set("Content-Type", "application/json")
					if test.primaryFails {
						w.WriteHeader(503)
						_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"No available accounts: no available accounts"}}`)
						return
					}
					if test.stream {
						w.Header().Set("Content-Type", "text/event-stream")
						if test.preludeFailure != "" {
							_, _ = io.WriteString(w, "event: ping\ndata: "+`{"type":"ping","sudoapi_history":{"phase":"replaying","completed_turns":72,"total_turns":116}}`+"\n\n")
							w.(http.Flusher).Flush()
							message := "provider limit"
							if test.preludeFailure == "no_available_accounts" {
								message = "No available accounts: no schedulable capacity"
							}
							_, _ = fmt.Fprintf(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":%q,\"message\":%q}}\n\n", test.preludeFailure, message)
							return
						}
						_, _ = io.WriteString(w, "event: message_start\ndata: "+`{"type":"message_start","message":{"id":"msg_capacity_fixture","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":2,"output_tokens":0}}}`+"\n\nevent: content_block_delta\ndata: "+`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"RECOVERED"}}`+"\n\n")
						if test.terminalStreamError {
							_, _ = io.WriteString(w, "event: error\ndata: "+`{"type":"error","error":{"type":"upstream_rate_limit","code":429,"message":"provider limit"}}`+"\n\n")
							return
						}
						if !test.interruptedStream || test.finalReceipt {
							_, _ = io.WriteString(w, "event: message_delta\ndata: "+`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`+"\n\n")
						}
						if !test.interruptedStream {
							_, _ = io.WriteString(w, "event: message_stop\ndata: "+`{"type":"message_stop"}`+"\n\n")
						}
						return
					}
					_, _ = io.WriteString(w, `{"id":"msg_capacity_fixture","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"RECOVERED"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`)
				}))
				defer primary.Close()
				fallback := newPeer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					fallbackCalls.Add(1)
					assert.Equal(t, "fallback", r.Header.Get("X-Fixture-Fallback"))
					assert.Empty(t, r.Header.Get("X-Fixture-Route"))
					w.Header().Set("Content-Type", "application/json")
					if test.fallbackStatus != 0 {
						w.WriteHeader(test.fallbackStatus)
						return
					}
					if test.fallbackSucceeds {
						if test.stream {
							w.Header().Set("Content-Type", "text/event-stream")
							_, _ = io.WriteString(w, "event: message_start\ndata: "+`{"type":"message_start","message":{"id":"msg_fallback_fixture","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":2,"output_tokens":0}}}`+"\n\n")
							_, _ = io.WriteString(w, "event: content_block_delta\ndata: "+`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"RECOVERED"}}`+"\n\n")
							_, _ = io.WriteString(w, "event: message_delta\ndata: "+`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`+"\n\n")
							_, _ = io.WriteString(w, "event: message_stop\ndata: "+`{"type":"message_stop"}`+"\n\n")
							return
						}
						_, _ = io.WriteString(w, `{"id":"msg_fallback_fixture","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"RECOVERED"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`)
						return
					}
					w.WriteHeader(503)
					_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"No available accounts: no available accounts"}}`)
				}))
				defer fallback.Close()
				if test.verifyCooldown {
					roots := x509.NewCertPool()
					roots.AddCert(primary.Certificate())
					roots.AddCert(fallback.Certificate())
					originalTransport := http.DefaultTransport
					transport := originalTransport.(*http.Transport).Clone()
					transport.TLSClientConfig = &tls.Config{RootCAs: roots}
					http.DefaultTransport = transport
					service.InitHttpClient()
					redisClient := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
					originalRedis, originalRedisEnabled := common.RDB, common.RedisEnabled
					common.RDB, common.RedisEnabled = redisClient, true
					t.Setenv("SUDOAPI_CAPACITY_COOLDOWN_ORIGINS", primary.URL+" "+fallback.URL)
					t.Cleanup(func() {
						common.RDB, common.RedisEnabled = originalRedis, originalRedisEnabled
						require.NoError(t, redisClient.Close())
						http.DefaultTransport = originalTransport
						transport.CloseIdleConnections()
						service.InitHttpClient()
					})
				}
				primaryGroup := "default"
				if test.primaryOtherGroup {
					primaryGroup = "other-owner"
				}
				primaryPriority, fallbackPriority := int64(198), int64(99)
				if test.samePriority {
					primaryPriority = fallbackPriority
				}
				channels := []model.Channel{
					{Id: 42, Name: "primary-fixture", Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled, Key: "upstream-fixture", BaseURL: &primary.URL, Models: "claude-sonnet-4-6", Group: primaryGroup, Priority: &primaryPriority},
					{Id: 74, Name: "fallback-fixture", Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled, Key: "upstream-fixture", BaseURL: &fallback.URL, Models: "claude-sonnet-4-6", Group: "default", Priority: &fallbackPriority},
				}
				primaryHeaders, fallbackHeaders := `{"X-Fixture-Route":"primary"}`, `{"X-Fixture-Fallback":"fallback"}`
				paramOverride := `{"temperature":1}`
				channels[0].HeaderOverride, channels[1].HeaderOverride = &primaryHeaders, &fallbackHeaders
				channels[0].ParamOverride = &paramOverride
				require.NoError(t, model.BatchInsertChannels(channels))
				model.InitChannelCache()
				user := model.User{Username: "capacity-fixture-user", Status: common.UserStatusEnabled, Group: "default", Quota: 10000000}
				require.NoError(t, model.DB.Create(&user).Error)
				token := model.Token{UserId: user.Id, Key: "capacityfixturekey", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
				if test.interruptedStream {
					// Exercise a real reservation, partial settlement, and deferred error refund.
					token.UnlimitedQuota = false
					token.RemainQuota = 10000
				}
				require.NoError(t, model.DB.Create(&token).Error)
				body := `{"model":"claude-sonnet-4-6","stream":` + fmt.Sprint(test.stream) + `,"max_tokens":8,"metadata":{"user_id":"` + t.Name() + `"},"messages":[{"role":"user","content":"Fixture task"}]}`
				seed, _ := gin.CreateTestContext(httptest.NewRecorder())
				seed.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				_, _ = service.GetPreferredChannelByAffinity(seed, "claude-sonnet-4-6", "default")
				service.RecordChannelAffinity(seed, test.pinned)
				engine := gin.New()
				SetRelayRouter(engine)
				request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("x-api-key", "capacityfixturekey")
				response := httptest.NewRecorder()
				engine.ServeHTTP(response, request)
				require.Equal(t, test.wantStatus, response.Code, "%s", response.Body)
				assert.Equal(t, test.wantPrimary, primaryCalls.Load())
				assert.Equal(t, test.wantFallback, fallbackCalls.Load(), "an exhausted pool must not be retried repeatedly")
				verify, _ := gin.CreateTestContext(httptest.NewRecorder())
				verify.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				bound, found := service.GetPreferredChannelByAffinity(verify, "claude-sonnet-4-6", "default")
				var consumes []model.Log
				require.NoError(t, model.DB.Where("type = ?", model.LogTypeConsume).Find(&consumes).Error)
				if test.preludeFailure != "" {
					assert.Contains(t, response.Body.String(), `"completed_turns":72`)
					if test.fallbackSucceeds {
						assert.Equal(t, 1, strings.Count(response.Body.String(), "event: message_start"))
						assert.Equal(t, 1, strings.Count(response.Body.String(), "event: message_stop"))
						assert.NotContains(t, response.Body.String(), "event:error")
					} else {
						assert.Equal(t, test.skipRetry, found)
						if test.skipRetry {
							assert.Equal(t, test.pinned, bound)
						}
						assert.Equal(t, 1, strings.Count(response.Body.String(), "event:error"))
						assert.Contains(t, response.Body.String(), `"code":429`)
						assert.NotContains(t, response.Body.String(), "message_start")
						assert.Empty(t, consumes)
						return
					}
				}
				if test.verifyCooldown {
					// A new conversation has no affinity. The confirmed empty pool should
					// already be cooling, so it goes directly to the healthy channel.
					freshBody := strings.Replace(body, t.Name(), "fresh-session", 1)
					freshRequest := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(freshBody))
					freshRequest.Header.Set("Content-Type", "application/json")
					freshRequest.Header.Set("x-api-key", "capacityfixturekey")
					freshResponse := httptest.NewRecorder()
					engine.ServeHTTP(freshResponse, freshRequest)
					require.Equal(t, http.StatusOK, freshResponse.Code)
					assert.Contains(t, freshResponse.Body.String(), "RECOVERED")
					assert.Equal(t, test.wantPrimary, primaryCalls.Load())
					assert.Equal(t, test.wantFallback+1, fallbackCalls.Load())
				}
				if test.interruptedStream {
					assert.False(t, found, "a partial stream must not establish channel affinity")
					result := response.Body.String()
					assert.Equal(t, 1, strings.Count(result, "RECOVERED"))
					assert.Equal(t, 1, strings.Count(result, "upstream_stream_interrupted"))
					assert.Contains(t, result, `"code":502`)
					assert.NotContains(t, result, "event: message_stop")
					assert.Equal(t, 1, strings.Count(result, "event:error"))
					require.Len(t, consumes, 1)
					entry := consumes[0]
					assert.Equal(t, 2, entry.PromptTokens)
					if test.finalReceipt {
						assert.Equal(t, 1, entry.CompletionTokens)
						assert.NotContains(t, entry.Other, "usage_partial")
					} else {
						assert.Zero(t, entry.CompletionTokens)
						assert.Contains(t, entry.Other, `"usage_partial":true`)
					}
					assert.NotContains(t, entry.Other, "usage_estimated")
					assert.Positive(t, entry.Quota)
					var billed model.User
					require.NoError(t, model.DB.First(&billed, user.Id).Error)
					assert.EqualValues(t, entry.Quota, user.Quota-billed.Quota)
					var charged model.Token
					require.NoError(t, model.DB.First(&charged, token.Id).Error)
					assert.EqualValues(t, entry.Quota, token.RemainQuota-charged.RemainQuota)
					assert.EqualValues(t, entry.Quota, charged.UsedQuota)
				} else if test.terminalStreamError {
					assert.False(t, found, "a terminal SSE error must not establish channel affinity")
					body := response.Body.String()
					assert.Equal(t, 1, strings.Count(body, "RECOVERED"))
					assert.Contains(t, body, `"code":429`)
					assert.Contains(t, body, `"type":"upstream_rate_limit"`)
					assert.NotContains(t, body, "message_stop")
					assert.Empty(t, consumes)
				} else if test.wantStatus == 200 {
					assert.Contains(t, response.Body.String(), "RECOVERED")
					winner := 42
					if test.fallbackSucceeds {
						winner = 74
					}
					if !test.verifyCooldown {
						assert.True(t, found)
						assert.Equal(t, winner, bound, "subsequent turns must retain the successful pool")
					}
					require.Len(t, consumes, 1, "only the successful inference can be billed")
					assert.Equal(t, winner, consumes[0].ChannelId)
					assert.NotContains(t, consumes[0].Other, "usage_partial")
				} else {
					assert.Empty(t, consumes)
					if test.fallbackStatus != 0 {
						assert.NotContains(t, response.Body.String(), "No available accounts")
					}
					if test.skipRetry {
						assert.True(t, found)
						assert.Equal(t, 74, bound)
					} else {
						assert.False(t, found)
					}
				}
			})
		}
	}
}
