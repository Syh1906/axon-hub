package responses

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
)

func TestResponsesWebSocketPoolFaultLinuxSmallSlowWriteCheckpoint(t *testing.T) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer listener.Close()
	accepted := poolFaultAsync(func() (*net.TCPConn, error) { return listener.AcceptTCP() })
	client, err := net.DialTCP("tcp", nil, listener.Addr().(*net.TCPAddr))
	require.NoError(t, err)
	defer client.Close()
	peer := poolFaultAwait(t, accepted)
	defer peer.Close()
	require.NoError(t, client.SetWriteBuffer(1024))
	require.NoError(t, peer.SetReadBuffer(64<<10))
	require.NoError(t, poolFaultSaturate(client))
	payload := bytes.Repeat([]byte("x"), 128<<10)
	timing := &httpclient.WebSocketWriteTiming{Submitted: len(payload)}
	started := time.Now()
	finish := measureWebSocketTCPWindow(client, started, timing, false)
	require.NotNil(t, finish)
	finished := false
	defer func() {
		if !finished {
			finish()
		}
	}()
	write := poolFaultAsync(func() (int, error) { return client.Write(payload) })
	// Force the non-sampled small-message branch without changing the
	// production five-second threshold or depending on random admission.
	checkpoint := time.NewTimer(5250 * time.Millisecond)
	defer checkpoint.Stop()
	select {
	case result := <-write:
		t.Fatalf("small TCP write escaped real backpressure before the checkpoint: bytes=%d error=%v", result.value, result.err)
	case <-checkpoint.C:
	}
	require.NoError(t, peer.SetReadBuffer(1<<20))
	drain := poolFaultAsync(func() (int64, error) { return io.Copy(io.Discard, peer) })
	n := poolFaultAwait(t, write)
	require.Equal(t, len(payload), n)
	finish()
	finished = true
	require.NotNil(t, timing.TCPStart)
	require.NotNil(t, timing.TCPEnd)
	require.NotNil(t, timing.TCPDelta)
	require.GreaterOrEqual(t, timing.TCPStart.OffsetUs, int64((5*time.Second)/time.Microsecond))
	require.Greater(t, timing.TCPEnd.OffsetUs, timing.TCPStart.OffsetUs)
	require.LessOrEqual(t, timing.TCPEnd.OffsetUs, time.Since(started).Microseconds())
	require.Equal(t, timing.TCPEnd.OffsetUs-timing.TCPStart.OffsetUs, timing.TCPDelta.WindowUs)
	require.Positive(t, timing.TCPDelta.Acked)
	require.NotNil(t, timing.TCPStart.OutQueue)
	require.NotNil(t, timing.TCPEnd.OutQueue)
	require.Equal(t, *timing.TCPEnd.OutQueue-*timing.TCPStart.OutQueue, *timing.TCPDelta.OutQueue)
	require.NoError(t, client.Close())
	require.Positive(t, poolFaultAwait(t, drain))
}

func TestResponsesWebSocketPoolFaultLinuxTCPWindow(t *testing.T) {
	// Delay draining the TLS peer while the client has a small send buffer.
	// The event proves delivery, independently of all socket-level counters.
	start := make(chan struct{})
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		select {
		case <-start:
		case <-time.After(poolFaultDeadline):
			return
		}
		time.Sleep(25 * time.Millisecond)
		_, reader, err := conn.NextReader()
		if err != nil {
			return
		}
		if _, err = io.Copy(io.Discard, reader); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"ack","status":"completed","output":[]}}`))
	}))
	defer s.Close()
	client := newPoolFaultClient(t, nil)
	body, err := json.Marshal(map[string]string{"input": string(bytes.Repeat([]byte("x"), 512<<10))})
	require.NoError(t, err)
	trace := new(httpclient.TransportTrace)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, err = client.executor.Do(ctx, &httpclient.Request{URL: s.URL, Body: body, TransportTrace: trace, OnReplayUnsafe: func() { close(start) }})
	require.NoError(t, err)
	ws := trace.Snapshot().WebSocket
	require.NotNil(t, ws.Dial.TLSUs)
	require.NotNil(t, ws.Dial.UpgradeUs)
	m := ws.Write
	require.NotNil(t, m.TCPStart)
	require.NotNil(t, m.TCPEnd)
	require.NotNil(t, m.TCPStart.OutQueue)
	require.NotNil(t, m.TCPEnd.OutQueue)
	require.Greater(t, m.TCPEnd.OffsetUs, m.TCPStart.OffsetUs)
	require.Greater(t, m.TCPEnd.Acked, m.TCPStart.Acked)
	require.NotNil(t, m.TCPDelta)
	require.Equal(t, m.TCPEnd.Acked-m.TCPStart.Acked, m.TCPDelta.Acked)
	require.Equal(t, m.TCPEnd.OffsetUs-m.TCPStart.OffsetUs, m.TCPDelta.WindowUs)
	require.Equal(t, *m.TCPEnd.OutQueue-*m.TCPStart.OutQueue, *m.TCPDelta.OutQueue)
	require.Equal(t, m.Submitted, m.Flushed)
	require.Equal(t, ws.FrameBytes, m.Flushed)
	t.Logf("write %d bytes, socket ACK delta %d bytes, queue %d -> %d bytes, sampling window %d us", m.Flushed, m.TCPEnd.Acked-m.TCPStart.Acked, *m.TCPStart.OutQueue, *m.TCPEnd.OutQueue, m.TCPEnd.OffsetUs-m.TCPStart.OffsetUs)
}
