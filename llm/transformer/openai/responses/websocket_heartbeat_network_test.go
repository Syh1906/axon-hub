package responses

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

const (
	heartbeatNetworkSilent int32 = iota
	heartbeatNetworkEcho
	heartbeatNetworkEmpty
	heartbeatNetworkWrong
)

type heartbeatNetworkPeer struct {
	conn     *websocket.Conn
	mode     atomic.Int32
	pings    chan string
	requests chan []byte
	readDone <-chan poolFaultResult[struct{}]
	writeMu  sync.Mutex
}

type heartbeatNetworkServer struct {
	server   *httptest.Server
	accepted chan *heartbeatNetworkPeer
	upgrades atomic.Int32
	creates  atomic.Int32
	mu       sync.Mutex
	peers    []*heartbeatNetworkPeer
}

func newHeartbeatNetworkServer(t *testing.T, echoProgress bool, initial ...int32) *heartbeatNetworkServer {
	t.Helper()
	mode := int32(heartbeatNetworkEcho)
	if len(initial) != 0 {
		mode = initial[0]
	}
	s := &heartbeatNetworkServer{accepted: make(chan *heartbeatNetworkPeer, 32)}
	s.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := http.Header{IndependentRequestsHeader: {"1"}}
		if echoProgress && r.Header.Get(WebSocketProgressHeader) == "1" {
			headers.Set(WebSocketProgressHeader, "1")
		}
		conn, err := new(websocket.Upgrader).Upgrade(w, r, headers)
		if err != nil {
			t.Errorf("heartbeat network upgrade: %v", err)
			return
		}
		p := &heartbeatNetworkPeer{conn: conn, pings: make(chan string, 256), requests: make(chan []byte, 32)}
		p.mode.Store(mode)
		conn.SetPingHandler(func(payload string) error {
			p.pings <- payload
			switch p.mode.Load() {
			case heartbeatNetworkEcho:
			case heartbeatNetworkEmpty:
				payload = ""
			case heartbeatNetworkWrong:
				payload = "not-" + payload
			default:
				return nil
			}
			return conn.WriteControl(websocket.PongMessage, []byte(payload), time.Now().Add(poolFaultDeadline))
		})
		s.mu.Lock()
		s.peers = append(s.peers, p)
		s.mu.Unlock()
		s.upgrades.Add(1)
		p.readDone = poolFaultAsync(func() (struct{}, error) {
			for {
				_, body, err := conn.ReadMessage()
				if err != nil {
					return struct{}{}, nil
				}
				s.creates.Add(1)
				p.requests <- body
			}
		})
		s.accepted <- p
		<-p.readDone
		_ = poolFaultRaw(conn.NetConn()).Close()
	}))
	t.Cleanup(func() {
		s.mu.Lock()
		for _, peer := range s.peers {
			_ = poolFaultRaw(peer.conn.NetConn()).Close()
		}
		s.mu.Unlock()
		s.server.Close()
	})
	return s
}

func heartbeatNetworkClient(t *testing.T) *poolFaultClient {
	t.Helper()
	client := newPoolFaultClient(t, nil)
	client.executor.heartbeatTiming = webSocketHeartbeatTiming{
		idle: 40 * time.Millisecond, first: 40 * time.Millisecond,
		timeout: 100 * time.Millisecond, retry: 20 * time.Millisecond, control: 50 * time.Millisecond,
	}
	return client
}

func heartbeatNetworkRequest(s *heartbeatNetworkServer, mode, session string) *httpclient.Request {
	return &httpclient.Request{
		URL: s.server.URL, Headers: http.Header{webSocketSessionHeader: {session}},
		Body:               []byte(`{"model":"network-test","input":"hello"}`),
		ResponsesWebSocket: &httpclient.ResponsesWebSocketPolicy{HeartbeatMode: mode, HeartbeatScope: session + s.server.URL},
	}
}

func heartbeatNetworkStart(t *testing.T, client *poolFaultClient, request *httpclient.Request) streams.Stream[*httpclient.StreamEvent] {
	t.Helper()
	ctx, cancel := context.WithTimeout(webSocketTestContext(), 3*time.Second)
	t.Cleanup(cancel)
	stream, err := client.executor.DoStream(ctx, request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = stream.Close() })
	return stream
}

