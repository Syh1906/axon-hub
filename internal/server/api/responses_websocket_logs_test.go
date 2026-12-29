package api

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/lifecycle"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
)

type responsesObservedLog struct {
	message string
	fields  map[string]any
}

type responsesObservedLogKey struct{}

// Logger.AddHook mutates the logger. Register before concurrent handlers
// start, and capture only requests carrying the individual test's sink.
func init() {
	log.GetGlobalLogger().AddHook(log.HookFunc(func(ctx context.Context, message string, fields ...log.Field) []log.Field {
		if ctx == nil || !strings.Contains(message, "Responses WebSocket") {
			return fields
		}
		entries, ok := ctx.Value(responsesObservedLogKey{}).(chan responsesObservedLog)
		if !ok {
			return fields
		}
		encoded := zapcore.NewMapObjectEncoder()
		for _, field := range fields {
			field.AddTo(encoded)
		}
		entries <- responsesObservedLog{message: message, fields: encoded.Fields}
		return fields
	}))
}

func captureResponsesWebSocketLogs(ctx context.Context, entries chan responsesObservedLog) context.Context {
	return context.WithValue(log.ForceEnableLevel(ctx, log.DebugLevel), responsesObservedLogKey{}, entries)
}

func TestResponsesWebSocketInvalidFramesLogOnlyAvailableCorrelation(t *testing.T) {
	entries := make(chan responsesObservedLog, 32)
	finished := make(chan struct{})
	cache := newResponsesWebSocketCache(nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		c, _ := gin.CreateTestContext(w)
		c.Request = r.WithContext(captureResponsesWebSocketLogs(r.Context(), entries))
		serveResponsesWebSocket(c, cache, 0, nil, nil)
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	for _, input := range []struct {
		kind int
		body string
	}{
		{websocket.BinaryMessage, "private-binary"},
		{websocket.TextMessage, `{"private-malformed":`},
		{websocket.TextMessage, `{"type":"unexpected-private-kind"}`},
		{websocket.TextMessage, `{"type":"response.create","stream_id":"private invalid stream"}`},
	} {
		require.NoError(t, conn.WriteMessage(input.kind, []byte(input.body)))
		_, _, err := conn.ReadMessage()
		require.NoError(t, err)
	}
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.interrupt","response_id":"private-unknown-response"}`)))
	_, _, err = conn.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"m","generate":false,"input":"private-warmup"}`)))
	for range 3 {
		_, _, err := conn.ReadMessage()
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		return len(cache.idle) == 1 && cache.idle[0].queued == 0 && cache.idle[0].session.currentWarmup() != ""
	}, time.Second, time.Millisecond, "the warmup turn must return to idle before testing an idle close")
	require.NoError(t, conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "private-close-reason"), time.Now().Add(time.Second)))
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("production WebSocket handler did not finish")
	}
	var received, rejected, disconnected int
	connectionID := ""
	for len(entries) > 0 {
		entry := <-entries
		require.NotContains(t, entry.fields, "context_error", "session cleanup must not invent a canceled log context")
		require.NotContains(t, entry.fields, "downstream_ws_stream_id_hash", "default and invalid streams have no stream hash")
		require.NotContains(t, entry.fields, "error", "peer close reason must not enter logs")
		id, ok := entry.fields["downstream_ws_connection_id"].(string)
		require.True(t, ok, entry.message)
		require.Regexp(t, `^[0-9a-f]{32}$`, id)
		if connectionID == "" {
			connectionID = id
		}
		require.Equal(t, connectionID, id)
		switch entry.message {
		case "Received Responses WebSocket create":
			received++
			require.Equal(t, uint64(received), entry.fields["downstream_ws_turn_seq"])
		case "Rejected Responses WebSocket message":
			rejected++
			if rejected < 4 {
				require.NotContains(t, entry.fields, "downstream_ws_turn_seq")
			} else {
				require.Equal(t, uint64(1), entry.fields["downstream_ws_turn_seq"])
			}
		case "Responses WebSocket disconnected":
			disconnected++
			require.Equal(t, "client_close", entry.fields["disconnect_source"])
			require.EqualValues(t, websocket.CloseNormalClosure, entry.fields["close_code"])
			require.Equal(t, true, entry.fields["idle"])
		default:
			t.Fatalf("unexpected WebSocket log: %s", entry.message)
		}
	}
	require.Equal(t, 2, received, "only response.create messages receive turn numbers")
	require.Equal(t, 4, rejected)
	require.Equal(t, 1, disconnected)
}

func TestResponsesWebSocketServerStopLogsOriginalSource(t *testing.T) {
	for _, force := range []bool{false, true} {
		name := "drained_idle"
		if force {
			name = "forced_active"
		}
		t.Run(name, func(t *testing.T) {
			entries := make(chan responsesObservedLog, 32)
			manager := lifecycle.New()
			defer manager.Shutdown(nil)
			finished := make(chan struct{})
			started := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(finished)
				c, _ := gin.CreateTestContext(w)
				c.Request = r.WithContext(manager.Attach(captureResponsesWebSocketLogs(r.Context(), entries)))
				serveResponsesWebSocket(c, newResponsesWebSocketCache(nil), 0, func(ctx context.Context, _ *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
					close(started)
					<-ctx.Done()
					return orchestrator.ChatCompletionResult{}, ctx.Err()
				}, nil)
			}))
			t.Cleanup(server.Close)
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
			if force {
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"hold"}`)))
				select {
				case <-started:
				case <-time.After(3 * time.Second):
					t.Fatal("active turn did not start")
				}
				manager.Shutdown(errors.New("test shutdown"))
			} else {
				manager.BeginDrain()
			}
			for {
				_, _, err := conn.ReadMessage()
				if err != nil {
					break
				}
			}
			select {
			case <-finished:
			case <-time.After(3 * time.Second):
				t.Fatal("stopped handler did not finish")
			}
			disconnected := 0
			for len(entries) > 0 {
				entry := <-entries
				if entry.message != "Responses WebSocket disconnected" {
					continue
				}
				disconnected++
				require.NotContains(t, entry.fields, "context_error")
				if force {
					require.Equal(t, "server_shutdown", entry.fields["disconnect_source"])
					require.Equal(t, false, entry.fields["idle"])
					require.EqualValues(t, 1, entry.fields["pending"])
				} else {
					require.Equal(t, "server_draining", entry.fields["disconnect_source"])
					require.Equal(t, true, entry.fields["idle"])
				}
			}
			require.Equal(t, 1, disconnected)
		})
	}
}

