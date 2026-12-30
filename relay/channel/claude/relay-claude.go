package claude

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func stopReasonClaude2OpenAI(reason string) string {
	return relayconvert.StopReasonClaudeToOpenAI(reason)
}

func maybeMarkClaudeRefusal(c *gin.Context, stopReason string) {
	if c == nil {
		return
	}
	if strings.EqualFold(stopReason, "refusal") {
		common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "claude_stop_reason=refusal")
	}
}

func StreamResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.ChatCompletionsStreamResponse {
	return relayconvert.StreamResponseClaude2OpenAI(claudeResponse)
}

func ResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.OpenAITextResponse {
	return relayconvert.ResponseClaude2OpenAI(claudeResponse)
}

type ClaudeResponseInfo = relayconvert.ClaudeResponseInfo

func cacheCreationTokensForOpenAIUsage(usage *dto.Usage) int {
	if usage == nil {
		return 0
	}
	openAIUsage := relayconvert.UsageFromClaudeUsage(usage)
	if openAIUsage == nil {
		return 0
	}
	return openAIUsage.PromptTokens - usage.PromptTokens - usage.PromptTokensDetails.CachedTokens
}

func buildOpenAIStyleUsageFromClaudeUsage(usage *dto.Usage) dto.Usage {
	mapped := relayconvert.UsageFromClaudeUsage(usage)
	if mapped == nil {
		return dto.Usage{}
	}
	return *mapped
}

func buildMessageDeltaPatchUsage(claudeResponse *dto.ClaudeResponse, claudeInfo *ClaudeResponseInfo) *dto.ClaudeUsage {
	return relayconvert.BuildMessageDeltaPatchUsage(claudeResponse, claudeInfo)
}

func shouldSkipClaudeMessageDeltaUsagePatch(info *relaycommon.RelayInfo) bool {
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled {
		return true
	}
	if info == nil {
		return false
	}
	return info.ChannelSetting.PassThroughBodyEnabled
}

func patchClaudeMessageDeltaUsageData(data string, usage *dto.ClaudeUsage) string {
	return relayconvert.PatchClaudeMessageDeltaUsageData(data, usage)
}

func FormatClaudeResponseInfo(claudeResponse *dto.ClaudeResponse, oaiResponse *dto.ChatCompletionsStreamResponse, claudeInfo *ClaudeResponseInfo) bool {
	return relayconvert.FormatClaudeResponseInfo(claudeResponse, oaiResponse, claudeInfo)
}

func HandleStreamResponseData(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, data string) *types.NewAPIError {
	var frame dto.ClaudeResponse
	if err := decodeClaudeStreamFrame(data, &frame); err != nil {
		return err
	}
	return handleStreamFrame(c, info, claudeInfo, data, &frame, nil)
}

