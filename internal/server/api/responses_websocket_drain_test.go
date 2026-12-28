package api

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/server/lifecycle"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

type drainingResponsesStream struct {
	ctx          context.Context
	id           string
	release      <-chan struct{}
	index        int
	current      *httpclient.StreamEvent
	closed       atomic.Int32
	acknowledged atomic.Int32
}

func (s *drainingResponsesStream) Next() bool {
	var data string
	switch s.index {
	case 0:
		data = fmt.Sprintf(`{"type":"response.created","response":{"id":%q,"status":"in_progress","output":[]}}`, s.id)
	case 1:
		data = `{"type":"response.output_text.delta","delta":"already delivered"}`
	case 2:
		select {
		case <-s.release:
		case <-s.ctx.Done():
			return false
		}
		data = fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed","output":[]}}`, s.id)
	default:
		return false
	}
	s.index++
	s.current = &httpclient.StreamEvent{Data: []byte(data)}
	return true
}
func (s *drainingResponsesStream) Current() *httpclient.StreamEvent { return s.current }
func (s *drainingResponsesStream) Err() error {
	if s.index == 3 {
		return nil
	}
	return s.ctx.Err()
}
func (s *drainingResponsesStream) Close() error {
	s.closed.Add(1)
	return nil
}
func (s *drainingResponsesStream) AcknowledgeDelivery()       { s.acknowledged.Add(1) }
func (s *drainingResponsesStream) DeliveryAcknowledged() bool { return s.acknowledged.Load() != 0 }

var _ streams.DeliveryAcknowledger = (*drainingResponsesStream)(nil)

func newDrainingResponsesServer(t *testing.T, manager *lifecycle.Manager, process responsesWebSocketProcessFunc) *httptest.Server {
	t.Helper()
	router := gin.New()
	router.GET("/v1/responses", func(c *gin.Context) {
		c.Request = c.Request.WithContext(manager.Attach(c.Request.Context()))
		serveResponsesWebSocket(c, newResponsesWebSocketCache(nil), 0, process, nil)
	})
	site := httptest.NewServer(router)
	t.Cleanup(site.Close)
	t.Cleanup(func() { manager.Shutdown(nil) })
	return site
}

func TestResponsesWebSocketDrainKeepsActiveAndQueuedLanes(t *testing.T) {
	manager := lifecycle.New()
	release := make(chan struct{})
	started := make(chan *drainingResponsesStream, responsesWebSocketMaxActive+2)
	var calls atomic.Int32
	site := newDrainingResponsesServer(t, manager, func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		calls.Add(1)
		s := &drainingResponsesStream{ctx: ctx, id: gjson.GetBytes(request.Body, "input").String(), release: release}
		started <- s
		return orchestrator.ChatCompletionResult{ChatCompletionStream: s}, nil
	})
	conn := dialResponsesWebSocket(t, site.URL, nil)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	terminalsExpected := map[string]int{"queued": 1, "slot-waiter": 1}
	for i := range responsesWebSocketMaxActive {
		id := fmt.Sprintf("active-%d", i)
		terminalsExpected[id] = 1
		require.NoError(t, conn.WriteJSON(gin.H{"type": "response.create", "stream_id": id, "model": "test", "input": id}))
	}
	for _, turn := range []struct{ lane, input string }{{"active-0", "queued"}, {"slot-waiter", "slot-waiter"}} {
		require.NoError(t, conn.WriteJSON(gin.H{"type": "response.create", "stream_id": turn.lane, "model": "test", "input": turn.input}))
	}
	// A reply to this later frame proves the same-lane and slot-waiting turns were admitted.
	require.NoError(t, conn.WriteJSON(gin.H{"type": "admission-barrier"}))
	barrier := false
	output := 0
	for !barrier || output < responsesWebSocketMaxActive {
		_, event, err := conn.ReadMessage()
		require.NoError(t, err)
		switch gjson.GetBytes(event, "type").String() {
		case "response.output_text.delta":
			output++
		case "error":
			barrier = true
		}
	}
	manager.BeginDrain()
	require.NoError(t, manager.Context().Err())
	pong := false
	conn.SetPongHandler(func(string) error { pong = true; return nil })
	require.NoError(t, conn.WriteControl(websocket.PingMessage, []byte("draining"), time.Now().Add(time.Second)))
	require.NoError(t, conn.WriteJSON(gin.H{"type": "response.create", "stream_id": "not-admitted", "model": "test", "input": "must-not-run"}))
	_, rejected, err := conn.ReadMessage()
	require.NoError(t, err)
	require.True(t, pong, "heartbeats must remain usable while accepted turns drain")
	require.Equal(t, "server_draining", gjson.GetBytes(rejected, "error.code").String(), string(rejected))
	require.Equal(t, "not-admitted", gjson.GetBytes(rejected, "stream_id").String())
	require.EqualValues(t, http.StatusServiceUnavailable, gjson.GetBytes(rejected, "status").Int())
	require.NoError(t, conn.WriteJSON(gin.H{"type": "response.interrupt", "response_id": "missing"}))
	_, interrupted, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "response_not_found", gjson.GetBytes(interrupted, "error.code").String(), "draining must retain the interrupt control path")
	close(release)
	terminals := map[string]int{}
	for {
		_, event, err := conn.ReadMessage()
		if err != nil {
			require.True(t, websocket.IsCloseError(err, websocket.CloseGoingAway), "drained socket closed abnormally: %v", err)
			break
		}
		if gjson.GetBytes(event, "type").String() == "response.completed" {
			terminals[gjson.GetBytes(event, "response.id").String()]++
		}
	}
	require.Equal(t, terminalsExpected, terminals)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, manager.WaitHandlers(ctx))
	require.EqualValues(t, len(terminalsExpected), calls.Load(), "only creates accepted before draining may generate")
	for range len(terminalsExpected) {
		s := <-started
		require.EqualValues(t, 1, s.closed.Load())
		require.EqualValues(t, 1, s.acknowledged.Load(), "a terminal must be delivered and acknowledged exactly once")
	}
	require.NoError(t, manager.Context().Err(), "a clean WS drain must precede forced shutdown")
}

