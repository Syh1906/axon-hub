package responses

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const poolFaultDeadline = 2 * time.Second

// Every asynchronous result includes panics, so a failed network fixture cannot
// silently turn into a timeout or crash an unrelated test in the package.
type poolFaultResult[T any] struct {
	value T
	err   error
}

func poolFaultAsync[T any](fn func() (T, error)) <-chan poolFaultResult[T] {
	done := make(chan poolFaultResult[T], 1)
	go func() {
		var result poolFaultResult[T]
		completed := false
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error("panic in Responses WebSocket fault fixture", "panic", recovered)
				result.err = fmt.Errorf("fault fixture panic: %v", recovered)
			}
			if !completed && result.err == nil {
				result.err = errors.New("fault fixture exited without returning a result")
			}
			done <- result
		}()
		result.value, result.err = fn()
		completed = true
	}()
	return done
}

func poolFaultAwait[T any](tb testing.TB, done <-chan poolFaultResult[T]) T {
	tb.Helper()
	select {
	case result := <-done:
		require.NoError(tb, result.err)
		return result.value
	case <-time.After(poolFaultDeadline):
		tb.Fatal("Responses WebSocket operation did not finish within fixture deadline")
		var zero T
		return zero
	}
}

func poolFaultReceive[T any](tb testing.TB, ch <-chan T) T {
	tb.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(poolFaultDeadline):
		tb.Fatal("Responses WebSocket fixture did not reach the requested network phase")
		var zero T
		return zero
	}
}

func poolFaultRaw(conn net.Conn) net.Conn {
	for {
		switch wrapped := conn.(type) {
		case interface{ NetConn() net.Conn }:
			conn = wrapped.NetConn()
		case interface{ Unwrap() net.Conn }:
			conn = wrapped.Unwrap()
		default:
			return conn
		}
	}
}

type poolFaultPeer struct {
	conn *websocket.Conn
	raw  net.Conn
}

type poolFaultServer struct {
	server   *httptest.Server
	accepted chan *poolFaultPeer
	active   atomic.Int64
	stop     chan struct{}
	mu       sync.Mutex
	peers    []*poolFaultPeer
}

func newPoolFaultServer(tb testing.TB, drain bool) *poolFaultServer {
	tb.Helper()
	fixture := &poolFaultServer{accepted: make(chan *poolFaultPeer, 512), stop: make(chan struct{})}
	upgrader := websocket.Upgrader{}
	fixture.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			tb.Errorf("fault fixture upgrade: %v", err)
			return
		}
		raw := poolFaultRaw(conn.NetConn())
		if tcp, ok := raw.(*net.TCPConn); ok && !drain {
			if err := tcp.SetReadBuffer(1024); err != nil {
				tb.Errorf("fault fixture receive buffer: %v", err)
			}
		}
		peer := &poolFaultPeer{conn: conn, raw: raw}
		fixture.mu.Lock()
		fixture.peers = append(fixture.peers, peer)
		fixture.mu.Unlock()
		fixture.active.Add(1)
		defer fixture.active.Add(-1)
		defer raw.Close()
		fixture.accepted <- peer
		if !drain {
			<-fixture.stop
			return
		}
		for {
			_, reader, err := conn.NextReader()
			if err != nil {
				return
			}
			if _, err := io.Copy(io.Discard, reader); err != nil {
				return
			}
		}
	}))
	tb.Cleanup(func() {
		close(fixture.stop)
		fixture.mu.Lock()
		for _, peer := range fixture.peers {
			_ = peer.raw.Close()
		}
		fixture.mu.Unlock()
		fixture.server.Close()
	})
	return fixture
}

type poolFaultObservedConn struct {
	net.Conn
	pending   atomic.Int32
	bytes     atomic.Int64
	writeGate atomic.Pointer[chan struct{}]
}

func (c *poolFaultObservedConn) NetConn() net.Conn { return c.Conn }

type poolFaultUnwrapConn struct{ net.Conn }

