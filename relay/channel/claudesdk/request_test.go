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

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
)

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

func TestClaudeSDKMessagesWithoutIDKeepRequestsIndependent(t *testing.T) {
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
	turn := func(key string, continuation bool) {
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
		assert.Empty(t, id)
		if key == "busy" {
			defer resp.Body.Close()
			require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			return
		}
		_, failure := a.DoResponse(c, resp, info)
		if key == "interrupted" {
			require.NotNil(t, failure)
		} else {
			require.Nil(t, failure)
		}
		return
	}
	turn("ok", false)
	turn("ok", false)
	turn("ok", true)
	turn("busy", false)
	turn("interrupted", false)
	turn("stream", false)
	turn("ok", true)
	assert.Empty(t, cache.Keys())
}
