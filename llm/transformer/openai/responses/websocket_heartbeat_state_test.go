package responses

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestWebSocketHeartbeatEnforcementWindow(t *testing.T) {
	var scopes webSocketHeartbeatScopes
	start := time.Unix(1_750_000_000, 0)
	require.False(t, scopes.miss("cold", 1, start))
	scopes.match("verified", start)
	require.False(t, scopes.miss("other", 1, start))
	require.True(t, scopes.miss("verified", 2, start.Add(24*time.Hour-time.Nanosecond)))
	require.False(t, scopes.miss("verified", 2, start.Add(24*time.Hour)))
}

func TestWebSocketHeartbeatBackoffBoundaries(t *testing.T) {
	start := time.Unix(1_750_000_000, 0)
	for _, tc := range []struct {
		name        string
		generations []uint64
		span        time.Duration
		business    bool
		backoff     bool
	}{
		{"one socket", []uint64{1, 1, 1, 1, 1}, time.Minute, true, false},
		{"four misses", []uint64{1, 1, 2, 2}, time.Minute, true, false},
		{"business absent", []uint64{1, 1, 1, 2, 2}, time.Minute, false, false},
		{"old socket outside window", []uint64{1, 2, 2, 2, 2}, 10 * time.Minute, true, false},
		{"exact threshold", []uint64{1, 2, 2, 2, 2}, 10*time.Minute - time.Nanosecond, true, true},
		{"other socket still recent", []uint64{1, 2, 2, 2, 2, 2}, time.Minute, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var scopes webSocketHeartbeatScopes
			scopes.match("scope", start)
			if tc.business {
				scopes.businessFrame("scope", start)
			}
			for i, generation := range tc.generations {
				at := start
				if i > 0 {
					at = start.Add(tc.span)
				}
				enforce := scopes.miss("scope", generation, at)
				require.Equal(t, !(tc.backoff && i >= 4), enforce)
			}
		})
	}
	for _, restored := range []bool{false, true} {
		var scopes webSocketHeartbeatScopes
		scopes.match("s", start)
		for i := range 5 {
			require.True(t, scopes.miss("s", uint64(1+i%2), start))
		}
		scopes.businessFrame("s", start)
		require.False(t, scopes.miss("s", 3, start.Add(time.Second)))
		if restored {
			scopes.match("s", start.Add(2*time.Second))
			require.True(t, scopes.miss("s", 4, start.Add(3*time.Second)))
		} else {
			require.False(t, scopes.miss("s", 1, start.Add(30*time.Minute-time.Nanosecond)))
			require.True(t, scopes.miss("s", 2, start.Add(30*time.Minute)))
		}
	}
}

func TestWebSocketHeartbeatWriteWaiterRechecksLease(t *testing.T) {
	for _, change := range []string{"cancel", "generation", "previous", "suspect", "unusable", "closed", "deadline", "healthy"} {
		t.Run(change, func(t *testing.T) {
			pc := &pooledWebSocketConn{writeState: writeControl, generation: 7, lastResponseID: "parent"}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reached := make(chan struct{})
			lease := &webSocketLease{pooled: pc, generation: 7}
			w := webSocketMessageWriter{lease: lease, previous: "parent", ctx: &poolFaultWaitContext{Context: ctx, reached: reached}, timing: new(httpclient.WebSocketTimings), deadline: time.Now().Add(time.Second)}
			if change == "deadline" {
				w.deadline = time.Now().Add(-time.Second)
			}
			result := poolFaultAsync(func() (int, error) { return 0, w.claim(pc) })
			poolFaultReceive(t, reached)
			pc.mu.Lock()
			switch change {
			case "cancel":
				cancel()
			case "generation":
				pc.generation++
			case "previous":
				pc.lastResponseID = "newer"
			case "suspect":
				pc.heartbeat.suspect = true
			case "unusable":
				pc.unusable = true
			case "closed":
				pc.closed = true
			}
			if change != "cancel" && change != "deadline" {
				pc.releaseWriteLocked()
			}
			pc.mu.Unlock()
			err := poolFaultReceive(t, result).err
			switch change {
			case "cancel":
				require.ErrorIs(t, err, context.Canceled)
			case "deadline":
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case "healthy":
				require.NoError(t, err)
				require.Same(t, lease, pc.readerLease)
				require.Equal(t, writeBusiness, pc.writeState)
				return
			default:
				require.ErrorIs(t, err, shared.ErrResponsesContinuationUnavailable)
			}
			require.Nil(t, pc.readerLease)
			require.Zero(t, pc.turnSeq)
		})
	}
}

