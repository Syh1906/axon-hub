package responses

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"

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

func (pc *pooledWebSocketConn) observeProgress(data string) error {
	if data == httpclient.WebSocketReasoningSignal || data == httpclient.WebSocketReasoningReset {
		pc.mu.Lock()
		if lease := pc.readerLease; lease != nil && lease.trace != nil {
			lease.trace.SetPeerReasoning(data == httpclient.WebSocketReasoningSignal)
		}
		pc.mu.Unlock()
	}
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
		pc.unusable, pc.readErr = true, closed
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
		pc.mu.Unlock()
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
