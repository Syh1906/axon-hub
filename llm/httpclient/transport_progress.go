package httpclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type TransportPhase string

const (
	WebSocketReasoningSignal = "axonhub.reasoning.started"
	WebSocketReasoningReset  = "axonhub.reasoning.reset"
)

const (
	TransportWebSocketPreparing        TransportPhase = "websocket_preparing"
	TransportWebSocketStartExpired     TransportPhase = "websocket_start_expired"
	TransportWebSocketReasoningStarted TransportPhase = WebSocketReasoningSignal
	TransportWebSocketReasoningReset   TransportPhase = WebSocketReasoningReset
	webSocketFrame                     TransportPhase = "websocket_frame"
	webSocketEvent                     TransportPhase = "websocket_event"
	TransportEncoding                  TransportPhase = "encoding"
	TransportStarted                   TransportPhase = "started"
	TransportConnected                 TransportPhase = "connected"
	TransportUploaded                  TransportPhase = "uploaded"
	TransportHeaders                   TransportPhase = "headers"
	TransportFirstByte                 TransportPhase = "first_byte"
	TransportFirstEvent                TransportPhase = "first_event"
)

// TransportTrace is local to one attempt. net/http invokes some hooks concurrently.
type TransportTrace struct {
	peerReasoning      atomic.Pointer[time.Time]
	expectRemaining    atomic.Pointer[atomic.Int64]
	httpBodyBytes      atomic.Int64
	streamStart        *streamStartTrace
	mu                 sync.Mutex
	times              map[TransportPhase]time.Time
	poolGeneration     uint64
	connectionID       uint64
	protocol           string
	reused             *bool
	connectionAttempts int
	poolAttempts       int
	everConnected      bool
	wireBytes          int64
	zstdEncoded        bool
	encodeDuration     time.Duration
	poolRecovery       string
	poolCount          int
	poolAction         string
	recoverUpload      func() (string, func())
	verifyUpload       func() bool
	rejectProtocol     func()
	finishProtocol     func(time.Time)
	webSocket          *WebSocketTimings
	uploadBudget       *HTTPUploadBudgetTiming
	timeout            *ResponseTimeoutTiming
}

// 对端重试时仍在使用同一条连接，收到撤销提示后不能沿用前一次的时间。
func (t *TransportTrace) SetPeerReasoning(active bool) {
	if !active {
		t.peerReasoning.Store(nil)
		return
	}
	at := time.Now()
	t.peerReasoning.Store(&at)
}

func (t *TransportTrace) PeerReasoningAt() *time.Time {
	if t == nil {
		return nil
	}
	return t.peerReasoning.Load()
}

// WebSocketTimings describes the upstream response.create message. Checkout
// includes dialing and waiting for the existing session's current turn to end.
type WebSocketTimings struct {
	Connection       string                `json:"connection,omitempty"`
	Reason           string                `json:"reason,omitempty"`
	Payload          string                `json:"payload,omitempty"`
	CheckoutMs       int64                 `json:"checkout_ms"`
	FrameBytes       int                   `json:"frame_bytes,omitempty"`
	Restored         bool                  `json:"restored_before_write,omitempty"`
	ConnectionID     string                `json:"connection_id,omitempty"`
	Generation       uint64                `json:"generation,omitempty"`
	TurnSeq          uint64                `json:"turn_seq,omitempty"`
	ReuseCount       uint64                `json:"reuse_count,omitempty"`
	AgeMs            int64                 `json:"age_ms,omitempty"`
	IdleMs           int64                 `json:"idle_ms,omitempty"`
	PeerMessageLimit int64                 `json:"peer_message_limit,omitempty"`
	LastPongAt       *time.Time            `json:"last_pong_at,omitempty"`
	PoolMiss         string                `json:"pool_miss,omitempty"`
	HeaderDiff       string                `json:"header_diff,omitempty"`
	PrefixMode       string                `json:"prefix_mode,omitempty"`
	PrefixOutcome    string                `json:"prefix_outcome,omitempty"`
	MismatchAt       string                `json:"mismatch_at,omitempty"`
	MismatchIndex    *int                  `json:"mismatch_index,omitempty"`
	MismatchDetail   string                `json:"mismatch_detail,omitempty"`
	SessionTag       string                `json:"session_tag,omitempty"`
	CacheKeyTag      string                `json:"cache_key_tag,omitempty"`
	ToolsTag         string                `json:"tools_tag,omitempty"`
	ShadowSavedBytes int                   `json:"shadow_saved_bytes,omitempty"`
	Dial             *WebSocketDialTiming  `json:"dial,omitempty"`
	Write            *WebSocketWriteTiming `json:"write,omitempty"`
	Close            *WebSocketCloseTiming `json:"close,omitempty"`
}

