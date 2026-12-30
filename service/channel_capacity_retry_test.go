// sudoapi: Avoid repeating failed attempts within authorized channels.

package service

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCapacityFailureRequiresUncommittedExplicitAdmissionError(t *testing.T) {
	for _, test := range []struct {
		name, kind, message              string
		status                           int
		committed, pinned, noRetry, want bool
	}{
		{name: "native_capacity", kind: "api_error", message: "No available accounts: no available accounts", status: 503, want: true},
		{name: "typed_native_capacity", kind: "no_available_accounts", message: "No available accounts: no schedulable capacity", status: 503, want: true},
		{name: "native_short_capacity", kind: "api_error", message: "No available accounts", status: 503, want: true},
		{name: "overload_is_uncertain", kind: "overloaded_error", message: "Overloaded", status: 503},
		{name: "transport_is_uncertain", kind: "api_error", message: "Upstream request failed", status: 503},
		{name: "other_status", kind: "api_error", message: "No available accounts", status: 429},
		{name: "started_stream", kind: "api_error", message: "No available accounts", status: 503, committed: true},
		{name: "pinned_channel", kind: "api_error", message: "No available accounts", status: 503, pinned: true},
		{name: "explicit_no_retry", kind: "api_error", message: "No available accounts", status: 503, noRetry: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			if test.committed {
				c.Writer.WriteHeaderNow()
			}
			if test.pinned {
				c.Set("specific_channel_id", 74)
			}
			err := types.WithClaudeError(types.ClaudeError{Type: test.kind, Message: test.message}, test.status)
			if test.noRetry {
				err = types.WithClaudeError(types.ClaudeError{Type: test.kind, Message: test.message}, test.status, types.ErrOptionWithSkipRetry())
			}
			param := &RetryParam{}
			param.RecordChannelFailure(c, err, 74)
			param.RecordChannelFailure(c, err, 74)
			assert.Equal(t, test.want, !param.NonCapacityFailure)
			if test.want || test.committed {
				assert.Equal(t, []int{74}, param.ExhaustedChannels)
			} else {
				assert.Empty(t, param.ExhaustedChannels)
			}
		})
	}
}

func TestTerminalRelayFailurePreservesProviderLimitAcrossEmptyPools(t *testing.T) {
	rate := types.WithClaudeError(types.ClaudeError{Type: "upstream_rate_limit", Message: "rate limited"}, 429)
	empty := types.WithClaudeError(types.ClaudeError{Type: "no_available_accounts", Message: "No available accounts: no schedulable capacity"}, 503)
	httpEmpty := types.WithOpenAIError(types.OpenAIError{Type: "api_error", Code: "no_available_accounts", Message: "No available accounts"}, 503)
	unavailable := types.WithClaudeError(types.ClaudeError{Type: "upstream_overloaded", Message: "overloaded"}, 503)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	p := &RetryParam{}
	p.RecordChannelFailure(c, rate, 10)
	c.Writer.WriteHeaderNow()
	p.RecordChannelFailure(c, empty, 20)
	p.RecordChannelFailure(c, httpEmpty, 30)
	assert.Same(t, rate, p.TerminalError)
	assert.Equal(t, []int{10, 20, 30}, p.ExhaustedChannels)
	assert.True(t, p.NonCapacityFailure)
	assert.Empty(t, p.coordinatedBindings)

	p.RecordChannelFailure(c, unavailable, 40)
	assert.Same(t, unavailable, p.TerminalError)
	assert.NotContains(t, p.ExhaustedChannels, 40)
	p.RecordChannelFailure(c, httpEmpty, 30)
	assert.Same(t, httpEmpty, p.TerminalError)
}