func (p *heartbeatNetworkPeer) event(t *testing.T, payload string) {
	t.Helper()
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	require.NoError(t, p.conn.WriteMessage(websocket.TextMessage, []byte(payload)))
}

func heartbeatNetworkComplete(t *testing.T, p *heartbeatNetworkPeer, stream streams.Stream[*httpclient.StreamEvent], id string) {
	t.Helper()
	p.event(t, fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed","output":[]}}`, id))
	poolFaultAwait(t, poolFaultAsync(func() (struct{}, error) {
		for stream.Next() {
		}
		return struct{}{}, stream.Err()
	}))
	require.NoError(t, stream.Close())
}

func heartbeatNetworkMatched(t *testing.T, stream streams.Stream[*httpclient.StreamEvent]) {
	t.Helper()
	pc := stream.(*webSocketStream).lease.pooled
	require.Eventually(t, func() bool {
		pc.mu.Lock()
		defer pc.mu.Unlock()
		return !pc.heartbeat.lastPongAt.IsZero()
	}, poolFaultDeadline, time.Millisecond, "the real peer must echo a heartbeat before enforce is activated")
}

func TestResponsesWebSocketHeartbeatNetworkExactPongAndIdleReuse(t *testing.T) {
	s := newHeartbeatNetworkServer(t, false)
	client := heartbeatNetworkClient(t)
	request := heartbeatNetworkRequest(s, "enforce", t.Name())
	first := heartbeatNetworkStart(t, client, request)
	peer := poolFaultReceive(t, s.accepted)
	poolFaultReceive(t, peer.requests)
	heartbeatNetworkMatched(t, first)
	heartbeatNetworkComplete(t, peer, first, "first-parent")
	// Drain the in-flight phase's observed Ping. The following Ping must
	// come from the idle phase after the lease has returned its slot.
	for len(peer.pings) > 0 {
		<-peer.pings
	}
	idlePing := poolFaultReceive(t, peer.pings)
	require.True(t, strings.HasPrefix(idlePing, "ah-hb:"))
	second := heartbeatNetworkStart(t, client, request)
	poolFaultReceive(t, peer.requests)
	heartbeatNetworkComplete(t, peer, second, "second-parent")
	require.EqualValues(t, 1, s.upgrades.Load())
	require.EqualValues(t, 2, s.creates.Load())
}

func TestResponsesWebSocketHeartbeatNetworkEvidenceAndObserveDoNotKillSilentPeer(t *testing.T) {
	for _, mode := range []string{"observe", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			s := newHeartbeatNetworkServer(t, false, heartbeatNetworkSilent)
			client := heartbeatNetworkClient(t)
			request := heartbeatNetworkRequest(s, mode, t.Name())
			stream := heartbeatNetworkStart(t, client, request)
			peer := poolFaultReceive(t, s.accepted)
			peer.mode.Store(heartbeatNetworkSilent)
			poolFaultReceive(t, peer.requests)
			for range 4 {
				require.True(t, strings.HasPrefix(poolFaultReceive(t, peer.pings), "ah-hb:"))
			}
			pc := stream.(*webSocketStream).lease.pooled
			pc.mu.Lock()
			unusable, suspect := pc.unusable, pc.heartbeat.suspect
			pc.mu.Unlock()
			require.False(t, unusable)
			require.False(t, suspect)
			heartbeatNetworkComplete(t, peer, stream, "silent-success")
			require.EqualValues(t, 1, s.creates.Load())
		})
	}
}

