package responses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-json-experiment/json/jsontext"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func ContinuationAuthIdentity(request *httpclient.Request) string {
	headers := request.Headers
	return hashSecret(authPoolIdentity(request.Auth, headers) + "\x00" + headerPoolIdentity(headers) + "\x00" + headers.Get(webSocketAccountIDHeader) + "\x00" + headers.Get(webSocketOrgHeader) + "\x00" + headers.Get(webSocketProjectHeader))
}

// WebSocketCredentialIdentity intentionally excludes client/session metadata.
func WebSocketCredentialIdentity(r *httpclient.Request) string {
	return hashSecret(authPoolIdentity(r.Auth, r.Headers) + "\x00" + r.Headers.Get("Authorization") + "\x00" + r.Headers.Get("X-Api-Key"))
}

func isWebSocketRecoveryEvent(raw []byte) bool {
	return gjson.GetBytes(raw, "code").Str == "previous_response_not_found" || gjson.GetBytes(raw, "error.code").Str == "previous_response_not_found"
}

type webSocketErrorFrame struct {
	status      responseErrorStatus
	valid       bool
	history     bool
	hasResponse bool
	hasUsage    bool
	peerClosed  bool
}

func inspectWebSocketErrorFrame(raw []byte) webSocketErrorFrame {
	detail := gjson.GetBytes(raw, "error")
	frame := webSocketErrorFrame{
		status:  eventErrorStatus(raw, detail),
		valid:   gjson.GetBytes(raw, "type").Str == "error" && jsontext.Value(raw).IsValid(),
		history: isWebSocketRecoveryEvent(raw),
		// A provider may redact accounting or response data after execution.
		// Explicit null is therefore different from an absent field.
		hasResponse: gjson.GetBytes(raw, "response").Exists() || detail.Get("response").Exists(),
		hasUsage:    gjson.GetBytes(raw, "usage").Exists() || detail.Get("usage").Exists() || gjson.GetBytes(raw, "response.usage").Exists(),
	}
	if detail.Exists() && !detail.IsObject() {
		frame.valid = false
	}
	for _, field := range []string{"message", "param"} {
		value := gjson.GetBytes(raw, field)
		if value.Exists() && value.Type != gjson.String && value.Type != gjson.Null {
			frame.valid = false
		}
	}
	top, nested := gjson.GetBytes(raw, "code"), detail.Get("code")
	// Ordinary provider errors can have a null code. A continuation refusal
	// still needs unambiguous agreement from every supplied code field.
	if top.Type != gjson.Null && top.Type != gjson.String || nested.Type != gjson.Null && nested.Type != gjson.String ||
		top.Exists() && nested.Exists() && top.Str != nested.Str && (frame.history || top.Str != "" && nested.Str != "") {
		frame.valid = false
	}
	frame.peerClosed = frame.valid && frame.status.valid && frame.status.code == http.StatusBadGateway &&
		(top.Str == httpclient.ErrCodeUpstreamWebSocketClosed1011 || nested.Str == httpclient.ErrCodeUpstreamWebSocketClosed1011)
	return frame
}

// Only the reader knows whether a delta was sent and this is its first event.
// Never infer eligibility from an HTTP status or a reconstructed error body.
func (frame webSocketErrorFrame) decision(delta, seen bool) string {
	switch {
	case !frame.valid:
		return "invalid_frame"
	case !frame.status.valid:
		return "invalid_status"
	case frame.peerClosed:
		return "connection_closed"
	case seen:
		return "prior_event"
	case frame.hasResponse || frame.hasUsage:
		return "execution_evidence"
	case !frame.history:
		return "other_error"
	case !delta:
		return "full_input"
	case frame.status.onlyRefusalStatuses:
		return "continuation_rejected"
	default:
		return "other_status"
	}
}

type webSocketWriteState uint8

const (
	writeIdle webSocketWriteState = iota
	writeBusiness
	writeControl
)

type webSocketMessageWriter struct {
	ctx      context.Context
	lease    *webSocketLease
	previous string
	onWrite  func()
	optimize func(context.Context, []byte) []byte
	timing   *httpclient.WebSocketTimings
	deadline time.Time
}

