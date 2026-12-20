// sudoapi: Buffered Claude origin response transport.

package controller

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

const (
	claudeBufferedTransportHeader      = "X-Sudorouter-Response-Transport"
	claudeBufferedAuthorizationHeader  = "X-Sudorouter-Transport-Authorization"
	claudeBufferedTransportVersion     = "buffered-v1"
	claudeBufferedTransportType        = "application/x-sudorouter-buffered-response"
	claudeBufferedProgressInterval     = 25 * time.Second
	claudeBufferedProgressWriteTimeout = 30 * time.Second
	claudeBufferedMaxResponseFrame     = 16 * 1024
	claudeBufferedTransportTokenEnv    = "SUDOROUTER_BUFFERED_ORIGIN_TRANSPORT_TOKEN"
)

var claudeBufferedTransportToken string

// InitClaudeBufferedTransport loads the deployment credential once, before
// serving requests. An unconfigured origin uses the public response format.
func InitClaudeBufferedTransport() error {
	token := os.Getenv(claudeBufferedTransportTokenEnv)
	if path := os.Getenv(claudeBufferedTransportTokenEnv + "_FILE"); path != "" {
		if token != "" || !filepath.IsAbs(path) {
			return errors.New("buffered Claude transport requires a single credential source and an absolute credential file path")
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
			return errors.New("buffered Claude transport credential must be an owner-private regular file")
		}
		file, err := os.Open(path)
		if err != nil {
			return errors.New("buffered Claude transport credential could not be read")
		}
		defer file.Close()
		opened, err := file.Stat()
		if err != nil || !os.SameFile(info, opened) {
			return errors.New("buffered Claude transport credential file changed during startup")
		}
		const maxCredentialFileSize = 1024
		data, err := io.ReadAll(io.LimitReader(file, maxCredentialFileSize+1))
		if err != nil || len(data) > maxCredentialFileSize {
			return errors.New("buffered Claude transport credential could not be read")
		}
		token = strings.TrimRight(string(data), "\r\n")
		if token == "" || strings.IndexFunc(token, func(r rune) bool { return r <= ' ' || r >= 0x7f }) >= 0 {
			return errors.New("buffered Claude transport credential file must contain one nonempty token")
		}
	}
	claudeBufferedTransportToken = token
	return nil
}

func takeClaudeBufferedTransport(headers http.Header) bool {
	versions := headers.Values(claudeBufferedTransportHeader)
	credentials := headers.Values(claudeBufferedAuthorizationHeader)
	headers.Del(claudeBufferedTransportHeader)
	headers.Del(claudeBufferedAuthorizationHeader)

	token := claudeBufferedTransportToken
	return token != "" && len(versions) == 1 && versions[0] == claudeBufferedTransportVersion &&
		len(credentials) == 1 && subtle.ConstantTimeCompare([]byte(credentials[0]), []byte(token)) == 1
}

// Track the application response separately from the frames sent to the edge.
// Route retries and billing must observe application writes.
type claudeBufferedResponse struct {
	gin.ResponseWriter
	header http.Header
	status int
	size   int

	stopProgress  chan struct{}
	progressDone  chan struct{}
	progressEnded bool
	cancel        context.CancelFunc
	// The progress goroutine owns wire writes and this error until progressDone.
	wireErr error
}

func startClaudeBufferedResponse(c *gin.Context, interval time.Duration) *claudeBufferedResponse {
	ctx, cancel := context.WithCancel(c.Request.Context())
	wire := c.Writer
	w := &claudeBufferedResponse{
		ResponseWriter: wire,
		header:         wire.Header().Clone(),
		status:         wire.Status(),
		size:           -1,
		stopProgress:   make(chan struct{}),
		progressDone:   make(chan struct{}),
		cancel:         cancel,
	}
	clear(wire.Header())
	wire.Header().Set("Content-Type", claudeBufferedTransportType)
	wire.Header().Set("Cache-Control", "no-store, no-transform")
	wire.WriteHeader(http.StatusOK)
	c.Writer = w
	c.Request = c.Request.WithContext(ctx)
	go w.sendProgress(ctx, interval)
	return w
}

func (w *claudeBufferedResponse) sendProgress(ctx context.Context, interval time.Duration) {
	defer close(w.progressDone)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	controller := http.NewResponseController(w.ResponseWriter)
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.stopProgress:
			return
		default:
		}
		// Bound a blocked heartbeat so finishing the application response can
		// always join this writer. Normal application writes keep their own policy.
		deadlineSet := controller.SetWriteDeadline(time.Now().Add(claudeBufferedProgressWriteTimeout)) == nil
		_, err := w.ResponseWriter.WriteString("{\"type\":\"progress\"}\n")
		if err == nil {
			err = controller.Flush()
		}
		if deadlineSet {
			clearErr := controller.SetWriteDeadline(time.Time{})
			if err == nil {
				err = clearErr
			}
		}
		if err != nil {
			w.wireErr = err
			w.cancel()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-w.stopProgress:
			return
		case <-ticker.C:
		}
	}
}

func (w *claudeBufferedResponse) endProgress() {
	if !w.progressEnded {
		close(w.stopProgress)
		<-w.progressDone
		w.progressEnded = true
	}
}

func (w *claudeBufferedResponse) finish() {
	w.endProgress()
	w.cancel()
}

func (w *claudeBufferedResponse) Header() http.Header { return w.header }
func (w *claudeBufferedResponse) Status() int         { return w.status }
func (w *claudeBufferedResponse) Size() int           { return w.size }
func (w *claudeBufferedResponse) Written() bool       { return w.size >= 0 }

func (w *claudeBufferedResponse) WriteHeader(status int) {
	if status >= 200 && !w.Written() {
		w.status = status
	}
}

func (w *claudeBufferedResponse) WriteHeaderNow() {
	if w.Written() {
		return
	}
	w.endProgress()
	w.size = 0
	if w.wireErr != nil {
		return
	}
	headers := w.header.Clone()
	for _, value := range headers.Values("Connection") {
		for _, field := range strings.Split(value, ",") {
			headers.Del(strings.TrimSpace(field))
		}
	}
	for _, name := range []string{
		"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
	} {
		headers.Del(name)
	}
	pairs := make([][2]string, 0, len(headers))
	for name, values := range headers {
		for _, value := range values {
			pairs = append(pairs, [2]string{name, value})
		}
	}
	frame, err := common.Marshal(struct {
		Type    string      `json:"type"`
		Status  int         `json:"status"`
		Headers [][2]string `json:"headers"`
	}{"response", w.status, pairs})
	if err == nil && len(frame) > claudeBufferedMaxResponseFrame {
		err = errors.New("buffered response metadata exceeds the transport limit")
	}
	if err == nil {
		_, err = w.ResponseWriter.Write(append(frame, '\n'))
	}
	if err != nil {
		w.wireErr = err
		w.cancel()
	}
}

func (w *claudeBufferedResponse) Write(body []byte) (int, error) {
	w.WriteHeaderNow()
	if w.wireErr != nil {
		return 0, w.wireErr
	}
	n, err := w.ResponseWriter.Write(body)
	w.size += n
	return n, err
}

func (w *claudeBufferedResponse) WriteString(body string) (int, error) {
	return w.Write([]byte(body))
}

func (w *claudeBufferedResponse) Flush() {
	w.WriteHeaderNow()
	if w.wireErr == nil {
		if err := http.NewResponseController(w.ResponseWriter).Flush(); err != nil {
			w.wireErr = err
			w.cancel()
		}
	}
}