func (c *poolFaultUnwrapConn) Unwrap() net.Conn { return c.Conn }

func (c *poolFaultObservedConn) Write(p []byte) (int, error) {
	c.pending.Add(1)
	defer c.pending.Add(-1)
	if gate := c.writeGate.Load(); gate != nil {
		<-*gate
	}
	n, err := c.Conn.Write(p)
	c.bytes.Add(int64(n))
	return n, err
}

// TCP may admit one small control frame even after a large write timed out.
// Hold the actual Gorilla write lock until the competing writer has run;
// the socket itself still produces the deadline error.
func (c *poolFaultObservedConn) holdWrite() func() {
	gate := make(chan struct{})
	c.writeGate.Store(&gate)
	return sync.OnceFunc(func() { c.writeGate.Store(nil); close(gate) })
}

type poolFaultClient struct {
	executor *WebSocketExecutor
	raws     chan *poolFaultObservedConn
	mu       sync.Mutex
	allRaw   []net.Conn
}

func newPoolFaultClient(tb testing.TB, proxy func(*http.Request) (*url.URL, error)) *poolFaultClient {
	tb.Helper()
	fixture := &poolFaultClient{executor: NewWebSocketExecutor(nil), raws: make(chan *poolFaultObservedConn, 512)}
	fixture.executor.dialer.Proxy = proxy
	fixture.executor.dialer.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // Local ephemeral TLS certificate.
	fixture.executor.dialer.NetDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{Timeout: poolFaultDeadline}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if tcp, ok := conn.(*net.TCPConn); ok {
			if err := tcp.SetWriteBuffer(1024); err != nil {
				_ = conn.Close()
				return nil, err
			}
		}
		observed := &poolFaultObservedConn{Conn: conn}
		fixture.mu.Lock()
		fixture.allRaw = append(fixture.allRaw, observed)
		fixture.mu.Unlock()
		fixture.raws <- observed
		if proxy != nil {
			return &poolFaultUnwrapConn{Conn: observed}, nil
		}
		return observed, nil
	}
	tb.Cleanup(func() {
		// Close raw sockets first even after a lock-order assertion fails. This
		// unblocks the actual network writer before waiting for pool cleanup.
		fixture.mu.Lock()
		for _, raw := range fixture.allRaw {
			_ = raw.Close()
		}
		fixture.mu.Unlock()
		poolFaultAwait(tb, poolFaultAsync(func() (struct{}, error) { return struct{}{}, fixture.executor.Close() }))
	})
	return fixture
}

func poolFaultRequest(server *poolFaultServer, session string) (*httpclient.Request, string, http.Header) {
	headers := http.Header{webSocketSessionHeader: {session}}
	wsURL := "wss" + strings.TrimPrefix(server.server.URL, "https")
	return &httpclient.Request{URL: server.server.URL, Headers: headers}, wsURL, headers
}

func poolFaultCheckout(tb testing.TB, client *poolFaultClient, server *poolFaultServer, session string) (*pooledWebSocketConn, *poolFaultObservedConn) {
	tb.Helper()
	request, wsURL, headers := poolFaultRequest(server, session)
	key, bypass := client.executor.poolKey(webSocketTestContext(), request, wsURL, headers)
	require.Empty(tb, bypass)
	ctx, cancel := context.WithTimeout(webSocketTestContext(), poolFaultDeadline)
	defer cancel()
	pc, err := client.executor.checkout(ctx, request, headers, key, false, false)
	require.NoError(tb, err)
	poolFaultReceive(tb, server.accepted)
	return pc, poolFaultReceive(tb, client.raws)
}

func poolFaultLease(executor *WebSocketExecutor, pc *pooledWebSocketConn) *webSocketLease {
	return &webSocketLease{owner: executor, pooled: pc, conn: pc.conn, generation: pc.generation}
}

