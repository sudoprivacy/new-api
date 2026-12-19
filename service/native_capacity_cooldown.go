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
    elseif op == tostring(i) and (ours or redis.call('EXISTS', k) == 0) then
        local delay = math.min(300000, 2*tonumber(redis.call('HGET', k, 'delay') or '15000'))
        redis.call('HSET', k, 'delay', delay, 'until', now+delay, 'owner', '')
        redis.call('PERSIST', k)
    elseif ours and op == 'success' then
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

// Opt in only known native origins. Scope always includes the actual native
// credential. Two private accounts on the same host cannot poison each other.
func BeginNativeCapacityAttempt(c *gin.Context, model string) (*NativeCapacityAttempt, bool) {
	origin := strings.TrimRight(common.GetContextKeyString(c, constant.ContextKeyChannelBaseUrl), "/")
	key := common.GetContextKeyString(c, constant.ContextKeyChannelKey)
	if !common.RedisEnabled || common.RDB == nil || key == "" || model == "" || !strings.HasPrefix(origin, "https://") ||
		c.GetInt("channel_type") != constant.ChannelTypeAnthropic ||
		!nativeCapacityOriginAllowed(c.GetInt("channel_id"), origin) {
		return nil, true
	}
	switch c.Request.URL.Path {
	case "/v1/messages", "/v1/chat/completions", "/v1/responses":
	default:
		return nil, true
	}
	prefix := "native-capacity:{" + resetChannelBinding(origin, key) + "}:"
	attempt := &NativeCapacityAttempt{keys: []string{prefix + "pool", prefix + "model:" + resetChannelBinding(strconv.Itoa(c.GetInt("channel_id")), model)}, id: uuid.NewString(), model: model}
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

func nativeCapacityScope(failure *types.NewAPIError, model string) string {
	if !isNativeAdmissionFailure(failure) {
		return ""
	}
	switch failure.ToClaudeError().Message {
	case "No available accounts: no schedulable capacity":
		return "1"
	case "No available accounts: no available accounts supporting model: " + model:
		return "2"
	}
	return ""
}

// IsNewManagedClaudeCapacityRefusal is limited to the native scheduler's
// exact failure forms. Every skipped charge must exhaust a new channel in
// the same explicit group. Cross-group retry uses its own counter semantics.
func (p *RetryParam) IsNewManagedClaudeCapacityRefusal(failure *types.NewAPIError, channelID int) bool {
	c := p.Ctx
	if c.Request == nil || c.Request.Method != http.MethodPost || p.RequestPath != "/v1/messages" ||
		p.TokenGroup == "" || p.TokenGroup == "auto" || channelID <= 0 ||
		c.GetInt("channel_type") != constant.ChannelTypeAnthropic || slices.Contains(p.ExhaustedChannels, channelID) ||
		nativeCapacityScope(failure, p.ModelName) == "" {
		return false
	}
	origin := strings.TrimRight(common.GetContextKeyString(c, constant.ContextKeyChannelBaseUrl), "/")
	return strings.HasPrefix(origin, "https://") && nativeCapacityOriginAllowed(channelID, origin)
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
		op = nativeCapacityScope(failure, a.model)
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
