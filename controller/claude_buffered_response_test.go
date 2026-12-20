// sudoapi: Buffered Claude origin response transport.

package controller

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestClaudeBufferedTransportConsumesOnlyAuthenticatedNegotiation(t *testing.T) {
	t.Cleanup(func() { claudeBufferedTransportToken = "" })
	t.Setenv(claudeBufferedTransportTokenEnv+"_FILE", "")
	for _, trial := range []struct {
		name        string
		token       string
		credentials []string
		accepted    bool
	}{
		{"enabled", "fixture-private", []string{"fixture-private"}, true},
		{"disabled", "", []string{""}, false},
		{"incorrect", "fixture-private", []string{"caller-value"}, false},
		{"ambiguous", "fixture-private", []string{"fixture-private", "caller-value"}, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			t.Setenv(claudeBufferedTransportTokenEnv, trial.token)
			require.NoError(t, InitClaudeBufferedTransport())
			header := http.Header{"Authorization": {"Bearer caller-value"}}
			header.Set(claudeBufferedTransportHeader, claudeBufferedTransportVersion)
			for _, credential := range trial.credentials {
				header.Add(claudeBufferedAuthorizationHeader, credential)
			}
			require.Equal(t, trial.accepted, takeClaudeBufferedTransport(header))
			require.Equal(t, http.Header{"Authorization": {"Bearer caller-value"}}, header)
		})
	}
}

func TestClaudeBufferedTransportReadsPrivateCredentialAtStartup(t *testing.T) {
	t.Cleanup(func() { claudeBufferedTransportToken = "" })
	t.Setenv(claudeBufferedTransportTokenEnv, "")
	path := filepath.Join(t.TempDir(), "origin-token")
	t.Setenv(claudeBufferedTransportTokenEnv+"_FILE", path)
	require.Error(t, InitClaudeBufferedTransport())
	require.NoError(t, os.WriteFile(path, []byte("mounted-fixture\n"), 0600))
	require.NoError(t, InitClaudeBufferedTransport())
	require.NoError(t, os.Remove(path))
	header := make(http.Header)
	header.Set(claudeBufferedTransportHeader, claudeBufferedTransportVersion)
	header.Set(claudeBufferedAuthorizationHeader, "mounted-fixture")
	require.True(t, takeClaudeBufferedTransport(header))
	require.Empty(t, header)

	require.NoError(t, os.WriteFile(path, []byte("bad\nsecond\n"), 0600))
	require.Error(t, InitClaudeBufferedTransport())
	if runtime.GOOS != "windows" {
		require.NoError(t, os.WriteFile(path, []byte("mounted-fixture"), 0600))
		require.NoError(t, os.Chmod(path, 0644))
		require.Error(t, InitClaudeBufferedTransport())
		require.NoError(t, os.Chmod(path, 0600))
	}
	t.Setenv(claudeBufferedTransportTokenEnv, "env-fixture")
	require.Error(t, InitClaudeBufferedTransport())
}

func TestClaudeBufferedProgressPreservesRetriesAndTerminalJSON(t *testing.T) {
	const failure = `{"type":"error","error":{"type":"upstream_rate_limit","message":"fixture failure"}}`
	release := make(chan struct{})
	type attemptState struct {
		beforeAllowed, afterAllowed bool
		status, size                int
	}
	state := make(chan attemptState, 1)
	router := gin.New()
	router.POST("/v1/messages", func(c *gin.Context) {
		c.Header("Request-Id", "original-request")
		transport := startClaudeBufferedResponse(c, 10*time.Millisecond)
		defer transport.finish()
		select {
		case <-release:
		case <-c.Request.Context().Done():
			return
		}
		upstream := service.DecodeClaudeHTTPError(c, &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": {"7"}, "X-Should-Retry": {"true"}},
			Body:       io.NopCloser(strings.NewReader(failure)),
		}, "")
		before := shouldRetry(c, upstream, 1, true)
		writeRelayError(c, types.RelayFormatClaude, upstream)
		state <- attemptState{
			beforeAllowed: before,
			afterAllowed:  shouldRetry(c, upstream, 1, true),
			status:        c.Writer.Status(),
			size:          c.Writer.Size(),
		}
	})
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/messages", nil)
	require.NoError(t, err)
	response, err := server.Client().Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, claudeBufferedTransportType, response.Header.Get("Content-Type"))

	reader := bufio.NewReader(response.Body)
	for range 2 {
		ping, err := reader.ReadString('\n')
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"progress"}`, ping)
	}
	close(release)
	var frame struct {
		Type    string
		Status  int
		Headers [][2]string
	}
	for frame.Type != "response" {
		line, err := reader.ReadBytes('\n')
		require.NoError(t, err)
		require.NoError(t, common.Unmarshal(line, &frame))
	}
	require.Equal(t, http.StatusTooManyRequests, frame.Status)
	headers := make(http.Header)
	for _, pair := range frame.Headers {
		headers.Add(pair[0], pair[1])
	}
	require.Equal(t, "original-request", headers.Get("Request-Id"))
	require.Equal(t, "7", headers.Get("Retry-After"))
	require.Equal(t, "true", headers.Get("X-Should-Retry"))
	require.Contains(t, headers.Get("Content-Type"), "application/json")
	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Contains(t, string(body), "fixture failure")
	require.NotContains(t, string(body), `"type":"progress"`)
	select {
	case actual := <-state:
		require.True(t, actual.beforeAllowed, "outer heartbeats must not consume the relay retry")
		require.False(t, actual.afterAllowed, "an actual terminal response prevents a retry")
		require.Equal(t, http.StatusTooManyRequests, actual.status)
		require.Equal(t, len(body), actual.size)
	case <-ctx.Done():
		t.Fatal("route did not finish")
	}
}

func TestClaudeBufferedProgressStopsWhenDownstreamCancels(t *testing.T) {
	stopped := make(chan struct{})
	router := gin.New()
	router.POST("/v1/messages", func(c *gin.Context) {
		transport := startClaudeBufferedResponse(c, time.Millisecond)
		<-c.Request.Context().Done()
		transport.finish()
		close(stopped)
	})
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/messages", nil)
	require.NoError(t, err)
	response, err := server.Client().Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	_, err = bufio.NewReader(response.Body).ReadString('\n')
	require.NoError(t, err)
	cancel()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("origin progress was not stopped after client cancellation")
	}
}
