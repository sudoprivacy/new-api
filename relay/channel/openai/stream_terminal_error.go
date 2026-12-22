// sudoapi: Report native OpenAI streams without a protocol terminal event.

package openai

import (
	"fmt"
	"net/http"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

type responsesTerminalKind uint8

const (
	responsesNotTerminal responsesTerminalKind = iota
	responsesFinished
	responsesFailed
)

func responsesTerminalEvent(kind string) responsesTerminalKind {
	switch kind {
	case "response.completed", "response.done", "response.incomplete":
		return responsesFinished
	case "response.failed", "response.error", "response.cancelled", "response.canceled", "error":
		return responsesFailed
	default:
		return responsesNotTerminal
	}
}

func missingResponsesStreamTerminal(c *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage) (*dto.Usage, *types.NewAPIError) {
	failure := missingStreamTerminalError(c, info.StreamStatus, "Responses", "a terminal event")
	if usage == nil || (usage.TotalTokens == 0 && !hasResponsesToolUsage(info.ResponsesUsageInfo)) {
		return nil, failure
	}
	usage.Partial = true
	return usage, failure
}

func missingStreamTerminalError(c *gin.Context, status *relaycommon.StreamStatus, protocol, expectedTerminal string) *types.NewAPIError {
	code, kind := http.StatusBadGateway, "upstream_stream_interrupted"
	message := fmt.Sprintf("The upstream %s stream ended before %s.", protocol, expectedTerminal)
	switch {
	case c.Request.Context().Err() != nil || status.EndReason == relaycommon.StreamEndReasonClientGone:
		code, kind = 499, "client_disconnected"
		message = fmt.Sprintf("The client disconnected before the %s response completed.", protocol)
	case status.EndReason == relaycommon.StreamEndReasonTimeout:
		code, kind = http.StatusGatewayTimeout, "upstream_stream_timeout"
		message = fmt.Sprintf("The upstream %s stream timed out before %s.", protocol, expectedTerminal)
	}
	status.RecordError(message)
	return types.WithOpenAIError(types.OpenAIError{Type: kind, Code: kind, Message: message}, code, types.ErrOptionWithSkipRetry())
}

func hasResponsesToolUsage(info *relaycommon.ResponsesUsageInfo) bool {
	if info == nil {
		return false
	}
	for _, tool := range info.BuiltInTools {
		if tool != nil && tool.CallCount > 0 {
			return true
		}
	}
	return false
}
