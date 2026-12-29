// sudoapi: Keep non-streaming Claude gateway responses alive.

package relay

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestClaudeGatewayProgressInterrupted(t *testing.T) {
	service.InitHttpClient()
	t.Cleanup(func() { require.NoError(t, service.InitClaudeGatewayTransport()) })
	t.Setenv("SUDOAPI_BUFFERED_MESSAGES_CHANNELS", "17")
	require.NoError(t, service.InitClaudeGatewayTransport())
	for _, cancelWait := range []bool{false, true} {
		name := "missing body after success"
		if cancelWait {
			name = "caller disconnect during progress"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			offered := make(chan string, 1)
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/x-sudoapi-buffered-response")
				_, _ = io.WriteString(w, "{\"type\":\"progress\"}\n")
				w.(http.Flusher).Flush()
				offered <- r.Header.Get("X-Sudoapi-Response-Transport")
				if cancelWait {
					select {
					case <-r.Context().Done():
					case <-ctx.Done():
					}
					return
				}
				_, _ = io.WriteString(w, `{"type":"response","status":200,"headers":{"Content-Type":["application/json"]}}`+"\n"+`{"type":`)
			}))
			defer origin.Close()
			client := service.GetHttpClient()
			before := client.Transport
			client.Transport = origin.Client().Transport
			defer func() { client.Transport = before }()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-5-5","max_tokens":30,"messages":[{"role":"user","content":"fixture"}]}`)).WithContext(ctx)
			var request dto.ClaudeRequest
			require.NoError(t, common.DecodeJson(c.Request.Body, &request))
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeAnthropic)
			common.SetContextKey(c, constant.ContextKeyChannelId, 17)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, origin.URL)
			common.SetContextKey(c, constant.ContextKeyOriginalModel, request.Model)
			info := relaycommon.GenRelayInfoClaude(c, &request)
			finished := make(chan *types.NewAPIError, 1)
			go func() { finished <- ClaudeHelper(c, info) }()
			select {
			case header := <-offered:
				require.Equal(t, "buffered-v1", header)
			case <-ctx.Done():
				t.Fatal("request did not reach the enrolled channel")
			}
			if cancelWait {
				cancel()
			}
			select {
			case err := <-finished:
				require.NotNil(t, err)
				require.True(t, types.IsSkipRetryError(err))
				if cancelWait {
					require.Equal(t, 499, err.StatusCode)
				} else {
					require.Empty(t, c.GetString("claude_before_first_message_reason"))
				}
			case <-time.After(4 * time.Second):
				t.Fatal("relay did not stop")
			}
		})
	}
}