func poolFaultAssertRetired(tb testing.TB, pc *pooledWebSocketConn) {
	tb.Helper()
	pc.mu.Lock()
	unusable, closed, retired := pc.unusable, pc.closed, pc.retired
	retained, input, responseID := pc.retainedBytes, len(pc.lastInput), pc.lastResponseID
	pc.mu.Unlock()
	require.True(tb, unusable)
	require.True(tb, closed)
	require.True(tb, retired)
	require.Zero(tb, retained)
	require.Zero(tb, input)
	require.Empty(tb, responseID)
	if pc.readerExited != nil {
		poolFaultReceive(tb, pc.readerExited)
	}
}

// Saturating the TCP send queue directly leaves TLS with no active Write and
// no cached TLS write error. tls.Close would therefore try a blocked close_notify
// on this real socket unless the fault path closes the underlying TCP first.
func poolFaultSaturate(raw net.Conn) error {
	raw = poolFaultRaw(raw)
	if err := raw.SetWriteDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
		return err
	}
	buffer := make([]byte, 64<<10)
	var total int
	for {
		n, err := raw.Write(buffer)
		total += n
		if err != nil {
			var timeout net.Error
			if !errors.As(err, &timeout) || !timeout.Timeout() {
				return fmt.Errorf("fixture did not stop on genuine TCP backpressure: %w", err)
			}
			break
		}
	}
	if total == 0 {
		return errors.New("fixture filled no TCP send queue bytes")
	}
	return raw.SetWriteDeadline(time.Time{})
}

func poolFaultFast(tb testing.TB, fn func() error) {
	tb.Helper()
	elapsed := poolFaultAwait(tb, poolFaultAsync(func() (time.Duration, error) {
		started := time.Now()
		err := fn()
		return time.Since(started), err
	}))
	require.Less(tb, elapsed, 50*time.Millisecond, "fault termination must not enter TLS close_notify's extra timeout")
}

func newPoolFaultProxy(tb testing.TB) func(*http.Request) (*url.URL, error) {
	tb.Helper()
	var mu sync.Mutex
	var connections []net.Conn
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		upstream, err := net.DialTimeout("tcp", r.Host, poolFaultDeadline)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		downstream, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = upstream.Close()
			tb.Errorf("CONNECT hijack: %v", err)
			return
		}
		mu.Lock()
		connections = append(connections, upstream, downstream)
		mu.Unlock()
		defer upstream.Close()
		defer downstream.Close()
		if _, err := io.WriteString(downstream, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		forward := poolFaultAsync(func() (int64, error) {
			n, _ := io.Copy(upstream, buffered.Reader)
			_ = upstream.Close()
			return n, nil
		})
		_, _ = io.Copy(downstream, upstream)
		_ = downstream.Close()
		<-forward
	}))
	tb.Cleanup(func() {
		mu.Lock()
		for _, conn := range connections {
			_ = conn.Close()
		}
		mu.Unlock()
		proxy.Close()
	})
	parsed, err := url.Parse(proxy.URL)
	require.NoError(tb, err)
	return http.ProxyURL(parsed)
}

func TestResponsesWebSocketPoolFaultBlockedTLSDoesNotSerializeSessions(t *testing.T) {
	for _, proxied := range []bool{false, true} {
		t.Run(fmt.Sprintf("proxy=%t", proxied), func(t *testing.T) {
			poolFaultBlockedTLSDoesNotSerializeSessions(t, proxied)
		})
	}
}

