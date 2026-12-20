// sudoapi: Trace Claude safeguards negotiation failures without recording request headers.

package service

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeSafeguardsNegotiationLogsOnlyHeaderPresence(t *testing.T) {
	const rejection = "safeguards requires the dangerous-tool-use-2026-09-03 beta header on the SDK backend"
	const privateValue = "fixture-private-value"
	var logs bytes.Buffer
	common.LogWriterMu.Lock()
	originalWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logs
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = originalWriter
		common.LogWriterMu.Unlock()
	})
	for _, tc := range []struct {
		name      string
		ingress   []string
		outbound  []string
		message   string
		wantFlags string
	}{
		{
			name: "capability absent at ingress", ingress: []string{privateValue, "dangerous-tool-use-2026-09-03-extra"},
			outbound: []string{privateValue}, message: rejection, wantFlags: "ingress_present=false outbound_present=false",
		},
		{
			name: "capability removed in router", ingress: []string{privateValue, claudeSafeguardsBeta},
			outbound: []string{privateValue}, message: rejection, wantFlags: "ingress_present=true outbound_present=false",
		},
		{
			name: "capability forwarded by router", ingress: []string{claudeSafeguardsBeta},
			outbound: []string{privateValue + ", " + claudeSafeguardsBeta}, message: rejection,
			wantFlags: "ingress_present=true outbound_present=true",
		},
		{
			name: "different upstream error", message: "different unsupported request",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Set(common.RequestIdKey, "fixture-request-id")
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(privateValue))
			for _, value := range tc.ingress {
				c.Request.Header.Add("Anthropic-Beta", value)
			}
			sent := httptest.NewRequest(http.MethodPost, "https://fixture.invalid/v1/messages", nil)
			sent.Header.Set("X-Api-Key", privateValue)
			for _, value := range tc.outbound {
				sent.Header.Add("Anthropic-Beta", value)
			}
			encoded, err := common.Marshal(gin.H{"type": "error", "error": gin.H{
				"type": "backend_unsupported_request", "message": tc.message,
			}})
			require.NoError(t, err)
			rejected := DecodeClaudeHTTPError(c, &http.Response{
				StatusCode: http.StatusBadRequest, Body: io.NopCloser(bytes.NewReader(encoded)), Request: sent,
			}, "")
			require.Equal(t, http.StatusBadRequest, rejected.StatusCode)
			assert.Equal(t, tc.message, rejected.ToClaudeError().Message)
			if tc.wantFlags == "" {
				assert.Empty(t, logs.String())
				return
			}
			assert.Contains(t, logs.String(), "fixture-request-id | claude_safeguards_beta_rejected "+tc.wantFlags)
			assert.NotContains(t, logs.String(), privateValue)
		})
	}
}
