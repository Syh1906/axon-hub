package api

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

// The pool fault tests cover a blocked socket and partial failure. Here the
// peer continuously drains real TLS records, slower than the sender produces
// them, and acknowledges only a complete WS message. Socket ACKs alone cannot
// prove that the provider received response.create.
func TestResponsesWebSocketPacedTLSUpload(t *testing.T) {
	const payloadSize = 13 << 20
	const chunk = 128 << 10
	const interval = 8 * time.Millisecond
	var attempts, upgrades, messages atomic.Int32
	var received atomic.Int64
	finished := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !assert.EqualValues(t, 1, upgrades.Add(1)) {
			return
		}
		defer close(finished)
		conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		tcp := conn.NetConn().(*tls.Conn).NetConn().(*net.TCPConn)
		if !assert.NoError(t, tcp.SetReadBuffer(2*chunk)) || !assert.NoError(t, conn.SetReadDeadline(time.Now().Add(8*time.Second))) {
			return
		}
		kind, reader, err := conn.NextReader()
		if !assert.NoError(t, err) || !assert.Equal(t, websocket.TextMessage, kind) {
			return
		}
		messages.Add(1)
		for {
			n, err := io.CopyN(io.Discard, reader, chunk)
			received.Add(n)
			if errors.Is(err, io.EOF) {
				break
			}
			if !assert.NoError(t, err) {
				return
			}
			time.Sleep(interval)
		}
		assert.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(timeoutCompleted("ack"))))
	}))
	defer server.Close()
	client := httpclient.NewHttpClientWithClient(server.Client())
	defer client.CloseIdleConnections()
	executor := responses.NewWebSocketExecutor(client)
	defer executor.Close()
	trace := new(httpclient.TransportTrace)
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
	defer cancel()
	response, err := executor.Do(ctx, &httpclient.Request{
		URL: server.URL, Body: []byte(`{"model":"synthetic-model","input":"` + strings.Repeat("x", payloadSize) + `"}`),
		TransportTrace: trace, OnReplayUnsafe: func() { attempts.Add(1) },
	})
	if upgrades.Load() > 0 {
		responsesIntegrationAwait(t, finished)
	}
	require.NoError(t, err)
	require.Equal(t, "ack", gjson.GetBytes(response.Body, "id").Str)
	require.EqualValues(t, 1, attempts.Load())
	require.EqualValues(t, 1, upgrades.Load())
	require.EqualValues(t, 1, messages.Load())
	snapshot := trace.Snapshot()
	require.False(t, snapshot.HTTPObserved)
	require.NotNil(t, snapshot.WebSocket)
	m := snapshot.WebSocket.Write
	require.NotNil(t, m)
	require.Greater(t, m.Submitted, payloadSize)
	require.EqualValues(t, received.Load(), m.Submitted)
	require.Equal(t, m.Submitted, m.Flushed)
	require.Equal(t, m.Flushed, snapshot.WebSocket.FrameBytes)
	require.NotNil(t, m.FirstFlushUs)
	require.Greater(t, m.LastFlushUs-*m.FirstFlushUs, (10 * interval).Microseconds(), "loopback absorbed the message without sustained backpressure")
	t.Logf("paced TLS upload: %d bytes received, first flush %d us, last flush %d us, TCP delta %+v", received.Load(), *m.FirstFlushUs, m.LastFlushUs, m.TCPDelta)
}
