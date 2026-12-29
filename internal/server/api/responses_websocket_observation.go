package api

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/looplj/axonhub/internal/log"
)

type responsesWebSocketDisconnect struct {
	source  string
	err     error
	pending int
	active  int
}

type responsesWebSocketObservation struct {
	mu            sync.Mutex
	dispatcher    *responsesWebSocketDispatcher
	connectionID  string
	pingCount     uint64
	pingError     error
	progressError error
	lastPong      time.Time
	lastMessage   time.Time
	disconnect    *responsesWebSocketDisconnect
}

func (o *responsesWebSocketObservation) pong() {
	o.mu.Lock()
	o.lastPong = time.Now()
	o.mu.Unlock()
}

func (o *responsesWebSocketObservation) message() {
	o.mu.Lock()
	o.lastMessage = time.Now()
	o.mu.Unlock()
}

func (o *responsesWebSocketObservation) ping(err error) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.pingCount++
	if err != nil && o.pingError == nil {
		o.pingError = err
	}
	o.mu.Unlock()
}

func (o *responsesWebSocketObservation) progressFailed(err error) {
	if o == nil {
		return
	}
	o.mu.Lock()
	if o.progressError == nil {
		o.progressError = err
	}
	o.mu.Unlock()
}

func (o *responsesWebSocketObservation) stopping(source string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.disconnect == nil {
		d := o.dispatcher
		o.disconnect = &responsesWebSocketDisconnect{source: source, pending: len(d.pending), active: len(d.active)}
	}
}

func (o *responsesWebSocketObservation) failed(source string, err error) {
	if o == nil || err == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.disconnect != nil {
		if o.disconnect.err == nil {
			o.disconnect.err = err
		}
		return
	}
	d := o.dispatcher
	o.disconnect = &responsesWebSocketDisconnect{source: source, err: err, pending: len(d.pending), active: len(d.active)}
}

func (snapshot *responsesWebSocketDisconnect) classification() (string, log.Level) {
	source := snapshot.source
	if source == "server_draining" || source == "server_shutdown" {
		if snapshot.pending == 0 && snapshot.active == 0 {
			return source, log.DebugLevel
		}
		return source, log.WarnLevel
	}
	normal := websocket.IsCloseError(snapshot.err, websocket.CloseNormalClosure, websocket.CloseGoingAway) || errors.Is(snapshot.err, io.EOF)
	var timeout net.Error
	readTimeout := source == "read" && errors.As(snapshot.err, &timeout) && timeout.Timeout()
	var closeError *websocket.CloseError
	switch {
	case source == "write":
		source = "write_failure"
	case readTimeout:
		source = "read_timeout"
	case normal:
		source = "client_close"
	case errors.As(snapshot.err, &closeError) && (closeError.Code == websocket.CloseProtocolError || closeError.Code == websocket.CloseUnsupportedData || closeError.Code == websocket.CloseInvalidFramePayloadData || closeError.Code == websocket.CloseMessageTooBig):
		source = "protocol_error"
	case closeError == nil && strings.HasPrefix(snapshot.err.Error(), "websocket: "):
		source = "protocol_error"
	default:
		source = "read_failure"
	}
	idle := snapshot.pending == 0 && snapshot.active == 0
	switch {
	case idle && source == "client_close":
		return source, log.DebugLevel
	case idle && readTimeout:
		return source, log.InfoLevel
	default:
		return source, log.WarnLevel
	}
}

func (o *responsesWebSocketObservation) report(ctx context.Context) {
	o.mu.Lock()
	defer o.mu.Unlock()
	snapshot := o.disconnect
	if snapshot == nil {
		return
	}
	source, level := snapshot.classification()
	fields := []log.Field{
		log.String("downstream_ws_connection_id", o.connectionID),
		log.String("disconnect_source", source), log.Bool("idle", snapshot.pending == 0 && snapshot.active == 0),
		log.Int("pending", snapshot.pending), log.Int("active", snapshot.active),
		log.Uint64("ping_count", o.pingCount), log.NamedError("ping_error", o.pingError),
		log.NamedError("progress_control_error", o.progressError),
	}
	if !o.lastPong.IsZero() {
		fields = append(fields, log.Time("last_pong", o.lastPong))
	}
	if !o.lastMessage.IsZero() {
		fields = append(fields, log.Time("last_business_message", o.lastMessage))
	}
	// A peer may include arbitrary text in its Close reason.
	if closed, ok := errors.AsType[*websocket.CloseError](snapshot.err); ok {
		fields = append(fields, log.Int("close_code", closed.Code))
	} else {
		fields = append(fields, log.Cause(snapshot.err))
	}
	switch level {
	case log.DebugLevel:
		log.Debug(ctx, "Responses WebSocket disconnected", fields...)
	case log.InfoLevel:
		log.Info(ctx, "Responses WebSocket disconnected", fields...)
	default:
		log.Warn(ctx, "Responses WebSocket disconnected", fields...)
	}
}