func TestCapacityRetrySelectsRemainingGroupMemberAndReturnsRateLimit(t *testing.T) {
	for _, tc := range []struct{ name, kind, body string }{
		{"provider limit", "upstream_rate_limit", `{"type":"error","error":{"type":"upstream_rate_limit","message":"rate limited"}}`},
		{"native concurrency limit", "gateway_concurrency_limit", `{"type":"error","error":{"type":"rate_limit_error","code":"gateway_concurrency_limit","message":"Concurrency limit exceeded for user"}}`},
		{"native queue full", "gateway_queue_full", `{"type":"error","error":{"type":"rate_limit_error","code":"gateway_queue_full","message":"Too many pending requests"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupChannelSelectAutoGroupsTest(t)
			const modelName = "capacity-test-model"
			createChannelSelectAutoGroupsChannel(t, db, 401, "team", modelName)
			createChannelSelectAutoGroupsChannel(t, db, 402, "team", modelName)
			createChannelSelectAutoGroupsChannel(t, db, 403, "other", modelName)
			model.InitChannelCache()

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			p := &RetryParam{Ctx: c, TokenGroup: "team", ModelName: modelName, RequestPath: "/v1/messages"}
			first, _, err := CacheGetRandomSatisfiedChannel(p)
			require.NoError(t, err)
			require.NotNil(t, first)
			require.Contains(t, []int{401, 402}, first.Id)
			rate := RelayErrorHandler(c, &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}, false)
			require.Equal(t, tc.kind, rate.ToClaudeError().Type)
			p.RecordChannelFailure(c, rate, first.Id)
			require.Equal(t, []int{first.Id}, p.ExhaustedChannels)
			require.Empty(t, p.coordinatedBindings)
			p.IncreaseRetry()
			second, _, err := CacheGetRandomSatisfiedChannel(p)
			require.NoError(t, err)
			require.NotNil(t, second)
			require.Contains(t, []int{401, 402}, second.Id)
			require.NotEqual(t, first.Id, second.Id)

			c.Writer.WriteHeaderNow()
			empty := RelayErrorHandler(c, &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(
				`{"type":"error","error":{"type":"api_error","code":"no_available_accounts","message":"No available accounts: no schedulable capacity"}}`))}, false)
			p.RecordChannelFailure(c, empty, second.Id)
			p.IncreaseRetry()
			next, _, err := CacheGetRandomSatisfiedChannel(p)
			require.NoError(t, err)
			assert.Nil(t, next)
			assert.Same(t, rate, p.TerminalError)
			assert.True(t, p.NonCapacityFailure)
		})
	}
}

func TestClaudeOriginFailureRetrySkipsFailedChannel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"bad gateway", http.StatusBadGateway, `{"status":502,"title":"Bad gateway","detail":"The origin web server returned an invalid or incomplete response"}`},
		{"unavailable origin", http.StatusServiceUnavailable, "<title>Service unavailable</title>"},
		{"origin routing error", 530, "<title>Origin routing is unavailable</title>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupChannelSelectAutoGroupsTest(t)
			const modelName = "claude-origin-test-model"
			createChannelSelectAutoGroupsChannel(t, db, 411, "team", modelName)
			createChannelSelectAutoGroupsChannel(t, db, 412, "team", modelName)
			createChannelSelectAutoGroupsChannel(t, db, 413, "other", modelName)
			model.InitChannelCache()

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			p := &RetryParam{Ctx: c, TokenGroup: "team", ModelName: modelName, RequestPath: c.Request.URL.Path}
			first, _, err := CacheGetRandomSatisfiedChannel(p)
			require.NoError(t, err)
			require.NotNil(t, first)
			failure := RelayErrorHandler(c, &http.Response{
				StatusCode: tc.status,
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}, false)
			require.Equal(t, types.ErrorCodeBadResponseStatusCode, failure.GetErrorCode())
			p.RecordChannelFailure(c, failure, first.Id)
			require.Equal(t, []int{first.Id}, p.ExhaustedChannels)
			require.Same(t, failure, p.TerminalError)
			require.True(t, p.NonCapacityFailure)
			require.Empty(t, p.coordinatedBindings)
			p.IncreaseRetry()
			second, _, err := CacheGetRandomSatisfiedChannel(p)
			require.NoError(t, err)
			require.NotNil(t, second)
			require.Contains(t, []int{411, 412}, second.Id)
			require.NotEqual(t, first.Id, second.Id)

			for _, tc := range []struct {
				name    string
				path    string
				prepare func(*gin.Context)
			}{
				{"committed", "/v1/messages", func(c *gin.Context) { c.Writer.WriteHeaderNow() }},
				{"pinned", "/v1/messages", func(c *gin.Context) { c.Set("specific_channel_id", first.Id) }},
				{"other protocol", "/v1/chat/completions", func(*gin.Context) {}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					c.Request = httptest.NewRequest(http.MethodPost, tc.path, nil)
					tc.prepare(c)
					p := &RetryParam{Ctx: c, TokenGroup: "team", ModelName: modelName, RequestPath: tc.path}
					p.RecordChannelFailure(c, failure, first.Id)
					require.Empty(t, p.ExhaustedChannels)
				})
			}
		})
	}
}

func TestClaudeOriginFailureHonorsRetryPolicy(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	for _, status := range []int{http.StatusGatewayTimeout, 524} {
		p := &RetryParam{Ctx: c, RequestPath: c.Request.URL.Path}
		failure := RelayErrorHandler(c, &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("<title>Origin timeout</title>"))}, false)
		p.RecordChannelFailure(c, failure, 411)
		require.Empty(t, p.ExhaustedChannels)
		require.True(t, p.NonCapacityFailure)
	}
}

func TestCheckpointRejectionTriesOtherAuthorizedChannelsOnce(t *testing.T) {
	for _, tc := range []struct{ kind, transport string }{
		{"checkpoint_mismatch", "http"}, {"checkpoint_mismatch", "sse"},
		{"unknown_session", "http"}, {"unknown_session", "sse"},
	} {
		t.Run(tc.kind+"/"+tc.transport, func(t *testing.T) {
			db := setupChannelSelectAutoGroupsTest(t)
			const modelName = "checkpoint-replay-model"
			createChannelSelectAutoGroupsChannel(t, db, 411, "team", modelName)
			createChannelSelectAutoGroupsChannel(t, db, 412, "team", modelName)
			createChannelSelectAutoGroupsChannel(t, db, 413, "other", modelName)
			model.InitChannelCache()

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			p := &RetryParam{Ctx: c, TokenGroup: "team", ModelName: modelName, RequestPath: "/v1/messages"}
			first, _, err := CacheGetRandomSatisfiedChannel(p)
			require.NoError(t, err)
			require.NotNil(t, first)
			conflict := types.WithClaudeError(types.ClaudeError{Type: tc.kind, Message: "This conversation checkpoint is unavailable"}, http.StatusConflict)
			if tc.transport == "http" {
				conflict = RelayErrorHandler(c, &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader(
					fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":"This conversation checkpoint is unavailable"}}`, tc.kind)))}, false)
			}
			p.RecordChannelFailure(c, conflict, first.Id)
			require.Equal(t, []int{first.Id}, p.ExhaustedChannels)
			p.IncreaseRetry()

			second, _, err := CacheGetRandomSatisfiedChannel(p)
			require.NoError(t, err)
			require.NotNil(t, second)
			require.ElementsMatch(t, []int{411, 412}, []int{first.Id, second.Id})
			empty := types.WithClaudeError(types.ClaudeError{Type: "no_available_accounts", Message: "No available accounts"}, http.StatusServiceUnavailable)
			p.RecordChannelFailure(c, empty, second.Id)
			p.IncreaseRetry()

			next, _, err := CacheGetRandomSatisfiedChannel(p)
			require.NoError(t, err)
			assert.Nil(t, next)
			assert.Same(t, conflict, p.TerminalError)
			assert.True(t, p.NonCapacityFailure)

			// A later request can use the same channel with a different history.
			fresh := &RetryParam{Ctx: c, TokenGroup: "team", ModelName: modelName, RequestPath: "/v1/messages"}
			again, _, err := CacheGetRandomSatisfiedChannel(fresh)
			require.NoError(t, err)
			assert.NotNil(t, again)
		})
	}
}

