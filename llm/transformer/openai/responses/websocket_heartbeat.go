package responses

import (
	"errors"
	"net"
	"strconv"
	"time"

	"github.com/gorilla/websocket"
	"github.com/looplj/axonhub/llm/httpclient"
)

type webSocketHeartbeatTiming struct {
	idle, first, timeout, retry, control time.Duration
}

// All fields belong to pc.mu. Epoch changes invalidate callbacks already
// dispatched by time.AfterFunc, including a write completing in another turn.
type webSocketHeartbeat struct {
	mode, scope                                              string
	seq                                                      uint64
	timer                                                    *time.Timer
	payload                                                  string
	deadline, pendingPong                                    time.Time
	suspect                                                  bool
	lastPongAt                                               time.Time
	sent, matched, emptyPongs, missed, skipped, lockTimeouts uint64
	writeFailed                                              bool
}

type heartbeatProbe struct {
	generation, seq uint64
	lease           *webSocketLease // nil identifies the idle phase; lease pointers are never recycled.
}

func (p heartbeatProbe) current(pc *pooledWebSocketConn) bool {
	return !pc.unusable && !pc.closed && pc.generation == p.generation && pc.heartbeat.seq == p.seq && pc.readerLease == p.lease
}

func (h *webSocketHeartbeat) stop() {
	if h.timer != nil {
		h.timer.Stop()
		h.timer = nil
		h.seq++
	}
	h.suspect, h.payload = false, ""
	h.pendingPong = time.Time{}
}

func (pc *pooledWebSocketConn) beginTurnLocked(request *httpclient.Request) {
	pc.closeTrace = request.TransportTrace
	h := &pc.heartbeat
	h.stop()
	h.mode, h.scope = "", ""
	if policy := request.ResponsesWebSocket; policy != nil && !policy.Probe {
		h.mode, h.scope = policy.HeartbeatMode, policy.HeartbeatScope
	}
}

func (l *webSocketLease) uploadedAt(at time.Time) {
	l.progressMu.Lock()
	defer l.progressMu.Unlock()
	l.trace.WebSocketFrameWritten()
	if l.progress != nil {
		l.progress(httpclient.TransportUploaded, at)
	}
	var pending webSocketPendingProgress
	var pendingAt time.Time
	if pc := l.pooled; pc != nil {
		pc.mu.Lock()
		l.uploaded = true
		l.uploadFinalizing = false
		pending, pendingAt = l.pendingProgress, l.pendingProgressAt
		l.pendingProgress, l.pendingProgressAt = webSocketPendingProgressNone, time.Time{}
		if pc.readerLease == l && !pc.unusable && !l.receivedFrame {
			l.owner.scheduleHeartbeatLocked(pc, l, at.Add(l.owner.heartbeatTiming.first))
		}
		if pc.readerLease != l || !pc.progressNegotiated || pc.unusable || l.namedStream || l.generation != pc.generation {
			pending = webSocketPendingProgressNone
		}
		pc.mu.Unlock()
	}
	if pending != webSocketPendingProgressNone {
		l.deliverProgress(pending == webSocketPendingProgressStarted, pendingAt)
	}
}

func (e *WebSocketExecutor) scheduleHeartbeatLocked(pc *pooledWebSocketConn, lease *webSocketLease, due time.Time) {
	h := &pc.heartbeat
	if h.mode != "observe" && h.mode != "enforce" {
		return
	}
	h.seq++
	p := heartbeatProbe{generation: pc.generation, seq: h.seq, lease: lease}
	h.timer = time.AfterFunc(time.Until(due), func() {
		defer recoverWebSocketWorker("heartbeat ping")
		e.ping(pc, p, due)
	})
}

