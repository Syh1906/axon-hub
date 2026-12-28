package httpclient

import (
	"context"
	"time"
)

// ResponsesWebSocketPolicy separates a deliberate model probe from live traffic.
// HTTPURL is the saved HTTP endpoint after address selection.
type ResponsesWebSocketPolicy struct {
	Probe bool
	// SkipPrefixMatch keeps a recovered full input independent of any pooled turn.
	SkipPrefixMatch bool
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
	Observe            func(WebSocketObservation)
	// Failed business frames are not necessarily evidence about route health.
	ObserveFailure func(*WebSocketFailure)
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
