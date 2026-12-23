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

	relaycommon "github.com/QuantumNous/new-api/relay/common"
)

func TestClaudeSDKExplicitSessionAndContent(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Request.Header.Set("X-Session-ID", "alternate")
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