func (t *TransportTrace) RecordWebSocket(timings WebSocketTimings) {
	if t != nil {
		t.mu.Lock()
		if t.webSocket != nil {
			if timings.Dial == nil {
				timings.Dial = t.webSocket.Dial
			}
			if timings.Close == nil {
				timings.Close = t.webSocket.Close
			}
			if pong := t.webSocket.LastPongAt; pong != nil && t.webSocket.Generation == timings.Generation &&
				(timings.LastPongAt == nil || pong.After(*timings.LastPongAt)) {
				timings.LastPongAt = pong
			}
		}
		t.webSocket = &timings
		t.mu.Unlock()
	}
}

// FinishProtocolObservation receives the first meaningful upstream output of a
// successfully delivered stream. A zero timestamp discards an incomplete trial.
func (t *TransportTrace) FinishProtocolObservation(first time.Time) {
	t.mu.Lock()
	finish := t.finishProtocol
	t.finishProtocol = nil
	t.mu.Unlock()
	if finish != nil {
		finish(first)
	}
}

type ResponseTimeoutTiming struct {
	Timer       string    `json:"timer"`
	At          time.Time `json:"at"`
	RemainingMs *int64    `json:"remaining_ms,omitempty"`
	// A matching peer log is required to establish which gateway expired first.
	AwaitingPeer bool `json:"awaiting_peer,omitempty"`
}

func (t *TransportTrace) RecordResponseTimeout(timer string, deadline time.Time) {
	if t == nil {
		return
	}
	at := time.Now()
	if timer == "request_deadline" && !deadline.IsZero() {
		// Finalization may run after billing and persistence have completed.
		at = deadline
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.timeout != nil {
		return
	}
	t.timeout = &ResponseTimeoutTiming{Timer: timer, At: at, AwaitingPeer: t.webSocket != nil &&
		t.webSocket.ConnectionID != "" && t.webSocket.FrameBytes > 0 && t.times[webSocketFrame].IsZero()}
	if !deadline.IsZero() {
		t.timeout.RemainingMs = new(max(int64(0), deadline.Sub(at).Milliseconds()))
	}
}

func (t *TransportTrace) ObserveWebSocketFrame(at time.Time) {
	if t != nil {
		t.record(webSocketFrame, at)
	}
}

func (t *TransportTrace) ObserveWebSocketEvent(at time.Time) {
	if t != nil {
		t.record(webSocketEvent, at)
	}
}

// TransportTimings uses nullable durations: absent evidence is not zero latency.
type TransportTimings struct {
	UploadBudget             *HTTPUploadBudgetTiming `json:"upload_budget,omitempty"`
	Timeout                  *ResponseTimeoutTiming  `json:"timeout,omitempty"`
	FirstFrameWaitMs         *int64                  `json:"first_frame_wait_ms,omitempty"`
	FirstProtocolEventWaitMs *int64                  `json:"first_protocol_event_wait_ms,omitempty"`
	WebSocket                *WebSocketTimings       `json:"websocket,omitempty"`
	StreamStart              *StreamStartTimings     `json:"stream_start,omitempty"`
	WireBodyBytes            int64                   `json:"wire_body_bytes,omitempty"`
	ZstdEncoded              bool                    `json:"zstd_encoded,omitempty"`
	EncodeMs                 int64                   `json:"request_encode_ms,omitempty"`
	HTTPObserved             bool                    `json:"http_observed"`
	ConnectMs                *int64                  `json:"connect_ms,omitempty"`
	UploadMs                 *int64                  `json:"upload_ms,omitempty"`
	HeadersWaitMs            *int64                  `json:"headers_wait_ms,omitempty"`
	FirstByteWaitMs          *int64                  `json:"first_byte_wait_ms,omitempty"`
	FirstEventWaitMs         *int64                  `json:"first_event_wait_ms,omitempty"`
	UploadCompleted          bool                    `json:"upload_completed"`
	PoolGeneration           uint64                  `json:"pool_generation,omitempty"`
	ConnectionID             uint64                  `json:"connection_id,omitempty"`
	Protocol                 string                  `json:"protocol,omitempty"`
	Reused                   *bool                   `json:"connection_reused,omitempty"`
	ConnectionAttempts       int                     `json:"connection_attempts,omitempty"`
	PoolRecovery             string                  `json:"pool_recovery,omitempty"`
	PoolCount                int                     `json:"pool_count,omitempty"`
	PoolAction               string                  `json:"pool_action,omitempty"`
}

func (t *TransportTrace) beginPoolAttempt(generation uint64, recoverUpload func() (string, func()), verifyUpload func() bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.poolAttempts++
	t.poolGeneration, t.recoverUpload = generation, recoverUpload
	t.verifyUpload = verifyUpload
	// Redirects use a different RoundTrip and may select a different origin.
	t.times = map[TransportPhase]time.Time{TransportStarted: time.Now()}
	t.connectionID, t.protocol, t.reused, t.connectionAttempts = 0, "", nil, 0
	t.poolRecovery = ""
	t.poolCount, t.poolAction = 0, ""
}

func (t *TransportTrace) setPoolChoice(generation uint64, count int, action string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.poolGeneration != generation {
		return
	}
	t.poolCount, t.poolAction = count, action
}

func (t *TransportTrace) recordConnection(info httptrace.GotConnInfo) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.everConnected = true
	t.connectionID, t.protocol = connectionIdentity(info.Conn)
	t.reused = new(info.Reused)
}

