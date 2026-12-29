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

func (pc *pooledWebSocketConn) terminate() {
	closeWebSocket(pc.conn, pc.closeTrace, pc.closeReason)
	if pc.readerDone != nil {
		close(pc.readerDone)
	}
}

func shutdownWebSockets(idle []*pooledWebSocketConn) error {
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
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	// A stalled reader must not prevent the remaining TCP closes from starting.
	workers := min(8, len(idle))
	finished := make(chan struct{}, workers)
	for worker := range workers {
		go func() {
			defer func() { finished <- struct{}{} }()
			defer recoverWebSocketWorker("shutdown")
			for i := worker; i < len(idle); i += workers {
				idle[i].terminate()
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
	for _, pc := range idle {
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
