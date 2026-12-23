// sudoapi: Cancel synchronous upstream requests with their caller.

package relay

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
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

func TestClaudeCallerDisconnectCancelsInFlightRequest(t *testing.T) {
	service.InitHttpClient()
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	for _, test := range []struct {
		name   string
		stream bool
		ping   bool
	}{
		{name: "stream before headers", stream: true},
		{name: "stream after a ping", stream: true, ping: true},
		{name: "buffered before headers"},
	} {
		t.Run(test.name, func(t *testing.T) {
			started := make(chan struct{})
			upstreamCanceled := make(chan struct{})
			release := make(chan struct{})
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if test.ping {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
					w.(http.Flusher).Flush()
				}
				close(started)
				select {
				case <-r.Context().Done():
					close(upstreamCanceled)
				case <-release:
				}
			}))
			defer origin.Close()

			type relayResult struct {
				failure *types.NewAPIError
				reason  string
			}
			finished := make(chan relayResult, 1)
			gateway := gin.New()
			gateway.POST("/v1/messages", func(c *gin.Context) {
				var request dto.ClaudeRequest
				if err := common.DecodeJson(c.Request.Body, &request); err != nil {
					c.Status(http.StatusBadRequest)
					return
				}
				common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeAnthropic)
				common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, origin.URL)
				common.SetContextKey(c, constant.ContextKeyOriginalModel, request.Model)
				info := relaycommon.GenRelayInfoClaude(c, &request)
				failure := ClaudeHelper(c, info)
				finished <- relayResult{failure, c.GetString("claude_before_first_message_reason")}
			})
			server := httptest.NewServer(gateway)
			defer server.Close()
			defer close(release)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			body := strings.NewReader(`{"model":"claude-sonnet-5-5","max_tokens":30,"stream":` +
				strconv.FormatBool(test.stream) +
				`,"messages":[{"role":"user","content":"fixture"}]}`)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/messages", body)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			firstFrame := make(chan string, 1)
			clientDone := make(chan error, 1)
			go func() {
				resp, err := server.Client().Do(req)
				if err == nil {
					defer resp.Body.Close()
					reader := bufio.NewReader(resp.Body)
					if test.ping {
						var firstLine string
						firstLine, err = reader.ReadString('\n')
						firstFrame <- firstLine
					}
					if err == nil {
						_, err = io.Copy(io.Discard, reader)
					}
				}
				clientDone <- err
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("relay did not dispatch to the origin")
			}
			if test.ping {
				select {
				case firstLine := <-firstFrame:
					require.Equal(t, "event: ping\n", firstLine)
				case <-time.After(3 * time.Second):
					t.Fatal("client did not receive the upstream ping")
				}
			}
			cancel()
			select {
			case err := <-clientDone:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(3 * time.Second):
				t.Fatal("client did not return after cancellation")
			}
			select {
			case <-upstreamCanceled:
			case <-time.After(3 * time.Second):
				t.Fatal("origin kept an active request after the caller disconnected")
			}
			select {
			case result := <-finished:
				require.NotNil(t, result.failure)
				require.Equal(t, 499, result.failure.StatusCode)
				require.Equal(t, "client_disconnected", result.failure.ToClaudeError().Type)
				require.True(t, types.IsSkipRetryError(result.failure))
				require.Equal(t, "client_gone", result.reason)
			case <-time.After(3 * time.Second):
				t.Fatal("relay did not finish after cancellation")
			}
		})
	}
}