func TestResponsesWebSocketDrainAcrossProxySwitch(t *testing.T) {
	blue, green := lifecycle.New(), lifecycle.New()
	hold := make(chan struct{})
	ready := make(chan struct{})
	close(ready)
	var target atomic.Pointer[url.URL]
	var blueCalls, greenCalls atomic.Int32
	slot := func(manager *lifecycle.Manager, name string, release <-chan struct{}, calls *atomic.Int32) *url.URL {
		site := newDrainingResponsesServer(t, manager, func(ctx context.Context, _ *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
			calls.Add(1)
			stream := &drainingResponsesStream{ctx: ctx, id: name, release: release}
			return orchestrator.ChatCompletionResult{ChatCompletionStream: stream}, nil
		})
		u, err := url.Parse(site.URL)
		require.NoError(t, err)
		return u
	}
	target.Store(slot(blue, "blue", hold, &blueCalls))
	next := slot(green, "green", ready, &greenCalls)
	proxy := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target.Load())
	}})
	defer proxy.Close()
	start := func(name string) *websocket.Conn {
		t.Helper()
		conn := dialResponsesWebSocket(t, proxy.URL, nil)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		require.NoError(t, conn.WriteJSON(gin.H{"type": "response.create", "model": "test", "input": name}))
		for _, kind := range []string{"response.created", "response.output_text.delta"} {
			_, data, err := conn.ReadMessage()
			require.NoError(t, err)
			require.Equal(t, kind, gjson.GetBytes(data, "type").Str)
		}
		return conn
	}
	finish := func(conn *websocket.Conn, name string) {
		t.Helper()
		_, data, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, "response.completed", gjson.GetBytes(data, "type").Str)
		require.Equal(t, name, gjson.GetBytes(data, "response.id").Str)
	}

	old := start("first")
	target.Store(next)
	blue.BeginDrain()
	finish(start("second"), "green")
	close(hold)
	finish(old, "blue")
	_, _, err := old.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseGoingAway), "%v", err)
	require.EqualValues(t, 1, blueCalls.Load())
	require.EqualValues(t, 1, greenCalls.Load())
}

func TestResponsesWebSocketDrainClosesIdleAndRejectsUpgrade(t *testing.T) {
	manager := lifecycle.New()
	var calls atomic.Int32
	site := newDrainingResponsesServer(t, manager, func(context.Context, *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		calls.Add(1)
		return orchestrator.ChatCompletionResult{}, nil
	})
	conn := dialResponsesWebSocket(t, site.URL, nil)
	defer conn.Close()
	manager.BeginDrain()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	_, _, err := conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseGoingAway), "%v", err)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, manager.WaitHandlers(ctx))
	request, err := http.NewRequest(http.MethodGet, site.URL+"/v1/responses", nil)
	require.NoError(t, err)
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	request.Header.Set("Sec-WebSocket-Version", "13")
	request.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	response, err := site.Client().Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	require.Zero(t, calls.Load())
}