func (t *TransportTrace) startConnectionAttempt() {
	t.mu.Lock()
	defer t.mu.Unlock()
	// A Transport may transparently retry on a fresh connection within one
	// RoundTrip. Its last connection/upload evidence must not label the new
	// dial as an upload or suppress recovery for the new upload.
	t.times = map[TransportPhase]time.Time{TransportStarted: time.Now()}
	t.connectionID, t.protocol, t.reused = 0, "", nil
	t.connectionAttempts++
}

func (t *TransportTrace) recordProtocol(protocol string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.protocol = protocol
}

// RecoverHTTPUpload changes only future connection selection. The pipeline
// calls this for its own upload timeout, never for cancellation or response
// timeouts. A missing WroteRequest callback alone is not permission to replay.
func (r *Request) RecoverHTTPUpload() {
	t := r.TransportTrace
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.recoverUpload == nil || t.poolRecovery != "" ||
		!t.times[TransportUploaded].IsZero() || !t.times[TransportHeaders].IsZero() {
		t.mu.Unlock()
		return
	}
	if t.rejectProtocol != nil {
		t.rejectProtocol()
		t.rejectProtocol = nil
	}
	if t.times[TransportConnected].IsZero() {
		t.mu.Unlock()
		return
	}
	status, cleanup := t.recoverUpload()
	t.poolRecovery = status
	t.mu.Unlock()
	if cleanup != nil {
		cleanup()
	}
}

func (t *TransportTrace) record(phase TransportPhase, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.times == nil {
		t.times = make(map[TransportPhase]time.Time)
	}
	if t.times[phase].IsZero() {
		t.times[phase] = at
	}
	switch phase {
	case TransportConnected, TransportUploaded, TransportHeaders, TransportFirstByte, TransportFirstEvent, webSocketFrame, webSocketEvent:
		t.everConnected = true
	}
	if t.verifyUpload != nil && !t.times[TransportUploaded].IsZero() && !t.times[TransportHeaders].IsZero() {
		if t.verifyUpload() {
			t.poolRecovery = "upload_verified"
		}
		t.verifyUpload = nil
	}
}

// ResponseTimes returns the observed upload and HTTP response headers of the final connection attempt.
func (t *TransportTrace) ResponseTimes() (uploaded, headers *time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if at := t.times[TransportUploaded]; !at.IsZero() {
		uploaded = &at
	}
	if at := t.times[TransportHeaders]; !at.IsZero() {
		headers = &at
	}
	return
}

