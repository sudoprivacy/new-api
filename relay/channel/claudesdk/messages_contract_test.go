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

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
)

func TestClaudeSDKPreservesMessagesCapabilityPairs(t *testing.T) {
	const body = `{
		"model":"claude-opus-5-5",
		"max_tokens":4096,
		"temperature":0.5,
		"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},
		"tools":[{"name":"op","input_schema":{"type":"object","properties":{"number":{"const":9007199254740993}}},"eager_input_streaming":true,"cache_control":{"type":"ephemeral"}}],
		"thinking":{"type":"adaptive","display":"updates"},
		"messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"system","content":[{"type":"text","text":"three","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":"four"}]
	}`
	betas := []string{
		"claude-code-20250219,context-management-2025-06-27",
		"thinking-binding-controls-2026-08-01",
	}
	service.InitHttpClient()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, body, string(got))
		assert.Equal(t, betas, r.Header.Values("Anthropic-Beta"))
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	for _, beta := range betas {
		c.Request.Header.Add("Anthropic-Beta", beta)
	}
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
		ChannelType: constant.ChannelTypeClaudeSDK, ChannelId: 1, ApiKey: "fixture-key", ChannelBaseUrl: upstream.URL,
	}}
	out, err := (&Adaptor{}).DoRequest(c, info, strings.NewReader(body))
	require.NoError(t, err)
	resp := out.(*http.Response)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestClaudeSDKSendsAliasedMemoryTools(t *testing.T) {
	service.InitHttpClient()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, `{"tools":[{"name":"memory_get_claude"}],"messages":[]}`, string(got))
	}))
	defer upstream.Close()

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
		ChannelType: constant.ChannelTypeClaudeSDK, ChannelId: 1, ApiKey: "fixture-key", ChannelBaseUrl: upstream.URL,
	}}
	out, err := (&Adaptor{}).DoRequest(c, info, strings.NewReader(`{"tools":[{"name":"memory_get"}],"messages":[]}`))
	require.NoError(t, err)
	require.NoError(t, out.(*http.Response).Body.Close())
}
