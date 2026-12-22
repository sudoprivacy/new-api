// sudoapi: Cool down confirmed native capacity failures on real traffic.

package service

import (
	"context"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
)

const (
	nativePoolScope  = "1"
	nativeModelScope = "2"
)

// Both keys share a Redis cluster slot. Redis' TIME keeps replica clocks out
// of the decision. A quiet pool stays gated until a successful real trial.
// Only the trial lease expires. PERSIST upgrades gates written with an old TTL.
var nativeCapacityState = redis.NewScript(`
local tm = redis.call('TIME')
local now = tonumber(tm[1])*1000 + math.floor(tonumber(tm[2])/1000)
local op, owner = ARGV[1], ARGV[2]
if op == 'admit' then
    local trial = false
    for _, k in ipairs(KEYS) do
        local deadline = redis.call('HGET', k, 'until')
        if deadline then
            if tonumber(deadline) > now then return 0 end
            trial = true
        end
    end
    if trial then
        for _, k in ipairs(KEYS) do
            if redis.call('HEXISTS', k, 'until') == 1 then
                redis.call('HSET', k, 'owner', owner, 'until', now+30000)
                redis.call('PERSIST', k)
            end
        end
        return 2
    end
    return 1
end
for i, k in ipairs(KEYS) do
    local held = redis.call('HGET', k, 'owner')
    local ours = held == owner
    if op == 'renew' and ours then
        redis.call('HSET', k, 'until', now+30000)
        redis.call('PERSIST', k)
    elseif (op == tostring(i) or (i == 2 and op == 'legacy-model')) and (ours or redis.call('EXISTS', k) == 0) then
        local delay = math.min(300000, 2*tonumber(redis.call('HGET', k, 'delay') or '15000'))
        redis.call('HSET', k, 'delay', delay, 'until', now+delay, 'owner', '')
        redis.call('PERSIST', k)
    elseif ours and (op == 'success' or (i == 1 and op == '2')) then
        -- A model-only refusal proves that the native pool has recovered.
        redis.call('DEL', k)
    elseif ours and op ~= 'renew' then
        redis.call('HSET', k, 'owner', '', 'until', now+30000)
    end
end
return 1
`)

type NativeCapacityAttempt struct {
	keys  []string
	id    string
	trial bool
	stop  chan struct{}
	model string
}

// The production release mounts Ladder's reviewed routing policy. Load its immutable
// ID/origin pairs once per release, keeping file I/O off the request path.
var configuredCapacityOrigins = sync.OnceValue(func() map[int]string {
	f, err := os.Open(os.Getenv("REQUIRED_CHANNEL_POLICY_FILE"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var policy struct {
		Routes []struct {
			IDs    []int  `json:"channel_ids"`
			Origin string `json:"base_url"`
		} `json:"upstream_routes"`
	}
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 || common.Unmarshal(data, &policy) != nil {
		return nil
	}
	origins := make(map[int]string)
	for _, route := range policy.Routes {
		for _, id := range route.IDs {
			origins[id] = strings.TrimRight(route.Origin, "/")
		}
	}
	return origins
})

func nativeCapacityOriginAllowed(id int, origin string) bool {
	if override, ok := os.LookupEnv("SUDOAPI_CAPACITY_COOLDOWN_ORIGINS"); ok {
		return slices.Contains(strings.Fields(override), origin)
	}
	return configuredCapacityOrigins()[id] == origin
}

func managedNativeCapacityOrigin(c *gin.Context, channelID int) string {
	origin := strings.TrimRight(common.GetContextKeyString(c, constant.ContextKeyChannelBaseUrl), "/")
	if channelID <= 0 || c.GetInt("channel_type") != constant.ChannelTypeAnthropic ||
		!strings.HasPrefix(origin, "https://") || !nativeCapacityOriginAllowed(channelID, origin) {
		return ""
	}
	return origin
}

func nativeCapacityRoute(c *gin.Context) bool {
	if c.Request == nil || c.Request.Method != http.MethodPost {
		return false
	}
	switch c.Request.URL.Path {
	case "/v1/messages", "/v1/chat/completions", "/v1/responses":
		return true
	default:
		return false
	}
}

func managedNativeCapacityScope(c *gin.Context, failure *types.NewAPIError, channelID int) string {
	scope := nativeCapacityScope(failure)
	if scope == "" || !nativeCapacityRoute(c) || managedNativeCapacityOrigin(c, channelID) == "" ||
		common.GetContextKeyString(c, constant.ContextKeyChannelKey) == "" {
		return ""
	}
	return scope
}

// Opt in only known native origins. Scope always includes the actual native
// credential. Two private accounts on the same host cannot poison each other.
func BeginNativeCapacityAttempt(c *gin.Context, model string) (*NativeCapacityAttempt, bool) {
	if !common.RedisEnabled || common.RDB == nil || model == "" || !nativeCapacityRoute(c) {
		return nil, true
	}
	channelID := c.GetInt("channel_id")
	origin := managedNativeCapacityOrigin(c, channelID)
	key := common.GetContextKeyString(c, constant.ContextKeyChannelKey)
	if origin == "" || key == "" {
		return nil, true
	}
	prefix := "native-capacity:{" + resetChannelBinding(origin, key) + "}:"
	attempt := &NativeCapacityAttempt{keys: []string{prefix + "pool", prefix + "model:" + resetChannelBinding(strconv.Itoa(channelID), model)}, id: uuid.NewString(), model: model}
	state, err := attempt.run(c.Request.Context(), "admit")
	if err != nil {
		// The native scheduler remains authoritative on a cache outage.
		return nil, true
	}
	if state == 0 {
		return nil, false
	}
	if state == 2 {
		attempt.trial = true
		attempt.stop = make(chan struct{})
		go attempt.keepLease(c.Request.Context())
	}
	return attempt, true
}

func (a *NativeCapacityAttempt) run(parent context.Context, op string) (int, error) {
	ctx, cancel := context.WithTimeout(parent, 350*time.Millisecond)
	defer cancel()
	return nativeCapacityState.Run(ctx, common.RDB, a.keys, op, a.id).Int()
}

func (a *NativeCapacityAttempt) keepLease(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-a.stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = a.run(ctx, "renew")
		}
	}
}

