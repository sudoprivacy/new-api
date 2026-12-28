// sudoapi: Keep Claude affinity identifiers out of durable diagnostics.

package service

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/samber/hot"
)

// A log row can open the existing admin stats dialog without storing a
// reusable user fingerprint. References never go to Redis or the upstream.
const affinityStatsRefPrefix = "req-"

var affinityStatsRefs = sync.OnceValue(func() *hot.HotCache[string, ChannelAffinityStatsContext] {
	capacity := 100_000
	if s := operation_setting.GetChannelAffinitySetting(); s != nil && s.MaxEntries > 0 {
		capacity = min(capacity, s.MaxEntries)
	}
	return hot.NewHotCache[string, ChannelAffinityStatsContext](hot.LRU, capacity).
		WithTTL(time.Hour).WithJanitor().Build()
})

// Both success and error receipts pass through this boundary. Keep routing
// and usage accounting on the original context, including after retries.
func affinityAdminFields(c *gin.Context, info map[string]any) map[string]any {
	path, _ := info["request_path"].(string)
	source, _ := info["key_path"].(string)
	if source != "metadata.user_id" && !strings.Contains(path+"/", "/v1/messages/") {
		return info
	}

	out := make(map[string]any, len(info))
	for _, field := range []string{
		"reason", "rule_name", "using_group", "selected_group", "model",
		"request_path", "channel_id", "key_source", "key_key", "key_path", "override_template",
	} {
		if value, ok := info[field]; ok {
			out[field] = value
		}
	}
	stats, ok := GetChannelAffinityStatsContext(c)
	if ok && info["key_fp"] == stats.KeyFingerprint && info["rule_name"] == stats.RuleName && info["using_group"] == stats.UsingGroup {
		ref := affinityStatsRefPrefix + common.GetUUID()
		ttl := time.Duration(min(stats.TTLSeconds, 3600)) * time.Second
		affinityStatsRefs().SetWithTTL(ref, stats, ttl)
		out["key_fp"] = ref
	}
	return out
}

// Resolve only for the original group and rule. A missing or expired
// reference behaves like a stats cache miss. Historical keys still work.
func affinityStatsLookupKey(rule, group, key string) string {
	if strings.HasPrefix(key, affinityStatsRefPrefix) {
		stats, found, err := affinityStatsRefs().Get(key)
		if err != nil || !found || stats.RuleName != rule || stats.UsingGroup != group {
			return ""
		}
		key = stats.KeyFingerprint
	}
	return channelAffinityUsageCacheEntryKey(rule, group, key)
}

// Cache keys and even backend error strings can contain the full caller ID.
func affinityCacheFailure(operation string, err error) string {
	return fmt.Sprintf("channel affinity cache %s failed: err=%T", operation, err)
}
