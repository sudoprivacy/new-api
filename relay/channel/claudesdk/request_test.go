// sudoapi: Claude SDK channel compatibility.

package claudesdk

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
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

func TestClaudeSDKAliasesMemoryTools(t *testing.T) {
	data, restore, err := aliasToolNames([]byte(`{
        "tools":[{"name":"memory_search"},{"name":"other"}],
        "tool_choice":{"type":"tool","name":"memory_search"},
        "messages":[
            {"role":"assistant","content":[{"type":"tool_use","name":"memory_search","input":{"name":"memory_search","value":9007199254740993}}]},
            {"role":"user","content":[{"type":"tool_result","content":[{"type":"tool_reference","tool_name":"memory_search"}]}]}
        ]
    }`))
	require.NoError(t, err)
	assert.Equal(t, "memory_search_claude", gjson.GetBytes(data, "tools.0.name").String())
	assert.Equal(t, "other", gjson.GetBytes(data, "tools.1.name").String())
	assert.Equal(t, "memory_search_claude", gjson.GetBytes(data, "tool_choice.name").String())
	assert.Equal(t, "memory_search_claude", gjson.GetBytes(data, "messages.0.content.0.name").String())
	assert.Equal(t, `{"name":"memory_search","value":9007199254740993}`, gjson.GetBytes(data, "messages.0.content.0.input").Raw)
	assert.Equal(t, "memory_search_claude", gjson.GetBytes(data, "messages.1.content.0.content.0.tool_name").String())
	// Only tools declared by this request are restored.
	assert.Equal(t, map[string]string{"memory_search_claude": "memory_search"}, restore)

	for _, tc := range []struct {
		name   string
		stream bool
		body   string
		want   string
	}{
		{
			name: "json",
			body: `{"content":[{"type":"text","text":"memory_search_claude"},{"type":"tool_use","name":"memory_search_claude"},{"type":"tool_search_tool_result","content":{"tool_references":[{"type":"tool_reference","tool_name":"memory_search_claude"}]}}]}`,
			want: `{"content":[{"type":"text","text":"memory_search_claude"},{"type":"tool_use","name":"memory_search"},{"type":"tool_search_tool_result","content":{"tool_references":[{"type":"tool_reference","tool_name":"memory_search"}]}}]}`,
		},
		{
			name:   "stream tool search",
			stream: true,
			body:   "data: {\"content_block\":{\"type\":\"tool_search_tool_result\",\"content\":{\"tool_references\":[{\"type\":\"tool_reference\",\"tool_name\":\"memory_search_claude\"}]}}}\n",
			want:   "data: {\"content_block\":{\"type\":\"tool_search_tool_result\",\"content\":{\"tool_references\":[{\"type\":\"tool_reference\",\"tool_name\":\"memory_search\"}]}}}\n",
		},
		{
			name:   "stream",
			stream: true,
			body:   "event: content_block_start\ndata: {\"content_block\":{\"type\":\"tool_use\",\"name\":\"memory_search_claude\"}}\n\n",
			want:   "event: content_block_start\ndata: {\"content_block\":{\"type\":\"tool_use\",\"name\":\"memory_search\"}}\n\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := restoreToolNames(io.NopCloser(strings.NewReader(tc.body)), tc.stream, restore)
			require.NoError(t, err)
			defer body.Close()
			got, err := io.ReadAll(body)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))
		})
	}
}
