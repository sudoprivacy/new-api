// sudoapi: Avoid repeating failed attempts within authorized channels.

package service

import (
	"net/http"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

const claudeAdmissionRefusalContext = "claude_conversation_admission_refusal"
const claudeUnusedAttemptsContext = "claude_unused_attempts"
const nativeCapacityRefusalContext = "native_capacity_refusal"
const claudeExpiredHopKey = "api_key_expired"

// RecordClaudeAdmissionRefusal consumes private dispositions from a signed
// gateway. A failed model attempt never earns an admission-only retry.
func RecordClaudeAdmissionRefusal(c *gin.Context, resp *http.Response, err *types.NewAPIError) {
	values := resp.Header.Values(claudeConversationAccountingHeader)
	resp.Header.Del(claudeConversationAccountingHeader)
	if !isAuthenticatedClaudeHop(resp) || resp.Request.Header.Get(claudeConversationAccountingModeHeader) != claudeConversationAccountingMode {
		return
	}
	if len(values) == 1 && values[0] == "retry_exhausted_without_usage" && resp.StatusCode == http.StatusBadGateway {
		recordClaudeUnusedAttempts(c, resp, err)
	}
	storeRefused := len(values) == 1 && values[0] == "admission_refused" &&
		resp.StatusCode == http.StatusServiceUnavailable && isClaudeConversationStoreUnavailable(err)
	keyExpired := resp.StatusCode == http.StatusForbidden && isClaudeExpiredHopKey(err)
	if storeRefused || keyExpired {
		c.Set(claudeAdmissionRefusalContext, err)
	}
}

// RecordClaudeStreamAdmissionRefusal binds the private error to this attempt.
// A keepalive can commit HTTP headers before the upstream admits the turn.
func RecordClaudeStreamAdmissionRefusal(c *gin.Context, resp *http.Response, err *types.NewAPIError) {
	if AcceptsClaudeAccountingEvents(resp) && isClaudeConversationStoreUnavailable(err) &&
		(!c.Writer.Written() || common.HasOnlySSEPrelude(c)) {
		c.Set(claudeAdmissionRefusalContext, err)
	}
}

// RecordClaudeStreamUnusedAttempts binds the proof to this exact error.
// Only the signed, negotiated stream may carry private accounting events.
func RecordClaudeStreamUnusedAttempts(c *gin.Context, resp *http.Response, err *types.NewAPIError) {
	if AcceptsClaudeAccountingEvents(resp) && len(resp.Header.Values(claudeConversationAccountingHeader)) == 0 {
		recordClaudeUnusedAttempts(c, resp, err)
	}
}

// Both transports must agree on the authenticated request, response
// boundary and retry policy. Never infer this disposition from a 502.
func recordClaudeUnusedAttempts(c *gin.Context, resp *http.Response, err *types.NewAPIError) {
	if !isClaudeExecutionFailure(err) || (c.Writer.Written() && !common.HasOnlySSEPrelude(c)) ||
		len(resp.Request.Header.Values(claudeConversationSubjectHeader)) != 1 ||
		len(resp.Request.Header.Values(claudeConversationAccountingModeHeader)) != 1 {
		return
	}
	if hints := resp.Header.Values("X-Should-Retry"); len(hints) > 1 || (len(hints) == 1 && hints[0] != "true") {
		return
	}
	c.Set(claudeUnusedAttemptsContext, err)
}

func isClaudeExecutionFailure(err *types.NewAPIError) bool {
	return err != nil && err.StatusCode == http.StatusBadGateway && err.ToClaudeError().Type == "backend_execution_error"
}

func hasClaudeAdmissionRefusal(c *gin.Context, err *types.NewAPIError) bool {
	refusal, _ := c.Get(claudeAdmissionRefusalContext)
	return (isClaudeConversationStoreUnavailable(err) || isClaudeExpiredHopKey(err)) && refusal == err
}

func isClaudeExpiredHopKey(err *types.NewAPIError) bool {
	return err != nil && err.StatusCode == http.StatusForbidden && err.ToClaudeError().Type == claudeExpiredHopKey
}

// IsNewClaudeAdmissionRefusal preserves an inference attempt only when the
// next attempt will exclude this hop in the same explicit group.
func (p *RetryParam) IsNewClaudeAdmissionRefusal(failure *types.NewAPIError, channelID int) bool {
	c := p.Ctx
	if c.Request == nil || c.Request.Method != http.MethodPost || p.RequestPath != "/v1/messages" ||
		p.TokenGroup == "" || p.TokenGroup == "auto" || channelID <= 0 ||
		slices.Contains(p.ExhaustedChannels, channelID) {
		return false
	}
	if hasClaudeAdmissionRefusal(c, failure) &&
		(!c.Writer.Written() || common.HasOnlySSEPrelude(c)) &&
		claudeConversationSubjects.applies(c.Request.Method, p.RequestPath, channelID, c.GetBool(claudeHeaderSessionContext)) {
		return true
	}
	// Older native gateways can report exact capacity refusals without a subtype.
	return managedNativeCapacityScope(c, failure, channelID) != "" ||
		(legacyNativeCapacityScope(failure, p.ModelName) != "" && managedNativeCapacityOrigin(c, channelID) != "")
}

// RecordChannelFailure keeps the public failure separate from each attempt's
// audit and the evidence required by the reset coordinator. The return
// value allows a header-only session rejected before admission to try a signed channel.
func (p *RetryParam) RecordChannelFailure(c *gin.Context, err *types.NewAPIError, channelID int) bool {
	uncommitted := !c.Writer.Written()
	beforeOutput := uncommitted || common.HasOnlySSEPrelude(c)
	nativeScope := ""
	if beforeOutput {
		nativeScope = managedNativeCapacityScope(c, err, channelID)
	}
	if nativeScope != "" && p.RequestPath == "/v1/messages" {
		c.Set(nativeCapacityRefusalContext, err)
	}
	admission := nativeScope != nativeModelScope && isNativeAdmissionFailure(err)
	capabilityRefusal := uncommitted && isChannelCapabilityRefusal(p.RequestPath, err)
	messagesRequest := p.RequestPath == "/v1/messages"
	originHTTPFailure := messagesRequest && err != nil &&
		err.GetErrorCode() == types.ErrorCodeBadResponseStatusCode && err.StatusCode >= http.StatusInternalServerError
	// A fallback origin can be unavailable before answering with a Messages
	// error. Keep an authenticated checkpoint admission failure as the public
	// cause, while leaving the latest attempt's status and retry rules intact.
	keepVerifiedAdmission := messagesRequest && beforeOutput && hasClaudeAdmissionRefusal(c, p.TerminalError) &&
		(originHTTPFailure || (isClaudeConversationStoreUnavailable(err) && !hasClaudeAdmissionRefusal(c, err)))
	keepTerminal := isChannelCapacity429(p.TerminalError) || isClaudeCheckpointRejection(p.TerminalError) ||
		isClaudeCheckpointsDisabled(c, p.TerminalError) ||
		isClaudeSDKHopFailure(p.RequestPath, p.TerminalError) ||
		isChannelCapabilityRefusal(p.RequestPath, p.TerminalError) ||
		(requiresSignedClaudeChannel(c) && isClaudeConversationStoreUnavailable(p.TerminalError))
	// Keep an actionable capacity refusal and its retry guidance when a later
	// tunnel failure contributes no Claude error before any assistant output.
	keepRateLimit := originHTTPFailure && beforeOutput && requiresSignedClaudeChannel(c) &&
		isChannelCapacity429(p.TerminalError)
	preferPrevious := keepVerifiedAdmission || keepRateLimit || (keepTerminal && (admission || capabilityRefusal || nativeScope != ""))
	if !preferPrevious || types.IsSkipRetryError(err) {
		p.TerminalError = err
	}
	_, pinned := c.Get("specific_channel_id")
	if channelID <= 0 || types.IsSkipRetryError(err) || pinned || ShouldSkipRetryAfterChannelAffinityFailure(c) {
		p.NonCapacityFailure = true
		return false
	}

	// A committed response and a provider limit cannot authorize a reset.
	preludeRetry := CanRetryAfterClaudePrelude(c, err)
	preAdmission := admission && uncommitted
	if !preAdmission {
		p.NonCapacityFailure = true
	}
	// A different channel may still have the checkpoint. Avoid repeating a
	// failed rebuild on the same channel within this request.
	checkpointConflict := uncommitted && isClaudeCheckpointRejection(err)
	// Spend the existing retry budget on other eligible channels after an origin error.
	originFailure := uncommitted && originHTTPFailure && operation_setting.ShouldRetryByStatusCode(err.StatusCode)
	headerOnly := c.GetBool(claudeHeaderSessionContext)
	enrolled := (uncommitted || preludeRetry) && c.Request != nil &&
		claudeConversationSubjects.applies(c.Request.Method, p.RequestPath, channelID, headerOnly)
	// The proof authorizes only a different signed channel in the same
	// explicit group. It cannot open up the auto-group fallback path.
	if preludeRetry && isClaudeExecutionFailure(err) && (!enrolled || p.TokenGroup == "" || p.TokenGroup == "auto") {
		c.Set(claudeUnusedAttemptsContext, nil)
		p.NonCapacityFailure = true
		return false
	}
	// An unenrolled first hop may discard the caller's explicit session ID.
	retrySignedSession := uncommitted && headerOnly && !enrolled && claudeConversationSubjects != nil &&
		c.Request != nil && c.Request.Method == http.MethodPost && p.RequestPath == "/v1/messages" &&
		err != nil && err.StatusCode == http.StatusBadRequest && err.ToClaudeError().Type == "session_id_required"
	if retrySignedSession {
		ids := claudeCallerSessionIDs(c.Request.Header)
		retrySignedSession = len(ids) == 1 && strings.TrimSpace(ids[0]) != ""
	}
	// Keep one signed checkpoint identity for this request's remaining hops.
	if enrolled || retrySignedSession {
		requireSignedClaudeChannel(c, headerOnly)
	}
	storeOutage := enrolled && isClaudeConversationStoreUnavailable(err)
	checkpointUnavailable := beforeOutput && isClaudeCheckpointsDisabled(c, err)
	sdkHopFailure := (uncommitted || preludeRetry) && isClaudeSDKHopFailure(p.RequestPath, err)
	expiredHopKey := beforeOutput && messagesRequest && isClaudeExpiredHopKey(err) && hasClaudeAdmissionRefusal(c, err)
	if !admission && !isChannelCapacity429(err) && !checkpointConflict && !storeOutage &&
		!checkpointUnavailable && !originFailure && !retrySignedSession && !sdkHopFailure && !capabilityRefusal &&
		!expiredHopKey && nativeScope == "" {
		return false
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
	return retrySignedSession
}

// These errors describe the selected SDK hop. When the ordinary relay policy
// allows a retry, use another eligible channel for this request.
func isClaudeSDKHopFailure(path string, err *types.NewAPIError) bool {
	if path != "/v1/messages" || err == nil {
		return false
	}
	if isClaudeSDKAccountRefusal(err) {
		return true
	}
	return (err.ToClaudeError().Type == "backend_control_unavailable" && err.StatusCode == http.StatusServiceUnavailable) ||
		isClaudeExecutionFailure(err)
}

func isChannelCapacity429(err *types.NewAPIError) bool {
	if err == nil || err.StatusCode != http.StatusTooManyRequests {
		return false
	}
	switch err.ToClaudeError().Type {
	case "upstream_rate_limit", "rate_limit_error", "backend_busy",
		"gateway_concurrency_limit", "gateway_queue_full":
		return true
	default:
		return false
	}
}

// CanRetryAfterClaudePrelude permits explicit pre-output rejections within the
// existing SSE response. The caller still applies ordinary retry policy.
func CanRetryAfterClaudePrelude(c *gin.Context, err *types.NewAPIError) bool {
	if !common.HasOnlySSEPrelude(c) {
		return false
	}
	if isClaudeExecutionFailure(err) {
		failure, _ := c.Get(claudeUnusedAttemptsContext)
		return failure == err && c.Request != nil && c.Request.Method == http.MethodPost &&
			c.Request.URL.Path == "/v1/messages"
	}
	if isClaudeConversationStoreUnavailable(err) {
		return hasClaudeAdmissionRefusal(c, err) && requiresSignedClaudeChannel(c)
	}
	if isClaudeExpiredHopKey(err) {
		return hasClaudeAdmissionRefusal(c, err)
	}
	nativeRefusal, _ := c.Get(nativeCapacityRefusalContext)
	return (err != nil && nativeRefusal == err) || isChannelCapacity429(err) || isNativeAdmissionFailure(err) ||
		isClaudeCheckpointsDisabled(c, err) || (c.Request != nil && c.Request.Method == http.MethodPost &&
		c.Request.URL.Path == "/v1/messages" && isClaudeSDKAccountRefusal(err))
}

func isClaudeSDKAccountRefusal(err *types.NewAPIError) bool {
	if err == nil {
		return false
	}
	switch err.ToClaudeError().Type {
	case "upstream_access_denied":
		return err.StatusCode == http.StatusForbidden
	case "backend_unavailable":
		return err.StatusCode == http.StatusServiceUnavailable
	default:
		return false
	}
}

func isClaudeCheckpointRejection(err *types.NewAPIError) bool {
	if err == nil || err.StatusCode != http.StatusConflict {
		return false
	}
	switch err.ToClaudeError().Type {
	case "checkpoint_mismatch", "unknown_session":
		return true
	default:
		return false
	}
}

func isClaudeConversationStoreUnavailable(err *types.NewAPIError) bool {
	return err != nil && err.StatusCode == http.StatusServiceUnavailable && err.ToClaudeError().Type == "conversation_store_unavailable"
}

func isClaudeCheckpointsDisabled(c *gin.Context, err *types.NewAPIError) bool {
	return err != nil && err.StatusCode == http.StatusServiceUnavailable && c.Request != nil &&
		c.Request.Method == http.MethodPost && c.Request.URL.Path == "/v1/messages" &&
		err.ToClaudeError().Type == "checkpoints_disabled"
}

// A channel can reject a model or capability while staying available for
// other requests. Keep the exclusion within the current request.
func isChannelCapabilityRefusal(path string, err *types.NewAPIError) bool {
	if err == nil || (path != "/v1/messages" && path != "/v1/chat/completions") {
		return false
	}
	switch err.GetErrorCode() {
	case "backend_capability_unavailable":
		return err.StatusCode == http.StatusServiceUnavailable
	case types.ErrorCodeModelNotFound:
		return err.StatusCode == http.StatusNotFound || err.StatusCode == http.StatusServiceUnavailable
	default:
		return false
	}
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