func (t *TransportTrace) WebSocketFrameWritten() {
	if t != nil {
		t.record(TransportUploaded, time.Now())
	}
}

// ConfirmedHTTPPreConnectFailure reports whether an observed plain-HTTP attempt
// failed before any connection or upload ever succeeded, including across
// redirects and transparent connection retries.
func (t *TransportTrace) ConfirmedHTTPPreConnectFailure() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.times[TransportStarted].IsZero() &&
		t.webSocket == nil &&
		!t.everConnected &&
		t.poolAttempts <= 1 &&
		t.connectionAttempts == 1 &&
		t.times[TransportConnected].IsZero() &&
		t.times[TransportUploaded].IsZero() &&
		t.times[TransportHeaders].IsZero()
}

// UploadedBody confirms a completed business frame or HTTP request body.
// With Expect: 100-continue, net/http may report WroteRequest(nil) after
// a final response to the headers alone, without reading the body.
func (t *TransportTrace) UploadedBody() bool {
	_, _, _, sent := t.UploadedPayload()
	return sent
}

// UploadedPayload distinguishes a successful business write from a prepared
// request, including a failed WS handshake followed by an HTTP POST.
func (t *TransportTrace) UploadedPayload() (size, compressed int, wsMode string, sent bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.times[TransportUploaded].IsZero() {
		return
	}
	if remaining := t.expectRemaining.Load(); remaining != nil && remaining.Load() != 0 {
		return
	}
	if ws := t.webSocket; ws != nil && ws.FrameBytes > 0 {
		return ws.FrameBytes, 0, ws.Payload, true
	}
	size = int(t.httpBodyBytes.Load())
	// Both encoders keep the original POST when encoding would not shrink
	// it. An inherited Content-Encoding header alone is not a measurement.
	if t.zstdEncoded && t.wireBytes > 0 && t.wireBytes < int64(size) {
		compressed = int(t.wireBytes)
	} else if t.wireBytes > 0 {
		size = int(t.wireBytes)
	}
	return size, compressed, "", true
}

type expectContinueBody struct {
	io.ReadCloser
	remaining *atomic.Int64
}

func (b *expectContinueBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.remaining.Add(-int64(n))
	return n, err
}

func (t *TransportTrace) trackExpectBody(req *http.Request) {
	if t == nil || req.Body == nil || req.ContentLength <= 0 || !strings.Contains(strings.ToLower(req.Header.Get("Expect")), "100-continue") {
		return
	}
	if tracked, ok := req.Body.(*expectContinueBody); ok {
		t.expectRemaining.Store(tracked.remaining)
		return
	}
	size := req.ContentLength
	wrap := func(body io.ReadCloser) io.ReadCloser {
		remaining := new(atomic.Int64)
		remaining.Store(size)
		t.expectRemaining.Store(remaining)
		return &expectContinueBody{ReadCloser: body, remaining: remaining}
	}
	req.Body = wrap(req.Body)
	if getBody := req.GetBody; getBody != nil {
		req.GetBody = func() (io.ReadCloser, error) {
			body, err := getBody()
			if err != nil {
				return nil, err
			}
			return wrap(body), nil
		}
	}
}