func TestResponsesWebSocketHeartbeatNetworkTimeoutNeverReplays(t *testing.T) {
	for _, reply := range []int32{heartbeatNetworkSilent, heartbeatNetworkEmpty, heartbeatNetworkWrong} {
		t.Run(fmt.Sprintf("reply=%d", reply), func(t *testing.T) {
			s := newHeartbeatNetworkServer(t, false)
			client := heartbeatNetworkClient(t)
			request := heartbeatNetworkRequest(s, "enforce", t.Name())
			var restores, unsafe atomic.Int32
			request.OnReplayUnsafe = func() { unsafe.Add(1) }
			request.ResponsesWebSocket.RestoreBeforeWrite = func(context.Context, *httpclient.Request) error { restores.Add(1); return nil }
			stream := heartbeatNetworkStart(t, client, request)
			peer := poolFaultReceive(t, s.accepted)
			poolFaultReceive(t, peer.requests)
			heartbeatNetworkMatched(t, stream)
			peer.mode.Store(reply)
			result := poolFaultReceive(t, poolFaultAsync(func() (int, error) {
				var events int
				for stream.Next() {
					events++
				}
				return events, stream.Err()
			}))
			require.ErrorIs(t, result.err, httpclient.ErrWebSocketHeartbeatTimeout)
			require.ErrorIs(t, result.err, httpclient.ErrRequestMayHaveExecuted)
			require.NotErrorIs(t, result.err, httpclient.ErrRequestNotSent)
			require.Zero(t, result.value)
			require.Zero(t, restores.Load())
			require.EqualValues(t, 1, unsafe.Load())
			require.EqualValues(t, 1, s.upgrades.Load())
			require.EqualValues(t, 1, s.creates.Load())
			require.ErrorIs(t, stream.Err(), httpclient.ErrWebSocketHeartbeatTimeout, "raw-close wakeup must not overwrite the published timeout")
		})
	}
}

func TestResponsesWebSocketHeartbeatNetworkReaderBackpressurePausesJudgment(t *testing.T) {
	s := newHeartbeatNetworkServer(t, false)
	client := heartbeatNetworkClient(t)
	stream := heartbeatNetworkStart(t, client, heartbeatNetworkRequest(s, "enforce", t.Name()))
	peer := poolFaultReceive(t, s.accepted)
	poolFaultReceive(t, peer.requests)
	heartbeatNetworkMatched(t, stream)
	peer.mode.Store(heartbeatNetworkSilent)
	peer.event(t, `{"type":"response.output_text.delta","delta":"held by consumer"}`)
	lease := stream.(*webSocketStream).lease
	reader, consumed, err := lease.nextReader()
	require.NoError(t, err)
	require.NotNil(t, consumed)
	defer func() {
		if consumed != nil {
			close(consumed)
		}
	}()
	// Beyond two shortened probe windows; this is downstream consumption,
	// not an unresponsive upstream. No extra read goroutine can consume it.
	timer := time.NewTimer(350 * time.Millisecond)
	defer timer.Stop()
	<-timer.C
	lease.pooled.mu.Lock()
	unusable := lease.pooled.unusable
	lease.pooled.mu.Unlock()
	require.False(t, unusable)
	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Contains(t, string(body), "held by consumer")
	close(consumed)
	consumed = nil
	heartbeatNetworkComplete(t, peer, stream, "backpressure-success")
}

func TestResponsesWebSocketHeartbeatNetworkProgressPongRequiresNegotiation(t *testing.T) {
	for _, negotiated := range []bool{false, true} {
		t.Run(fmt.Sprintf("negotiated=%t", negotiated), func(t *testing.T) {
			s := newHeartbeatNetworkServer(t, negotiated)
			client := heartbeatNetworkClient(t)
			request := heartbeatNetworkRequest(s, "enforce", t.Name())
			request.TransportTrace = new(httpclient.TransportTrace)
			stream := heartbeatNetworkStart(t, client, request)
			peer := poolFaultReceive(t, s.accepted)
			poolFaultReceive(t, peer.requests)
			require.NoError(t, peer.conn.WriteControl(websocket.PongMessage, []byte(httpclient.WebSocketReasoningSignal), time.Now().Add(poolFaultDeadline)))
			heartbeatNetworkMatched(t, stream)
			if negotiated {
				require.Eventually(t, func() bool { return request.TransportTrace.PeerReasoningAt() != nil }, poolFaultDeadline, time.Millisecond)
			} else {
				require.Nil(t, request.TransportTrace.PeerReasoningAt())
			}
			heartbeatNetworkComplete(t, peer, stream, "progress-success")
		})
	}
}