func TestWebSocketHeartbeatProbeFencesAndSkippedWrites(t *testing.T) {
	e := NewWebSocketExecutor(nil)
	e.heartbeatTiming.retry = time.Hour
	pc := &pooledWebSocketConn{generation: 7, writeState: writeBusiness}
	lease := &webSocketLease{generation: 7}
	pc.readerLease = lease
	scope := fmt.Sprintf("%s-%p", t.Name(), pc)
	heartbeatScopes.match(scope, time.Now())
	pc.heartbeat = webSocketHeartbeat{mode: "enforce", scope: scope, seq: 17}
	defer func() { pc.mu.Lock(); pc.heartbeat.stop(); pc.mu.Unlock() }()
	for _, stale := range []heartbeatProbe{
		{generation: 6, seq: 17, lease: lease},
		{generation: 7, seq: 16, lease: lease},
		{generation: 7, seq: 17},
		{generation: 7, seq: 17, lease: &webSocketLease{generation: 7}},
	} {
		e.heartbeatExpired(pc, stale, time.Now())
		require.False(t, pc.heartbeat.suspect)
		require.Nil(t, pc.heartbeat.timer)
	}
	p := heartbeatProbe{generation: 7, seq: 17, lease: lease}
	e.ping(pc, p, time.Now())
	require.False(t, pc.heartbeat.suspect)
	require.Equal(t, writeBusiness, pc.writeState)
	require.NotNil(t, pc.heartbeat.timer)
	heartbeatScopes.mu.Lock()
	missAt := heartbeatScopes.entries[scope].misses[0]
	heartbeatScopes.mu.Unlock()
	require.True(t, missAt.IsZero())
}

func TestWebSocketHeartbeatProgressRequiresNegotiatedCurrentDefaultLease(t *testing.T) {
	e := NewWebSocketExecutor(nil)
	pc := &pooledWebSocketConn{generation: 2}
	var phases []httpclient.TransportPhase
	lease := &webSocketLease{generation: 2, trace: new(httpclient.TransportTrace), progress: func(phase httpclient.TransportPhase, _ time.Time) {
		require.True(t, pc.mu.TryLock(), "transport callback invoked under socket mutex")
		pc.mu.Unlock()
		phases = append(phases, phase)
	}}
	signal := func(data string) { require.NoError(t, e.observePong(pc, data)) }
	pc.readerLease = lease
	lease.uploaded = true
	signal(httpclient.WebSocketReasoningSignal)
	pc.progressNegotiated = true
	lease.uploaded = false
	signal(httpclient.WebSocketReasoningSignal)
	lease.uploaded, lease.namedStream = true, true
	signal(httpclient.WebSocketReasoningSignal)
	lease.namedStream, lease.generation = false, 1
	signal(httpclient.WebSocketReasoningSignal)
	lease.generation = 2
	signal("")
	signal("ah-hb:2")
	require.Empty(t, phases)
	require.Nil(t, lease.trace.PeerReasoningAt())
	signal(httpclient.WebSocketReasoningSignal)
	require.NotNil(t, lease.trace.PeerReasoningAt())
	signal(httpclient.WebSocketReasoningReset)
	require.Nil(t, lease.trace.PeerReasoningAt())
	pc.readerLease = nil
	signal(httpclient.WebSocketReasoningSignal)
	require.Equal(t, []httpclient.TransportPhase{httpclient.TransportWebSocketReasoningStarted, httpclient.TransportWebSocketReasoningReset}, phases)
}