func poolFaultBlockedTLSDoesNotSerializeSessions(t *testing.T, proxied bool) {
	t.Helper()
	server := newPoolFaultServer(t, false)
	var proxy func(*http.Request) (*url.URL, error)
	if proxied {
		proxy = newPoolFaultProxy(t)
	}
	client := newPoolFaultClient(t, proxy)
	executor := client.executor
	var retained atomic.Int64
	executor.retainedBudget = shared.NewConnectionBudget(64<<20, func(delta int) bool {
		retained.Add(int64(delta))
		return true
	}, nil)
	pc, raw := poolFaultCheckout(t, client, server, "blocked-A")
	lease := poolFaultLease(executor, pc)
	input := []json.RawMessage{json.RawMessage(`"retained history"`)}
	require.True(t, pc.rememberTurn(input, "parent-A", 1<<20))
	require.Positive(t, retained.Load())
	payload := webSocketCreatePayload{"type": json.RawMessage(`"response.create"`), "input": json.RawMessage(`"` + strings.Repeat("x", 13<<20) + `"`)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	write := poolFaultAsync(func() (int, error) { return lease.write(ctx, payload, nil, &httpclient.WebSocketTimings{}) })
	require.Eventually(t, func() bool { return raw.pending.Load() > 0 }, poolFaultDeadline, time.Millisecond)
	select {
	case result := <-write:
		t.Fatalf("TLS write unexpectedly finished before cancellation: %+v", result)
	case <-time.After(15 * time.Millisecond):
	}
	require.Positive(t, raw.pending.Load(), "fixture must remain blocked inside real TCP Write, not JSON encoding")
	if !pc.mu.TryLock() {
		t.Fatal("business socket Write holds pc.mu and blocks the reader/pool lock order")
	}
	pc.mu.Unlock()

	poolFaultAwait(t, poolFaultAsync(func() (struct{}, error) {
		request, wsURL, headers := poolFaultRequest(server, "unrelated-B")
		key, _ := executor.poolKey(webSocketTestContext(), request, wsURL, headers)
		operation, stop := context.WithTimeout(context.Background(), poolFaultDeadline)
		defer stop()
		other, err := executor.checkout(operation, request, headers, key, false, false)
		if err != nil {
			return struct{}{}, err
		}
		executor.releasePooled(other, false, false)
		started := time.Now()
		reused, err := executor.checkout(operation, request, headers, key, false, false)
		if err != nil {
			return struct{}{}, err
		}
		if reused != other {
			return struct{}{}, errors.New("unrelated idle session did not reuse its own socket")
		}
		executor.releasePooled(reused, false, false)
		executor.mu.Lock()
		executor.cleanupExpiredLocked(time.Now())
		executor.mu.Unlock()
		if elapsed := time.Since(started); elapsed >= 50*time.Millisecond {
			return struct{}{}, fmt.Errorf("unrelated reuse/release/cleanup blocked for %s", elapsed)
		}
		return struct{}{}, executor.Close()
	}))
	require.Len(t, pc.inFlight, 1, "Close must leave the active lease's slot alone")
	started := time.Now()
	cancel()
	result := poolFaultReceive(t, write)
	require.ErrorIs(t, result.err, httpclient.ErrRequestMayHaveExecuted)
	require.Less(t, time.Since(started), 50*time.Millisecond)
	executor.evict(pc)
	executor.evict(pc)
	require.Len(t, pc.inFlight, 1, "retire must not steal the active lease's slot")
	lease.release(true)
	lease.release(true)
	require.Empty(t, pc.inFlight)
	poolFaultAssertRetired(t, pc)
	require.Zero(t, retained.Load(), "repeated retirement must neither leak nor double-return history bytes")
	require.True(t, executor.retainedBudget.Replace(0, 64<<20), "retirement must return retained-history budget exactly once")
	executor.retainedBudget.Replace(64<<20, 0)
}

// Done is evaluated only after checkout/acquireContinuation has selected its
// old socket and is about to wait for that socket's occupied inFlight slot.
type poolFaultWaitContext struct {
	context.Context
	reached chan struct{}
	once    sync.Once
}

func (c *poolFaultWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.reached) })
	return c.Context.Done()
}