func decodeClaudeStreamFrame(data string, frame *dto.ClaudeResponse) *types.NewAPIError {
	if err := common.UnmarshalJsonStr(data, frame); err != nil {
		common.SysLog("error unmarshalling stream response: " + err.Error())
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	return nil
}

// sudoapi: Use the decoded event for both forwarding and accounting.
func handleStreamFrame(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, data string, frame *dto.ClaudeResponse, responses *relayconvert.ChatToResponsesStreamState) *types.NewAPIError {
	if failure := claudeResponseError(frame, nil); failure != nil {
		return failure
	}
	if frame.StopReason != "" {
		maybeMarkClaudeRefusal(c, frame.StopReason)
	}
	if frame.Delta != nil && frame.Delta.StopReason != nil {
		maybeMarkClaudeRefusal(c, *frame.Delta.StopReason)
	}
	if info.RelayFormat == types.RelayFormatClaude {
		FormatClaudeResponseInfo(frame, nil, claudeInfo)

		if frame.Type == "message_start" {
			// message_start, 获取usage
			if frame.Message != nil {
				info.UpstreamModelName = frame.Message.Model
			}
		} else if frame.Type == "message_delta" {
			// 确保 message_delta 的 usage 包含完整的 input_tokens 和 cache 相关字段
			// 解决 AWS Bedrock 等上游返回的 message_delta 缺少这些字段的问题
			if !shouldSkipClaudeMessageDeltaUsagePatch(info) {
				data = patchClaudeMessageDeltaUsageData(data, buildMessageDeltaPatchUsage(frame, claudeInfo))
			}
		}
		countClaudeStreamBillableTools(c, info, frame)
		if err := helper.ClaudeChunkData(c, *frame, data); err != nil {
			return downstreamWriteError(err)
		}
	} else if info.RelayFormat == types.RelayFormatOpenAI || responses != nil {
		response := StreamResponseClaude2OpenAI(frame)

		if !FormatClaudeResponseInfo(frame, response, claudeInfo) {
			return nil
		}

		countClaudeStreamBillableTools(c, info, frame)

		// sudoapi: Convert Claude Messages for OpenAI Responses.
		if responses != nil {
			events, err := relayconvert.ChatCompletionsStreamChunkToResponsesEvents(response, responses)
			if err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody, types.ErrOptionWithSkipRetry())
			}
			return writeClaudeResponsesEvents(c, events)
		}
		if err := helper.ObjectData(c, response); err != nil {
			return downstreamWriteError(err)
		}
	}
	return nil
}

func countClaudeStreamBillableTools(c *gin.Context, info *relaycommon.RelayInfo, claudeResponse *dto.ClaudeResponse) {
	if claudeResponse == nil {
		return
	}
	if claudeResponse.Type == "content_block_start" &&
		claudeResponse.ContentBlock != nil &&
		claudeResponse.ContentBlock.Type == "tool_use" {
		info.CountBillableToolCall(dto.BuildInCallToolUse, claudeResponse.ContentBlock.Name)
	}
	if claudeResponse.Type == "message_delta" &&
		claudeResponse.Usage != nil &&
		claudeResponse.Usage.ServerToolUse != nil &&
		claudeResponse.Usage.ServerToolUse.WebSearchRequests > 0 {
		c.Set("claude_web_search_requests", claudeResponse.Usage.ServerToolUse.WebSearchRequests)
	}
}

func HandleStreamFinalResponse(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo) *types.NewAPIError {
	finalizeClaudeStreamUsage(c, info, claudeInfo)

	if info.RelayFormat == types.RelayFormatOpenAI {
		if info.ShouldIncludeUsage {
			openAIUsage := buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)

			// sudoapi: Quota in chat completions usage for sudowork.
			if channel.IsSudoworkRequest(c) {
				openAIUsage.Quota = service.CalculateTextQuota(c, info, &openAIUsage)
			}

			response := helper.GenerateFinalUsageResponse(claudeInfo.ResponseId, claudeInfo.Created, info.UpstreamModelName, openAIUsage)
			err := helper.ObjectData(c, response)
			if err != nil {
				return downstreamWriteError(err)
			}
		}
		if err := helper.StringData(c, "[DONE]"); err != nil {
			return downstreamWriteError(err)
		}
	}
	return nil
}

func ClaudeStreamHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	claudeInfo := &ClaudeResponseInfo{
		ResponseId:   helper.GetResponseID(c),
		Created:      common.GetTimestamp(),
		Model:        info.UpstreamModelName,
		ResponseText: strings.Builder{},
		Usage:        &dto.Usage{CommittedReply: service.TakeClaudeCommittedReply(resp)},
	}
	// sudoapi: Convert Claude Messages for OpenAI Responses.
	var responses *relayconvert.ChatToResponsesStreamState
	if info.RelayFormat == types.RelayFormatOpenAIResponses {
		responses = relayconvert.NewChatToResponsesStreamState("", "")
	}
	var err *types.NewAPIError
	var messageStarted, messageStopped, inputReported, outputReported, terminalUsageReported bool
	// sudoapi: Measure Claude response timing from model content.
	helper.StreamScannerWithResponseFilter(c, resp, info, claudeFrameHasModelContent, func(data string, sr *helper.StreamResult) {
		var frame dto.ClaudeResponse
		if err = decodeClaudeStreamFrame(data, &frame); err != nil {
			sr.Stop(err)
			return
		}
		if frame.Type == service.ClaudeCommittedReplyEvent {
			if messageStarted || claudeInfo.Usage.CommittedReply || !service.AcceptsClaudeAccountingEvents(resp) ||
				(c.Writer.Written() && !common.HasOnlySSEPrelude(c)) {
				err = types.NewError(errors.New("invalid private Claude accounting event"), types.ErrorCodeBadResponseBody, types.ErrOptionWithSkipRetry())
				sr.Stop(err)
				return
			}
			claudeInfo.Usage.CommittedReply = true
			return
		}
		err = handleStreamFrame(c, info, claudeInfo, data, &frame, responses)
		// Upstream usage in this very frame remains valid if its downstream write fails.
		if err != nil && !isStreamDeliveryFailure(err) {
			if !messageStarted && !claudeInfo.Usage.CommittedReply && frame.Type == "error" {
				if gjson.Get(data, "sudoapi_admission_refused").Type == gjson.True {
					service.RecordClaudeStreamAdmissionRefusal(c, resp, err)
				} else if gjson.Get(data, "sudoapi_retry_exhausted_without_usage").Type == gjson.True {
					service.RecordClaudeStreamUnusedAttempts(c, resp, err)
				}
			}
			sr.Stop(err)
			return
		}
		if frame.Type == "message_start" && frame.Message != nil {
			messageStarted = true
			inputReported = gjson.Get(data, "message.usage.input_tokens").Type == gjson.Number
		}
		if messageStarted && frame.Type == "message_delta" && frame.Usage != nil {
			inputReported = inputReported || gjson.Get(data, "usage.input_tokens").Type == gjson.Number
			if gjson.Get(data, "usage.output_tokens").Type == gjson.Number {
				outputReported = true
				if frame.Delta != nil && frame.Delta.StopReason != nil && *frame.Delta.StopReason != "" {
					terminalUsageReported = true
				}
			}
		}
		if messageStarted && frame.Type == "message_stop" {
			messageStopped = true
		}
		if err != nil {
			sr.Stop(err)
		} else if messageStopped {
			sr.Done()
		}
	})
	if err != nil && (!isStreamDeliveryFailure(err) || !messageStarted) {
		if messageStarted || claudeInfo.Usage.CommittedReply {
			types.ErrOptionWithSkipRetry()(err)
		}
		return nil, err
	}
	if !messageStarted {
		reason := relaycommon.StreamEndReasonNone
		var cause error
		if info.StreamStatus != nil {
			reason = info.StreamStatus.EndReason
			cause = info.StreamStatus.EndError
		}
		return nil, BeforeFirstMessageError(c, reason, cause)
	}

	// A provider can deliver its final counters and stop_reason before the transport
	// loses message_stop. Preserve the complete receipt alongside the delivery error.
	claudeInfo.Usage.Partial = !inputReported || !(terminalUsageReported || (messageStopped && outputReported))
	if err != nil {
		finalizeClaudeStreamUsage(c, info, claudeInfo)
		return claudeInfo.Usage, err
	}
	if !messageStopped {
		failure := incompleteClaudeStreamError(c, info.StreamStatus)
		finalizeClaudeStreamUsage(c, info, claudeInfo)
		return claudeInfo.Usage, failure
	}
	failure := HandleStreamFinalResponse(c, info, claudeInfo)
	// sudoapi: Convert Claude Messages for OpenAI Responses.
	if failure == nil && responses != nil {
		usage := buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)
		responses.Usage = relayconvert.UsageFromChatUsage(&usage)
		failure = writeClaudeResponsesEvents(c, relayconvert.FinalizeChatCompletionsStreamToResponses(responses))
	}
	if failure != nil {
		info.StreamStatus.RecordError(failure.Error())
	}
	return claudeInfo.Usage, failure
}