func TestWebSocketProgressDuringUploadCallback(t *testing.T) {
	pc := &pooledWebSocketConn{generation: 7, progressNegotiated: true}
	entered, resume := make(chan struct{}), make(chan struct{})
	phases := make(chan httpclient.TransportPhase, 2)
	lease := &webSocketLease{owner: NewWebSocketExecutor(nil), pooled: pc, generation: 7, progress: func(p httpclient.TransportPhase, _ time.Time) {
		if p == httpclient.TransportUploaded {
			close(entered)
			<-resume
		}
		phases <- p
	}}
	pc.readerLease = lease
	go lease.uploadedAt(time.Now())
	<-entered
	received := poolFaultAsync(func() (struct{}, error) { return struct{}{}, pc.observeProgress(httpclient.WebSocketReasoningSignal) })
	select {
	case <-received:
		close(resume)
		t.Fatal("progress was dropped or delivered before upload notification completed")
	case <-time.After(20 * time.Millisecond):
		close(resume)
	}
	require.NoError(t, poolFaultReceive(t, received).err)
	require.Equal(t, httpclient.TransportUploaded, poolFaultReceive(t, phases))
	require.Equal(t, httpclient.TransportWebSocketReasoningStarted, poolFaultReceive(t, phases))
}

func TestWebSocketProgressDuringUploadFinalize(t *testing.T) {
	pc := &pooledWebSocketConn{generation: 7, progressNegotiated: true}
	var phases []httpclient.TransportPhase
	lease := &webSocketLease{
		owner:            NewWebSocketExecutor(nil),
		pooled:           pc,
		generation:       7,
		uploadFinalizing: true,
		trace:            new(httpclient.TransportTrace),
		progress: func(p httpclient.TransportPhase, _ time.Time) {
			require.True(t, pc.mu.TryLock(), "transport callback invoked under socket mutex")
			pc.mu.Unlock()
			phases = append(phases, p)
		},
	}
	pc.readerLease = lease

	require.NoError(t, pc.observeProgress(httpclient.WebSocketReasoningSignal))
	require.Empty(t, phases)
	require.Nil(t, lease.trace.PeerReasoningAt())

	lease.uploadedAt(time.Now())
	require.Equal(t, []httpclient.TransportPhase{
		httpclient.TransportUploaded,
		httpclient.TransportWebSocketReasoningStarted,
	}, phases)
	require.NotNil(t, lease.trace.PeerReasoningAt())
	require.False(t, lease.uploadFinalizing)
}

func TestWebSocketHeartbeatCountsEmptyPongOnlyDuringProbe(t *testing.T) {
	e := NewWebSocketExecutor(nil)
	pc := &pooledWebSocketConn{}
	require.NoError(t, e.observePong(pc, ""))
	pc.heartbeat.mode = "observe"
	require.NoError(t, e.observePong(pc, ""))
	pc.heartbeat.payload = "ah-hb:7"
	pc.heartbeat.deadline = time.Now().Add(-time.Second)
	require.NoError(t, e.observePong(pc, ""))
	require.Zero(t, pc.heartbeat.emptyPongs)
	pc.heartbeat.deadline = time.Now().Add(time.Minute)
	require.NoError(t, e.observePong(pc, ""))
	require.EqualValues(t, 1, pc.heartbeat.emptyPongs)
	require.True(t, pc.heartbeat.lastPongAt.IsZero())
	require.Equal(t, "ah-hb:7", pc.heartbeat.payload)
	pc.heartbeat.stop()
	require.NoError(t, e.observePong(pc, ""))
	require.EqualValues(t, 1, pc.heartbeat.emptyPongs)
}