func (l *webSocketLease) write(ctx context.Context, payload webSocketCreatePayload, onWrite func(), timing *httpclient.WebSocketTimings) (int, error) {
	deadline := time.Now().Add(30 * time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	w := webSocketMessageWriter{ctx: ctx, lease: l, previous: explicitPreviousResponseID(payload), onWrite: onWrite, optimize: l.optimizeBeforeWrite, timing: timing, deadline: deadline}
	encoder := json.NewEncoder(&w)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return 0, err
	}
	return timing.Write.Submitted, nil
}

// encoding/json.Encoder calls Write once with the complete value and trailing
// newline. Check that actual encoding without allocating a second copy.
func (w *webSocketMessageWriter) Write(p []byte) (int, error) {
	// Save the unoptimized slice length: json.Encoder requires Write to return
	// len(input), otherwise shrinking p via OptimizeBeforeWrite triggers io.ErrShortWrite.
	origLen := len(p)
	if len(p) == 0 {
		return 0, nil
	}
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if w.optimize != nil {
		// Optimize only the actual outgoing frame (delta suffix or confirmed full
		// payload) after prefix matching, without mutating retained history evidence.
		if optimized := w.optimize(w.ctx, p); len(optimized) > 0 {
			p = optimized
		}
	}
	l, timing := w.lease, w.timing
	measure := &httpclient.WebSocketWriteTiming{Submitted: len(p)}
	timing.Write = measure
	timing.PeerMessageLimit = l.peerMessageLimit
	if pc := l.pooled; pc != nil {
		timing.PeerMessageLimit = pc.peerMessageLimit
		timing.Generation, timing.ConnectionID = l.generation, pc.connectionID
	}
	if limit := timing.PeerMessageLimit; limit > 0 && int64(len(p)) > limit {
		timing.Reason = "message_too_large"
		return 0, &llm.ResponseError{StatusCode: http.StatusRequestEntityTooLarge, Cause: httpclient.ErrWebSocketMessageTooLarge,
			Detail: llm.ErrorDetail{Type: "invalid_request_error", Code: "websocket_message_too_large", Message: "The request exceeds the upstream WebSocket message limit."}}
	}
	if pc := l.pooled; pc != nil {
		if err := w.claim(pc); err != nil {
			return 0, err
		}
		defer pc.releaseWrite()
	}
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if !time.Now().Before(w.deadline) {
		return 0, context.DeadlineExceeded
	}
	if err := l.conn.SetWriteDeadline(w.deadline); err != nil {
		return 0, err
	}
	start := time.Now()
	finish := measureWebSocketTCP(l.conn.NetConn(), start, measure)
	var uploaded time.Time
	defer func() {
		// The TCP sampler still mutates measure until finish returns. Publish
		// its final value before the phase callback can snapshot this attempt.
		if finish != nil {
			finish()
		}
		if !uploaded.IsZero() {
			timing.FrameBytes = len(p)
			l.trace.RecordWebSocket(*timing)
			l.uploadedAt(uploaded)
			return
		}
		if pc := l.pooled; pc != nil {
			pc.mu.Lock()
			l.uploadFinalizing = false
			l.pendingProgress = webSocketPendingProgressNone
			l.pendingProgressAt = time.Time{}
			pc.mu.Unlock()
		}
	}()
	stop := context.AfterFunc(w.ctx, l.cancelWrite)
	defer stop()
	if w.onWrite != nil {
		w.onWrite()
	}
	writer, err := l.conn.NextWriter(websocket.TextMessage)
	if err != nil {
		return 0, l.writeError(err)
	}
	// Gorilla flushes a full client frame on the *next* byte. Keep the
	// buffered tail out of progress, including on a later partial failure.
	frameSize := l.owner.socketDialer().WriteBufferSize
	if frameSize <= 0 {
		frameSize = 4096 // Gorilla's defaultWriteBufferSize when no size was configured.
	}
	for offset := 0; offset < len(p); {
		end := min(len(p), measure.Flushed+frameSize+1)
		if _, err = writer.Write(p[offset:end]); err != nil {
			break
		}
		offset = end
		if end > measure.Flushed+frameSize {
			measure.Flushed += frameSize
			recordFlush(measure, start)
		}
	}
	if err == nil {
		if pc := l.pooled; pc != nil {
			pc.mu.Lock()
			l.uploadFinalizing = true
			pc.mu.Unlock()
		}
	}
	if closeErr := writer.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		measure.DurationUs = time.Since(start).Microseconds()
		return 0, l.writeError(err)
	}
	measure.Flushed = len(p)
	recordFlush(measure, start)
	measure.DurationUs = measure.LastFlushUs
	uploaded = time.Now()
	// Return origLen to satisfy json.Encoder's io.Writer contract when p was compressed.
	return origLen, nil
}