func TestResponsesWebSocketHeartbeatNetworkLatePongCannotValidateNewTurn(t *testing.T) {
	s := newHeartbeatNetworkServer(t, false)
	client := heartbeatNetworkClient(t)
	request := heartbeatNetworkRequest(s, "enforce", t.Name())
	first := heartbeatNetworkStart(t, client, request)
	peer := poolFaultReceive(t, s.accepted)
	poolFaultReceive(t, peer.requests)
	heartbeatNetworkMatched(t, first)
	for len(peer.pings) > 0 {
		<-peer.pings
	}
	peer.mode.Store(heartbeatNetworkSilent)
	oldPing := poolFaultReceive(t, peer.pings)
	heartbeatNetworkComplete(t, peer, first, "old-turn")
	second := heartbeatNetworkStart(t, client, request)
	poolFaultReceive(t, peer.requests)
	require.NoError(t, peer.conn.WriteControl(websocket.PongMessage, []byte(oldPing), time.Now().Add(poolFaultDeadline)))
	result := poolFaultReceive(t, poolFaultAsync(func() (struct{}, error) {
		for second.Next() {
		}
		return struct{}{}, second.Err()
	}))
	require.ErrorIs(t, result.err, httpclient.ErrWebSocketHeartbeatTimeout)
	require.ErrorIs(t, result.err, httpclient.ErrRequestMayHaveExecuted)
	require.EqualValues(t, 1, s.upgrades.Load())
	require.EqualValues(t, 2, s.creates.Load())
}

func TestResponsesWebSocketHeartbeatNetworkSuspectReplacementDestroysOldSocket(t *testing.T) {
	s := newHeartbeatNetworkServer(t, false)
	client := heartbeatNetworkClient(t)
	client.executor.heartbeatTiming.retry = 250 * time.Millisecond
	request := heartbeatNetworkRequest(s, "enforce", t.Name())
	first := heartbeatNetworkStart(t, client, request)
	peer := poolFaultReceive(t, s.accepted)
	poolFaultReceive(t, peer.requests)
	heartbeatNetworkMatched(t, first)
	old := first.(*webSocketStream).lease.pooled
	heartbeatNetworkComplete(t, peer, first, "idle-parent")
	peer.mode.Store(heartbeatNetworkSilent)
	require.Eventually(t, func() bool {
		old.mu.Lock()
		defer old.mu.Unlock()
		return old.heartbeat.suspect
	}, poolFaultDeadline, time.Millisecond)
	client.executor.mu.Lock()
	stillOwned := client.executor.pool[old.key] == old
	client.executor.mu.Unlock()
	require.True(t, stillOwned, "idle Suspect must retain its original pool slot until replacement")
	second := heartbeatNetworkStart(t, client, request)
	replacementPeer := poolFaultReceive(t, s.accepted)
	poolFaultReceive(t, replacementPeer.requests)
	replacement := second.(*webSocketStream).lease.pooled
	require.NotEqual(t, old.generation, replacement.generation)
	poolFaultReceive(t, old.readerExited)
	poolFaultAssertRetired(t, old)
	heartbeatNetworkComplete(t, replacementPeer, second, "replacement-parent")
	require.EqualValues(t, 2, s.upgrades.Load())
	require.EqualValues(t, 2, s.creates.Load())
}