func TestResponsesWebSocketControlTimeoutDoesNotCaptureDisconnect(t *testing.T) {
	completed := make(chan *responsesWebSocketObservation, 1)
	ready := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		d := &responsesWebSocketDispatcher{pending: make(chan struct{}, 1), active: make(chan struct{}, 1)}
		observation := &responsesWebSocketObservation{dispatcher: d}
		// Gorilla can reject a control write before taking the write lock;
		// no bytes have been attempted and later reads remain valid.
		err = conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(-time.Second))
		if err == nil {
			t.Error("expired control write unexpectedly succeeded")
			return
		}
		observation.ping(err)
		observation.progressFailed(err)
		if observation.disconnect != nil {
			t.Error("non-fatal control timeout captured a false disconnect")
		}
		d.pending <- struct{}{}
		d.active <- struct{}{}
		close(ready)
		_, _, err = conn.ReadMessage()
		observation.failed("read", err)
		completed <- observation
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	defer conn.Close()
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("control timeout was not observed")
	}
	require.NoError(t, conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)))
	select {
	case observation := <-completed:
		require.NotNil(t, observation.pingError)
		require.NotNil(t, observation.progressError)
		require.Equal(t, 1, observation.disconnect.pending)
		require.Equal(t, 1, observation.disconnect.active)
		require.True(t, websocket.IsCloseError(observation.disconnect.err, websocket.CloseNormalClosure))
		_, level := observation.disconnect.classification()
		require.Equal(t, log.WarnLevel, level)
	case <-time.After(3 * time.Second):
		t.Fatal("real disconnect was not observed")
	}
}

type responsesBlockingPingConn struct {
	net.Conn

	started chan<- struct{}
	release <-chan struct{}
}

func (c *responsesBlockingPingConn) Write(p []byte) (int, error) {
	if len(p) > 0 && p[0] == 0x89 {
		c.started <- struct{}{}
		<-c.release
	}
	return c.Conn.Write(p)
}

type responsesBlockingPingWriter struct {
	http.ResponseWriter

	started chan<- struct{}
	release <-chan struct{}
}

func (w responsesBlockingPingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffered, err := w.ResponseWriter.(http.Hijacker).Hijack()
	if err != nil {
		return nil, nil, err
	}
	return &responsesBlockingPingConn{Conn: conn, started: w.started, release: w.release}, buffered, nil
}

func TestResponsesWebSocketReadDisconnectCancelsBeforePingJoin(t *testing.T) {
	pingStarted := make(chan struct{}, 1)
	releasePing := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releasePing) })
	canceled := make(chan struct{})
	generationStarted := make(chan struct{})
	finished := make(chan struct{})
	var calls atomic.Int32
	cache := newResponsesWebSocketCache(nil)
	policy := *cache.policy.Load()
	policy.PingSeconds = 1
	cache.configure(&policy)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		c, _ := gin.CreateTestContext(responsesBlockingPingWriter{ResponseWriter: w, started: pingStarted, release: releasePing})
		c.Request = r
		serveResponsesWebSocket(c, cache, 0, func(ctx context.Context, _ *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
			if calls.Add(1) != 1 {
				t.Error("queued generation started after client disconnect")
				return orchestrator.ChatCompletionResult{}, errors.New("unexpected queued generation")
			}
			close(generationStarted)
			<-ctx.Done()
			close(canceled)
			return orchestrator.ChatCompletionResult{}, ctx.Err()
		}, nil)
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"active"}`)))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"queued"}`)))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"admission-barrier"}`)))
	_, _, err = conn.ReadMessage()
	require.NoError(t, err)
	select {
	case <-generationStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("active generation did not start")
	}
	select {
	case <-pingStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("production ping loop did not reach the held socket write")
	}
	require.NoError(t, conn.Close())
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("read disconnect waited for the blocked ping before canceling generation")
	}
	require.EqualValues(t, 1, calls.Load())
	select {
	case <-finished:
		t.Fatal("handler returned before joining its ping goroutine")
	default:
	}
	releaseOnce.Do(func() { close(releasePing) })
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("handler failed to join canceled work")
	}
	require.EqualValues(t, 1, calls.Load())
}