func (l *webSocketLease) writeError(err error) error {
	if pc := l.pooled; pc != nil {
		pc.mu.Lock()
		closed, _ := pc.readErr.(*websocket.CloseError)
		pc.mu.Unlock()
		if closed != nil {
			err = errors.Join(closed, err)
		}
	}
	return fmt.Errorf("%w: failed to write response.create: %w", httpclient.ErrRequestMayHaveExecuted, err)
}

func recordFlush(m *httpclient.WebSocketWriteTiming, start time.Time) {
	m.LastFlushUs = time.Since(start).Microseconds()
	if m.FirstFlushUs == nil {
		m.FirstFlushUs = new(m.LastFlushUs)
	}
}

func (w *webSocketMessageWriter) claim(pc *pooledWebSocketConn) error {
	for {
		pc.mu.Lock()
		if pc.unusable || pc.closed || pc.heartbeat.suspect || pc.generation != w.lease.generation || (w.previous != "" && w.previous != pc.lastResponseID) {
			pc.mu.Unlock()
			return shared.ResponsesRecoveryError()
		}
		if pc.writeState == writeIdle {
			pc.writeState = writeBusiness
			w.lease.frames = make(chan pooledWebSocketFrame)
			pc.readerLease = w.lease
			if pc.heartbeat.mode == "observe" || pc.heartbeat.mode == "enforce" {
				w.lease.heartbeatScope = pc.heartbeat.scope
			}
			if !pc.heartbeat.lastPongAt.IsZero() {
				w.timing.LastPongAt = new(pc.heartbeat.lastPongAt)
			}
			w.timing.AgeMs = time.Since(pc.createdAt).Milliseconds()
			if pc.used {
				w.timing.IdleMs = time.Since(pc.lastUsedAt).Milliseconds()
			}
			w.timing.ReuseCount = pc.turnSeq
			pc.turnSeq++
			w.timing.TurnSeq = pc.turnSeq
			pc.mu.Unlock()
			return nil
		}
		if pc.writeReady == nil {
			pc.writeReady = make(chan struct{})
		}
		ready := pc.writeReady
		pc.mu.Unlock()
		select {
		case <-ready:
		case <-pc.readerDone:
			return shared.ResponsesRecoveryError()
		case <-w.ctx.Done():
			return w.ctx.Err()
		case <-time.After(time.Until(w.deadline)):
			return context.DeadlineExceeded
		}
	}
}

func (pc *pooledWebSocketConn) releaseWrite() {
	pc.mu.Lock()
	pc.releaseWriteLocked()
	pc.mu.Unlock()
}

func (pc *pooledWebSocketConn) releaseWriteLocked() {
	pc.writeState = writeIdle
	if pc.writeReady != nil {
		close(pc.writeReady)
		pc.writeReady = nil
	}
}

func (l *webSocketLease) cancelWrite() {
	defer recoverWebSocketWorker("write cancellation")
	if l.pooled == nil {
		l.release(true)
		return
	}
	pc := l.pooled
	pc.mu.Lock()
	current := pc.readerLease == l && pc.writeState == writeBusiness && pc.generation == l.generation
	if current {
		pc.unusable = true
	}
	pc.mu.Unlock()
	if current {
		l.owner.evict(pc)
	}
}
