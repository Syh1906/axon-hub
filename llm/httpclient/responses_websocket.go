package httpclient

import (
	"context"
	"errors"
	"time"

	"github.com/gorilla/websocket"
)

// ResponsesWSLargeHistoryMode controls >16 MiB hybrid prefix retention for HTTP-to-WS turns.
type ResponsesWSLargeHistoryMode string

const (
	ResponsesWSLargeHistoryOff     ResponsesWSLargeHistoryMode = "off"
	ResponsesWSLargeHistoryShadow  ResponsesWSLargeHistoryMode = "shadow"
	ResponsesWSLargeHistoryEnforce ResponsesWSLargeHistoryMode = "enforce"
)

// ResponsesWebSocketPolicy separates a deliberate model probe from live traffic.
// HTTPURL is the saved HTTP endpoint after address selection.
type ResponsesWebSocketPolicy struct {
	Probe bool
	// NamedStream survives removal of the downstream stream_id. Reasoning
	// control messages carry no stream identifier.
	NamedStream    bool
	HeartbeatMode  string
	HeartbeatScope string
	// SkipPrefixMatch keeps a recovered full input independent of any pooled turn.
	SkipPrefixMatch bool
	// LargeHistoryMode controls >16 MiB HTTP-to-WS prefix handling.
	LargeHistoryMode ResponsesWSLargeHistoryMode
	// OptimizeBeforeWrite optionally optimizes images on the actual outgoing WS
	// frame (delta suffix or confirmed full payload) after prefix matching so
	// image recompression never mutates the stable prefix evidence.
	// Callers must NOT retain the passed slice (it aliases json.Encoder's pooled buffer).
	OptimizeBeforeWrite func(context.Context, []byte) []byte
	// OptimizeHTTPBody optionally optimizes images whenever this transport
	// dispatches over HTTP (both direct HTTP routing and fallback after WS failure).
	OptimizeHTTPBody func(context.Context, *Request) *Request
	// VerifiedHTTP permits an HTTP generation to use a verified pooled WS.
	VerifiedHTTP bool
	NativeOnly   bool
	// HTTPDisabled forbids even the initial HTTP dispatch. NativeOnly also
	// covers legacy routes that forbid retrying a failed WebSocket handshake.
	HTTPDisabled bool
	HTTPReason   string
	HTTPURL      string
	PrepareHTTP  func(*Request) *Request
	// RestoreBeforeWrite rebuilds an owned native continuation after its socket
	// is proven unavailable. It is called at most once, before any frame write.
	RestoreBeforeWrite func(context.Context, *Request) error
	HandshakeTimeout   time.Duration
	// BeginDial is called only for a new production connection. Its receipt
	// belongs to this one handshake, not the potentially much longer turn.
	BeginDial func(context.Context) (func(WebSocketObservation), error)
	Observe   func(WebSocketObservation)
	// Failed business frames are not necessarily evidence about route health.
	ObserveFailure func(*WebSocketFailure)
}

var (
	ErrWebSocketHeartbeatTimeout = errors.New("upstream WebSocket heartbeat timed out")
	ErrWebSocketPeerClosed1011   = errors.New("upstream gateway reported WebSocket close 1011")
	ErrWebSocketDialProtected    = errors.New("new WebSocket connections temporarily suspended")
	ErrWebSocketMessageTooLarge  = errors.New("response.create exceeds peer message limit")
)

// IsWebSocketTransportVerdict excludes ordinary 502s: only the frame reader
// can attest a relayed 1011 when a timeout races the reply.
func IsWebSocketTransportVerdict(err error) bool {
	if errors.Is(err, ErrWebSocketHeartbeatTimeout) || errors.Is(err, ErrWebSocketPeerClosed1011) {
		return true
	}
	closed, ok := errors.AsType[*websocket.CloseError](err)
	return ok && closed.Code == websocket.CloseInternalServerErr
}

// IsLocalWebSocketRejection includes the final Responses HTTP fallback budget check.
// A possibly executed request must never inherit their recovery exemptions.
func IsLocalWebSocketRejection(err error) bool {
	return !errors.Is(err, ErrRequestMayHaveExecuted) && errors.Is(err, ErrRequestNotSent) &&
		(errors.Is(err, ErrWebSocketDialProtected) || errors.Is(err, ErrWebSocketMessageTooLarge) || errors.Is(err, ErrHTTPUploadBudget))
}

const ErrCodeUpstreamWebSocketClosed1011 = "upstream_websocket_closed_1011"

// WebSocketFailure describes a single attempt before errors are translated.
// Status is the event status (zero if absent), never the HTTP handshake.
// HasResponse and HasUsage describe field presence on the failing frame only.
type WebSocketFailure struct {
	Status      int    `json:"status,omitempty"`
	CloseCode   int    `json:"close_code,omitempty"`
	Phase       string `json:"phase"`
	Reason      string `json:"reason"`
	SeenEvent   bool   `json:"seen_event"`
	HasResponse bool   `json:"has_response"`
	HasUsage    bool   `json:"has_usage"`
}

// WebSocketObservation contains protocol evidence only, never provider payloads.
type WebSocketObservation struct {
	Stage      string
	Reason     string
	Status     int
	Handshake  time.Duration
	RetryAfter time.Duration
}