func (t *TransportTrace) Snapshot() TransportTimings {
	if t == nil {
		return TransportTimings{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	duration := func(start, end TransportPhase) *int64 {
		a, b := t.times[start], t.times[end]
		if a.IsZero() || b.IsZero() {
			return nil
		}
		if b.Before(a) {
			// The pooled reader can observe a reply before the writer reports
			// its final flush. Unlike HTTP early headers this is zero wait.
			if end == webSocketFrame || end == webSocketEvent {
				return new(int64)
			}
			return nil
		}
		return new(b.Sub(a).Milliseconds())
	}
	return TransportTimings{
		WebSocket:                t.webSocket,
		UploadBudget:             t.uploadBudget,
		Timeout:                  t.timeout,
		FirstFrameWaitMs:         duration(TransportUploaded, webSocketFrame),
		FirstProtocolEventWaitMs: duration(TransportUploaded, webSocketEvent),
		StreamStart:              t.streamStart.snapshot(),
		WireBodyBytes:            t.wireBytes, ZstdEncoded: t.zstdEncoded, EncodeMs: t.encodeDuration.Milliseconds(),
		HTTPObserved:     !t.times[TransportStarted].IsZero(),
		ConnectMs:        duration(TransportStarted, TransportConnected),
		UploadMs:         duration(TransportConnected, TransportUploaded),
		HeadersWaitMs:    duration(TransportUploaded, TransportHeaders),
		FirstByteWaitMs:  duration(TransportUploaded, TransportFirstByte),
		FirstEventWaitMs: duration(TransportUploaded, TransportFirstEvent),
		UploadCompleted:  !t.times[TransportUploaded].IsZero(),
		PoolGeneration:   t.poolGeneration, ConnectionID: t.connectionID,
		Protocol: t.protocol, Reused: t.reused, ConnectionAttempts: t.connectionAttempts,
		PoolRecovery: t.poolRecovery,
		PoolCount:    t.poolCount, PoolAction: t.poolAction,
	}
}

// ReportWebSocketProgress notifies nested response guards without fabricating
// HTTP dispatch or upload evidence. WebSocketFrameWritten owns write evidence.
func (r *Request) ReportWebSocketProgress(phase TransportPhase, at time.Time) {
	if r.OnHTTPProgress != nil {
		r.OnHTTPProgress(phase, at)
	}
}

func (r *Request) ReportHTTPProgress(phase TransportPhase, at time.Time) {
	if r.TransportTrace != nil {
		r.TransportTrace.record(phase, at)
	}
	if r.OnHTTPProgress != nil {
		r.OnHTTPProgress(phase, at)
	}
}

func traceHTTPRequest(request *Request, raw *http.Request) *http.Request {
	if request.TransportTrace == nil {
		request.TransportTrace = new(TransportTrace)
	}
	// The HTTP adapter may have rewritten the body after WS negotiation.
	request.TransportTrace.httpBodyBytes.Store(raw.ContentLength)
	request.TransportTrace.trackExpectBody(raw)
	request.ReportHTTPProgress(TransportStarted, time.Now())
	trace := &httptrace.ClientTrace{
		GetConn: func(string) {
			request.TransportTrace.startConnectionAttempt()
			request.ReportHTTPProgress(TransportStarted, time.Now())
		},
		GotConn: func(info httptrace.GotConnInfo) {
			request.TransportTrace.recordConnection(info)
			request.ReportHTTPProgress(TransportConnected, time.Now())
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				request.ReportHTTPProgress(TransportUploaded, time.Now())
			}
		},
	}
	ctx := context.WithValue(raw.Context(), transportObserverKey{}, request.TransportTrace)
	if request.LearnHTTP1 && raw.Method == http.MethodPost && raw.URL.Scheme == "https" {
		ctx = context.WithValue(ctx, protocolPreferenceKey{}, request.ProtocolPreference)
		ctx = context.WithValue(ctx, protocolScopeKey{}, protocolScope{
			channel: request.EncodingScope, generation: request.EncodingGeneration, work: request.ProtocolWork, varyHeaders: request.ProtocolVaryHeaders,
		})
	}
	if raw.Method == http.MethodPost && raw.URL.Scheme == "https" && len(request.HTTP1Endpoints) > 0 {
		if endpoint := raw.URL.String(); slices.Contains(request.HTTP1Endpoints, endpoint) {
			ctx = context.WithValue(ctx, http1EndpointKey{}, endpoint)
		}
	}
	if request.LearnZstd || len(request.ZstdEndpoints) != 0 || request.MeasurePlainUpload {
		ctx = context.WithValue(ctx, requestEncodingKey{}, requestEncodingInput{
			body: request.Body, endpoints: request.ZstdEndpoints, disabled: request.NoZstdEndpoints,
			learn: request.LearnZstd, scope: request.EncodingScope, generation: request.EncodingGeneration, measure: request.MeasurePlainUpload,
			progress: request.OnHTTPProgress,
		})
	}
	ctx = request.PeerDictionary.bind(ctx, raw, request)
	return raw.WithContext(httptrace.WithClientTrace(ctx, trace))
}

func (r *Request) observeFirstByte(at time.Time) {
	r.ReportHTTPProgress(TransportFirstByte, at)
	if r.OnFirstResponseByte != nil {
		r.OnFirstResponseByte(at)
	}
}
