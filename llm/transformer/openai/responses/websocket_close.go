package responses

import (
	"context"
	"log/slog"
	"net"
	"time"

	"github.com/gorilla/websocket"
	"github.com/looplj/axonhub/llm/httpclient"
)

func recoverWebSocketWorker(operation string) {
	if p := recover(); p != nil {
		slog.Error("panic in upstream Responses WebSocket worker", "operation", operation, "panic", p)
	}
}

func webSocketRawConn(c net.Conn) net.Conn {
	for {
		switch wrapped := c.(type) {
		case interface{ NetConn() net.Conn }:
			c = wrapped.NetConn()
		case interface{ Unwrap() net.Conn }:
			c = wrapped.Unwrap()
		default:
			return c
		}
	}
}

func closeWebSocket(conn *websocket.Conn, trace *httpclient.TransportTrace, reason string) {
	start := time.Now()
	// tls.Conn.Close can install its own five-second close_notify deadline.
	// Terminate the underlying transport before releasing TLS and WS state.
	raw := webSocketRawConn(conn.NetConn())
	_ = raw.Close()
	_ = conn.Close()
	elapsed := time.Since(start)
	trace.RecordWebSocketClose(httpclient.WebSocketCloseTiming{Reason: reason, DurationUs: elapsed.Microseconds(), RawClose: true})
	if elapsed >= 50*time.Millisecond {
		slog.Warn("Slow upstream Responses WebSocket close", "reason", reason, "elapsed", elapsed)
	}
}

const (
	maxIdleClosers  = 8
	idleCloseBudget = 500 * time.Millisecond
	shutdownBudget  = time.Second
)

func (pc *pooledWebSocketConn) terminate() {
	budget := idleCloseBudget
	if pc.closeReason == "shutdown" {
		budget = shutdownBudget
	}
	pc.terminateBy(time.Now().Add(budget))
}

func (pc *pooledWebSocketConn) terminateBy(deadline time.Time) {
	if pc.readerDone != nil {
		defer close(pc.readerDone)
	}
	// Retirement freezes the heartbeat counters before the pool lock is released.
	if h := &pc.heartbeat; h.sent+h.emptyPongs+h.skipped+h.lockTimeouts > 0 || h.writeFailed {
		slog.Info("Upstream Responses WebSocket heartbeat summary", "generation", pc.generation, "reason", pc.closeReason,
			"sent", h.sent, "matched", h.matched, "empty", h.emptyPongs, "missed", h.missed,
			"skipped", h.skipped, "lock_timeouts", h.lockTimeouts, "write_failed", h.writeFailed)
	}
	code := websocket.CloseNormalClosure
	switch pc.closeReason {
	case "expired", "capacity":
	case "shutdown":
		code = websocket.CloseGoingAway
	default:
		closeWebSocket(pc.conn, pc.closeTrace, pc.closeReason)
		return
	}
	start := time.Now()
	if !start.Before(deadline) {
		closeWebSocket(pc.conn, pc.closeTrace, pc.closeReason)
		return
	}
	// tls.Conn.Close installs a fresh five-second deadline. Only closing
	// the raw transport can bound both WriteControl and close_notify.
	raw := webSocketRawConn(pc.conn.NetConn())
	aborted := make(chan struct{})
	abort := time.AfterFunc(time.Until(deadline), func() {
		defer close(aborted)
		defer recoverWebSocketWorker("graceful close deadline")
		_ = raw.Close()
	})
	sent := pc.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), deadline) == nil
	fast := !sent
	if !sent {
		_ = raw.Close()
	}
	if err := pc.conn.Close(); err != nil && sent {
		fast = true
		_ = raw.Close()
	}
	if !abort.Stop() {
		<-aborted
		fast = true
	}
	elapsed := time.Since(start)
	pc.closeTrace.RecordWebSocketClose(httpclient.WebSocketCloseTiming{
		Reason: pc.closeReason, DurationUs: elapsed.Microseconds(), RawClose: fast, Graceful: sent,
	})
	slog.Debug("Upstream Responses WebSocket idle close", "reason", pc.closeReason, "generation", pc.generation,
		"elapsed", elapsed, "raw_close", fast, "graceful", sent)
}

// Register under e.mu before shutdown can lose sight of the retired socket.
// No queue: saturated callers abort the raw socket after releasing the lock.
func (e *WebSocketExecutor) closeIdleAsyncLocked(pc *pooledWebSocketConn) bool {
	if pc.closeReason != "capacity" && pc.closeReason != "expired" || len(e.closing) >= maxIdleClosers {
		return false
	}
	if e.closing == nil {
		e.closing = make(map[*pooledWebSocketConn]struct{})
	}
	e.closing[pc] = struct{}{}
	deadline := time.Now().Add(idleCloseBudget)
	go func() {
		defer recoverWebSocketWorker("idle retirement")
		defer func() {
			e.mu.Lock()
			delete(e.closing, pc)
			e.mu.Unlock()
		}()
		pc.terminateBy(deadline)
		if pc.readerExited != nil {
			<-pc.readerExited
		}
	}()
	return true
}

func abortIdleSockets(overflow []*pooledWebSocketConn) {
	for _, pc := range overflow {
		pc.terminateBy(time.Time{})
	}
}

func shutdownWebSockets(idle []*pooledWebSocketConn, toClose int) error {
	if len(idle) == 0 {
		return nil
	}
	timeout := func() error {
		pending := 0
		for _, pc := range idle {
			select {
			case <-pc.readerExited:
			default:
				pending++
			}
		}
		slog.Warn("Upstream Responses WebSocket shutdown timed out", "connections", len(idle), "pending_readers", pending)
		return context.DeadlineExceeded
	}
	// Reserve the tail for retiring sockets not yet reached by a worker
	// and joining all reader pumps, even if the first group stalls in TLS.
	closeBy := time.Now().Add(shutdownBudget - 100*time.Millisecond)
	deadline := time.NewTimer(shutdownBudget)
	defer deadline.Stop()
	// A stalled reader must not prevent the remaining TCP closes from starting.
	workers := min(maxIdleClosers, toClose)
	finished := make(chan struct{}, workers)
	for worker := range workers {
		go func() {
			defer func() { finished <- struct{}{} }()
			defer recoverWebSocketWorker("shutdown")
			for i := worker; i < toClose; i += workers {
				idle[i].terminateBy(closeBy)
			}
		}()
	}
	for range workers {
		select {
		case <-finished:
		case <-deadline.C:
			return timeout()
		}
	}
	for i, pc := range idle {
		// A peer may reply to Close before the local TLS close has finished.
		if i >= toClose && pc.readerDone != nil {
			select {
			case <-pc.readerDone:
			case <-deadline.C:
				return timeout()
			}
		}
		if pc.readerExited != nil {
			select {
			case <-pc.readerExited:
			case <-deadline.C:
				return timeout()
			}
		}
	}
	return nil
}
