package responses

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

type gracefulNetworkPeer struct {
	conn       *websocket.Conn
	closeFrame chan int
	stopped    chan struct{}
}

type gracefulNetworkRawConn struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

func (c *gracefulNetworkRawConn) Close() error {
	var err error
	c.once.Do(func() {
		err = c.Conn.Close()
		close(c.closed)
	})
	return err
}

type gracefulNetworkTLSConn struct {
	*tls.Conn
	raw        *gracefulNetworkRawConn
	peerMu     sync.Mutex
	peer       *gracefulNetworkPeer
	closeStart chan struct{}
	closeDone  chan struct{}
	saturated  chan error
	once       sync.Once
}

func (c *gracefulNetworkTLSConn) NetConn() net.Conn { return c.Conn.NetConn() }

func (c *gracefulNetworkTLSConn) Close() error {
	c.once.Do(func() {
		close(c.closeStart)
		defer close(c.closeDone)
		raw := c.NetConn()
		c.peerMu.Lock()
		peer := c.peer
		c.peerMu.Unlock()
		// Early upgrade cleanup has no WS peer yet. Fault fast-close also
		// never sends WS Close, so the real raw Close wakes this wait instead
		// of adding a separate per-connection fixture timeout.
		if peer != nil {
			select {
			case <-peer.stopped:
				// Congestion begins only after the actual WS Close arrived.
				// Raw fast-close may already have won the shared deadline.
				select {
				case <-c.raw.closed:
				default:
					c.saturated <- poolFaultSaturate(raw)
				}
			case <-c.raw.closed:
			}
		}
		_ = c.Conn.Close()
	})
	return nil
}

type gracefulNetworkFixture struct {
	server   *httptest.Server
	client   *poolFaultClient
	mu       sync.Mutex
	peers    []*gracefulNetworkPeer
	stop     chan struct{}
	accepted chan *gracefulNetworkPeer
}

func newGracefulNetworkFixture(t *testing.T) *gracefulNetworkFixture {
	t.Helper()
	f := &gracefulNetworkFixture{stop: make(chan struct{})}
	accepted := make(chan *gracefulNetworkPeer, 128)
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("graceful network upgrade: %v", err)
			return
		}
		raw := poolFaultRaw(conn.NetConn())
		defer raw.Close()
		if tcp, ok := raw.(*net.TCPConn); ok {
			if err := tcp.SetReadBuffer(1024); err != nil {
				t.Errorf("graceful peer receive buffer: %v", err)
			}
		}
		peer := &gracefulNetworkPeer{conn: conn, closeFrame: make(chan int, 1), stopped: make(chan struct{})}
		conn.SetCloseHandler(func(code int, _ string) error {
			peer.closeFrame <- code
			close(peer.stopped)
			// Do not read TLS again, and do not send a WS Close response.
			return nil
		})
		f.mu.Lock()
		f.peers = append(f.peers, peer)
		f.mu.Unlock()
		accepted <- peer
		_, _, _ = conn.NextReader()
		<-f.stop
	}))
	f.client = newPoolFaultClient(t, nil)
	f.client.executor.dialer.NetDialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		raw, err := (&net.Dialer{Timeout: poolFaultDeadline}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if tcp, ok := raw.(*net.TCPConn); ok {
			if err := tcp.SetWriteBuffer(1024); err != nil {
				_ = raw.Close()
				return nil, err
			}
		}
		tracked := &gracefulNetworkRawConn{Conn: raw, closed: make(chan struct{})}
		f.client.mu.Lock()
		f.client.allRaw = append(f.client.allRaw, tracked)
		f.client.mu.Unlock()
		secure := tls.Client(tracked, &tls.Config{InsecureSkipVerify: true})
		if err := secure.HandshakeContext(ctx); err != nil {
			_ = tracked.Close()
			return nil, err
		}
		// Upgrade happens after NetDialTLSContext returns. Bind the peer
		// lazily before an executor Close can reach the TLS wrapper.
		wrapped := &gracefulNetworkTLSConn{Conn: secure, raw: tracked, closeStart: make(chan struct{}), closeDone: make(chan struct{}), saturated: make(chan error, 1)}
		return wrapped, nil
	}
	t.Cleanup(func() {
		close(f.stop)
		f.mu.Lock()
		for _, peer := range f.peers {
			_ = poolFaultRaw(peer.conn.NetConn()).Close()
		}
		f.mu.Unlock()
		f.server.Close()
	})
	// The channel is consumed synchronously by checkout, one socket at a
	// time, so each TLS wrapper is bound to its actual upgraded peer.
	f.accepted = accepted
	return f
}

func (f *gracefulNetworkFixture) checkout(t *testing.T, session string) *pooledWebSocketConn {
	t.Helper()
	request := heartbeatNetworkRequest(&heartbeatNetworkServer{server: f.server}, "off", session)
	wsURL := "wss" + strings.TrimPrefix(f.server.URL, "https")
	key, bypass := f.client.executor.poolKey(webSocketTestContext(), request, wsURL, request.Headers)
	require.Empty(t, bypass)
	pc, err := f.client.executor.checkout(webSocketTestContext(), request, request.Headers, key, false, false)
	require.NoError(t, err)
	peer := poolFaultReceive(t, f.accepted)
	wrapper := pc.conn.NetConn().(*gracefulNetworkTLSConn)
	wrapper.peerMu.Lock()
	wrapper.peer = peer
	wrapper.peerMu.Unlock()
	f.client.executor.releasePooled(pc, false, false)
	return pc
}