func TestResponsesWebSocketPoolFaultOldWaiterCannotWriteRetiredGeneration(t *testing.T) {
	for _, continuation := range []bool{false, true} {
		t.Run(fmt.Sprintf("continuation=%t", continuation), func(t *testing.T) {
			server := newPoolFaultServer(t, false)
			client := newPoolFaultClient(t, nil)
			executor := client.executor
			old, _ := poolFaultCheckout(t, client, server, "same-session")
			oldLease := poolFaultLease(executor, old)
			require.True(t, old.rememberTurn([]json.RawMessage{json.RawMessage(`"history"`)}, "old-parent", 1<<20))
			request, wsURL, headers := poolFaultRequest(server, "same-session")
			base, cancel := context.WithTimeout(webSocketTestContext(), poolFaultDeadline)
			defer cancel()
			ctx := &poolFaultWaitContext{Context: base, reached: make(chan struct{})}
			var unsafeOld atomic.Int32
			waiter := poolFaultAsync(func() (uint64, error) {
				var lease *webSocketLease
				var err error
				if continuation {
					lease, err = executor.acquireContinuation(ctx, request, wsURL, headers, "old-parent")
				} else {
					var pc *pooledWebSocketConn
					pc, err = executor.checkout(ctx, request, headers, old.key, false, false)
					if err == nil {
						lease = poolFaultLease(executor, pc)
					}
				}
				if err != nil {
					if continuation && shared.IsResponsesRecoveryError(err) {
						return 0, nil
					}
					return 0, err
				}
				defer lease.release(false)
				_, err = lease.write(ctx, webSocketCreatePayload{"input": json.RawMessage(`"new turn"`)}, func() {
					if lease.generation == old.generation {
						unsafeOld.Add(1)
					}
				}, &httpclient.WebSocketTimings{})
				if lease.generation == old.generation {
					return old.generation, fmt.Errorf("acquire returned a retired generation (write error=%v)", err)
				}
				return lease.generation, err
			})
			poolFaultReceive(t, ctx.reached)
			executor.evict(old)
			require.Len(t, old.inFlight, 1)
			// The old consumer still owns its slot. Retirement, not that
			// consumer's eventual release, must wake a checkout waiter.
			generation := poolFaultAwait(t, waiter)
			require.Len(t, old.inFlight, 1)
			if !continuation {
				require.NotZero(t, generation)
				require.NotEqual(t, old.generation, generation)
			}
			// Only now inspect the new lease; never race a second proactive
			// dial against the waiter's own replacement connection.
			requestKey, _ := executor.poolKey(webSocketTestContext(), request, wsURL, headers)
			pc, err := executor.checkout(base, request, headers, requestKey, false, false)
			require.NoError(t, err)
			require.NotEqual(t, old.generation, pc.generation)
			if !continuation {
				require.Equal(t, generation, pc.generation)
			}
			executor.releasePooled(pc, false, false)
			oldLease.release(true)
			oldLease.release(true)
			require.Zero(t, unsafeOld.Load(), "OnReplayUnsafe must never run for the old generation")
			require.Empty(t, old.inFlight)
			require.Empty(t, pc.inFlight)
			poolFaultAssertRetired(t, old)
			poolFaultFast(t, executor.Close)
			require.True(t, executor.retainedBudget.Replace(0, 64<<20))
			executor.retainedBudget.Replace(64<<20, 0)
		})
	}
}

func TestResponsesWebSocketPoolFaultReadErrorPublishesBeforeRetireLock(t *testing.T) {
	server := newPoolFaultServer(t, false)
	client := newPoolFaultClient(t, nil)
	pc, _ := poolFaultCheckout(t, client, server, "read-error")
	peer := server.peers[0]
	require.True(t, pc.rememberTurn(nil, "parent", 0))
	lease := poolFaultLease(client.executor, pc)
	func() {
		client.executor.mu.Lock()
		defer client.executor.mu.Unlock()
		require.NoError(t, peer.raw.Close())
		require.Eventually(t, func() bool {
			if !pc.mu.TryLock() {
				return false
			}
			defer pc.mu.Unlock()
			return pc.readErr != nil && pc.unusable
		}, poolFaultDeadline, time.Millisecond, "reader must publish unusable without reversing pc.mu -> e.mu")
		require.False(t, pc.canContinue("parent", pc.generation, time.Now(), time.Hour, time.Hour))
		var unsafe atomic.Int32
		_, err := lease.write(context.Background(), webSocketCreatePayload{"input": json.RawMessage(`"x"`)}, func() { unsafe.Add(1) }, &httpclient.WebSocketTimings{})
		require.Error(t, err)
		require.Zero(t, unsafe.Load())
	}()
	poolFaultAwait(t, poolFaultAsync(func() (struct{}, error) {
		lease.release(true)
		lease.release(true)
		return struct{}{}, nil
	}))
	poolFaultAssertRetired(t, pc)
	require.Empty(t, pc.inFlight)
}