func TestConversationRetryStaysOnEnrolledGroupMembers(t *testing.T) {
	failures := []struct {
		name, kind, message string
		status              int
		excluded            bool
		prelude             bool
	}{
		{"store outage", "conversation_store_unavailable", "The SDK conversation store is temporarily unavailable", 503, true, false},
		{"worker checkpoints unavailable", "checkpoints_disabled", "This worker cannot store conversation checkpoints.", 503, true, false},
		{"worker checkpoints unavailable after progress", "checkpoints_disabled", "This worker cannot store conversation checkpoints.", 503, true, true},
		{"capacity", "no_available_accounts", "No available accounts", 503, true, false},
		{"rate limit", "upstream_rate_limit", "Rate limited", 429, true, false},
		{"capacity after progress", "no_available_accounts", "No available accounts", 503, true, true},
		{"rate limit after progress", "upstream_rate_limit", "Rate limited", 429, true, true},
		{"checkpoint mismatch", "checkpoint_mismatch", "Conversation history rejected", 409, true, false},
		{"SDK upstream account denied", "upstream_access_denied", "Claude denied access for the selected upstream account", 403, true, false},
		{"SDK upstream account denied after progress", "upstream_access_denied", "Claude denied access for the selected upstream account", 403, true, true},
		{"SDK backend control unavailable", "backend_control_unavailable", "Could not verify the saved conversation backend.", 503, true, false},
		{"SDK worker unavailable", "backend_unavailable", "The selected SDK worker is temporarily unavailable", 503, true, false},
		{"SDK worker unavailable after progress", "backend_unavailable", "The selected SDK worker is temporarily unavailable", 503, true, true},
		{"SDK execution failed", "backend_execution_error", "The SDK backend could not complete the request", 502, true, false},
		{"client authorization denied", "permission_error", "Client denied", 403, false, false},
		{"overload", "upstream_overloaded", "Overloaded", 503, false, false},
	}
	for _, memory := range []bool{false, true} {
		for _, failure := range failures {
			t.Run(fmt.Sprintf("%s/memory=%t", failure.name, memory), func(t *testing.T) {
				db := setupChannelSelectAutoGroupsTest(t)
				common.MemoryCacheEnabled = memory
				prev := claudeConversationSubjects
				claudeConversationSubjects = &claudeConversationFederation{channels: map[int]bool{421: true, 422: true, 424: true}}
				t.Cleanup(func() { claudeConversationSubjects = prev })
				const modelName = "shared-checkpoint-model"
				createChannelSelectAutoGroupsChannel(t, db, 421, "team", modelName)
				createChannelSelectAutoGroupsChannel(t, db, 422, "team", modelName)
				createChannelSelectAutoGroupsChannel(t, db, 423, "team", modelName)
				createChannelSelectAutoGroupsChannel(t, db, 424, "other", modelName)
				for id, priority := range map[int]int{421: 3, 422: 1, 423: 2, 424: 4} {
					require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", id).Update("priority", priority).Error)
					require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", id).Update("priority", priority).Error)
				}
				model.InitChannelCache()

				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				if failure.prelude {
					common.TrackSSEPrelude(c)
					c.Header("Content-Type", "text/event-stream")
					require.NoError(t, common.WriteSSEPrelude(c, ": PING\n\n"))
				}
				p := &RetryParam{Ctx: c, TokenGroup: "team", ModelName: modelName, RequestPath: "/v1/messages"}
				failed, _, err := CacheGetRandomSatisfiedChannel(p)
				require.NoError(t, err)
				require.NotNil(t, failed)
				require.Equal(t, 421, failed.Id)
				upstream := RelayErrorHandler(c, &http.Response{StatusCode: failure.status, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
					`{"type":"error","error":{"type":%q,"message":%q}}`, failure.kind, failure.message)))}, false)
				p.RecordChannelFailure(c, upstream, failed.Id)
				p.IncreaseRetry()
				second, _, err := CacheGetRandomSatisfiedChannel(p)
				require.NoError(t, err)
				require.NotNil(t, second)
				require.Equal(t, 422, second.Id)
				if failure.excluded {
					assert.Equal(t, []int{421}, p.ExhaustedChannels)
				} else {
					assert.Empty(t, p.ExhaustedChannels)
				}
				assert.Equal(t, failure.name != "capacity", p.NonCapacityFailure)
				if failure.prelude {
					assert.Empty(t, p.coordinatedBindings)
				}

				if failure.excluded {
					full := types.WithClaudeError(types.ClaudeError{Type: "no_available_accounts", Message: "No available accounts"}, http.StatusServiceUnavailable)
					p.RecordChannelFailure(c, full, second.Id)
					p.IncreaseRetry()
					next, _, err := CacheGetRandomSatisfiedChannel(p)
					require.NoError(t, err)
					assert.Nil(t, next)
					if failure.name != "capacity" && failure.name != "capacity after progress" {
						assert.Same(t, upstream, p.TerminalError)
					}
				}

				fresh := &RetryParam{Ctx: c, TokenGroup: "team", ModelName: modelName, RequestPath: "/v1/messages"}
				available, _, err := CacheGetRandomSatisfiedChannel(fresh)
				require.NoError(t, err)
				require.NotNil(t, available)
				assert.Equal(t, 421, available.Id, "a later request can try the recovered channel")
			})
		}
	}
}

