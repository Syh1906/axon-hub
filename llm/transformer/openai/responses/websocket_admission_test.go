package responses

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestWebSocketMessageAdmissionPreservesUnusedAndReusedSocket(t *testing.T) {
	const limit = 256
	const connectionID = "0123456789abcdef0123456789abcdef"
	var upgrades atomic.Int32
	frames := make(chan []byte, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrades.Add(1)
		if r.Header.Get(WebSocketConnectionHeader) != "1" {
			t.Error("missing connection ID negotiation")
		}
		conn, err := new(websocket.Upgrader).Upgrade(w, r, http.Header{MaxMessageBytesHeader: {strconv.Itoa(limit)}, WebSocketConnectionHeader: {connectionID}})
		if err != nil {
			return
		}
		defer conn.Close()
		for i := 1; ; i++ {
			_, p, err := conn.ReadMessage()
			if err != nil {
				return
			}
			frames <- p
			if conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, `{"type":"response.completed","response":{"status":"completed","id":"r%d","output":[]}}`, i)) != nil {
				return
			}
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(shared.WithSessionID(shared.WithResponsesWebSocket(webSocketTestContext()), "oversized"), 5*time.Second)
	defer cancel()
	e := NewWebSocketExecutor(nil)
	defer e.Close()
	writes := 0
	call := func(input string, parent string, reject bool) *httpclient.WebSocketTimings {
		t.Helper()
		body := fmt.Appendf(nil, `{"input":%q%s}`, input, parent)
		trace := new(httpclient.TransportTrace)
		_, err := e.Do(ctx, &httpclient.Request{URL: server.URL, Body: body, OnReplayUnsafe: func() { writes++ }, TransportTrace: trace})
		if reject {
			require.ErrorIs(t, err, httpclient.ErrWebSocketMessageTooLarge)
			require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
			require.NotErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			require.False(t, trace.UploadedBody())
		} else {
			require.NoError(t, err)
		}
		require.False(t, trace.Snapshot().HTTPObserved)
		return trace.Snapshot().WebSocket
	}
	// The newline alone takes the first message over the negotiated limit.
	size := limit - len(`{"input":"","type":"response.create"}`)
	first := call(strings.Repeat("x", size), "", true)
	require.Equal(t, limit+1, first.Write.Submitted)
	require.Zero(t, first.Write.Flushed)
	require.Zero(t, writes)
	e.mu.Lock()
	var pc *pooledWebSocketConn
	for _, p := range e.pool {
		pc = p
	}
	e.mu.Unlock()
	require.NotNil(t, pc)
	pc.mu.Lock()
	used := pc.used
	pc.mu.Unlock()
	require.False(t, used)
	require.Empty(t, pc.inFlight)
	accepted := call(strings.Repeat("x", size-1), "", false)
	require.Equal(t, "new", accepted.Connection)
	require.Equal(t, limit, len(<-frames))
	require.EqualValues(t, 1, accepted.TurnSeq)
	require.Equal(t, connectionID, accepted.ConnectionID)
	_, last, _ := pc.poolState(time.Now(), e.maxLifetime)
	const parent = `,"previous_response_id":"r1"`
	call(strings.Repeat("x", size), parent, true)
	closed, after, _ := pc.poolState(time.Now(), e.maxLifetime)
	require.False(t, closed)
	require.Equal(t, last, after)
	require.Empty(t, pc.inFlight)
	require.Equal(t, 1, writes)
	child := call("<&>", parent, false)
	require.Equal(t, "r1", gjson.GetBytes(<-frames, "previous_response_id").Str)
	require.Equal(t, "reused", child.Connection)
	require.EqualValues(t, 2, child.TurnSeq)
	require.Equal(t, accepted.Generation, child.Generation)
	require.Equal(t, 2, writes)
	require.EqualValues(t, 1, upgrades.Load())
}

