// sudoapi: Reject Claude streams without an upstream message before billing.

package claude

import (
	"net/http"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// BeforeFirstMessageError records failures before a Claude message has started,
// including failures while waiting for upstream HTTP headers.
func BeforeFirstMessageError(c *gin.Context, reason relaycommon.StreamEndReason) *types.NewAPIError {
	if reason != relaycommon.StreamEndReasonNone {
		c.Set("claude_before_first_message_reason", string(reason))
	}
	// Preserve the first observed transport outcome. No receipt or safe retry exists here.
	status, kind, message := http.StatusBadGateway, "upstream_stream_interrupted", "The upstream stream was interrupted before message_start."
	switch reason {
	case relaycommon.StreamEndReasonClientGone:
		status, kind, message = 499, "client_disconnected", "The downstream connection closed before message_start."
	case relaycommon.StreamEndReasonTimeout:
		status, kind, message = http.StatusGatewayTimeout, "upstream_stream_timeout", "The upstream stream timed out before message_start."
	case relaycommon.StreamEndReasonScannerErr:
		kind, message = "upstream_stream_read_error", "Reading the upstream stream failed before message_start."
	case relaycommon.StreamEndReasonEOF:
		kind, message = string(types.ErrorCodeEmptyResponse), "The upstream stream reached EOF before message_start."
	case relaycommon.StreamEndReasonDone:
		kind, message = string(types.ErrorCodeEmptyResponse), "The upstream stream finished before message_start."
	}
	return types.WithClaudeError(types.ClaudeError{Type: kind, Message: message}, status, types.ErrOptionWithSkipRetry())
}

func incompleteClaudeStreamError(c *gin.Context, stream *relaycommon.StreamStatus) *types.NewAPIError {
	status, kind, message := http.StatusBadGateway, "upstream_stream_interrupted", "The upstream Claude stream ended before message_stop."
	if c.Request.Context().Err() != nil || stream.EndReason == relaycommon.StreamEndReasonClientGone {
		status, kind, message = 499, "client_disconnected", "The client disconnected before the response completed."
	} else if stream.EndReason == relaycommon.StreamEndReasonTimeout {
		status, kind, message = http.StatusGatewayTimeout, "upstream_stream_timeout", "The upstream Claude stream timed out before message_stop."
	}
	stream.RecordError(message)
	return types.WithClaudeError(types.ClaudeError{Type: kind, Message: message}, status, types.ErrOptionWithSkipRetry())
}

func finalizeClaudeStreamUsage(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo) {
	usage := claudeInfo.Usage
	usage.UsageSemantic = dto.BillingUsageSemanticAnthropic
	if usage.CommittedReply {
		*usage = dto.Usage{CommittedReply: true, UsageSemantic: dto.BillingUsageSemanticAnthropic}
		return
	}
	if usage.Partial && usage.BillingUsage != nil {
		// A partial provider receipt is still authoritative for the counters it supplied.
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		return
	}
	if usage.CompletionTokens == 0 || !claudeInfo.Done {
		fallback := service.ResponseText2Usage(c, claudeInfo.ResponseText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		if usage.CompletionTokens == 0 || (!claudeInfo.Done && fallback.CompletionTokens > usage.CompletionTokens) {
			usage.CompletionTokens = fallback.CompletionTokens
		}
		if usage.PromptTokens == 0 {
			usage.PromptTokens = fallback.PromptTokens
		}
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	if usage.BillingUsage == nil {
		usage.BillingUsage = dto.NewClaudeMessagesBillingUsage(buildMessageDeltaPatchUsage(nil, claudeInfo))
		if usage.BillingUsage != nil {
			usage.BillingUsage.Estimated = true
		}
	}
}
