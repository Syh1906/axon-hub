package responses

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/looplj/axonhub/llm/httpclient"
)

// NextReader services ping, pong and close frames even between turns. A data
// reader is lent only to the active lease; the pump waits until Next has
// consumed and classified it before touching the Gorilla read side again.
type pooledWebSocketFrame struct {
	reader   io.Reader
	consumed chan struct{}
}

func (l *webSocketLease) deliverProgress(started bool, at time.Time) {
	if l.trace != nil {
		l.trace.SetPeerReasoning(started)
	}
	if l.progress != nil {
		phase := httpclient.TransportWebSocketReasoningReset
		if started {
			phase = httpclient.TransportWebSocketReasoningStarted
		}
		l.progress(phase, at)
	}
}

func (pc *pooledWebSocketConn) observeProgress(data string) error {
	pc.mu.Lock()
	lease := pc.readerLease
	pc.mu.Unlock()
	if lease == nil {
		return nil
	}
	// A fast peer may answer while the upload callback is still arming the
	// guard, or right after the final frame hits the socket before uploadedAt
	// runs. Wait outside pc.mu, then recheck ownership before delivery.
	lease.progressMu.Lock()
	defer lease.progressMu.Unlock()
	started := data == httpclient.WebSocketReasoningSignal
	now := time.Now()
	pc.mu.Lock()
	eligible := pc.readerLease == lease && pc.progressNegotiated && !pc.unusable && !lease.namedStream && lease.generation == pc.generation
	if eligible && !lease.uploaded && lease.uploadFinalizing {
		if started {
			lease.pendingProgress = webSocketPendingProgressStarted
		} else {
			lease.pendingProgress = webSocketPendingProgressReset
		}
		lease.pendingProgressAt = now
		pc.mu.Unlock()
		return nil
	}
	active := eligible && lease.uploaded
	pc.mu.Unlock()
	if !active {
		return nil
	}
	lease.deliverProgress(started, now)
	return nil
}

func (pc *pooledWebSocketConn) closeHandler(reply func(int, string) error) func(int, string) error {
	return func(code int, text string) error {
		// Publish before Gorilla replies. Its default handler waits on the
		// same socket writer that a large response.create can be blocking.
		closed := &websocket.CloseError{Code: code}
		if code == websocket.CloseTryAgainLater && strings.EqualFold(strings.TrimSpace(text), "no available account") {
			closed.Text = "no available account"
		}
		pc.mu.Lock()
		if pc.readErr == nil {
			pc.unusable, pc.readErr = true, closed
		}
		writing := pc.writeState == writeBusiness
		pc.mu.Unlock()
		if writing {
			return nil
		}
		return reply(code, "")
	}
}

func (e *WebSocketExecutor) readPooledSocket(pc *pooledWebSocketConn) {
	defer close(pc.readerExited)
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Error("panic reading upstream Responses WebSocket", "panic", recovered)
		}
		e.evict(pc)
	}()
	for {
		_, reader, err := pc.conn.NextReader()
		pc.mu.Lock()
		lease := pc.readerLease
		if err == nil && lease == nil {
			err = errors.New("unsolicited upstream WebSocket message between responses")
		}
		if err != nil {
			if pc.readErr == nil {
				pc.readErr = err
			}
			// Fence checkout before dropping pc.mu. The deferred eviction
			// needs the executor lock first; it owns network teardown.
			pc.unusable = true
			pc.mu.Unlock()
			return
		}
		if pc.unusable {
			pc.mu.Unlock()
			return
		}
		first := !lease.receivedFrame
		if first {
			lease.receivedFrame = true
			pc.heartbeat.stop()
		}
		pc.mu.Unlock()
		if first {
			lease.trace.ObserveWebSocketFrame(time.Now())
		}
		frame := pooledWebSocketFrame{reader: reader, consumed: make(chan struct{})}
		select {
		case lease.frames <- frame:
		case <-pc.readerDone:
			return
		}
		select {
		case <-frame.consumed:
		case <-pc.readerDone:
			return
		}
	}
}

func (l *webSocketLease) nextReader() (io.Reader, chan struct{}, error) {
	if l.pooled == nil {
		_, r, err := l.conn.NextReader()
		if err == nil && !l.receivedFrame {
			l.receivedFrame = true
			l.trace.ObserveWebSocketFrame(time.Now())
		}
		return r, nil, err
	}
	select {
	case frame := <-l.frames:
		return frame.reader, frame.consumed, nil
	case <-l.pooled.readerDone:
		l.pooled.mu.Lock()
		defer l.pooled.mu.Unlock()
		if l.pooled.readErr != nil {
			return nil, nil, l.pooled.readErr
		}
		return nil, nil, net.ErrClosed
	}
}