func TestWebSocketLimitAfterRestoreAndUnpooled(t *testing.T) {
	for _, hint := range []string{"", "0", "invalid", "40"} {
		for _, pooled := range []bool{false, true} {
			t.Run(fmt.Sprintf("hint=%s/pooled=%v", hint, pooled), func(t *testing.T) {
				var frames atomic.Int32
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					h := http.Header{}
					if hint != "" {
						h.Set(MaxMessageBytesHeader, hint)
					}
					conn, err := new(websocket.Upgrader).Upgrade(w, r, h)
					if err != nil {
						return
					}
					defer conn.Close()
					_, p, err := conn.ReadMessage()
					if err != nil {
						return
					}
					frames.Add(1)
					if gjson.GetBytes(p, "previous_response_id").Exists() {
						t.Error("sent stale parent")
					}
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"fresh","status":"completed","output":[]}}`))
				}))
				defer s.Close()
				e := NewWebSocketExecutor(nil)
				defer e.Close()
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				if pooled {
					ctx = shared.WithSessionID(shared.WithSessionScope(ctx, "owner"), "lane")
				}
				writes, restores := 0, 0
				trace := new(httpclient.TransportTrace)
				policy := &httpclient.ResponsesWebSocketPolicy{RestoreBeforeWrite: func(_ context.Context, r *httpclient.Request) error {
					restores++
					r.Body = fmt.Appendf(nil, `{"input":%q}`, strings.Repeat("a", 300<<10))
					return nil
				}}
				_, err := e.Do(ctx, &httpclient.Request{URL: s.URL, Body: []byte(`{"previous_response_id":"stale","input":"x"}`), TransportTrace: trace, ResponsesWebSocket: policy, OnReplayUnsafe: func() { writes++ }})
				require.Equal(t, 1, restores)
				ws := trace.Snapshot().WebSocket
				require.True(t, ws.Restored)
				require.NotNil(t, ws.Dial.TCPUs)
				if !pooled {
					require.NotNil(t, ws.Close)
					require.Equal(t, "unpooled", ws.Close.Reason)
					require.True(t, ws.Close.RawClose)
					require.GreaterOrEqual(t, ws.Close.DurationUs, int64(0))
				}
				if hint == "40" {
					require.ErrorIs(t, err, httpclient.ErrWebSocketMessageTooLarge)
					require.Zero(t, writes)
					require.Zero(t, frames.Load())
					return
				}
				require.NoError(t, err)
				require.Equal(t, 1, writes)
				require.EqualValues(t, 1, frames.Load())
				require.Equal(t, ws.Write.Submitted, ws.Write.Flushed)
				require.NotNil(t, ws.Write.FirstFlushUs)
				require.LessOrEqual(t, *ws.Write.FirstFlushUs, ws.Write.LastFlushUs)
				require.LessOrEqual(t, ws.Write.LastFlushUs, ws.Write.DurationUs)
				require.Greater(t, ws.FrameBytes, 300<<10)
			})
		}
	}
}

func TestWebSocketHandshakeInterruptedAfterUpgradeRequest(t *testing.T) {
	for _, mode := range []string{"address", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var upgrades, posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !websocket.IsWebSocketUpgrade(r) {
					posts.Add(1)
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				upgrades.Add(1)
				if mode == "cancel" {
					cancel()
				}
				<-r.Context().Done()
			}))
			defer server.Close()
			var result httpclient.WebSocketObservation
			policy := &httpclient.ResponsesWebSocketPolicy{
				VerifiedHTTP: true, HandshakeTimeout: 3 * time.Second,
				BeginDial: func(context.Context) (func(httpclient.WebSocketObservation), error) {
					return func(o httpclient.WebSocketObservation) { result = o }, nil
				},
			}
			r := &httpclient.Request{URL: server.URL, Method: http.MethodPost, Body: []byte(`{"input":"test"}`), ResponsesWebSocket: policy}
			var addressExpired bool
			r.OnHTTPProgress = func(phase httpclient.TransportPhase, _ time.Time) {
				if phase == httpclient.TransportWebSocketStartExpired {
					addressExpired = true
				}
			}
			start := time.Now()
			if mode == "address" {
				r.StartDeadline = start.Add(150 * time.Millisecond)
			}
			client := httpclient.NewHttpClientWithClient(server.Client())
			ws := NewWebSocketExecutor(client)
			defer ws.Close()
			_, err := NewTransportExecutor(client, ws, false).DoStream(ctx, r)
			require.Less(t, time.Since(start), time.Second)
			require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
			require.NotErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			require.Equal(t, "canceled", result.Reason)
			require.Equal(t, mode == "address", addressExpired)
			require.EqualValues(t, 1, upgrades.Load())
			require.Zero(t, posts.Load())
		})
	}
}

func TestWebSocketDialFailurePhase(t *testing.T) {
	for _, kind := range []string{"tls", "timeout", "upgrade_rejected"} {
		t.Run(kind, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if kind == "timeout" {
					<-r.Context().Done()
					return
				}
				w.WriteHeader(http.StatusMethodNotAllowed)
			})
			start := httptest.NewServer
			if kind == "tls" {
				start = httptest.NewTLSServer
			}
			s := start(handler)
			defer s.Close()
			e := NewWebSocketExecutor(nil)
			defer e.Close()
			trace := new(httpclient.TransportTrace)
			policy := &httpclient.ResponsesWebSocketPolicy{HandshakeTimeout: 2 * time.Second}
			if kind == "timeout" {
				policy.HandshakeTimeout = 200 * time.Millisecond
			}
			_, err := e.Do(t.Context(), &httpclient.Request{URL: s.URL, Body: []byte(`{"input":"test"}`), ResponsesWebSocket: policy, TransportTrace: trace})
			require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
			dial := trace.Snapshot().WebSocket.Dial
			require.NotNil(t, dial.TCPUs)
			if kind == "tls" {
				require.NotNil(t, dial.TLSUs)
				require.Nil(t, dial.UpgradeUs)
			} else {
				require.Equal(t, kind, dial.Outcome)
				require.NotNil(t, dial.UpgradeUs)
			}
		})
	}
}

func TestWebSocketUpgradeAndRelayedErrorsAreDifferentEvidence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		reason   string
		frame    string
		fallback bool
	}{
		{"json_nonupgrade", 200, "upgrade_rejected", "", true},
		{"handshake_500", 500, "connection_failed", "", false},
		{"handshake_501", 501, "upgrade_rejected", "", true},
		{"relay_1011", 502, "connection_closed", `{"type":"error","status":502,"code":"upstream_websocket_closed_1011"}`, false},
		{"relay_502", 502, "model_failed", `{"type":"error","status":502,"message":"gateway"}`, false},
		{"relay_504", 504, "model_failed", `{"type":"error","status":504,"message":"timeout"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
					_, _ = w.Write([]byte(`{"id":"http"}`))
					return
				}
				if tc.frame == "" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{"error":"not upgraded"}`))
					return
				}
				conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				if _, _, err = conn.ReadMessage(); err == nil {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(tc.frame))
				}
			}))
			defer s.Close()
			client := httpclient.NewHttpClientWithClient(s.Client())
			defer client.CloseIdleConnections()
			e := NewWebSocketExecutor(client)
			defer e.Close()
			var observed httpclient.WebSocketObservation
			policy := &httpclient.ResponsesWebSocketPolicy{HTTPURL: s.URL, Observe: func(o httpclient.WebSocketObservation) {
				if o.Reason != "accepted" {
					observed = o
				}
			}}
			_, err := NewTransportExecutor(client, e, false).Do(shared.WithResponsesWebSocket(t.Context()), &httpclient.Request{Method: http.MethodPost, URL: s.URL, Body: []byte(`{"input":"hello"}`), ResponsesWebSocket: policy})
			require.Equal(t, tc.reason, observed.Reason)
			if tc.fallback {
				require.NoError(t, err)
				require.EqualValues(t, 1, posts.Load())
			} else {
				require.Error(t, err)
				require.Zero(t, posts.Load())
			}
			if tc.frame != "" {
				require.NotErrorIs(t, err, httpclient.ErrRequestNotSent)
				require.Equal(t, tc.name == "relay_1011", errors.Is(err, httpclient.ErrWebSocketPeerClosed1011))
			}
		})
	}
}

func TestWebSocketDialProtectionCannotBlockReuseOrReplayUnknown(t *testing.T) {
	var upgrades, posts atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			posts.Add(1)
			_, _ = w.Write([]byte(`{"id":"fallback"}`))
			return
		}
		upgrades.Add(1)
		conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			if conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"parent","status":"completed","output":[]}}`)) != nil {
				return
			}
		}
	}))
	defer s.Close()
	client := httpclient.NewHttpClientWithClient(s.Client())
	defer client.CloseIdleConnections()
	e := NewWebSocketExecutor(client)
	defer e.Close()
	transport := NewTransportExecutor(client, e, false)
	ctx := shared.WithSessionID(shared.WithResponsesWebSocket(webSocketTestContext()), "live")
	calls := 0
	policy := &httpclient.ResponsesWebSocketPolicy{HTTPURL: s.URL, BeginDial: func(context.Context) (func(httpclient.WebSocketObservation), error) {
		calls++
		if calls == 1 {
			return func(o httpclient.WebSocketObservation) { require.Equal(t, "accepted", o.Reason) }, nil
		}
		return nil, httpclient.ErrWebSocketDialProtected
	}}
	r := &httpclient.Request{Method: "POST", URL: s.URL, Body: []byte(`{"input":"start"}`), ResponsesWebSocket: policy}
	for range 2 {
		_, err := transport.Do(ctx, r)
		require.NoError(t, err)
	}
	require.Equal(t, 1, calls)
	require.EqualValues(t, 1, upgrades.Load())
	require.Zero(t, posts.Load())
	other := shared.WithSessionID(ctx, "other")
	var fallback string
	r.OnTransportSelected = func(protocol, reason string) {
		if protocol == TransportHTTP {
			fallback = reason
		}
	}
	_, err := transport.Do(other, r)
	require.NoError(t, err)
	require.Equal(t, "websocket_discovery_in_progress", fallback)
	require.EqualValues(t, 1, posts.Load())
	policy.HTTPDisabled = true
	_, err = transport.Do(other, r)
	require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
	require.ErrorIs(t, err, httpclient.ErrWebSocketDialProtected)
	policy.HTTPDisabled = false
	policy.BeginDial = func(context.Context) (func(httpclient.WebSocketObservation), error) {
		return nil, errors.Join(httpclient.ErrRequestNotSent, httpclient.ErrRequestMayHaveExecuted, httpclient.ErrWebSocketDialProtected, shared.ErrResponsesContinuationUnavailable)
	}
	_, err = transport.Do(other, r)
	require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
	require.EqualValues(t, 1, posts.Load())
	require.EqualValues(t, 1, upgrades.Load())
}