func TestResponsesWebSocketHeartbeatNetworkObserveRetiresRealControlWriteFailure(t *testing.T) {
	s := newPoolFaultServer(t, false)
	client := heartbeatNetworkClient(t)
	client.executor.heartbeatTiming.first = 150 * time.Millisecond
	request := heartbeatNetworkRequest(&heartbeatNetworkServer{server: s.server}, "observe", t.Name())
	stream := heartbeatNetworkStart(t, client, request)
	poolFaultReceive(t, s.accepted)
	raw := poolFaultReceive(t, client.raws)
	resume := raw.holdWrite()
	defer resume()
	require.Eventually(t, func() bool { return raw.pending.Load() > 0 }, time.Second, time.Millisecond)
	require.NoError(t, raw.SetWriteDeadline(time.Now()))
	resume()
	pc := stream.(*webSocketStream).lease.pooled
	result := poolFaultReceive(t, poolFaultAsync(func() (struct{}, error) {
		for stream.Next() {
		}
		return struct{}{}, stream.Err()
	}))
	require.Error(t, result.err)
	require.NotErrorIs(t, result.err, httpclient.ErrWebSocketHeartbeatTimeout, "a fatal Ping write is not missing-Pong evidence")
	pc.mu.Lock()
	fatal, missed := pc.heartbeat.writeFailed, pc.heartbeat.missed
	pc.mu.Unlock()
	require.True(t, fatal)
	require.Zero(t, missed)
	require.ErrorIs(t, result.err, httpclient.ErrRequestMayHaveExecuted)
	poolFaultAssertRetired(t, pc)
	require.Empty(t, pc.inFlight)
}

func TestResponsesWebSocketHeartbeatNetworkOffAndProbeSendNoPing(t *testing.T) {
	for _, probe := range []bool{false, true} {
		t.Run(fmt.Sprintf("probe=%t", probe), func(t *testing.T) {
			s := newHeartbeatNetworkServer(t, false)
			client := heartbeatNetworkClient(t)
			mode := "off"
			if probe {
				mode = "enforce"
			}
			request := heartbeatNetworkRequest(s, mode, t.Name())
			request.ResponsesWebSocket.Probe = probe
			stream := heartbeatNetworkStart(t, client, request)
			peer := poolFaultReceive(t, s.accepted)
			poolFaultReceive(t, peer.requests)
			timer := time.NewTimer(180 * time.Millisecond)
			defer timer.Stop()
			select {
			case ping := <-peer.pings:
				t.Fatalf("off or unpooled probe unexpectedly sent heartbeat %q", ping)
			case <-timer.C:
			}
			heartbeatNetworkComplete(t, peer, stream, "no-heartbeat")
		})
	}
}

func TestResponsesWebSocketNetwork1011BeforeWriteRestoresOnlyUnsentTurn(t *testing.T) {
	s := newHeartbeatNetworkServer(t, false)
	client := heartbeatNetworkClient(t)
	request := heartbeatNetworkRequest(s, "off", t.Name())
	first := heartbeatNetworkStart(t, client, request)
	oldPeer := poolFaultReceive(t, s.accepted)
	poolFaultReceive(t, oldPeer.requests)
	old := first.(*webSocketStream).lease.pooled
	heartbeatNetworkComplete(t, oldPeer, first, "parent-before-close")
	require.NoError(t, oldPeer.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "private-idle-fault"), time.Now().Add(poolFaultDeadline)))
	poolFaultReceive(t, old.readerExited)
	var restored, unsafe atomic.Int32
	request.Body = []byte(`{"model":"network-test","previous_response_id":"parent-before-close","input":"delta"}`)
	request.OnReplayUnsafe = func() { unsafe.Add(1) }
	request.ResponsesWebSocket.RestoreBeforeWrite = func(_ context.Context, request *httpclient.Request) error {
		restored.Add(1)
		request.Body = []byte(`{"model":"network-test","input":"complete restored history"}`)
		return nil
	}
	second := heartbeatNetworkStart(t, client, request)
	newPeer := poolFaultReceive(t, s.accepted)
	body := poolFaultReceive(t, newPeer.requests)
	require.NotContains(t, string(body), "previous_response_id")
	require.Contains(t, string(body), "complete restored history")
	heartbeatNetworkComplete(t, newPeer, second, "restored-parent")
	require.EqualValues(t, 1, restored.Load())
	require.EqualValues(t, 1, unsafe.Load())
	require.EqualValues(t, 2, s.upgrades.Load())
	require.EqualValues(t, 2, s.creates.Load(), "one original turn and one unsent restoration, never a replay of the closed turn")
}