func TestSDKHopFailuresDoNotEnableRetryAfterTheStreamStarts(t *testing.T) {
	for _, prelude := range []bool{true, false} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		if prelude {
			common.TrackSSEPrelude(c)
			require.NoError(t, common.WriteSSEPrelude(c, ": PING\n\n"))
		} else {
			_, err := c.Writer.WriteString("assistant output")
			require.NoError(t, err)
		}
		for kind, status := range map[string]int{
			"upstream_access_denied":      http.StatusForbidden,
			"backend_control_unavailable": http.StatusServiceUnavailable,
			"backend_execution_error":     http.StatusBadGateway,
		} {
			failure := types.WithClaudeError(types.ClaudeError{Type: kind}, status)
			retry := &RetryParam{Ctx: c, RequestPath: "/v1/messages"}
			assert.False(t, retry.RecordChannelFailure(c, failure, 421))
			assert.False(t, CanRetryAfterClaudePrelude(c, failure))
			assert.Empty(t, retry.ExhaustedChannels)
			assert.Empty(t, retry.coordinatedBindings)
		}
		if !prelude {
			unavailable := types.WithClaudeError(types.ClaudeError{Type: "backend_unavailable"}, http.StatusServiceUnavailable)
			retry := &RetryParam{Ctx: c, RequestPath: "/v1/messages"}
			assert.False(t, retry.RecordChannelFailure(c, unavailable, 421))
			assert.False(t, CanRetryAfterClaudePrelude(c, unavailable))
			assert.Empty(t, retry.ExhaustedChannels)
		}
	}
}

func TestConversationStoreOutageHonorsRetryBoundaries(t *testing.T) {
	prev := claudeConversationSubjects
	claudeConversationSubjects = &claudeConversationFederation{channels: map[int]bool{421: true, 422: true}}
	t.Cleanup(func() { claudeConversationSubjects = prev })
	outage := types.WithClaudeError(types.ClaudeError{Type: "conversation_store_unavailable"}, http.StatusServiceUnavailable)
	for _, tc := range []struct {
		name, path, method string
		id                 int
		started, pinned    bool
	}{
		{name: "output already sent", path: "/v1/messages", id: 421, started: true},
		{name: "hard pinned", path: "/v1/messages", id: 421, pinned: true},
		{name: "channel not enrolled", path: "/v1/messages", id: 420},
		{name: "different endpoint", path: "/v1/chat/completions", id: 421},
		{name: "different method", path: "/v1/messages", method: http.MethodGet, id: 421},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(tc.method, tc.path, nil)
			if tc.method == "" {
				c.Request.Method = http.MethodPost
			}
			if tc.started {
				c.Writer.WriteHeaderNow()
			}
			if tc.pinned {
				c.Set("specific_channel_id", tc.id)
			}
			p := &RetryParam{Ctx: c, RequestPath: tc.path}
			p.RecordChannelFailure(c, outage, tc.id)
			assert.False(t, requiresSignedClaudeChannel(c))
			assert.Empty(t, p.ExhaustedChannels)
			assert.Empty(t, p.coordinatedBindings)
			assert.True(t, p.NonCapacityFailure)
		})
	}
}

