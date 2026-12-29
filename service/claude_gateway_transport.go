// sudoapi: Keep the Claude gateway hop alive until the first application write.

package service

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"golang.org/x/net/http/httpguts"
)

type ClaudeGatewayOffer string

const (
	bufferedProgress      ClaudeGatewayOffer = "buffered-v1"
	streamProgress        ClaudeGatewayOffer = "sse-v1"
	gatewayProgressHeader                    = "X-Sudoapi-Response-Transport"
	gatewayProgressType                      = "application/x-sudoapi-buffered-response"
)

var claudeProgressChannels map[int]bool

// Transport enrollment has no bearing on session grants or billing trust.
func InitClaudeGatewayTransport() error {
	channels, err := parseClaudeConversationChannels(os.Getenv("SUDOAPI_BUFFERED_MESSAGES_CHANNELS"))
	if err != nil {
		return errors.New("SUDOAPI_BUFFERED_MESSAGES_CHANNELS requires positive channel IDs")
	}
	claudeProgressChannels = channels
	return nil
}

// OfferClaudeGatewayProgress runs after request passthrough and channel overrides.
// A caller cannot opt unrelated destinations into this hop-local protocol.
func OfferClaudeGatewayProgress(req *http.Request, channelID, channelType int, messages, stream bool) ClaudeGatewayOffer {
	for k := range req.Header {
		if strings.EqualFold(k, gatewayProgressHeader) {
			delete(req.Header, k)
		}
	}
	if !messages || !claudeProgressChannels[channelID] ||
		(channelType != constant.ChannelTypeClaudeSDK && channelType != constant.ChannelTypeAnthropic) ||
		req.Method != http.MethodPost || req.URL.Scheme != "https" || !strings.HasSuffix(req.URL.Path, "/v1/messages") {
		return ""
	}
	offer := bufferedProgress
	if stream {
		offer = streamProgress
	}
	req.Header.Set(gatewayProgressHeader, string(offer))
	return offer
}

type claudeGatewayBody struct {
	*bufio.Reader
	io.Closer
	offer ClaudeGatewayOffer
}

// ClaudeGatewayCompleted reports whether the gateway committed a final
// success before body decoding. Losing the body cannot make replay safe.
func ClaudeGatewayCompleted(resp *http.Response) bool {
	if resp == nil || resp.StatusCode != http.StatusOK {
		return false
	}
	// A streaming 200 can be just an SSE ping before admission. The stream
	// parser owns its retry decision until an actual message has started.
	body, framed := resp.Body.(*claudeGatewayBody)
	return framed && body.offer == bufferedProgress
}

// ReadClaudeGatewayResponse restores status and end-to-end headers before
// channel billing, retry classification and Messages decoding see the reply.
// Ordinary replies (including from an older gateway) pass through unchanged.
func ReadClaudeGatewayResponse(resp *http.Response, offered ClaudeGatewayOffer) error {
	if !strings.EqualFold(strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]), gatewayProgressType) {
		return nil
	}
	fail := func() error {
		_ = resp.Body.Close()
		return types.NewErrorWithStatusCode(errors.New("incomplete Claude gateway response"), types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
	}
	if (offered != bufferedProgress && offered != streamProgress) || resp.StatusCode != http.StatusOK || len(resp.Header.Values("Content-Type")) != 1 {
		return fail()
	}
	reader := bufio.NewReaderSize(resp.Body, 16*1024)
	// Bound framing even if the peer has no deadline. At a 25s interval the
	// progress budget exceeds seven hours.
	for range 1024 {
		line, err := reader.ReadSlice('\n')
		if err != nil {
			return fail()
		}
		if bytes.Equal(line, []byte("{\"type\":\"progress\"}\n")) {
			continue
		}
		var frame struct {
			Type    string      `json:"type"`
			Status  int         `json:"status"`
			Headers http.Header `json:"headers"`
		}
		if err := common.Unmarshal(line, &frame); err != nil || frame.Type != "response" || frame.Headers == nil ||
			(frame.Status != http.StatusOK && (frame.Status < 400 || frame.Status >= 600)) {
			return fail()
		}
		for name, values := range frame.Headers {
			switch name {
			case "Content-Type", "X-Request-Id", "X-Client-Request-Id", "X-Oneapi-Request-Id", "Retry-After", "X-Should-Retry", "X-Sudoapi-Accounting-Source":
			default:
				return fail()
			}
			if len(values) != 1 || !httpguts.ValidHeaderFieldValue(values[0]) {
				return fail()
			}
		}
		want := "application/json"
		if offered == streamProgress && frame.Status == http.StatusOK {
			want = "text/event-stream"
		}
		if !strings.EqualFold(strings.TrimSpace(strings.SplitN(frame.Headers.Get("Content-Type"), ";", 2)[0]), want) {
			return fail()
		}
		resp.StatusCode = frame.Status
		resp.Status = strconv.Itoa(frame.Status) + " " + http.StatusText(frame.Status)
		resp.Header = frame.Headers
		resp.ContentLength = -1
		resp.Body = &claudeGatewayBody{reader, resp.Body, offered}
		return nil
	}
	return fail()
}