func TestResponsesWebSocketGracefulNetworkExpiryBoundsTLSNotifyTail(t *testing.T) {
	f := newGracefulNetworkFixture(t)
	f.client.executor.idleTTL = 25 * time.Millisecond
	pc := f.checkout(t, t.Name())
	wrapped := pc.conn.NetConn().(*gracefulNetworkTLSConn)
	started := time.Now()
	code := poolFaultReceive(t, wrapped.peer.closeFrame)
	require.Equal(t, websocket.CloseNormalClosure, code)
	poolFaultReceive(t, wrapped.closeStart)
	require.NoError(t, poolFaultReceive(t, wrapped.saturated), "fixture must fill the real TCP queue before TLS close_notify")
	poolFaultReceive(t, wrapped.closeDone)
	poolFaultReceive(t, pc.readerExited)
	require.Less(t, time.Since(started), 800*time.Millisecond, "TLS close_notify must not add its own five-second tail to the 500ms expiry budget")
	poolFaultAssertRetired(t, pc)
}

func TestResponsesWebSocketGracefulNetworkCheckoutSkipsSlowRetirement(t *testing.T) {
	for _, reason := range []string{"capacity", "expired"} {
		t.Run(reason, func(t *testing.T) {
			f := newGracefulNetworkFixture(t)
			e := f.client.executor
			e.maxPoolSize = 1
			old := f.checkout(t, "old")
			wrapped := old.conn.NetConn().(*gracefulNetworkTLSConn)
			if reason == "expired" {
				old.mu.Lock()
				old.createdAt = time.Now().Add(-e.maxLifetime)
				old.mu.Unlock()
			}
			current := f.checkout(t, "current")
			require.NotSame(t, old, current)
			require.Equal(t, reason, old.closeReason)
			require.Equal(t, websocket.CloseNormalClosure, poolFaultReceive(t, wrapped.peer.closeFrame))
			require.NoError(t, poolFaultReceive(t, wrapped.saturated))
			select {
			case <-wrapped.closeDone:
				t.Fatal("the replacement checkout waited for an unrelated TLS close")
			default:
			}
			// Keep the replacement active so drain has only the outstanding
			// asynchronous retirement to join.
			current.inFlight <- struct{}{}
			defer e.releasePooled(current, true, false)
			require.NoError(t, e.Close())
			for _, done := range []<-chan struct{}{wrapped.closeDone, old.readerExited} {
				select {
				case <-done:
				default:
					t.Fatal("shutdown returned before the detached TLS socket and reader exited")
				}
			}
		})
	}
}

func TestResponsesWebSocketGracefulNetworkSaturationFastClosesOverflow(t *testing.T) {
	f := newGracefulNetworkFixture(t)
	e := f.client.executor
	connections := make([]*pooledWebSocketConn, maxIdleClosers+1)
	for i := range connections {
		connections[i] = f.checkout(t, fmt.Sprintf("old-%d", i))
	}
	for _, pc := range connections {
		pc.mu.Lock()
		pc.createdAt = time.Now().Add(-e.maxLifetime)
		pc.mu.Unlock()
	}
	f.checkout(t, "replacement")
	var fast, pending int
	for _, pc := range connections {
		wrapped := pc.conn.NetConn().(*gracefulNetworkTLSConn)
		select {
		case <-wrapped.raw.closed:
			fast++
			select {
			case <-wrapped.peer.stopped:
				t.Fatal("saturated cleanup waited for WS Close before aborting")
			default:
			}
		default:
			pending++
		}
	}
	require.Equal(t, 1, fast)
	require.Equal(t, maxIdleClosers, pending)
}

func TestResponsesWebSocketGracefulNetworkShutdown128HasOneDeadline(t *testing.T) {
	f := newGracefulNetworkFixture(t)
	connections := make([]*pooledWebSocketConn, 128)
	for i := range connections {
		connections[i] = f.checkout(t, fmt.Sprintf("drain-%03d", i))
	}
	started := time.Now()
	deadline, cancel := context.WithDeadline(t.Context(), started.Add(1300*time.Millisecond))
	defer cancel()
	shutdown := poolFaultAsync(func() (struct{}, error) { return struct{}{}, f.client.executor.Close() })
	var result poolFaultResult[struct{}]
	select {
	case result = <-shutdown:
	case <-deadline.Done():
		t.Fatal("128 TLS shutdown exceeded the shared completion deadline")
	}
	if result.err != nil {
		require.True(t, errors.Is(result.err, context.DeadlineExceeded), "only the shared drain cutoff may fail shutdown: %v", result.err)
	}
	require.Less(t, time.Since(started), 1300*time.Millisecond, "128 TLS closes cannot each consume an independent shutdown budget")
	var polite int
	for _, pc := range connections {
		wrapped := pc.conn.NetConn().(*gracefulNetworkTLSConn)
		select {
		case code := <-wrapped.peer.closeFrame:
			require.Equal(t, websocket.CloseGoingAway, code)
			polite++
		default:
		}
		select {
		case <-wrapped.raw.closed:
		case <-deadline.Done():
			t.Fatal("a raw TCP socket remained open past the shared shutdown deadline")
		}
		select {
		case <-pc.readerExited:
		case <-deadline.Done():
			t.Fatal("a pooled reader remained running past the shared shutdown deadline")
		}
		select {
		case <-wrapped.closeStart:
			select {
			case <-wrapped.closeDone:
			case <-deadline.Done():
				t.Fatal("a TLS fixture Close remained blocked after raw TCP shutdown")
			}
		default:
		}
		require.Empty(t, pc.inFlight)
		_, err := poolFaultRaw(pc.conn.NetConn()).Write([]byte{1})
		require.Error(t, err, "every raw TCP socket must be closed at drain completion")
	}
	require.Less(t, time.Since(started), 1300*time.Millisecond, "all TCP closes and reader exits must fit the same deadline, not one wait per socket")
	require.Positive(t, polite, "graceful drain must actually send WS Close before its cutoff")
}