func TestCheckpointUnavailableBeforeReplyOnOrdinaryMessagesChannel(t *testing.T) {
	previous := claudeConversationSubjects
	claudeConversationSubjects = nil
	t.Cleanup(func() { claudeConversationSubjects = previous })
	for _, tc := range []struct {
		name, path, method, output string
		status                     int
		pinned, skipRetry          bool
		want                       bool
	}{
		{name: "HTTP rejection", want: true},
		{name: "only SSE transport prelude", output: "prelude", want: true},
		{name: "assistant output", output: "output"},
		{name: "pinned channel", pinned: true},
		{name: "explicit no retry", skipRetry: true},
		{name: "different path", path: "/v1/chat/completions"},
		{name: "different method", method: http.MethodGet},
		{name: "different status", status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.path == "" {
				tc.path = "/v1/messages"
			}
			if tc.method == "" {
				tc.method = http.MethodPost
			}
			if tc.status == 0 {
				tc.status = http.StatusServiceUnavailable
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(tc.method, tc.path, nil)
			if tc.pinned {
				c.Set("specific_channel_id", 431)
			}
			switch tc.output {
			case "prelude":
				common.TrackSSEPrelude(c)
				c.Header("Content-Type", "text/event-stream")
				require.NoError(t, common.WriteSSEPrelude(c, ": PING\n\n"))
			case "output":
				_, err := c.Writer.WriteString("assistant output")
				require.NoError(t, err)
			}
			outage := types.WithClaudeError(types.ClaudeError{Type: "checkpoints_disabled"}, tc.status)
			if tc.skipRetry {
				outage = types.WithClaudeError(types.ClaudeError{Type: "checkpoints_disabled"}, tc.status, types.ErrOptionWithSkipRetry())
			}
			p := &RetryParam{Ctx: c, RequestPath: tc.path}
			p.RecordChannelFailure(c, outage, 431)
			assert.Equal(t, tc.want, len(p.ExhaustedChannels) == 1)
			assert.False(t, requiresSignedClaudeChannel(c))
			assert.Empty(t, p.coordinatedBindings)
			assert.True(t, p.NonCapacityFailure)
			if tc.want {
				empty := types.WithClaudeError(types.ClaudeError{
					Type: "no_available_accounts", Message: "No available accounts",
				}, http.StatusServiceUnavailable)
				p.RecordChannelFailure(c, empty, 432)
				assert.Same(t, outage, p.TerminalError)
			}
		})
	}
}

func TestSignedUnusedAttemptsPreserveTheInferenceBudget(t *testing.T) {
	const group, modelName = "team", "claude-unused-turn-fixture"
	db := setupChannelSelectAutoGroupsTest(t)
	for _, id := range []int{741, 742, 743} {
		createChannelSelectAutoGroupsChannel(t, db, id, group, modelName)
	}
	model.InitChannelCache()
	previous := claudeConversationSubjects
	claudeConversationSubjects = &claudeConversationFederation{channels: map[int]bool{741: true, 742: true}}
	t.Cleanup(func() { claudeConversationSubjects = previous })
	for _, tc := range []struct {
		name                                                                                  string
		unsigned, insecure, stale, duplicate, output, unmarked, legacy, incorrectStatus, want bool
		auto, unenrolled, duplicateMode, noEventStream, duplicateSubject, retryDenied         bool
	}{
		{name: "verified", want: true},
		{name: "not an event stream", noEventStream: true},
		{name: "no assertion", unsigned: true},
		{name: "insecure", insecure: true},
		{name: "different attempt", stale: true},
		{name: "other group possible", auto: true},
		{name: "unregistered channel", unenrolled: true},
		{name: "multiple modes", duplicateMode: true},
		{name: "multiple subjects", duplicateSubject: true},
		{name: "upstream declined retry", retryDenied: true},
		{name: "duplicate disposition", duplicate: true},
		{name: "assistant started", output: true},
		{name: "unverified", unmarked: true},
		{name: "no accounting negotiation", legacy: true},
		{name: "other status", incorrectStatus: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			common.TrackSSEPrelude(c)
			if !tc.noEventStream {
				c.Header("Content-Type", "text/event-stream")
			}
			require.NoError(t, common.WriteSSEPrelude(c, ": PING\n\n"))
			require.Equal(t, !tc.noEventStream, common.HasOnlySSEPrelude(c))
			upstream := httptest.NewRequest(http.MethodPost, "https://site.test/v1/messages", nil)
			if !tc.unsigned {
				upstream.Header.Set(claudeConversationSubjectHeader, "signed fixture")
			}
			if !tc.legacy {
				upstream.Header.Set(claudeConversationAccountingModeHeader, claudeConversationAccountingMode)
			}
			if tc.insecure {
				upstream.URL.Scheme = "http"
			}
			if tc.duplicateSubject {
				upstream.Header.Add(claudeConversationSubjectHeader, "other fixture")
			}
			if tc.duplicateMode {
				upstream.Header.Add(claudeConversationAccountingModeHeader, claudeConversationAccountingMode)
			}
			response := &http.Response{StatusCode: http.StatusBadGateway, Request: upstream, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(
				`{"type":"error","error":{"type":"backend_execution_error","message":"fixture"}}`))}
			if tc.retryDenied {
				response.Header.Set("X-Should-Retry", "false")
			}
			if tc.incorrectStatus {
				response.StatusCode = http.StatusServiceUnavailable
			}
			if !tc.unmarked {
				response.Header.Set(claudeConversationAccountingHeader, "retry_exhausted_without_usage")
			}
			if tc.duplicate {
				response.Header.Add(claudeConversationAccountingHeader, "retry_exhausted_without_usage")
			}
			failure := DecodeClaudeHTTPError(c, response, "")
			require.NotNil(t, failure)
			require.Empty(t, response.Header.Values(claudeConversationAccountingHeader))
			if tc.stale {
				failure = types.WithClaudeError(types.ClaudeError{Type: "backend_execution_error"}, http.StatusBadGateway)
			}
			if tc.output {
				_, err := c.Writer.WriteString("event: message_start\n\n")
				require.NoError(t, err)
			}
			retry := &RetryParam{Ctx: c, TokenGroup: group, ModelName: modelName, RequestPath: "/v1/messages"}
			retry.SetRetry(0)
			if tc.auto {
				retry.TokenGroup = "auto"
			}
			channelID := 741
			if tc.unenrolled {
				channelID = 743
			}
			assert.False(t, retry.IsNewClaudeAdmissionRefusal(failure, channelID))
			retry.RecordChannelFailure(c, failure, channelID)
			assert.Equal(t, tc.want, CanRetryAfterClaudePrelude(c, failure))
			if !tc.want {
				assert.Empty(t, retry.ExhaustedChannels)
				return
			}
			require.Equal(t, []int{741}, retry.ExhaustedChannels)
			assert.True(t, retry.NonCapacityFailure)
			retry.IncreaseRetry()
			assert.Equal(t, 1, retry.GetRetry())
			require.True(t, requiresSignedClaudeChannel(c))
			next, _, err := CacheGetRandomSatisfiedChannel(retry)
			require.NoError(t, err)
			require.NotNil(t, next)
			assert.Equal(t, 742, next.Id)
		})
	}
}

