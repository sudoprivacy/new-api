// sudoapi: Resolve clean stream endings after queued frames.

package helper

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type closeNotifyingStream struct {
	io.Reader
	closed chan struct{}
}

func (s closeNotifyingStream) Close() error {
	close(s.closed)
	return nil
}

func TestStreamScannerRecordsBufferedTerminalFrame(t *testing.T) {
	terminalError := errors.New("provider terminated the response")
	for _, tt := range []struct {
		name, trailer string
		handlerError  error
		want          relaycommon.StreamEndReason
	}{
		{name: "message_stop before EOF", want: relaycommon.StreamEndReasonDone},
		{name: "provider error before EOF", handlerError: terminalError, want: relaycommon.StreamEndReasonHandlerStop},
		{name: "provider error before DONE", trailer: "data: [DONE]\n\n", handlerError: terminalError, want: relaycommon.StreamEndReasonHandlerStop},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, resp, info := setupStreamTest(t, nil)
			ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
			const terminal = `{"type":"terminal_fixture"}`
			body := closeNotifyingStream{
				Reader: strings.NewReader("data: " + terminal + "\n\n" + tt.trailer),
				closed: make(chan struct{}),
			}
			resp.Body = body
			var received string
			StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
				// Let the scanner reach its clean ending before interpreting this frame.
				<-body.closed
				received = data
				if tt.handlerError != nil {
					sr.Stop(tt.handlerError)
				} else {
					sr.Done()
				}
			})
			require.NoError(t, ctx.Err())
			require.Equal(t, terminal, received)
			assert.Equal(t, tt.want, info.StreamStatus.EndReason)
			assert.Equal(t, tt.handlerError, info.StreamStatus.EndError)
		})
	}
}