func (e *WebSocketExecutor) ping(pc *pooledWebSocketConn, p heartbeatProbe, due time.Time) {
	pc.mu.Lock()
	if !p.current(pc) {
		pc.mu.Unlock()
		return
	}
	h := &pc.heartbeat
	deadline := due.Add(e.heartbeatTiming.timeout)
	// A skipped probe cannot supply evidence for either suspicion or eviction.
	if pc.writeState != writeIdle || !time.Now().Before(deadline) {
		h.skipped++
		e.scheduleHeartbeatLocked(pc, p.lease, time.Now().Add(e.heartbeatTiming.retry))
		pc.mu.Unlock()
		return
	}
	pc.writeState = writeControl
	payload := "ah-hb:" + strconv.FormatUint(p.seq, 10)
	h.payload, h.deadline = payload, deadline
	pc.mu.Unlock()

	writeDeadline := time.Now().Add(e.heartbeatTiming.control)
	if deadline.Before(writeDeadline) {
		writeDeadline = deadline
	}
	err := pc.conn.WriteControl(websocket.PingMessage, []byte(payload), writeDeadline)
	pc.mu.Lock()
	// Gorilla's private lock timeout is temporary. writeFatal applies
	// hideTempErr to every network error, including actual TCP timeouts.
	if err != nil && !heartbeatLockTimeout(err) {
		if !pc.unusable {
			pc.unusable, pc.readErr = true, err
			h.writeFailed = true
		}
		pc.releaseWriteLocked()
		pc.mu.Unlock()
		e.evict(pc)
		return
	}
	pc.releaseWriteLocked()
	if p.current(pc) {
		if err != nil {
			h.lockTimeouts++
			h.payload, h.pendingPong = "", time.Time{}
			e.scheduleHeartbeatLocked(pc, p.lease, time.Now().Add(e.heartbeatTiming.retry))
			pc.mu.Unlock()
			return
		}
		h.sent++
		if !h.pendingPong.IsZero() {
			e.matchedPongLocked(pc, h.pendingPong)
		} else {
			h.timer = time.AfterFunc(time.Until(deadline), func() {
				defer recoverWebSocketWorker("heartbeat timeout")
				e.heartbeatExpired(pc, p, deadline)
			})
		}
	}
	pc.mu.Unlock()
}

func heartbeatLockTimeout(err error) bool {
	timeout, ok := err.(net.Error)
	return ok && timeout.Timeout() && timeout.Temporary()
}

func (e *WebSocketExecutor) heartbeatExpired(pc *pooledWebSocketConn, p heartbeatProbe, deadline time.Time) {
	pc.mu.Lock()
	if !p.current(pc) {
		pc.mu.Unlock()
		return
	}
	h := &pc.heartbeat
	h.payload = ""
	h.missed++
	enforce := h.scope != "" && heartbeatScopes.miss(h.scope, pc.generation, time.Now()) && h.mode == "enforce"
	if enforce && h.suspect {
		pc.unusable = true
		pc.readErr = httpclient.ErrWebSocketHeartbeatTimeout
		if p.lease != nil {
			pc.readErr = errors.Join(httpclient.ErrRequestMayHaveExecuted, pc.readErr)
			p.lease.trace.RecordResponseTimeout("heartbeat", p.lease.deadline)
		}
		pc.mu.Unlock()
		e.evict(pc)
		return
	}
	h.suspect = enforce
	delay := e.heartbeatTiming.idle
	if enforce {
		delay = e.heartbeatTiming.retry
	} else if p.lease != nil {
		delay = e.heartbeatTiming.first
	}
	e.scheduleHeartbeatLocked(pc, p.lease, deadline.Add(delay))
	pc.mu.Unlock()
}

func (e *WebSocketExecutor) observePong(pc *pooledWebSocketConn, data string) error {
	if data == httpclient.WebSocketReasoningSignal || data == httpclient.WebSocketReasoningReset {
		return pc.observeProgress(data)
	}
	pc.mu.Lock()
	h := &pc.heartbeat
	defer pc.mu.Unlock()
	if pc.unusable || h.payload == "" {
		return nil
	}
	at := time.Now()
	if !at.Before(h.deadline) {
		return nil
	}
	if data == "" {
		h.emptyPongs++
		return nil
	}
	if data != h.payload {
		return nil
	}
	// The reader can beat the Ping writer back to pc.mu. Never grant
	// compatibility evidence until the control write actually succeeded.
	if pc.writeState == writeControl {
		h.pendingPong = at
	} else {
		e.matchedPongLocked(pc, at)
	}
	return nil
}

func (e *WebSocketExecutor) matchedPongLocked(pc *pooledWebSocketConn, at time.Time) {
	h := &pc.heartbeat
	h.stop()
	h.lastPongAt = at
	h.matched++
	if h.scope != "" {
		heartbeatScopes.match(h.scope, at)
	}
	lease := pc.readerLease
	delay := e.heartbeatTiming.idle
	if lease != nil {
		delay = e.heartbeatTiming.first
	}
	e.scheduleHeartbeatLocked(pc, lease, at.Add(delay))
	if lease != nil {
		lease.trace.RecordWebSocketPong(at, pc.generation)
	}
}