func TestWebSocketHeartbeatPongTraceAndLeaseFence(t *testing.T) {
	e := NewWebSocketExecutor(nil)
	trace := new(httpclient.TransportTrace)
	trace.RecordWebSocket(httpclient.WebSocketTimings{Generation: 3})
	before := trace.Snapshot().WebSocket
	lease := &webSocketLease{trace: trace, generation: 3}
	pc := &pooledWebSocketConn{generation: 3, readerLease: lease, writeState: writeControl}
	pc.heartbeat = webSocketHeartbeat{mode: "observe", seq: 8, payload: "ah-hb:8", deadline: time.Now().Add(time.Minute)}
	defer func() { pc.mu.Lock(); pc.heartbeat.stop(); pc.mu.Unlock() }()
	require.NoError(t, e.observePong(pc, "ah-hb:8"))
	require.Nil(t, trace.Snapshot().WebSocket.LastPongAt, "a still-blocked control write proves nothing")
	pc.mu.Lock()
	pc.releaseWriteLocked()
	e.matchedPongLocked(pc, pc.heartbeat.pendingPong)
	at := pc.heartbeat.lastPongAt
	pc.mu.Unlock()
	require.False(t, at.IsZero())
	require.Nil(t, before.LastPongAt)
	trace.RecordWebSocketPong(at.Add(time.Hour), 2)
	require.Equal(t, at, *trace.Snapshot().WebSocket.LastPongAt)
	require.NoError(t, e.observePong(pc, "ah-hb:8"))
	require.Equal(t, at, *trace.Snapshot().WebSocket.LastPongAt)
}

func TestWebSocketHeartbeatSuspectContinuationKeepsOriginalSlot(t *testing.T) {
	server := newPoolFaultServer(t, true)
	client := newPoolFaultClient(t, nil)
	e := client.executor
	pc, _ := poolFaultCheckout(t, client, server, "suspect")
	require.True(t, pc.rememberTurn(nil, "parent", 0))
	e.releasePooled(pc, false, true)
	req, url, headers := poolFaultRequest(server, "suspect")
	pc.mu.Lock()
	pc.heartbeat.mode = "observe"
	pc.heartbeat.suspect = true
	pc.heartbeat.payload = "ah-hb:1"
	pc.heartbeat.deadline = time.Now().Add(time.Minute)
	e.scheduleHeartbeatLocked(pc, nil, time.Now().Add(time.Hour))
	pc.mu.Unlock()
	require.False(t, pc.canContinue("parent", pc.generation, time.Now(), e.idleTTL, e.maxLifetime))
	_, err := e.acquireContinuation(webSocketTestContext(), req, url, headers, "parent")
	require.ErrorIs(t, err, shared.ErrResponsesContinuationUnavailable)
	require.Empty(t, pc.inFlight)
	e.mu.Lock()
	original := e.pool[pc.key]
	e.mu.Unlock()
	require.Same(t, pc, original)
	require.NoError(t, e.observePong(pc, "ah-hb:1"))
	lease, err := e.acquireContinuation(webSocketTestContext(), req, url, headers, "parent")
	require.NoError(t, err)
	defer lease.release(true)
	require.Same(t, pc, lease.pooled)
}

func TestWebSocketRelayFrameWithExpiredContext(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(pipeline.ErrNonStreamResponseTimeout)
	s := &webSocketStream{ctx: ctx, done: make(chan struct{})}
	s.inspectErrorFrame([]byte(`{"type":"error","status":502,"code":"upstream_websocket_closed_1011"}`))
	require.NoError(t, s.Close())
	require.ErrorIs(t, s.Err(), httpclient.ErrWebSocketPeerClosed1011)
	require.ErrorIs(t, s.Err(), httpclient.ErrRequestMayHaveExecuted)
	require.NotErrorIs(t, s.Err(), pipeline.ErrNonStreamResponseTimeout)
	require.NotErrorIs(t, s.Err(), context.Canceled)
}