func TestResponsesWebSocketDrainAllowsActiveInterrupt(t *testing.T) {
	manager := lifecycle.New()
	site := newDrainingResponsesServer(t, manager, func(ctx context.Context, _ *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		return orchestrator.ChatCompletionResult{ChatCompletionStream: &drainingResponsesStream{ctx: ctx, id: "interrupt-drain", release: make(chan struct{})}}, nil
	})
	conn := dialResponsesWebSocket(t, site.URL, nil)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	require.NoError(t, conn.WriteJSON(gin.H{"type": "response.create", "model": "test", "input": "first"}))
	for range 2 {
		_, _, err := conn.ReadMessage()
		require.NoError(t, err)
	}
	manager.BeginDrain()
	require.NoError(t, conn.WriteJSON(gin.H{"type": "response.interrupt", "response_id": "interrupt-drain", "discard_partial_items": true}))
	_, acknowledgement, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "response.interrupt.accepted", gjson.GetBytes(acknowledgement, "type").String())
	_, terminal, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "response.completed", gjson.GetBytes(terminal, "type").String())
	require.Equal(t, "incomplete", gjson.GetBytes(terminal, "response.status").String())
	_, _, err = conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseGoingAway), "interrupted turn must drain without a duplicate terminal: %v", err)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, manager.WaitHandlers(ctx))
}

type drainUpgradeWriter struct {
	gin.ResponseWriter
	entered chan<- struct{}
	proceed <-chan struct{}
}

func (w *drainUpgradeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	close(w.entered)
	<-w.proceed
	return w.ResponseWriter.Hijack()
}

func TestResponsesWebSocketDrainJoinsUpgradeAlreadyInProgress(t *testing.T) {
	manager := lifecycle.New()
	entered, proceed := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	router := gin.New()
	router.GET("/v1/responses", func(c *gin.Context) {
		c.Request = c.Request.WithContext(manager.Attach(c.Request.Context()))
		c.Writer = &drainUpgradeWriter{ResponseWriter: c.Writer, entered: entered, proceed: proceed}
		serveResponsesWebSocket(c, newResponsesWebSocketCache(nil), 0, func(context.Context, *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
			t.Error("draining upgrade must not generate")
			return orchestrator.ChatCompletionResult{}, nil
		}, nil)
	})
	site := httptest.NewServer(router)
	t.Cleanup(site.Close)
	t.Cleanup(func() {
		manager.Shutdown(nil)
		release()
	})
	type upgradeResult struct {
		conn *websocket.Conn
		err  error
	}
	result := make(chan upgradeResult, 1)
	var workers sync.WaitGroup
	workers.Go(func() {
		defer func() {
			if p := recover(); p != nil {
				result <- upgradeResult{err: fmt.Errorf("upgrade panic: %v", p)}
			}
		}()
		conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(site.URL, "http")+"/v1/responses", nil)
		if response != nil {
			_ = response.Body.Close()
		}
		result <- upgradeResult{conn: conn, err: err}
	})
	<-entered
	manager.BeginDrain()
	waiting, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, manager.WaitHandlers(waiting), context.Canceled, "an upgrade in progress must be registered before hijacking")
	release()
	upgraded := <-result
	require.NoError(t, upgraded.err)
	conn := upgraded.conn
	defer conn.Close()
	workers.Wait()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	_, _, err := conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseGoingAway), "%v", err)
	ctx, cleanup := context.WithTimeout(context.Background(), time.Second)
	defer cleanup()
	require.NoError(t, manager.WaitHandlers(ctx))
}

func TestResponsesWebSocketForcedShutdownCancelsActiveAndQueuedTurns(t *testing.T) {
	manager := lifecycle.New()
	started := make(chan context.Context, 2)
	var calls atomic.Int32
	site := newDrainingResponsesServer(t, manager, func(ctx context.Context, _ *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		calls.Add(1)
		started <- ctx
		return orchestrator.ChatCompletionResult{ChatCompletionStream: &drainingResponsesStream{ctx: ctx, id: "stalled", release: make(chan struct{})}}, nil
	})
	conn := dialResponsesWebSocket(t, site.URL, nil)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	for range 2 {
		require.NoError(t, conn.WriteJSON(gin.H{"type": "response.create", "stream_id": "same", "model": "test", "input": "stalled"}))
	}
	require.NoError(t, conn.WriteJSON(gin.H{"type": "admission-barrier"}))
	output, barrier := false, false
	for !output || !barrier {
		_, event, err := conn.ReadMessage()
		require.NoError(t, err)
		output = output || gjson.GetBytes(event, "type").String() == "response.output_text.delta"
		barrier = barrier || gjson.GetBytes(event, "type").String() == "error"
	}
	active := <-started
	manager.BeginDrain()
	timedOut, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, manager.WaitHandlers(timedOut), context.DeadlineExceeded)
	require.NoError(t, active.Err(), "the drain timeout alone must not cancel admitted work")
	manager.Shutdown(context.DeadlineExceeded)
	ctx, cleanup := context.WithTimeout(context.Background(), time.Second)
	defer cleanup()
	require.NoError(t, manager.WaitHandlers(ctx))
	require.ErrorIs(t, active.Err(), context.Canceled)
	require.EqualValues(t, 1, calls.Load(), "forced shutdown must not dispatch a queued create")
}