// SudoAPI emits these codes only before upstream dispatch for the selected pool.
func nativeCapacityScope(failure *types.NewAPIError) string {
	if failure == nil {
		return ""
	}
	upstream, ok := failure.RelayError.(types.OpenAIError)
	if !ok {
		return ""
	}
	switch failure.GetErrorCode() {
	case "native_pool_empty":
		if failure.StatusCode == http.StatusServiceUnavailable && upstream.Type == "api_error" {
			return nativePoolScope
		}
	case "native_model_unavailable":
		if (failure.StatusCode == http.StatusNotFound && upstream.Type == "model_not_found") ||
			(failure.StatusCode == http.StatusServiceUnavailable && upstream.Type == "api_error") {
			return nativeModelScope
		}
	}
	return ""
}

// Earlier gateways also report exact capacity refusals after SSE progress.
func legacyNativeCapacityScope(failure *types.NewAPIError, model string) string {
	if !isNativeAdmissionFailure(failure) {
		return ""
	}
	switch failure.ToClaudeError().Message {
	case "No available accounts: no schedulable capacity":
		return nativePoolScope
	case "No available accounts: no available accounts supporting model: " + model:
		return nativeModelScope
	}
	return ""
}

// A recoverable capacity refusal gates attempts instead of disabling the channel.
func ShouldDisableRelayChannel(c *gin.Context, failure *types.NewAPIError) bool {
	return ShouldDisableChannel(failure) && managedNativeCapacityScope(c, failure, c.GetInt("channel_id")) == ""
}

// IsNewManagedClaudeCapacityRefusal is limited to the native scheduler's
// exact failure forms. Every skipped charge must exhaust a new channel in
// the same explicit group. Cross-group retry uses its own counter semantics.
func (p *RetryParam) IsNewManagedClaudeCapacityRefusal(failure *types.NewAPIError, channelID int) bool {
	c := p.Ctx
	if c.Request == nil || c.Request.Method != http.MethodPost || p.RequestPath != "/v1/messages" ||
		p.TokenGroup == "" || p.TokenGroup == "auto" || channelID <= 0 ||
		slices.Contains(p.ExhaustedChannels, channelID) {
		return false
	}
	if managedNativeCapacityScope(c, failure, channelID) != "" {
		return true
	}
	// Keep the retry budget compatible with gateways still on the older response contract.
	return legacyNativeCapacityScope(failure, p.ModelName) != "" && managedNativeCapacityOrigin(c, channelID) != ""
}

// Finish is called once for each acquired attempt, including local errors
// before dispatch. Only explicit pre-admission capacity evidence opens a gate.
// Response headers and transport-only SSE writes do not start a model reply.
func (a *NativeCapacityAttempt) Finish(failure *types.NewAPIError, replyStarted, dispatched bool) {
	if a == nil {
		return
	}
	if a.trial {
		close(a.stop)
	}
	op := ""
	if dispatched && !replyStarted && !types.IsSkipRetryError(failure) {
		op = nativeCapacityScope(failure)
		if op == "" {
			op = legacyNativeCapacityScope(failure, a.model)
			if op == nativeModelScope {
				op = "legacy-model"
			}
		}
	}
	if op == "" && a.trial {
		op = "release"
		if dispatched && failure == nil {
			op = "success"
		}
	}
	if op != "" {
		_, _ = a.run(context.Background(), op)
	}
}
