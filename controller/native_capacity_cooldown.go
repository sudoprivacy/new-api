// sudoapi: Cool down confirmed native capacity failures on real traffic.

package controller

import (
	"net/http"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// Verified admission refusals can advance to another eligible channel without
// spending an inference retry. Ordinary retry and response boundaries still apply.
func retryAfterRelayFailure(c *gin.Context, p *service.RetryParam, failure *types.NewAPIError, channelID int) bool {
	admissionOnly := common.RetryTimes > 0 && p.IsNewClaudeAdmissionRefusal(failure, channelID)
	retrySignedSession := p.RecordChannelFailure(c, failure, channelID)
	remaining := common.RetryTimes - p.GetRetry()
	if admissionOnly {
		remaining = max(remaining, 1)
	}
	if !shouldRetry(c, failure, remaining, retrySignedSession) {
		return false
	}
	if admissionOnly {
		p.KeepRetryAfterNativeAdmission()
	}
	return true
}

// Start with the channel chosen through ordinary affinity and access checks.
// A cooldown may narrow that choice to the same resolved group and path.
func channelWithNativeCapacity(c *gin.Context, info *relaycommon.RelayInfo, p *service.RetryParam) (*model.Channel, *service.NativeCapacityAttempt, *types.NewAPIError) {
	channel, err := getChannel(c, info, p)
	if err != nil {
		return nil, nil, err
	}
	preludeRetry := service.CanRetryAfterClaudePrelude(c, info.LastError)
	skipped := slices.Clone(p.ExhaustedChannels)
	for {
		attempt, allowed := service.BeginNativeCapacityAttempt(c, p.ModelName)
		if allowed {
			return channel, attempt, nil
		}
		p.NonCapacityFailure = true // Cached evidence cannot authorize spending a reset.
		_, pinned := c.Get("specific_channel_id")
		if pinned || service.ShouldSkipRetryAfterChannelAffinityFailure(c) ||
			(c.Writer.Written() && !preludeRetry) {
			break
		}
		skipped = append(skipped, channel.Id)
		group := p.TokenGroup
		if group == "auto" {
			group = common.GetContextKeyString(c, constant.ContextKeyAutoGroup)
		}
		if group == "" {
			break
		}
		next, pickErr := p.PickChannel(group, 0, skipped)
		if pickErr != nil || next == nil || slices.Contains(skipped, next.Id) {
			break
		}
		if wireErr := middleware.SetupContextForSelectedChannel(c, next, info.OriginModelName); wireErr != nil {
			return nil, nil, wireErr
		}
		channel = next
	}
	// Skipping a cooling channel made no new upstream attempt. Match
	// getChannel on exhaustion so the relay can select the terminal error
	// and preserve its retry guidance using the original error identity.
	if preludeRetry || (len(p.ExhaustedChannels) > 0 && info.LastError != nil) {
		return nil, nil, info.LastError
	}
	return nil, nil, types.WithClaudeError(types.ClaudeError{Type: "native_capacity_cooldown", Message: "No channel with available capacity in the selected group."}, http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry())
}
