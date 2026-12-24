// sudoapi: Convert Claude Messages for OpenAI Responses.

package claude

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

func writeClaudeResponsesEvents(c *gin.Context, events []relayconvert.ChatToResponsesStreamEvent) *types.NewAPIError {
	for _, event := range events {
		data, err := common.Marshal(event.Payload)
		if err != nil {
			return types.NewError(err, types.ErrorCodeJsonMarshalFailed, types.ErrOptionWithSkipRetry())
		}
		if err := helper.ResponseChunkData(c, dto.ResponsesStreamResponse{Type: event.Type}, string(data)); err != nil {
			return downstreamWriteError(err)
		}
	}
	return nil
}