func TestSignedStorageAdmissionRetryAfterTransportPrelude(t *testing.T) {
	const group, modelName = "team", "claude-storage-admission-fixture"
	db := setupChannelSelectAutoGroupsTest(t)
	for _, id := range []int{461, 462, 463, 464} {
		createChannelSelectAutoGroupsChannel(t, db, id, group, modelName)
	}
	model.InitChannelCache()
	previous := claudeConversationSubjects
	claudeConversationSubjects = &claudeConversationFederation{channels: map[int]bool{461: true, 462: true, 463: true}}
	t.Cleanup(func() { claudeConversationSubjects = previous })

	for _, tc := range []struct {
		name, disposition, scheme string
		unsigned, stale, output   bool
		stream                    bool
		noPrelude                 bool
		want                      bool
	}{
		{name: "signed admission", disposition: "admission_refused", scheme: "https", want: true},
		{name: "signed admission before any bytes", disposition: "admission_refused", scheme: "https", noPrelude: true, want: true},
		{name: "signed admission after a prelude", disposition: "admission_refused", scheme: "https", stream: true, want: true},
		{name: "unsigned stream error", disposition: "admission_refused", scheme: "https", stream: true, unsigned: true},
		{name: "stream after assistant output", disposition: "admission_refused", scheme: "https", stream: true, output: true},
		{name: "unmarked stream failure", scheme: "https", stream: true},
		{name: "unmarked storage failure", scheme: "https"},
		{name: "unsigned response", disposition: "admission_refused", scheme: "https", unsigned: true},
		{name: "insecure hop", disposition: "admission_refused", scheme: "http"},
		{name: "previous attempt's disposition", disposition: "admission_refused", scheme: "https", stale: true},
		{name: "assistant already started", disposition: "admission_refused", scheme: "https", output: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			common.TrackSSEPrelude(c)
			c.Header("Content-Type", "text/event-stream")
			if !tc.noPrelude {
				require.NoError(t, common.WriteSSEPrelude(c, ": PING\n\n"))
			}
			p := &RetryParam{Ctx: c, TokenGroup: group, ModelName: modelName, RequestPath: "/v1/messages"}
			rateLimited := types.WithClaudeError(types.ClaudeError{Type: "upstream_rate_limit"}, http.StatusTooManyRequests)
			require.Equal(t, !tc.noPrelude, CanRetryAfterClaudePrelude(c, rateLimited))
			p.RecordChannelFailure(c, rateLimited, 461)

			makeResponse := func() *http.Response {
				request := httptest.NewRequest(http.MethodPost, tc.scheme+"://worker.example/v1/messages", nil)
				request.Header.Set(claudeConversationAccountingModeHeader, claudeConversationAccountingMode)
				if !tc.unsigned {
					request.Header.Set(claudeConversationSubjectHeader, "fixture signed outgoing assertion")
				}
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Request:    request,
					Header:     make(http.Header),
					Body: io.NopCloser(strings.NewReader(
						`{"type":"error","error":{"type":"conversation_store_unavailable","message":"The SDK conversation store is temporarily unavailable"}}`)),
				}
			}
			response := makeResponse()
			if tc.disposition != "" && !tc.stream {
				response.Header.Set(claudeConversationAccountingHeader, tc.disposition)
			}
			refusal := RelayErrorHandler(c.Request.Context(), response, false)
			RecordClaudeAdmissionRefusal(c, response, refusal)
			require.Empty(t, response.Header.Values(claudeConversationAccountingHeader))
			if tc.stale {
				refusal = RelayErrorHandler(c.Request.Context(), makeResponse(), false)
			}
			if tc.output {
				_, err := c.Writer.WriteString("event: message_start\n\n")
				require.NoError(t, err)
			}
			if tc.stream && tc.disposition == "admission_refused" {
				response.StatusCode = http.StatusOK
				RecordClaudeStreamAdmissionRefusal(c, response, refusal)
			}
			p.SetRetry(3)
			require.Equal(t, tc.want && !tc.noPrelude, CanRetryAfterClaudePrelude(c, refusal))
			admissionOnly := p.IsNewClaudeAdmissionRefusal(refusal, 462)
			require.Equal(t, tc.want, admissionOnly)
			require.False(t, p.IsNewClaudeAdmissionRefusal(refusal, 464), "unsigned channels cannot extend the budget")
			p.RecordChannelFailure(c, refusal, 462)
			require.False(t, p.IsNewClaudeAdmissionRefusal(refusal, 462), "the same channel may not extend the budget twice")
			if !tc.want {
				require.Equal(t, []int{461}, p.ExhaustedChannels)
				return
			}
			require.Equal(t, []int{461, 462}, p.ExhaustedChannels)
			p.KeepRetryAfterNativeAdmission()
			p.IncreaseRetry()
			require.Equal(t, 3, p.GetRetry())
			require.Equal(t, 4, p.RelayRetryIndex())
			next, _, err := CacheGetRandomSatisfiedChannel(p)
			require.NoError(t, err)
			require.NotNil(t, next)
			require.Equal(t, 463, next.Id)
		})
	}
}