func TestResponsesWebSocketPoolFaultTLSFastClose(t *testing.T) {
	for _, proxied := range []bool{false, true} {
		for _, mode := range []string{"pooled", "unpooled", "duplicate", "pool-full", "shutdown-dial"} {
			t.Run(fmt.Sprintf("proxy=%t/%s", proxied, mode), func(t *testing.T) {
				server := newPoolFaultServer(t, false)
				var proxy func(*http.Request) (*url.URL, error)
				if proxied {
					proxy = newPoolFaultProxy(t)
				}
				client := newPoolFaultClient(t, proxy)
				executor := client.executor
				if mode == "unpooled" {
					request, wsURL, headers := poolFaultRequest(server, "")
					lease, err := executor.acquire(context.Background(), request, wsURL, headers, nil)
					require.NoError(t, err)
					poolFaultReceive(t, server.accepted)
					require.NoError(t, poolFaultSaturate(poolFaultReceive(t, client.raws)))
					poolFaultFast(t, func() error { lease.release(true); return nil })
					return
				}
				pc, raw := poolFaultCheckout(t, client, server, "existing")
				lease := poolFaultLease(executor, pc)
				defer lease.release(true)
				if mode == "pooled" {
					require.NoError(t, poolFaultSaturate(raw))
					poolFaultFast(t, func() error { executor.evict(pc); return nil })
					require.Len(t, pc.inFlight, 1)
					poolFaultAssertRetired(t, pc)
					return
				}
				request, _, headers := poolFaultRequest(server, "existing")
				// The server can finish Upgrade before Gorilla clears the client's
				// handshake deadline. Saturate only after that final SetDeadline.
				upgraded := make(chan struct{})
				request.ResponsesWebSocket = &httpclient.ResponsesWebSocketPolicy{Observe: func(o httpclient.WebSocketObservation) {
					if o.Reason == "accepted" {
						close(upgraded)
					}
				}}
				key := pc.key
				if mode == "pool-full" {
					executor.maxPoolSize = 1
					key.SessionID, key.Slot = "overflow", 1
				}
				ctx, cancel := context.WithTimeout(context.Background(), poolFaultDeadline)
				defer cancel()
				executor.mu.Lock()
				pending := poolFaultAsync(func() (*pooledWebSocketConn, error) { return executor.dialPooled(ctx, request, key, headers.Clone()) })
				func() {
					defer executor.mu.Unlock()
					poolFaultReceive(t, server.accepted)
					poolFaultReceive(t, upgraded)
					require.NoError(t, poolFaultSaturate(poolFaultReceive(t, client.raws)))
					if mode == "shutdown-dial" {
						executor.closed = true
						cancel()
					}
				}()
				started := time.Now()
				result := poolFaultReceive(t, pending)
				require.Less(t, time.Since(started), 50*time.Millisecond, "discarding a new TLS socket must use fault fast-close")
				if mode == "duplicate" {
					require.NoError(t, result.err)
					require.Nil(t, result.value)
					require.Same(t, pc, executor.pool[key])
					require.Len(t, pc.inFlight, 1)
				} else {
					require.Error(t, result.err)
					if mode == "pool-full" {
						require.ErrorIs(t, result.err, errWebSocketPoolFull)
					} else {
						require.ErrorIs(t, result.err, context.Canceled)
					}
				}
			})
		}
	}
}