func TestResponsesWebSocketNetwork1011RelayDuringCancellation(t *testing.T) {
	const frame = `{"type":"error","status":502,"error":{"code":"upstream_websocket_closed_1011","message":"peer closed"}}`
	for _, cause := range []error{pipeline.ErrNonStreamResponseTimeout, pipeline.ErrStreamFirstEventTimeout, context.Canceled} {
		t.Run(cause.Error(), func(t *testing.T) {
			server := newHeartbeatNetworkServer(t, false)
			client := heartbeatNetworkClient(t)
			req := heartbeatNetworkRequest(server, "off", t.Name())
			ctx, cancel := context.WithCancelCause(webSocketTestContext())
			defer cancel(nil)
			var stream *webSocketStream
			var failures atomic.Int32
			req.ResponsesWebSocket.Observe = func(o httpclient.WebSocketObservation) {
				if o.Stage == "model" {
					cancel(cause)
					poolFaultReceive(t, stream.done)
				}
			}
			req.ResponsesWebSocket.ObserveFailure = func(f *httpclient.WebSocketFailure) {
				failures.Add(1)
				if f.CloseCode != websocket.CloseInternalServerErr {
					t.Errorf("unexpected failure: %+v", f)
				}
			}
			raw, err := client.executor.DoStream(ctx, req)
			require.NoError(t, err)
			stream = raw.(*webSocketStream)
			peer := poolFaultReceive(t, server.accepted)
			poolFaultReceive(t, peer.requests)
			peer.event(t, frame)
			require.False(t, stream.Next())
			require.ErrorIs(t, context.Cause(ctx), cause)
			require.NoError(t, stream.Close())
			require.EqualValues(t, 1, failures.Load())
			require.EqualValues(t, 1, server.creates.Load())
			err = stream.Err()
			require.ErrorIs(t, err, httpclient.ErrWebSocketPeerClosed1011)
			require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			require.NotErrorIs(t, err, cause)
			var wire *httpclient.Error
			require.ErrorAs(t, err, &wire)
			require.Equal(t, http.StatusBadGateway, wire.StatusCode)
			require.Contains(t, string(wire.Body), "peer closed")
		})
	}
}

func TestResponsesWebSocketNetwork1011ObservationOnce(t *testing.T) {
	for _, winner := range []string{"close", "reader", "concurrent"} {
		t.Run(winner, func(t *testing.T) {
			s := newHeartbeatNetworkServer(t, false)
			client := heartbeatNetworkClient(t)
			request := heartbeatNetworkRequest(s, "off", t.Name())
			var failures []*httpclient.WebSocketFailure
			var observations []httpclient.WebSocketObservation
			request.ResponsesWebSocket.ObserveFailure = func(f *httpclient.WebSocketFailure) {
				failures = append(failures, f)
			}
			request.ResponsesWebSocket.Observe = func(o httpclient.WebSocketObservation) {
				if o.Stage == "model" {
					observations = append(observations, o)
				}
			}
			stream := heartbeatNetworkStart(t, client, request)
			peer := poolFaultReceive(t, s.accepted)
			poolFaultReceive(t, peer.requests)
			pc := stream.(*webSocketStream).lease.pooled
			require.NoError(t, peer.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "sensitive"), time.Now().Add(poolFaultDeadline)))
			poolFaultReceive(t, pc.readerDone)
			switch winner {
			case "close":
				require.NoError(t, stream.Close())
			case "reader":
				require.False(t, stream.Next())
			case "concurrent":
				next := poolFaultAsync(func() (bool, error) { return stream.Next(), nil })
				require.NoError(t, stream.Close())
				require.False(t, poolFaultAwait(t, next))
			}
			require.NoError(t, stream.Close())
			require.False(t, stream.Next())
			require.ErrorIs(t, stream.Err(), httpclient.ErrRequestMayHaveExecuted)
			require.NotErrorIs(t, stream.Err(), httpclient.ErrRequestNotSent)
			require.NotContains(t, stream.Err().Error(), "sensitive")
			var closed *websocket.CloseError
			require.ErrorAs(t, stream.Err(), &closed)
			require.Equal(t, websocket.CloseInternalServerErr, closed.Code)
			require.Len(t, failures, 1)
			require.Equal(t, websocket.CloseInternalServerErr, failures[0].CloseCode)
			require.Equal(t, "awaiting_event", failures[0].Phase)
			require.Len(t, observations, 1)
			require.Equal(t, "connection_closed", observations[0].Reason)
			require.Equal(t, websocket.CloseInternalServerErr, observations[0].Status)
		})
	}
}

