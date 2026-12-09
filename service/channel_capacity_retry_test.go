// sudoapi: Avoid repeating failed attempts within authorized channels.

package service

import (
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

func TestCapacityRetrySelectsRemainingGroupMemberAndReturnsProviderLimit(t *testing.T) {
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
	rate := RelayErrorHandler(c, &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader(
		`{"type":"error","error":{"type":"upstream_rate_limit","message":"rate limited"}}`))}, false)
	p.RecordChannelFailure(c, rate, first.Id)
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
}

func TestCheckpointMismatchTriesOtherAuthorizedChannelsOnce(t *testing.T) {
	for _, test := range []struct {
		name        string
		memoryCache bool
	}{
		{name: "database"},
		{name: "memory_cache", memoryCache: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := setupChannelSelectAutoGroupsTest(t)
			const modelName = "checkpoint-replay-model"
			createChannelSelectAutoGroupsChannel(t, db, 411, "team", modelName)
			createChannelSelectAutoGroupsChannel(t, db, 412, "team", modelName)
			createChannelSelectAutoGroupsChannel(t, db, 413, "other", modelName)
			common.MemoryCacheEnabled = test.memoryCache
			if test.memoryCache {
				model.InitChannelCache()
			}

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			p := &RetryParam{Ctx: c, TokenGroup: "team", ModelName: modelName, RequestPath: "/v1/messages"}
			first, _, err := CacheGetRandomSatisfiedChannel(p)
			require.NoError(t, err)
			require.NotNil(t, first)
			conflict := RelayErrorHandler(c, &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader(
				`{"type":"error","error":{"type":"checkpoint_mismatch","message":"This conversation checkpoint is unavailable"}}`))}, false)
			p.RecordChannelFailure(c, conflict, first.Id)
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