func TestResponsesWebSocketPoolFaultClose128IdleTLS(t *testing.T) {
	server := newPoolFaultServer(t, false)
	client := newPoolFaultClient(t, nil)
	connections := make([]*pooledWebSocketConn, 128)
	saturation := make([]<-chan poolFaultResult[struct{}], 0, len(connections))
	for i := range connections {
		pc, raw := poolFaultCheckout(t, client, server, fmt.Sprintf("idle-%03d", i))
		connections[i] = pc
		client.executor.releasePooled(pc, false, false)
		saturation = append(saturation, poolFaultAsync(func() (struct{}, error) {
			return struct{}{}, poolFaultSaturate(raw)
		}))
	}
	for _, done := range saturation {
		poolFaultAwait(t, done)
	}
	started := time.Now()
	poolFaultAwait(t, poolFaultAsync(func() (struct{}, error) { return struct{}{}, client.executor.Close() }))
	require.Less(t, time.Since(started), time.Second, "128 idle TLS closes must share a bounded shutdown deadline")
	for _, pc := range connections {
		poolFaultAssertRetired(t, pc)
		require.Empty(t, pc.inFlight)
	}
	client.executor.mu.Lock()
	remaining := len(client.executor.pool)
	client.executor.mu.Unlock()
	require.Zero(t, remaining)
}

func TestResponsesWebSocketPoolFaultMultipleExecutorsReturnResources(t *testing.T) {
	server := newPoolFaultServer(t, true)
	beforeGoroutines := runtime.NumGoroutine()
	var before, live, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	clients := make([]*poolFaultClient, 4)
	var connections []*pooledWebSocketConn
	var retained atomic.Int64
	for i := range clients {
		clients[i] = newPoolFaultClient(t, nil)
		clients[i].executor.retainedBudget = shared.NewConnectionBudget(64<<20, func(delta int) bool {
			retained.Add(int64(delta))
			return true
		}, nil)
		for j := range 32 {
			pc, _ := poolFaultCheckout(t, clients[i], server, fmt.Sprintf("resource-%d-%d", i, j))
			require.True(t, pc.rememberTurn([]json.RawMessage{json.RawMessage(`"` + strings.Repeat("h", 8192) + `"`)}, "parent", 1<<20))
			clients[i].executor.releasePooled(pc, false, false)
			connections = append(connections, pc)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&live)
	require.Positive(t, retained.Load())
	for _, client := range clients {
		poolFaultAwait(t, poolFaultAsync(func() (struct{}, error) { return struct{}{}, client.executor.Close() }))
		require.True(t, client.executor.retainedBudget.Replace(0, 64<<20), "executor retirement leaked retained history budget")
		client.executor.retainedBudget.Replace(64<<20, 0)
	}
	for _, pc := range connections {
		poolFaultAssertRetired(t, pc)
		require.Empty(t, pc.inFlight)
	}
	require.Zero(t, retained.Load(), "multiple executors must return their exact shared-budget deltas")
	require.Eventually(t, func() bool { return server.active.Load() == 0 }, poolFaultDeadline, time.Millisecond)
	connections, clients = nil, nil
	server.mu.Lock()
	server.peers = nil
	server.mu.Unlock()
	require.Eventually(t, func() bool { return runtime.NumGoroutine() <= beforeGoroutines+8 }, poolFaultDeadline, time.Millisecond, "pool readers and executor cleanup goroutines must exit")
	runtime.GC()
	runtime.ReadMemStats(&after)
	require.Less(t, after.HeapAlloc, live.HeapAlloc, "closed executor histories and TLS buffers must be collectable")
	t.Logf("128 TLS sockets / 4 executors: live heap delta=%d B; after-close heap delta=%d B; goroutines before=%d after=%d", int64(live.HeapAlloc)-int64(before.HeapAlloc), int64(after.HeapAlloc)-int64(before.HeapAlloc), beforeGoroutines, runtime.NumGoroutine())
}