func TestWebSocketHeartbeatLateCloseKeepsPublishedTimeout(t *testing.T) {
	server := newPoolFaultServer(t, false)
	client := newPoolFaultClient(t, nil)
	e := client.executor
	pc, _ := poolFaultCheckout(t, client, server, "timeout")
	lease := poolFaultLease(e, pc)
	lease.trace = new(httpclient.TransportTrace)
	defer lease.release(true)
	ctx, cancel := context.WithCancelCause(t.Context())
	var failures []*httpclient.WebSocketFailure
	var observations []httpclient.WebSocketObservation
	s := &webSocketStream{ctx: ctx, lease: lease, done: make(chan struct{}), evidence: webSocketEvidence{policy: &httpclient.ResponsesWebSocketPolicy{
		ObserveFailure: func(f *httpclient.WebSocketFailure) { failures = append(failures, f) },
		Observe:        func(o httpclient.WebSocketObservation) { observations = append(observations, o) },
	}}}
	scope := fmt.Sprintf("%s-%p", t.Name(), pc)
	heartbeatScopes.match(scope, time.Now())
	pc.mu.Lock()
	pc.readerLease = lease
	pc.heartbeat = webSocketHeartbeat{mode: "enforce", scope: scope, seq: 2, suspect: true}
	pc.mu.Unlock()
	e.heartbeatExpired(pc, heartbeatProbe{generation: pc.generation, seq: 2, lease: lease}, time.Now())
	cancel(pipeline.ErrStreamFirstEventTimeout)
	require.NoError(t, s.Close())
	require.False(t, s.Next())
	require.NoError(t, s.Close())
	require.Len(t, failures, 1)
	require.Equal(t, "heartbeat_timeout", failures[0].Reason)
	require.Equal(t, "awaiting_event", failures[0].Phase)
	require.Len(t, observations, 1)
	require.Equal(t, "model", observations[0].Stage)
	require.NotErrorIs(t, s.Err(), pipeline.ErrStreamFirstEventTimeout)
	require.ErrorIs(t, s.Err(), httpclient.ErrWebSocketHeartbeatTimeout)
	require.ErrorIs(t, s.Err(), httpclient.ErrRequestMayHaveExecuted)
	require.NotErrorIs(t, s.Err(), httpclient.ErrRequestNotSent)
	require.Empty(t, pc.inFlight)
	poolFaultAssertRetired(t, pc)
}

func TestWebSocketGracefulCloseTrace(t *testing.T) {
	for _, reason := range []string{"expired", "capacity", "shutdown", "evicted"} {
		t.Run(reason, func(t *testing.T) {
			server := newPoolFaultServer(t, false)
			client := newPoolFaultClient(t, nil)
			e := client.executor
			pc, _ := poolFaultCheckout(t, client, server, t.Name())
			e.releasePooled(pc, false, false)
			trace := new(httpclient.TransportTrace)
			e.mu.Lock()
			pc.mu.Lock()
			pc.closeTrace = trace
			retired := e.markRetiredLocked(pc, reason)
			pc.mu.Unlock()
			e.mu.Unlock()
			require.True(t, retired)
			pc.terminate()
			poolFaultAssertRetired(t, pc)
			closeTiming := trace.Snapshot().WebSocket.Close
			require.Equal(t, reason, closeTiming.Reason)
			require.Equal(t, reason != "evicted", closeTiming.Graceful)
			require.Equal(t, reason == "evicted", closeTiming.RawClose)
		})
	}
}

