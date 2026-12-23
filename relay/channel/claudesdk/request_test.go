// sudoapi: Claude SDK channel compatibility.

package claudesdk

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
)

func TestClaudeSDKExplicitSessionAndContent(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Request.Header.Set("X-Conversation-ID", "alternate")
	const input = `{
        "metadata":{"user_id":"{\"device_id\":\"device\",\"session_id\":\"session\"}","label":"client"},
        "system":"original",
        "thinking":{"type":"disabled"},
        "messages":[{"role":"user","content":"start"},{"role":"assistant","content":[{"type":"tool_use","input":{"value":9007199254740993}}]}]
    }`
	data, err := prepareMessages(c, &relaycommon.RelayInfo{}, strings.NewReader(input))
	require.NoError(t, err)
	assert.JSONEq(t, input, string(data))
	assert.Equal(t, "9007199254740993", gjson.GetBytes(data, "messages.1.content.0.input.value").Raw)
}

func TestClaudeSDKRejectsSystemOnly(t *testing.T) {
	_, err := prepareMessages(nil, nil, strings.NewReader(`{"messages":[{"role":"system","content":"only instructions"}]}`))
	require.ErrorContains(t, err, "non-system")
}

func TestClaudeSDKFilterBeta(t *testing.T) {
	adaptor := &Adaptor{}
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{HeadersOverride: map[string]any{"Anthropic-Beta": "{client_header:Anthropic-Beta}"}}}
	header := http.Header{}
	header.Add("Anthropic-Beta", "other")
	adaptor.FinalizeRequestHeader(header, info)
	assert.NotContains(t, header, "Anthropic-Beta")
	header.Add("Anthropic-Beta", " advanced-tool-use-2025-11-20 , other")
	header.Add("Anthropic-Beta", "claude-code-20250219,advanced-tool-use-2025-11-20")
	adaptor.FinalizeRequestHeader(header, info)
	assert.Equal(t, []string{"advanced-tool-use-2025-11-20,claude-code-20250219"}, header.Values("Anthropic-Beta"))
}

func TestClaudeSDKRejectsAmbiguousCallerBeforeDispatch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ids      []string
		metadata string
	}{
		{"conflict", []string{"other"}, `{"user_id":"17359b35-cccc-4444-bbbb-161616161616"}`},
		{"duplicate", []string{"one", "two"}, ""},
		{"empty header", []string{" "}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			for _, id := range tc.ids {
				c.Request.Header.Add("X-Session-ID", id)
			}
			info := &relaycommon.RelayInfo{Request: &dto.ClaudeRequest{Metadata: []byte(tc.metadata)}, ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeClaudeSDK}}
			// An override that removed the body metadata must not mask a conflict.
			_, err := (&Adaptor{}).DoRequest(c, info, strings.NewReader(`{"messages":[{"role":"user","content":"hello"}]}`))
			var failure *types.NewAPIError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, http.StatusBadRequest, failure.StatusCode)
			assert.Equal(t, "session_id_required", failure.ToClaudeError().Type)
			assert.True(t, types.IsSkipRetryError(failure))
		})
	}
}

func TestClaudeSDKOnlySuccessfulRepliesBindOpening(t *testing.T) {
	cache := miniredis.RunT(t)
	previous, enabled := common.RDB, common.RedisEnabled
	timeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	common.RDB = redis.NewClient(&redis.Options{Addr: cache.Addr()})
	common.RedisEnabled = true
	t.Cleanup(func() {
		_ = common.RDB.Close()
		common.RDB, common.RedisEnabled = previous, enabled
		constant.StreamingTimeout = timeout
	})
	service.InitHttpClient()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Api-Key") {
		case "busy":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "stream", "interrupted":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + `{"type":"message_start","message":{"id":"msg_sdk","model":"claude-sonnet-4-6","usage":{"input_tokens":2}}}` + "\n\n"))
			if r.Header.Get("X-Api-Key") == "stream" {
				_, _ = w.Write([]byte("data: " + `{"type":"message_stop"}` + "\n\n"))
			}
		default:
			_, _ = w.Write([]byte(`{"id":"msg_sdk","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`))
		}
	}))
	defer upstream.Close()
	turn := func(key string, continuation bool) string {
		t.Helper()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		c.Set("channel_type", constant.ChannelTypeClaudeSDK)
		info := &relaycommon.RelayInfo{UserId: 7, TokenId: 9, RelayFormat: types.RelayFormatClaude, IsStream: key == "stream" || key == "interrupted",
			ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeClaudeSDK, ChannelId: 1, ApiKey: key, ChannelBaseUrl: upstream.URL}}
		history := ""
		if continuation {
			history = `,{"role":"assistant","content":"OK"},{"role":"user","content":"continue"}`
		}
		body := `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}` + history + `]}`
		a := &Adaptor{}
		out, err := a.DoRequest(c, info, strings.NewReader(body))
		require.NoError(t, err)
		resp := out.(*http.Response)
		id := resp.Request.Header.Get("X-Session-ID")
		require.NotEmpty(t, id)
		if key == "busy" {
			defer resp.Body.Close()
			require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			return id
		}
		_, failure := a.DoResponse(c, resp, info)
		if key == "interrupted" {
			require.NotNil(t, failure)
		} else {
			require.Nil(t, failure)
		}
		return id
	}
	first := turn("ok", false)
	assert.NotEqual(t, first, turn("busy", false))
	assert.Equal(t, first, turn("ok", true))
	assert.NotEqual(t, first, turn("interrupted", false))
	assert.Equal(t, first, turn("ok", true))
	fresh := turn("stream", false)
	assert.NotEqual(t, first, fresh)
	assert.Equal(t, fresh, turn("ok", true))
}
