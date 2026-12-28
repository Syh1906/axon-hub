package responses

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/go-json-experiment/json/jsontext"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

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

type webSocketMessageWriter struct {
	io.Writer
	bytes int
}

func (w *webSocketMessageWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.bytes += n
	return n, err
}

func (l *webSocketLease) write(ctx context.Context, payload webSocketCreatePayload, onWrite func()) (int, error) {
	if l.pooled != nil {
		l.pooled.mu.Lock()
		defer l.pooled.mu.Unlock()
		if l.pooled.closed || l.pooled.generation != l.generation {
			return 0, shared.ResponsesRecoveryError()
		}
		if id := explicitPreviousResponseID(payload); id != "" && id != l.pooled.lastResponseID {
			return 0, shared.ResponsesRecoveryError()
		}
		l.frames = make(chan pooledWebSocketFrame)
		l.pooled.readerLease = l
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	stop := context.AfterFunc(ctx, func() { _ = l.conn.Close() })
	defer stop()
	deadline := time.Now().Add(30 * time.Second)
	if expires, ok := ctx.Deadline(); ok && expires.Before(deadline) {
		deadline = expires
	}
	if err := l.conn.SetWriteDeadline(deadline); err != nil {
		return 0, err
	}
	if onWrite != nil {
		onWrite()
	}
	writer, err := l.conn.NextWriter(websocket.TextMessage)
	if err != nil {
		return 0, fmt.Errorf("%w: failed to open response.create writer: %w", httpclient.ErrRequestMayHaveExecuted, err)
	}
	counted := webSocketMessageWriter{Writer: writer}
	encoder := json.NewEncoder(&counted)
	encoder.SetEscapeHTML(false)
	err = encoder.Encode(payload)
	closeErr := writer.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, fmt.Errorf("%w: failed to write response.create: %w", httpclient.ErrRequestMayHaveExecuted, err)
	}
	return counted.bytes, nil
}