func TestTerminalMessagesErrorKeepsVerifiedAdmissionCauseAcrossOriginFailure(t *testing.T) {
	previous := claudeConversationSubjects
	claudeConversationSubjects = &claudeConversationFederation{channels: map[int]bool{461: true, 462: true}}
	t.Cleanup(func() { claudeConversationSubjects = previous })

	for _, tc := range []struct {
		name                                string
		unsigned, prelude, unverifiedHop    bool
		output, typedFailure, wantAdmission bool
	}{
		{name: "verified before headers", wantAdmission: true},
		{name: "verified after an SSE prelude", prelude: true, wantAdmission: true},
		{name: "later unverified storage error", unverifiedHop: true, wantAdmission: true},
		{name: "unsigned storage error", unsigned: true},
		{name: "after assistant output", output: true},
		{name: "later typed failure", typedFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			common.TrackSSEPrelude(c)
			c.Header("Content-Type", "text/event-stream")
			if tc.prelude {
				require.NoError(t, common.WriteSSEPrelude(c, ": PING\n\n"))
			}
			p := &RetryParam{Ctx: c, RequestPath: "/v1/messages", TokenGroup: "team"}
			hop := httptest.NewRequest(http.MethodPost, "https://worker.example/v1/messages", nil)
			hop.Header.Set(claudeConversationAccountingModeHeader, claudeConversationAccountingMode)
			if !tc.unsigned {
				hop.Header.Set(claudeConversationSubjectHeader, "fixture signed outgoing assertion")
			}
			admission := DecodeClaudeHTTPError(c, &http.Response{
				Request: hop, StatusCode: http.StatusServiceUnavailable,
				Header: http.Header{claudeConversationAccountingHeader: {"admission_refused"}},
				Body: io.NopCloser(strings.NewReader(
					`{"type":"error","error":{"type":"conversation_store_unavailable","message":"The SDK conversation store is temporarily unavailable"}}`)),
			}, "")
			require.Equal(t, !tc.unsigned, hasClaudeAdmissionRefusal(c, admission))
			p.RecordChannelFailure(c, admission, 461)
			if tc.unverifiedHop {
				unverified := DecodeClaudeHTTPError(c, &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Body: io.NopCloser(strings.NewReader(
						`{"type":"error","error":{"type":"conversation_store_unavailable","message":"Another gateway error"}}`)),
				}, "")
				p.RecordChannelFailure(c, unverified, 463)
				require.Same(t, admission, p.TerminalError)
			}
			if tc.output {
				_, err := c.Writer.WriteString("event: message_start\n\n")
				require.NoError(t, err)
			}
			status := 530 // The final hop's tunnel cannot reach its origin.
			body := `{"message":"Tunnel connector unavailable"}`
			if tc.typedFailure {
				status = http.StatusConflict
				body = `{"type":"error","error":{"type":"session_backend_conflict","message":"Conversation binding conflict"}}`
			}
			last := DecodeClaudeHTTPError(c, &http.Response{
				StatusCode: status, Body: io.NopCloser(strings.NewReader(body)),
			}, "")
			p.RecordChannelFailure(c, last, 462)
			if tc.wantAdmission {
				require.Same(t, admission, p.TerminalError)
				require.Equal(t, http.StatusServiceUnavailable, p.TerminalError.StatusCode)
			} else {
				require.Same(t, last, p.TerminalError)
			}
		})
	}
}

