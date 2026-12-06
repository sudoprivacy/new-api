// sudoapi: Fail over explicit pre-inference capacity failures within authorized channels.

package service

import (
	"net/http"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// RecordChannelFailure keeps the public failure separate from each attempt's
// audit and the evidence required by the reset coordinator.
func (p *RetryParam) RecordChannelFailure(c *gin.Context, err *types.NewAPIError, channelID int) {
	modelUnavailable := IsNativeModelUnavailable(c, err)
	admission := !modelUnavailable && isNativeAdmissionFailure(err)
	if !admission || !isProviderRateLimit(p.TerminalError) || types.IsSkipRetryError(err) {
		p.TerminalError = err
	}
	_, pinned := c.Get("specific_channel_id")
	if channelID <= 0 || types.IsSkipRetryError(err) || pinned || ShouldSkipRetryAfterChannelAffinityFailure(c) {
		p.NonCapacityFailure = true
		return
	}

	// A committed response and a provider limit cannot authorize a reset.
	preAdmission := admission && !c.Writer.Written()
	if !preAdmission {
		p.NonCapacityFailure = true
	}
	if !admission && !isProviderRateLimit(err) && !modelUnavailable {
		return
	}
	// Within this request, do not resend to a channel that just refused it.
	if !slices.Contains(p.ExhaustedChannels, channelID) {
		p.ExhaustedChannels = append(p.ExhaustedChannels, channelID)
	}
	if preAdmission {
		if p.coordinatedBindings == nil {
			p.coordinatedBindings = make(map[int]string)
		}
		p.coordinatedBindings[channelID] = resetChannelBinding(
			common.GetContextKeyString(c, constant.ContextKeyChannelBaseUrl),
			common.GetContextKeyString(c, constant.ContextKeyChannelKey),
		)
		ClearCurrentChannelAffinityCache(c)
	}
}

func isProviderRateLimit(err *types.NewAPIError) bool {
	return err != nil && err.StatusCode == http.StatusTooManyRequests && err.ToClaudeError().Type == "upstream_rate_limit"
}

func isNativeAdmissionFailure(err *types.NewAPIError) bool {
	if err == nil || err.StatusCode != http.StatusServiceUnavailable {
		return false
	}
	var kind, message string
	switch upstream := err.RelayError.(type) {
	case types.ClaudeError:
		kind, message = upstream.Type, upstream.Message
	case types.OpenAIError:
		kind, message = upstream.Type, upstream.Message
	default:
		return false
	}
	return (kind == "api_error" || kind == "no_available_accounts") &&
		(message == "No available accounts" || strings.HasPrefix(message, "No available accounts: "))
}