func TestResponsesWebSocketNetworkUploadCallbackSeesWrittenFrame(t *testing.T) {
	const id = "abcdef0123456789abcdef0123456789"
	frame := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := new(websocket.Upgrader).Upgrade(w, r, http.Header{WebSocketConnectionHeader: {id}})
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		frame <- data
		_, _, _ = conn.NextReader()
	}))
	defer server.Close()
	e := NewWebSocketExecutor(nil)
	defer e.Close()
	trace := new(httpclient.TransportTrace)
	var uploaded *httpclient.WebSocketTimings
	req := &httpclient.Request{
		URL: server.URL, Headers: http.Header{webSocketSessionHeader: {t.Name()}}, Body: []byte(`{"model":"test","input":"hello"}`),
		TransportTrace: trace,
		OnHTTPProgress: func(phase httpclient.TransportPhase, _ time.Time) {
			if phase == httpclient.TransportUploaded {
				trace.RecordResponseTimeout("start_deadline", time.Now())
				uploaded = trace.Snapshot().WebSocket
			}
		},
	}
	stream, err := e.DoStream(webSocketTestContext(), req)
	require.NoError(t, err)
	defer stream.Close()
	data := poolFaultReceive(t, frame)
	require.NotNil(t, uploaded)
	require.Equal(t, id, uploaded.ConnectionID)
	require.Equal(t, len(data), uploaded.FrameBytes)
	require.Equal(t, len(data), uploaded.Write.Flushed)
	require.Equal(t, "full", uploaded.Payload)
	snapshot := trace.Snapshot()
	require.True(t, snapshot.UploadCompleted)
	require.False(t, snapshot.HTTPObserved)
	require.NotNil(t, snapshot.Timeout)
	require.True(t, snapshot.Timeout.AwaitingPeer)
}

func TestResponsesWebSocketNetwork1011AfterUploadOutputAndTerminal(t *testing.T) {
	for _, phase := range []string{"uploaded", "output", "terminal"} {
		t.Run(phase, func(t *testing.T) {
			s := newHeartbeatNetworkServer(t, false)
			client := heartbeatNetworkClient(t)
			request := heartbeatNetworkRequest(s, "off", t.Name())
			var unsafe atomic.Int32
			request.OnReplayUnsafe = func() { unsafe.Add(1) }
			stream := heartbeatNetworkStart(t, client, request)
			peer := poolFaultReceive(t, s.accepted)
			poolFaultReceive(t, peer.requests)
			if phase == "output" {
				peer.event(t, `{"type":"response.output_text.delta","delta":"partial output"}`)
				require.True(t, stream.Next())
				require.Contains(t, string(stream.Current().Data), "partial output")
			}
			if phase == "terminal" {
				heartbeatNetworkComplete(t, peer, stream, "completed-before-close")
			}
			require.NoError(t, peer.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "private-upstream-detail"), time.Now().Add(poolFaultDeadline)))
			if phase == "terminal" {
				require.False(t, stream.Next())
				require.NoError(t, stream.Err(), "late transport closure cannot replace a completed response")
			} else {
				result := poolFaultReceive(t, poolFaultAsync(func() (struct{}, error) {
					for stream.Next() {
					}
					return struct{}{}, stream.Err()
				}))
				var closed *websocket.CloseError
				require.ErrorAs(t, result.err, &closed)
				require.Equal(t, websocket.CloseInternalServerErr, closed.Code)
				require.Empty(t, closed.Text)
				require.False(t, errors.Is(result.err, httpclient.ErrRequestNotSent))
				require.NotContains(t, result.err.Error(), "private-upstream-detail")
			}
			require.EqualValues(t, 1, s.upgrades.Load())
			require.EqualValues(t, 1, s.creates.Load())
			require.EqualValues(t, 1, unsafe.Load())
		})
	}
}