func TestWebSocketHeartbeatFatalPingFencesWaitingBusinessWriter(t *testing.T) {
	server := newPoolFaultServer(t, false)
	client := newPoolFaultClient(t, nil)
	e := client.executor
	pc, raw := poolFaultCheckout(t, client, server, t.Name())
	lease := poolFaultLease(e, pc)
	defer lease.release(true)
	resume := raw.holdWrite()
	defer resume()
	pc.mu.Lock()
	pc.heartbeat.mode = "observe"
	p := heartbeatProbe{generation: pc.generation}
	pc.mu.Unlock()
	ping := poolFaultAsync(func() (struct{}, error) {
		e.ping(pc, p, time.Now())
		return struct{}{}, nil
	})
	require.Eventually(t, func() bool { return raw.pending.Load() > 0 }, time.Second, time.Millisecond)
	reached := make(chan struct{})
	ctx := &poolFaultWaitContext{Context: t.Context(), reached: reached}
	pc.mu.Lock()
	pc.beginTurnLocked(&httpclient.Request{})
	pc.mu.Unlock()
	writer := poolFaultAsync(func() (bool, error) {
		unsafe := false
		_, err := lease.write(ctx, webSocketCreatePayload{}, func() { unsafe = true }, new(httpclient.WebSocketTimings))
		return unsafe, err
	})
	poolFaultReceive(t, reached)
	require.NoError(t, raw.SetWriteDeadline(time.Now()))
	resume()
	result := poolFaultReceive(t, writer)
	require.False(t, result.value)
	require.ErrorIs(t, result.err, shared.ErrResponsesContinuationUnavailable)
	require.NotErrorIs(t, result.err, httpclient.ErrRequestMayHaveExecuted)
	poolFaultAwait(t, ping)
	poolFaultAssertRetired(t, pc)
	require.Len(t, pc.inFlight, 1)
}

func TestWebSocketHeartbeatPassiveControlContentionIsNotAMiss(t *testing.T) {
	server := newPoolFaultServer(t, false)
	client := newPoolFaultClient(t, nil)
	e := client.executor
	e.heartbeatTiming.control = 10 * time.Millisecond
	e.heartbeatTiming.retry = time.Hour
	pc, raw := poolFaultCheckout(t, client, server, t.Name())
	lease := poolFaultLease(e, pc)
	defer lease.release(true)
	resume := raw.holdWrite()
	defer resume()
	passive := poolFaultAsync(func() (struct{}, error) {
		return struct{}{}, pc.conn.WriteControl(websocket.PongMessage, nil, time.Now().Add(poolFaultDeadline))
	})
	require.Eventually(t, func() bool { return raw.pending.Load() > 0 }, time.Second, time.Millisecond)
	scope := fmt.Sprintf("%s-%p", t.Name(), pc)
	heartbeatScopes.match(scope, time.Now())
	pc.mu.Lock()
	pc.heartbeat = webSocketHeartbeat{mode: "enforce", scope: scope}
	pc.mu.Unlock()
	e.ping(pc, heartbeatProbe{generation: pc.generation}, time.Now())
	pc.mu.Lock()
	suspect, unusable, state := pc.heartbeat.suspect, pc.unusable, pc.writeState
	lockTimeouts := pc.heartbeat.lockTimeouts
	pc.mu.Unlock()
	require.False(t, suspect)
	require.False(t, unusable)
	require.Equal(t, writeIdle, state)
	require.EqualValues(t, 1, lockTimeouts)
	heartbeatScopes.mu.Lock()
	missed := heartbeatScopes.entries[scope].misses[0]
	heartbeatScopes.mu.Unlock()
	require.True(t, missed.IsZero())
	require.NoError(t, raw.SetWriteDeadline(time.Now()))
	resume()
	require.Error(t, poolFaultReceive(t, passive).err)
}

func TestWebSocketHeartbeatGorillaLockTimeoutLeavesSocketWritable(t *testing.T) {
	server := newPoolFaultServer(t, true)
	client := newPoolFaultClient(t, nil)
	pc, _ := poolFaultCheckout(t, client, server, t.Name())
	lease := poolFaultLease(client.executor, pc)
	defer lease.release(true)
	err := pc.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(-time.Second))
	require.True(t, heartbeatLockTimeout(err))
	require.False(t, heartbeatLockTimeout(&net.OpError{Op: "write", Err: errors.New("socket failed")}))
	n, err := lease.write(t.Context(), webSocketCreatePayload{}, nil, new(httpclient.WebSocketTimings))
	require.NoError(t, err)
	require.Positive(t, n)
}