func TestExpiredClaudeHopCredentialCanRetryAfterTransportPrelude(t *testing.T) {
	previous := claudeConversationSubjects
	claudeConversationSubjects = &claudeConversationFederation{channels: map[int]bool{461: true, 462: true}}
	t.Cleanup(func() { claudeConversationSubjects = previous })

	const (
		authError    = `{"code":"API_KEY_EXPIRED","message":"API key has expired"}`
		sessionError = `{"type":"error","error":{"type":"api_key_expired","message":"API key has expired"}}`
	)
	for _, tc := range []struct {
		name, body           string
		status               int
		signed, output, want bool
	}{
		{"signed gateway authentication", authError, 403, true, false, true},
		{"signed transactional admission", sessionError, 403, true, false, true},
		{"unsigned message", authError, 403, false, false, false},
		{"unrelated status", authError, 502, true, false, false},
		{"assistant already started", authError, 403, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			common.TrackSSEPrelude(c)
			c.Header("Content-Type", "text/event-stream")
			require.NoError(t, common.WriteSSEPrelude(c, ": PING\n\n"))
			if tc.output {
				_, err := c.Writer.WriteString("event: message_start\n\n")
				require.NoError(t, err)
			}
			hop := httptest.NewRequest(http.MethodPost, "https://worker.example/v1/messages", nil)
			hop.Header.Set(claudeConversationAccountingModeHeader, claudeConversationAccountingMode)
			if tc.signed {
				hop.Header.Set(claudeConversationSubjectHeader, "fixture signed outgoing assertion")
			}
			failure := DecodeClaudeHTTPError(c, &http.Response{
				Request: hop, StatusCode: tc.status,
				Body: io.NopCloser(strings.NewReader(tc.body)),
			}, "")
			require.Equal(t, tc.want, CanRetryAfterClaudePrelude(c, failure))
			p := &RetryParam{Ctx: c, RequestPath: c.Request.URL.Path, TokenGroup: "team"}
			require.Equal(t, tc.want, p.IsNewClaudeAdmissionRefusal(failure, 461))
			require.False(t, p.IsNewClaudeAdmissionRefusal(failure, 463), "the channel must be enrolled")
			p.RecordChannelFailure(c, failure, 461)
			if tc.want {
				require.Equal(t, []int{461}, p.ExhaustedChannels)
				require.True(t, requiresSignedClaudeChannel(c))
			} else {
				require.Empty(t, p.ExhaustedChannels)
			}
		})
	}
}

func TestTerminalMessagesErrorRetainsRateLimitAfterTunnelFailure(t *testing.T) {
	previous := claudeConversationSubjects
	claudeConversationSubjects = &claudeConversationFederation{channels: map[int]bool{461: true, 462: true, 463: true}}
	t.Cleanup(func() { claudeConversationSubjects = previous })

	for _, tc := range []struct {
		name                  string
		path                  string
		prelude, output       bool
		laterTyped, wantLimit bool
	}{
		{name: "before HTTP headers", path: "/v1/messages", wantLimit: true},
		{name: "after only a keepalive", path: "/v1/messages", prelude: true, wantLimit: true},
		{name: "after assistant output", path: "/v1/messages", output: true},
		{name: "later typed error", path: "/v1/messages", laterTyped: true},
		{name: "other API", path: "/v1/chat/completions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, nil)
			common.TrackSSEPrelude(c)
			p := &RetryParam{Ctx: c, RequestPath: tc.path, TokenGroup: "team"}
			decode := func(status int, body string, headers http.Header) *types.NewAPIError {
				return DecodeClaudeHTTPError(c, &http.Response{
					StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body)),
				}, "")
			}

			admission := decode(503, `{"type":"error","error":{"type":"conversation_store_unavailable","message":"Store unavailable"}}`, nil)
			p.RecordChannelFailure(c, admission, 461)
			rate := decode(429, `{"type":"error","error":{"type":"upstream_rate_limit","message":"Upstream rate limit"}}`,
				http.Header{"Retry-After": {"61"}})
			p.RecordChannelFailure(c, rate, 462)
			require.Same(t, rate, p.TerminalError)

			if tc.prelude {
				c.Header("Content-Type", "text/event-stream")
				require.NoError(t, common.WriteSSEPrelude(c, ": PING\n\n"))
				require.True(t, common.HasOnlySSEPrelude(c))
			}
			if tc.output {
				_, err := c.Writer.WriteString("event: message_start\n\n")
				require.NoError(t, err)
			}
			last := decode(530, `{"message":"Tunnel connector unavailable"}`, nil)
			if tc.laterTyped {
				last = decode(409, `{"type":"error","error":{"type":"checkpoint_mismatch","message":"Checkpoint mismatch"}}`, nil)
			}
			p.RecordChannelFailure(c, last, 463)
			if tc.wantLimit {
				require.Same(t, rate, p.TerminalError)
				retryAfter, _ := claudeRetryGuidance(c, p.TerminalError)
				require.NotNil(t, retryAfter)
				require.Equal(t, uint64(61), *retryAfter)
			} else {
				require.Same(t, last, p.TerminalError)
			}
		})
	}
}