func HandleClaudeResponseData(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, httpResp *http.Response, data []byte) *types.NewAPIError {
	var claudeResponse dto.ClaudeResponse
	err := common.Unmarshal(data, &claudeResponse)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if failure := claudeResponseError(&claudeResponse, httpResp); failure != nil {
		return failure
	}
	maybeMarkClaudeRefusal(c, claudeResponse.StopReason)
	if claudeInfo.Usage == nil {
		claudeInfo.Usage = &dto.Usage{}
	}
	if service.TakeClaudeCommittedReply(httpResp) {
		*claudeInfo.Usage = dto.Usage{CommittedReply: true, UsageSemantic: dto.BillingUsageSemanticAnthropic}
	} else if claudeResponse.Usage != nil {
		claudeInfo.Usage.PromptTokens = claudeResponse.Usage.InputTokens
		claudeInfo.Usage.CompletionTokens = claudeResponse.Usage.OutputTokens
		claudeInfo.Usage.TotalTokens = claudeResponse.Usage.InputTokens + claudeResponse.Usage.OutputTokens
		claudeInfo.Usage.UsageSemantic = "anthropic"
		claudeInfo.Usage.BillingUsage = dto.NewClaudeMessagesBillingUsage(claudeResponse.Usage)
		claudeInfo.Usage.PromptTokensDetails.CachedTokens = claudeResponse.Usage.CacheReadInputTokens
		claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens = claudeResponse.Usage.CacheCreationInputTokens
		claudeInfo.Usage.ClaudeCacheCreation5mTokens = claudeResponse.Usage.GetCacheCreation5mTokens()
		claudeInfo.Usage.ClaudeCacheCreation1hTokens = claudeResponse.Usage.GetCacheCreation1hTokens()
	}
	var responseData []byte
	switch info.RelayFormat {
	case types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses:
		openaiResponse := ResponseClaude2OpenAI(&claudeResponse)
		openaiResponse.Usage = buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)

		// sudoapi: Quota in chat completions usage for sudowork.
		if info.RelayFormat == types.RelayFormatOpenAI && channel.IsSudoworkRequest(c) {
			openaiResponse.Usage.Quota = service.CalculateTextQuota(c, info, &openaiResponse.Usage)
		}

		var reply any = openaiResponse
		// sudoapi: Convert Claude Messages for OpenAI Responses.
		if info.RelayFormat == types.RelayFormatOpenAIResponses {
			result, err := relayconvert.ConvertResponse(c, info, types.RelayFormatOpenAIResponses, openaiResponse)
			if err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody)
			}
			reply = result.Value
		}
		responseData, err = common.Marshal(reply)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	case types.RelayFormatClaude:
		responseData = data
	}

	if claudeResponse.Usage != nil && claudeResponse.Usage.ServerToolUse != nil && claudeResponse.Usage.ServerToolUse.WebSearchRequests > 0 {
		c.Set("claude_web_search_requests", claudeResponse.Usage.ServerToolUse.WebSearchRequests)
	}

	for _, block := range claudeResponse.Content {
		if block.Type == "tool_use" {
			info.CountBillableToolCall(dto.BuildInCallToolUse, block.Name)
		}
	}

	service.IOCopyBytesGracefully(c, httpResp, responseData)
	return nil
}

func ClaudeHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	claudeInfo := &ClaudeResponseInfo{
		ResponseId:   helper.GetResponseID(c),
		Created:      common.GetTimestamp(),
		Model:        info.UpstreamModelName,
		ResponseText: strings.Builder{},
		Usage:        &dto.Usage{},
	}
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	logger.LogDebug(c, "responseBody: %s", responseBody)
	handleErr := HandleClaudeResponseData(c, info, claudeInfo, resp, responseBody)
	if handleErr != nil {
		return nil, handleErr
	}
	return claudeInfo.Usage, nil
}
