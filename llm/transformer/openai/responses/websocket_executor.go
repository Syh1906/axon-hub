package responses

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// IndependentRequestsHeader advertises that a complete response.create without
// a previous response ID starts an independent turn on this connection.
const IndependentRequestsHeader = "X-Axonhub-Ws-Independent-Requests"

const MaxMessageBytesHeader = "X-Codex-Websocket-Max-Message-Bytes"

// 仅在双方同意时用控制帧报告推理开始，业务帧仍由 Responses 协议处理。
const WebSocketProgressHeader = "X-Axonhub-Ws-Progress"

// WebSocketConnectionHeader negotiates a random, connection-local log key.
const WebSocketConnectionHeader = "X-Axonhub-Ws-Connection"

const WebSocketBetaHeaderValue = "responses_websockets=2026-02-06"

const (
	webSocketSessionHeader    = "Session_id"
	webSocketAccountIDHeader  = "Chatgpt-Account-Id"
	webSocketOriginatorHeader = "Originator"
	webSocketUserAgentHeader  = "User-Agent"
	webSocketOrgHeader        = "OpenAI-Organization"
	webSocketProjectHeader    = "OpenAI-Project"
	// OpenAI limits Responses WebSocket connections to 60 minutes. The
	// Codex store=false path depends on connection-local state: real upstream
	// probes show reconnecting loses previous_response_id recovery, and
	// prompt-cache hits appear only when the same WebSocket is reused. Keep
	// useful idle connections close to the upstream cap, but leave enough
	// headroom for a new turn to finish before that cap is reached.
	defaultWebSocketIdleTTL       = 50 * time.Minute
	defaultWebSocketMaxLifetime   = 50 * time.Minute
	defaultWebSocketMaxPoolSize   = 128
	webSocketParallelSlots        = 2
	defaultWebSocketMaxRetainedIn = 16 << 20
	minWebSocketCleanupDelay      = 10 * time.Millisecond
)

// A channel refresh can create a new executor while an older socket is still retiring.
var webSocketGeneration atomic.Uint64

const webSocketWriteBuffer = 64 << 10

var webSocketWritePool sync.Pool

// WebSocketPoolStats exposes non-sensitive classified counters for connection
// reuse, pool misses, header diffs, and prefix matching.
type WebSocketPoolStats struct {
	Reused              uint64
	FirstUse            uint64
	HeaderDiffPortOnly  uint64
	HeaderDiffWindowID  uint64
	HeaderDiffOther     uint64
	PoolKeyChanged      uint64
	Expired             uint64
	PeerClosed          uint64
	ConfigRefresh       uint64
	Evicted             uint64
	ConcurrentBranch    uint64
	PrefixMatched       uint64
	PrefixShadowMatched uint64
	PrefixMismatch      uint64
	HistoryUnavailable  uint64
	UpstreamRejected    uint64
}

type webSocketPoolCounters struct {
	reused              atomic.Uint64
	firstUse            atomic.Uint64
	headerDiffPortOnly  atomic.Uint64
	headerDiffWindowID  atomic.Uint64
	headerDiffOther     atomic.Uint64
	poolKeyChanged      atomic.Uint64
	expired             atomic.Uint64
	peerClosed          atomic.Uint64
	configRefresh       atomic.Uint64
	evicted             atomic.Uint64
	concurrentBranch    atomic.Uint64
	prefixMatched       atomic.Uint64
	prefixShadowMatched atomic.Uint64
	prefixMismatch      atomic.Uint64
	historyUnavailable  atomic.Uint64
	upstreamRejected    atomic.Uint64
}

// webSocketSessionTrackKey hashes (Scope, SessionID, ChannelID, Model) into a fixed
// 32-byte digest so sessionHistory never retains raw SessionIDs or URLs after eviction.
type webSocketSessionTrackKey [32]byte

type webSocketSessionTrack struct {
	keyDigest       [32]byte
	nonHeaderDigest [32]byte
	headersDigest   string
	noPortDigest    string
	noWindowDigest  string
	lastCloseReason string
	updatedAt       time.Time
}

type WebSocketExecutor struct {
	inner  pipeline.Executor
	dialer *websocket.Dialer

	mu               sync.Mutex
	pool             map[webSocketPoolKey]*pooledWebSocketConn
	opening          map[webSocketPoolKey]chan struct{}
	closing          map[*pooledWebSocketConn]struct{}
	sessionHistory   map[webSocketSessionTrackKey]*webSocketSessionTrack
	cleanupScheduled bool
	cleanupTimer     *time.Timer
	closed           bool
	idleTTL          time.Duration
	maxLifetime      time.Duration
	maxPoolSize      int
	maxRetainedInput int
	retainedBudget   *shared.ResponsesBudget
	shadowBudget     *shared.ResponsesBudget
	heartbeatTiming  webSocketHeartbeatTiming
	counters         webSocketPoolCounters
}

func (e *WebSocketExecutor) PoolStats() WebSocketPoolStats {
	if e == nil {
		return WebSocketPoolStats{}
	}
	return WebSocketPoolStats{
		Reused:              e.counters.reused.Load(),
		FirstUse:            e.counters.firstUse.Load(),
		HeaderDiffPortOnly:  e.counters.headerDiffPortOnly.Load(),
		HeaderDiffWindowID:  e.counters.headerDiffWindowID.Load(),
		HeaderDiffOther:     e.counters.headerDiffOther.Load(),
		PoolKeyChanged:      e.counters.poolKeyChanged.Load(),
		Expired:             e.counters.expired.Load(),
		PeerClosed:          e.counters.peerClosed.Load(),
		ConfigRefresh:       e.counters.configRefresh.Load(),
		Evicted:             e.counters.evicted.Load(),
		ConcurrentBranch:    e.counters.concurrentBranch.Load(),
		PrefixMatched:       e.counters.prefixMatched.Load(),
		PrefixShadowMatched: e.counters.prefixShadowMatched.Load(),
		PrefixMismatch:      e.counters.prefixMismatch.Load(),
		HistoryUnavailable:  e.counters.historyUnavailable.Load(),
		UpstreamRejected:    e.counters.upstreamRejected.Load(),
	}
}

func NewWebSocketExecutor(inner pipeline.Executor) *WebSocketExecutor {
	dialer := &websocket.Dialer{
		HandshakeTimeout: 30 * time.Second,
		Proxy:            http.ProxyFromEnvironment,
		NetDialContext:   httpclient.ScopedDialContext(&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}),
		WriteBufferSize:  webSocketWriteBuffer,
		WriteBufferPool:  &webSocketWritePool,
	}
	if hc, ok := inner.(*httpclient.HttpClient); ok {
		dialer.Proxy = hc.ProxyFunc()
		if config := hc.TLSConfig(); config != nil {
			dialer.TLSClientConfig = config
			dialer.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
	}

	return &WebSocketExecutor{
		inner:            inner,
		dialer:           dialer,
		pool:             map[webSocketPoolKey]*pooledWebSocketConn{},
		opening:          map[webSocketPoolKey]chan struct{}{},
		idleTTL:          defaultWebSocketIdleTTL,
		maxLifetime:      defaultWebSocketMaxLifetime,
		maxPoolSize:      defaultWebSocketMaxPoolSize,
		maxRetainedInput: defaultWebSocketMaxRetainedIn,
		retainedBudget:   shared.NewResponsesBudget(64 << 20),
		// Isolated 16 MiB budget for read-only shadow evidence so shadow sessions never starve production traffic.
		shadowBudget: shared.NewResponsesBudget(16 << 20),
		heartbeatTiming: webSocketHeartbeatTiming{
			idle: 30 * time.Second, first: 30 * time.Second, timeout: 10 * time.Second,
			retry: 5 * time.Second, control: 5 * time.Second,
		},
	}
}

func (e *WebSocketExecutor) Do(ctx context.Context, request *httpclient.Request) (*httpclient.Response, error) {
	stream, err := e.DoStream(ctx, request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Close() }()

	body, err := aggregateStream(ctx, stream, request.Headers.Get(httpclient.AcceptBillingTierHeader) == "1")
	if err != nil {
		return nil, err
	}
	// Response-level terminal events (response.failed, response.cancelled,
	// response.incomplete) are valid Responses API payloads, not transport
	// failures. Keep them as HTTP 200 response objects so callers can inspect
	// body.status/error/incomplete_details instead of retrying or disabling the
	// channel as if the WebSocket transport failed.
	return &httpclient.Response{
		StatusCode: http.StatusOK,
		Headers: http.Header{
			"Content-Type": []string{"application/json"},
		},
		Body:    body,
		Request: request,
	}, nil
}

// AggregateStream consumes each event before the decoder can reuse its buffer.
// The caller owns the stream and its transport headers.
func AggregateStream(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent]) ([]byte, error) {
	return aggregateStream(ctx, stream, false)
}

func aggregateStream(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent], acceptTier bool) ([]byte, error) {
	agg := NewStreamAggregation()
	var billingTier string
	var protocolErr error
	started := false
	for stream.Next() {
		ev := stream.Current()
		if ev == nil || protocolErr != nil {
			continue
		}
		if ev.Type == string(StreamEventTypeError) {
			protocolErr = TopLevelWebSocketError([]*httpclient.StreamEvent{ev})
			if started {
				protocolErr = fmt.Errorf("%w: %w", httpclient.ErrRequestMayHaveExecuted, protocolErr)
			}
			continue
		}
		started = true
		if acceptTier && isTerminalWebSocketEvent(ev.Type) {
			tier := gjson.GetBytes(ev.Data, "response."+httpclient.BillingTierField)
			if tier.Type == gjson.String {
				billingTier = tier.Str
			}
		}
		agg.Add(ctx, ev)
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	if protocolErr != nil {
		return nil, protocolErr
	}
	if !agg.terminalSeen {
		return nil, fmt.Errorf("%w: %w", httpclient.ErrRequestMayHaveExecuted, ErrStreamIncomplete)
	}
	body, meta, err := agg.Result()
	if err != nil && meta.AccountingEvidence == llm.AccountingEvidenceExplicitFinal {
		receipt := &AggregationError{cause: err, FinalUsage: meta.Usage, PeerBillingTier: billingTier}
		if agg.serviceTier != nil {
			receipt.ServiceTier = *agg.serviceTier
		}
		return nil, receipt
	}
	if attempt := shared.GetResponsesAttempt(ctx); attempt != nil && agg.conflict {
		attempt.MarkHistoryConflict()
	}
	if err == nil && billingTier != "" {
		return sjson.SetBytes(body, httpclient.BillingTierField, billingTier)
	}
	return body, err
}

// ErrWebSocketErrorFrame distinguishes a protocol error frame from an HTTP
// handshake rejection without losing the upstream status or response detail.
var ErrWebSocketErrorFrame = errors.New("websocket error frame")

// TopLevelWebSocketError returns an error when collected WebSocket stream events contain a top-level protocol error.
func TopLevelWebSocketError(chunks []*httpclient.StreamEvent) error {
	for _, chunk := range chunks {
		if chunk != nil && chunk.Type == string(StreamEventTypeError) {
			return topLevelWebSocketError(chunk.Data, inspectWebSocketErrorFrame(chunk.Data))
		}
	}
	return nil
}

func topLevelWebSocketError(raw []byte, frame webSocketErrorFrame) error {
	status := frame.status.code
	ambiguous := !frame.valid || !frame.status.valid
	if !frame.valid || frame.status.ambiguousRefusal() {
		return errors.Join(ErrWebSocketErrorFrame, httpclient.ErrRequestMayHaveExecuted, errors.New("invalid or conflicting websocket error event"))
	}
	if status == 0 && frame.history {
		status = http.StatusBadRequest
	}
	code, message, param := gjson.GetBytes(raw, "code"), gjson.GetBytes(raw, "message"), gjson.GetBytes(raw, "param")
	if status == 0 {
		var cause error
		switch {
		case code.Str != "" && message.Str != "":
			cause = fmt.Errorf("websocket error event: %s: %s", code.Str, message.Str)
		case message.Str != "":
			cause = fmt.Errorf("websocket error event: %s", message.Str)
		case code.Str != "":
			cause = fmt.Errorf("websocket error event: %s", code.Str)
		default:
			cause = errors.New("websocket error event")
		}
		return errors.Join(ErrWebSocketErrorFrame, httpclient.ErrRequestMayHaveExecuted, cause)
	}
	detail := make(map[string]json.RawMessage)
	if message.Str != "" {
		detail["message"] = json.RawMessage(message.Raw)
	}
	if code.Str != "" {
		detail["type"], detail["code"] = json.RawMessage(code.Raw), json.RawMessage(code.Raw)
	}
	if param.Str != "" {
		detail["param"] = json.RawMessage(param.Raw)
	}
	gjson.GetBytes(raw, "error").ForEach(func(key, value gjson.Result) bool {
		if key.Str == "response" || key.Str == "usage" {
			return true
		}
		if value.Type != gjson.Null && (value.Type != gjson.String || value.Str != "") {
			detail[key.Str] = json.RawMessage(value.Raw)
		}
		return true
	})
	body, err := json.Marshal(struct {
		Error map[string]json.RawMessage `json:"error"`
	}{Error: detail})
	if err != nil {
		return errors.Join(ErrWebSocketErrorFrame, httpclient.ErrRequestMayHaveExecuted, fmt.Errorf("failed to encode websocket error response: %w", err))
	}
	cause := errors.Join(ErrWebSocketErrorFrame, &httpclient.Error{StatusCode: status, Status: http.StatusText(status), Body: body})
	if frame.peerClosed {
		return errors.Join(httpclient.ErrRequestMayHaveExecuted, httpclient.ErrWebSocketPeerClosed1011, cause)
	}
	if ambiguous || frame.hasResponse || frame.hasUsage || status == http.StatusConflict || frame.history && status != http.StatusBadRequest {
		return errors.Join(httpclient.ErrRequestMayHaveExecuted, cause)
	}
	return cause
}

func (e *WebSocketExecutor) DoStream(ctx context.Context, request *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	if request == nil {
		return nil, fmt.Errorf("request is nil")
	}
	if e == nil {
		return nil, fmt.Errorf("websocket executor is nil")
	}

	request.ReportWebSocketProgress(httpclient.TransportWebSocketPreparing, time.Now())
	wsURL, err := toWebSocketURL(request.URL)
	if err != nil {
		return nil, err
	}

	payload, err := buildWebSocketCreatePayload(request.Body)
	if err != nil {
		return nil, err
	}

	headers := request.Headers.Clone()
	if headers == nil {
		headers = http.Header{}
	}
	for k := range managedWebSocketHeaders() {
		headers.Del(k)
	}
	if request.Auth != nil {
		if err := applyWebSocketAuth(headers, request.Auth); err != nil {
			return nil, err
		}
	}
	headers.Set("OpenAI-Beta", WebSocketBetaHeaderValue)
	if lane := shared.GetResponsesLane(ctx); lane != nil {
		setWebSocketLaneSession(headers, lane.ID())
	}

	var timing httpclient.WebSocketTimings
	defer func() {
		if timing.FrameBytes == 0 {
			request.TransportTrace.RecordWebSocket(timing)
		}
	}()
	lease, err := e.acquireAndWrite(ctx, request, wsURL, headers, payload, &timing)
	if errors.Is(err, shared.ErrResponsesContinuationUnavailable) && errors.Is(err, httpclient.ErrRequestNotSent) && !errors.Is(err, httpclient.ErrRequestMayHaveExecuted) {
		// Both checkout and the lease's generation check run before the business frame is written.
		// Rebuild only the original, unsent request. A peer's error frame or an
		// ambiguous write never enters this path.
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(httpclient.ErrRequestNotSent, err)
		}
		if previous := gjson.GetBytes(request.Body, "previous_response_id").String(); previous != "" {
			policy := request.ResponsesWebSocket
			if policy == nil || policy.RestoreBeforeWrite == nil {
				return nil, err
			}
			timing = httpclient.WebSocketTimings{CheckoutMs: timing.CheckoutMs, Reason: "continuation_unavailable"}
			if err := policy.RestoreBeforeWrite(ctx, request); err != nil {
				return nil, unsentWebSocketError(err)
			}
		}
		payload, err = buildWebSocketCreatePayload(request.Body)
		if err != nil || explicitPreviousResponseID(payload) != "" {
			return nil, errors.Join(httpclient.ErrRequestNotSent, shared.ResponsesRecoveryError())
		}
		timing = httpclient.WebSocketTimings{CheckoutMs: timing.CheckoutMs, Restored: true}
		lease, err = e.acquireAndWrite(ctx, request, wsURL, headers, payload, &timing)
	}
	if err != nil {
		// A write failure is ambiguous: the upstream may already have accepted and
		// executed the request. Replaying response.create on a fresh connection is
		// therefore unsafe, so the dead session is evicted and the error is surfaced
		// for the caller to decide.
		phase := "not_sent"
		if errors.Is(err, httpclient.ErrRequestMayHaveExecuted) {
			phase = "write_unknown"
			reportWebSocketFailure(request.ResponsesWebSocket, "write", err)
		}
		if !errors.Is(ctx.Err(), context.Canceled) {
			observeWebSocketClose(request.ResponsesWebSocket, err, phase)
		}
		return nil, err
	}

	sentDelta := timing.Payload == "delta"
	stream := &webSocketStream{ctx: ctx, lease: lease, done: make(chan struct{}), sentDelta: sentDelta, onFirstResponseByte: request.OnFirstResponseByte, evidence: webSocketEvidence{policy: request.ResponsesWebSocket}}
	go func() {
		defer recoverWebSocketWorker("stream cancellation")
		select {
		case <-ctx.Done():
			_ = stream.Close()
		case <-stream.done:
		}
	}()

	return stream, nil
}

func (e *WebSocketExecutor) acquireAndWrite(ctx context.Context, request *httpclient.Request, wsURL string, headers http.Header, payload webSocketCreatePayload, timing *httpclient.WebSocketTimings) (*webSocketLease, error) {
	lease, err := e.acquirePreparedLease(ctx, request, wsURL, headers, payload, timing)
	if err == nil {
		lease.trace = request.TransportTrace
		lease.deadline, _ = ctx.Deadline()
		if request.OnHTTPProgress != nil {
			lease.progress = request.ReportWebSocketProgress
		}
		lease.namedStream = request.ResponsesWebSocket != nil && request.ResponsesWebSocket.NamedStream ||
			len(payload["stream_id"]) != 0 && gjson.ParseBytes(payload["stream_id"]).String() != ""
		if pc := lease.pooled; pc != nil {
			if pc.firstHeaders != nil {
				request.ObserveResponseHeaders(ctx, pc.firstHeaders)
				pc.firstHeaders = nil
			} else if pc.billingTierAck {
				request.ObserveResponseHeaders(ctx, http.Header{httpclient.BillingTierAckHeader: {"1"}})
			}
		}
		if request.ResponsesWebSocket != nil {
			lease.optimizeBeforeWrite = request.ResponsesWebSocket.OptimizeBeforeWrite
		}
		if request.TransportTrace != nil {
			recordCacheHandshake(ctx, timing, lease.pooled, headers, payload)
		}
		_, err = lease.write(ctx, payload, request.OnReplayUnsafe, timing)
		if err != nil {
			if errors.Is(err, httpclient.ErrWebSocketMessageTooLarge) && !errors.Is(err, httpclient.ErrRequestMayHaveExecuted) {
				lease.returnSlot(false, false)
			} else {
				lease.release(true)
			}
		} else if lease.reused && lease.pooled != nil {
			// Count physical reuse only once the business frame has actually been
			// written onto the reused socket (never double-count internal reconnects
			// or pre-write recovery retries).
			e.counters.reused.Add(1)
		}
	}
	if err != nil {
		return nil, unsentWebSocketError(err)
	}
	return lease, nil
}

func unsentWebSocketError(err error) error {
	if errors.Is(err, httpclient.ErrRequestMayHaveExecuted) || errors.Is(err, httpclient.ErrRequestNotSent) {
		return err
	}
	return errors.Join(httpclient.ErrRequestNotSent, err)
}

func (e *WebSocketExecutor) Inner() pipeline.Executor {
	if e == nil {
		return nil
	}
	return e.inner
}

func (e *WebSocketExecutor) Close() error {
	if e == nil {
		return nil
	}

	e.mu.Lock()
	e.closed = true
	if e.cleanupTimer != nil {
		e.cleanupTimer.Stop()
		e.cleanupTimer = nil
	}
	e.cleanupScheduled = false
	idle := make([]*pooledWebSocketConn, 0, len(e.pool)+len(e.closing))
	for key, pc := range e.pool {
		if pc == nil {
			delete(e.pool, key)
			continue
		}
		if e.retireIdleLocked(pc, "shutdown") {
			idle = append(idle, pc)
		}
	}
	toClose := len(idle)
	for pc := range e.closing {
		idle = append(idle, pc)
	}
	e.mu.Unlock()
	return shutdownWebSockets(idle, toClose)
}

type webSocketPoolKey struct {
	Slot       int
	ChannelID  int
	Model      string
	URL        string
	SessionID  string
	Scope      string
	Auth       string
	AccountID  string
	Originator string
	UserAgent  string
	Org        string
	Project    string
	BetaHeader string
	Headers    string
}

type pooledWebSocketConn struct {
	firstHeaders        http.Header // delivered once, under the inFlight lease
	sessionTag          string      // immutable evidence from the physical handshake, not the current turn
	billingTierAck      bool
	independentRequests bool
	peerMessageLimit    int64
	key                 webSocketPoolKey
	conn                *websocket.Conn
	inFlight            chan struct{}
	createdAt           time.Time
	lastUsedAt          time.Time
	used                bool
	readerDone          chan struct{}
	readerExited        chan struct{}
	readErr             error
	readerLease         *webSocketLease
	connectionID        string
	turnSeq             uint64
	writeState          webSocketWriteState
	writeReady          chan struct{}
	unusable            bool
	retired             bool
	closeReason         string
	closeTrace          *httpclient.TransportTrace
	heartbeat           webSocketHeartbeat
	progressNegotiated  bool

	mu                  sync.Mutex
	closed              bool
	lastInput           []json.RawMessage
	lastInputCount      int
	lastEvidence        *webSocketHistoryEvidence
	lastResponseID      string
	historyLostReason   string
	largeHistoryMode    httpclient.ResponsesWSLargeHistoryMode
	generation          uint64
	retainedBytes       int
	retainedShadowBytes int
	budget              *shared.ResponsesBudget
	shadowBudget        *shared.ResponsesBudget
	lane                *shared.ResponsesLane
	origin              shared.ResponsesOrigin
}

type webSocketPendingProgress uint8

const (
	webSocketPendingProgressNone webSocketPendingProgress = iota
	webSocketPendingProgressStarted
	webSocketPendingProgressReset
)

type webSocketLease struct {
	trace               *httpclient.TransportTrace
	conn                *websocket.Conn
	owner               *WebSocketExecutor
	pooled              *pooledWebSocketConn
	reused              bool
	poolBypass          string
	poolMiss            string
	headerDiff          string
	peerMessageLimit    int64
	nextFullInput       []json.RawMessage
	nextEvidence        *webSocketHistoryEvidence
	historyLostReason   string
	largeHistoryMode    httpclient.ResponsesWSLargeHistoryMode
	optimizeBeforeWrite func(context.Context, []byte) []byte
	once                sync.Once
	generation          uint64
	native              bool
	frames              chan pooledWebSocketFrame
	progressMu          sync.Mutex // Order upload and peer progress without holding the pool lock.
	progress            func(httpclient.TransportPhase, time.Time)
	namedStream         bool
	uploaded            bool
	uploadFinalizing    bool
	pendingProgress     webSocketPendingProgress
	pendingProgressAt   time.Time
	receivedFrame       bool
	heartbeatScope      string
	deadline            time.Time
}

func (e *WebSocketExecutor) acquirePreparedLease(ctx context.Context, request *httpclient.Request, wsURL string, headers http.Header, payload webSocketCreatePayload, timing *httpclient.WebSocketTimings) (*webSocketLease, error) {
	previous := explicitPreviousResponseID(payload)
	var lease *webSocketLease
	var err error
	timing.Connection, timing.Payload = "", ""
	var reconnectReason string
	var carriedEvidence *webSocketHistoryEvidence
	requestedMode := httpclient.ResponsesWSLargeHistoryOff
	if request.ResponsesWebSocket != nil && request.ResponsesWebSocket.LargeHistoryMode != "" {
		requestedMode = request.ResponsesWebSocket.LargeHistoryMode
	}
	for {
		if err := ctx.Err(); err != nil {
			timing.Reason = "checkout_canceled"
			return nil, err
		}
		started := time.Now()
		if previous != "" {
			lease, err = e.acquireContinuation(ctx, request, wsURL, headers, previous)
		} else {
			lease, err = e.acquire(ctx, request, wsURL, headers, payload)
		}
		timing.CheckoutMs += time.Since(started).Milliseconds()
		if err != nil {
			timing.Reason = "checkout_failed"
			if errors.Is(err, shared.ErrResponsesContinuationUnavailable) {
				timing.Reason = "continuation_unavailable"
			}
			return nil, err
		}
		lease.native = shared.IsResponsesWebSocket(ctx)
		// Bind large-history rollout mode to the connection's first turn so
		// increasing trial_percent only enrolls new sessions/connections.
		effectiveMode := requestedMode
		if lease.pooled != nil && !lease.native {
			lease.pooled.mu.Lock()
			if lease.reused && lease.pooled.largeHistoryMode != "" {
				effectiveMode = lease.pooled.largeHistoryMode
			} else if lease.pooled.largeHistoryMode == "" {
				lease.pooled.largeHistoryMode = effectiveMode
			}
			lease.pooled.mu.Unlock()
		}
		lease.largeHistoryMode = effectiveMode
		if timing.PoolMiss == "" && lease.poolMiss != "" {
			timing.PoolMiss = lease.poolMiss
		}
		if timing.HeaderDiff == "" && lease.headerDiff != "" {
			timing.HeaderDiff = lease.headerDiff
		}
		skipPrefixMatch := timing.Restored || request.ResponsesWebSocket != nil && request.ResponsesWebSocket.SkipPrefixMatch
		timing.Reason, err = prepareWebSocketPayloadForLeaseWithTiming(payload, lease, skipPrefixMatch, timing, carriedEvidence)
		if err == nil {
			if reconnectReason != "" && !lease.reused {
				timing.Reason = reconnectReason
			}
			break
		}
		carriedEvidence = lease.nextEvidence
		lease.nextEvidence = nil
		if errors.Is(err, errWebSocketReconnectRequired) {
			lease.releaseWithReason("reconnect_required")
			// Another turn may take the replacement before this one gets its slot.
			// Recheck the acquired socket while this request is still unsent.
			reconnectReason = timing.Reason
			continue
		}
		lease.release(true)
		return nil, err
	}
	switch {
	case lease.pooled == nil:
		timing.Connection = "unpooled"
	case lease.reused:
		timing.Connection = "reused"
	default:
		timing.Connection = "new"
	}
	timing.Payload = "full"
	hasPreviousID := explicitPreviousResponseID(payload) != ""
	if hasPreviousID {
		timing.Payload = "delta"
	}
	if attempt := shared.GetResponsesAttempt(ctx); attempt != nil {
		origin := attempt.Origin()
		if hasPreviousID && origin.Generation != 0 && origin.Generation != lease.generation {
			timing.Reason = "generation_changed"
			lease.returnSlot(false, false)
			return nil, shared.ResponsesRecoveryError()
		}
		origin.Generation = lease.generation
		attempt.SetOrigin(origin)
		if lane := shared.GetResponsesLane(ctx); lane != nil && lease.pooled != nil {
			pc := lease.pooled
			attempt.PeerMessageLimit.Store(pc.peerMessageLimit)
			pc.mu.Lock()
			registered := !pc.unusable && !pc.closed && !pc.heartbeat.suspect && lane.RegisterLease(origin, func(id string) bool {
				return pc.canContinue(id, origin.Generation, time.Now(), e.idleTTL, e.maxLifetime)
			}, func() { e.evict(pc) })
			if registered {
				pc.lane, pc.origin = lane, origin
			}
			pc.mu.Unlock()
			if !registered {
				lease.release(true)
				return nil, shared.ResponsesRecoveryError()
			}
		}
	}

	return lease, nil
}

func (e *WebSocketExecutor) acquire(ctx context.Context, request *httpclient.Request, wsURL string, headers http.Header, payload webSocketCreatePayload) (*webSocketLease, error) {
	key, bypass := e.poolKey(ctx, request, wsURL, headers)
	if bypass != "" {
		conn, handshake, err := e.dial(ctx, request, wsURL, headers)
		if err != nil {
			return nil, err
		}
		request.ObserveResponseHeaders(ctx, handshake)
		return &webSocketLease{conn: conn, owner: e, poolBypass: bypass, peerMessageLimit: peerMessageLimit(handshake)}, nil
	}

	input, conversation := payload["input"], payload["conversation"]
	httpResponses := shared.IsResponsesAPI(ctx) && !shared.IsResponsesWebSocket(ctx)
	independent := httpResponses && (len(conversation) == 0 || bytes.Equal(conversation, []byte("null"))) &&
		len(input) > 0 && (input[0] == '[' || input[0] == '"')
	for {
		pc, err := e.checkout(ctx, request, headers, key, httpResponses, independent)
		if err != nil {
			return nil, err
		}
		used, ok := pc.claimLease(time.Now(), e.maxLifetime, request)
		if !ok {
			e.releasePooled(pc, false, false)
			continue
		}
		poolMiss, headerDiff := e.observePoolAcquisition(pc.key, headers, used)
		return &webSocketLease{conn: pc.conn, owner: e, pooled: pc, reused: used, poolMiss: poolMiss, headerDiff: headerDiff, generation: pc.generation}, nil
	}
}

var errWebSocketPoolFull = errors.New("websocket session pool is full")

// 主连接空闲时优先复用。只有支持独立输入的对端才能为 HTTP 请求使用额外连接。
func (e *WebSocketExecutor) checkout(ctx context.Context, request *httpclient.Request, headers http.Header, key webSocketPoolKey, httpResponses, independent bool) (*pooledWebSocketConn, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			return nil, fmt.Errorf("websocket executor is closed")
		}
		if overflow := e.cleanupExpiredLocked(time.Now()); len(overflow) != 0 {
			e.mu.Unlock()
			abortIdleSockets(overflow)
			continue
		}
		var sockets [1 + webSocketParallelSlots]*pooledWebSocketConn
		var slots, opening, retired [len(sockets)]chan struct{}
		dialSlot := -1
		for i := range sockets {
			if i > 0 && (!independent || sockets[0] == nil || !sockets[0].independentRequests) {
				break
			}
			key.Slot = i
			pc := e.pool[key]
			if pc == nil || pc.isClosed() {
				opening[i] = e.opening[key]
				if opening[i] == nil && dialSlot < 0 {
					dialSlot = i
				}
				continue
			}
			select {
			case pc.inFlight <- struct{}{}:
				e.mu.Unlock()
				return pc, nil
			default:
				sockets[i], slots[i], retired[i] = pc, pc.inFlight, pc.readerDone
			}
		}
		if dialSlot == 0 || dialSlot > 0 && (e.maxPoolSize <= 0 || len(e.pool)+len(e.opening) < e.maxPoolSize) {
			key.Slot = dialSlot
			if httpResponses {
				e.opening[key] = make(chan struct{})
			}
			e.mu.Unlock()
			pc, err := e.dialPooled(ctx, request, key, headers)
			if httpResponses {
				e.mu.Lock()
				close(e.opening[key])
				delete(e.opening, key)
				e.mu.Unlock()
			}
			if err != nil {
				if dialSlot > 0 && errors.Is(err, errWebSocketPoolFull) {
					continue
				}
				return nil, err
			}
			if pc == nil {
				continue // A competing dial published its connection first.
			}
			return pc, nil
		}
		e.mu.Unlock()

		// 等待握手的请求也能使用刚释放的连接，不必等指定分支的握手完成。
		var selected *pooledWebSocketConn
		select {
		case slots[0] <- struct{}{}:
			selected = sockets[0]
		case slots[1] <- struct{}{}:
			selected = sockets[1]
		case slots[2] <- struct{}{}:
			selected = sockets[2]
		case <-opening[0]:
		case <-opening[1]:
		case <-opening[2]:
		case <-retired[0]:
		case <-retired[1]:
		case <-retired[2]:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if selected != nil {
			// Key and generation are immutable. Replacement fences the old
			// socket before publishing the new one under e.mu.
			if !selected.isClosed() {
				return selected, nil
			}
			e.releasePooled(selected, false, false)
		}
	}
}

func (e *WebSocketExecutor) dialPooled(ctx context.Context, request *httpclient.Request, key webSocketPoolKey, headers http.Header) (*pooledWebSocketConn, error) {
	now := time.Now()

	if request.TransportTrace != nil || request.OnHTTPProgress != nil {
		headers.Set(WebSocketProgressHeader, "1")
		headers.Set(WebSocketConnectionHeader, "1")
	}
	conn, handshake, err := e.dial(ctx, request, key.URL, headers)
	if err != nil {
		return nil, err
	}

	pc := &pooledWebSocketConn{
		firstHeaders:        handshake,
		sessionTag:          handshakeSessionTag(ctx, headers),
		connectionID:        negotiatedConnectionID(headers, handshake),
		peerMessageLimit:    peerMessageLimit(handshake),
		billingTierAck:      handshake.Get(httpclient.BillingTierAckHeader) == "1",
		independentRequests: supportsIndependentRequests(key.URL, handshake),
		key:                 key,
		conn:                conn,
		inFlight:            make(chan struct{}, 1),
		createdAt:           now,
		lastUsedAt:          now,
		readerDone:          make(chan struct{}),
		readerExited:        make(chan struct{}),
	}
	pc.progressNegotiated = headers.Get(WebSocketProgressHeader) == "1" && handshake.Get(WebSocketProgressHeader) == "1"
	conn.SetPongHandler(func(data string) error { return e.observePong(pc, data) })
	conn.SetCloseHandler(pc.closeHandler(conn.CloseHandler()))

	e.mu.Lock()
	if err := ctx.Err(); err != nil {
		e.mu.Unlock()
		closeWebSocket(conn, request.TransportTrace, "canceled")
		return nil, err
	}
	// A channel refresh retires the pool, not the turn already dialing.
	// Reserve its slot before publication so Close cannot mistake it for idle.
	pc.inFlight <- struct{}{}
	if e.closed {
		pc.generation = webSocketGeneration.Add(1)
		pc.budget = e.retainedBudget
		e.mu.Unlock()
		go e.readPooledSocket(pc)
		return pc, nil
	}
	var victim *pooledWebSocketConn
	if existing := e.pool[key]; existing != nil {
		existing.mu.Lock()
		if !existing.replaceableLocked() {
			existing.mu.Unlock()
			e.mu.Unlock()
			closeWebSocket(conn, request.TransportTrace, "duplicate")
			return nil, nil
		}
		if e.markRetiredLocked(existing, "replaced") {
			victim = existing
		}
		existing.mu.Unlock()
	}
	if e.maxPoolSize > 0 && len(e.pool) >= e.maxPoolSize {
		if key.Slot == 0 {
			// A waiting checkout can still take the selected slot. Each
			// lost candidate stays busy until we release e.mu.
			for victim = e.oldestIdleLocked(); victim != nil; victim = e.oldestIdleLocked() {
				if e.retireIdleLocked(victim, "capacity") {
					break
				}
			}
		}
		if victim == nil {
			e.mu.Unlock()
			closeWebSocket(conn, request.TransportTrace, "pool_full")
			return nil, errWebSocketPoolFull
		}
	}
	if victim != nil && e.closeIdleAsyncLocked(victim) {
		victim = nil
	}
	e.pool[key] = pc
	pc.generation = webSocketGeneration.Add(1)
	pc.budget = e.retainedBudget
	pc.shadowBudget = e.shadowBudget
	e.scheduleCleanupLocked(now)
	e.mu.Unlock()

	go e.readPooledSocket(pc)
	if victim != nil {
		victim.terminateBy(time.Time{})
	}
	return pc, nil
}

func peerMessageLimit(handshake http.Header) int64 {
	limit, err := strconv.ParseInt(handshake.Get(MaxMessageBytesHeader), 10, 64)
	if err != nil || limit < 0 {
		return 0 // Invalid optional hints impose no limit.
	}
	return limit
}

func negotiatedConnectionID(headers, handshake http.Header) string {
	id := handshake.Get(WebSocketConnectionHeader)
	if headers.Get(WebSocketConnectionHeader) != "1" || len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		return ""
	}
	return id
}

func (e *WebSocketExecutor) socketDialer() *websocket.Dialer {
	if e.dialer == nil {
		return websocket.DefaultDialer
	}
	return e.dialer
}

func (e *WebSocketExecutor) dial(ctx context.Context, request *httpclient.Request, wsURL string, headers http.Header) (*websocket.Conn, http.Header, error) {
	// The phase guard cancels its child but cannot give the whole stream a
	// startup deadline: the stream may legitimately outlive that deadline.
	parentDeadline, bounded := ctx.Deadline()
	if limit := request.StartDeadline; !limit.IsZero() && (!bounded || limit.Before(parentDeadline)) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, limit)
		defer cancel()
		defer func() {
			// The socket's deadline can wake the executor before either timer.
			// Publish the phase cause before the first error observer runs.
			if now := time.Now(); !now.Before(limit) {
				request.ReportWebSocketProgress(httpclient.TransportWebSocketStartExpired, now)
			}
		}()
	}
	dialCtx := ctx
	policy := request.ResponsesWebSocket
	var complete func(httpclient.WebSocketObservation)
	if policy != nil && !policy.Probe && policy.BeginDial != nil {
		var err error
		complete, err = policy.BeginDial(ctx)
		if err != nil {
			if errors.Is(err, httpclient.ErrWebSocketDialProtected) {
				d := httpclient.WebSocketDialTiming{Outcome: "protected"}
				d.ProtectedMs = dialProtectionDelay(err).Milliseconds()
				request.TransportTrace.RecordWebSocketDial(d)
				return nil, nil, &llm.ResponseError{StatusCode: http.StatusServiceUnavailable, Cause: err, Detail: llm.ErrorDetail{
					Type: "server_error", Code: "websocket_dial_protected", Message: "New WebSocket connections are temporarily unavailable."}}
			}
			return nil, nil, err
		}
	}
	if policy != nil && policy.HandshakeTimeout > 0 {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithTimeout(ctx, policy.HandshakeTimeout)
		defer cancel()
	}
	var phases webSocketDialPhases
	dialCtx = phases.trace(dialCtx)
	started := time.Now()
	conn, resp, err := dialWebSocketHandshake(ctx, dialCtx, e.socketDialer(), wsURL, headers)
	end := time.Now()
	outcome := httpclient.WebSocketObservation{Stage: "handshake", Reason: "accepted", Handshake: end.Sub(started)}
	var failure *webSocketHandshakeError
	if err != nil {
		if !phases.started {
			if complete != nil {
				complete(httpclient.WebSocketObservation{Stage: "prepare", Reason: "local_error"})
			}
			request.TransportTrace.RecordWebSocketDial(httpclient.WebSocketDialTiming{Outcome: "local_error"})
			return nil, nil, err
		}
		failure = &webSocketHandshakeError{cause: newWebSocketDialError(request, resp, err)}
		outcome.Reason, outcome.Status = dialFailureReason(ctx, end, failure)
	}
	if complete != nil {
		complete(outcome)
	}
	if request.TransportTrace != nil {
		request.TransportTrace.RecordWebSocketDial(phases.result(outcome, end))
	}
	if failure != nil {
		if resp != nil {
			request.ObserveResponseHeaders(ctx, resp.Header)
		}
		if outcome.Reason == "canceled" {
			// A socket deadline can fire before the guard's timer goroutine.
			// Do not start an HTTP fallback after this address lost its budget.
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			return nil, nil, context.DeadlineExceeded
		}
		reportWebSocketFailure(policy, "handshake", failure)
		return nil, nil, failure
	}
	if policy != nil && policy.Observe != nil {
		policy.Observe(outcome)
	}
	return conn, resp.Header, nil
}

func (e *WebSocketExecutor) poolKey(ctx context.Context, request *httpclient.Request, wsURL string, headers http.Header) (webSocketPoolKey, string) {
	if policy := request.ResponsesWebSocket; policy != nil && policy.Probe {
		return webSocketPoolKey{}, "probe"
	}
	sessionID := strings.TrimSpace(headers.Get(webSocketSessionHeader))
	if lane := shared.GetResponsesLane(ctx); lane != nil {
		sessionID = lane.ID()
	}
	if sessionID == "" {
		if value, ok := shared.GetSessionID(ctx); ok {
			sessionID = strings.TrimSpace(value)
		}
	}
	if sessionID == "" {
		return webSocketPoolKey{}, "missing_session"
	}
	scope, ok := shared.GetSessionScope(ctx)
	if !ok || strings.TrimSpace(scope) == "" {
		return webSocketPoolKey{}, "missing_scope"
	}

	key := webSocketPoolKey{
		URL:        wsURL,
		SessionID:  sessionID,
		Scope:      strings.TrimSpace(scope),
		Auth:       authPoolIdentity(request.Auth, headers),
		AccountID:  strings.TrimSpace(headers.Get(webSocketAccountIDHeader)),
		Originator: strings.TrimSpace(headers.Get(webSocketOriginatorHeader)),
		UserAgent:  strings.TrimSpace(headers.Get(webSocketUserAgentHeader)),
		Org:        strings.TrimSpace(headers.Get(webSocketOrgHeader)),
		Project:    strings.TrimSpace(headers.Get(webSocketProjectHeader)),
		BetaHeader: strings.TrimSpace(headers.Get("OpenAI-Beta")),
		Headers:    headerPoolIdentity(headers),
	}
	if attempt := shared.GetResponsesAttempt(ctx); attempt != nil {
		origin := attempt.Origin()
		key.ChannelID, key.Model = origin.ChannelID, origin.Model
	}
	return key, ""
}

var (
	// Kept even though blockedHeaders strips these during MergeHTTPHeaders so we
	// still attribute explicit channel overrides or direct header pass-through.
	webSocketPortDiffHeaders = canonicalHeaderSet(
		"X-Real-Port",
		"X-Remote-Port",
		"X-Client-Port",
		"X-Forwarded-Port",
	)
	webSocketWindowDiffHeaders = canonicalHeaderSet(
		"X-Codex-Window-Id",
	)
)

func sessionTrackKeyFor(key webSocketPoolKey) webSocketSessionTrackKey {
	h := sha256.New()
	_, _ = h.Write([]byte(key.Scope))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(key.SessionID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strconv.Itoa(key.ChannelID)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(key.Model))
	var out webSocketSessionTrackKey
	h.Sum(out[:0])
	return out
}

func poolKeyDigests(key webSocketPoolKey) (fullDigest, nonHeaderDigest [32]byte) {
	writeNonHeader := func(h io.Writer) {
		for _, s := range []string{
			strconv.Itoa(key.ChannelID),
			key.Model, key.URL, key.SessionID, key.Scope, key.Auth,
			key.AccountID, key.Originator, key.UserAgent, key.Org, key.Project, key.BetaHeader,
		} {
			_, _ = h.Write([]byte(s))
			_, _ = h.Write([]byte{0})
		}
	}
	nh := sha256.New()
	writeNonHeader(nh)
	nh.Sum(nonHeaderDigest[:0])

	fh := sha256.New()
	_, _ = fh.Write(nonHeaderDigest[:])
	_, _ = fh.Write([]byte(strconv.Itoa(key.Slot)))
	_, _ = fh.Write([]byte{0})
	_, _ = fh.Write([]byte(key.Headers))
	fh.Sum(fullDigest[:0])
	return fullDigest, nonHeaderDigest
}

func headersContainAny(headers http.Header, names map[string]struct{}) bool {
	for key := range headers {
		if _, ok := names[http.CanonicalHeaderKey(key)]; ok {
			return true
		}
	}
	return false
}

func headerPoolIdentity(headers http.Header) string {
	return headerPoolIdentityExcluding(headers, nil)
}

func headerPoolIdentityExcluding(headers http.Header, extraExcluded map[string]struct{}) string {
	if len(headers) == 0 {
		return ""
	}
	keys := make([]string, 0, len(headers))
	for key := range headers {
		canonical := http.CanonicalHeaderKey(key)
		if _, excluded := webSocketPoolIdentityExcludedHeaders[canonical]; excluded {
			continue
		}
		if _, excluded := extraExcluded[canonical]; excluded {
			continue
		}
		keys = append(keys, canonical)
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)

	var builder strings.Builder
	for _, key := range keys {
		values := slices.Clone(headers.Values(key))
		sort.Strings(values)
		builder.WriteString(key)
		builder.WriteByte(':')
		for _, value := range values {
			builder.WriteString(value)
			builder.WriteByte('\x00')
		}
		builder.WriteByte('\n')
	}

	return hashSecret(builder.String())
}

func mapCloseReasonToPoolMiss(closeReason string) string {
	switch closeReason {
	case "expired":
		return "expired"
	case "read_error", "heartbeat_timeout", "heartbeat_write_error":
		return "peer_closed"
	case "shutdown":
		return "config_refresh"
	case "reconnect_required":
		return "reconnect_required"
	case "evicted", "capacity", "replaced", "lease_ended":
		return "evicted"
	default:
		return ""
	}
}

func (e *WebSocketExecutor) touchSessionHistory(key webSocketPoolKey) {
	if key.Slot != 0 {
		return
	}
	trackKey := sessionTrackKeyFor(key)
	e.mu.Lock()
	if entry := e.sessionHistory[trackKey]; entry != nil {
		entry.updatedAt = time.Now()
	}
	e.mu.Unlock()
}

func (e *WebSocketExecutor) observePoolAcquisition(key webSocketPoolKey, headers http.Header, reused bool) (poolMiss, headerDiff string) {
	if key.Slot > 0 {
		e.counters.concurrentBranch.Add(1)
		if reused {
			return "", ""
		}
		return "concurrent_branch", ""
	}
	if reused {
		e.touchSessionHistory(key)
		return "", ""
	}
	noPort := key.Headers
	if headersContainAny(headers, webSocketPortDiffHeaders) {
		noPort = headerPoolIdentityExcluding(headers, webSocketPortDiffHeaders)
	}
	noWindow := key.Headers
	if headersContainAny(headers, webSocketWindowDiffHeaders) {
		noWindow = headerPoolIdentityExcluding(headers, webSocketWindowDiffHeaders)
	}
	trackKey := sessionTrackKeyFor(key)
	keyDigest, nonHeaderDigest := poolKeyDigests(key)
	now := time.Now()
	e.mu.Lock()
	if e.sessionHistory == nil {
		e.sessionHistory = make(map[webSocketSessionTrackKey]*webSocketSessionTrack)
	}
	prev := e.sessionHistory[trackKey]
	switch {
	case prev == nil:
		poolMiss = "first_use"
		e.counters.firstUse.Add(1)
	case prev.keyDigest == keyDigest:
		poolMiss = mapCloseReasonToPoolMiss(prev.lastCloseReason)
		switch poolMiss {
		case "expired":
			e.counters.expired.Add(1)
		case "peer_closed":
			e.counters.peerClosed.Add(1)
		case "config_refresh":
			e.counters.configRefresh.Add(1)
		case "evicted":
			e.counters.evicted.Add(1)
		case "reconnect_required":
			// Originated from an internal prefix-mismatch/shadow reconnect, not an
			// external pool eviction.
			poolMiss = ""
		default:
			poolMiss = "first_use"
			e.counters.firstUse.Add(1)
		}
	case prev.nonHeaderDigest == nonHeaderDigest && prev.headersDigest != key.Headers:
		poolMiss = "header_diff"
		switch {
		case noPort == prev.noPortDigest:
			headerDiff = "port_only"
			e.counters.headerDiffPortOnly.Add(1)
		case noWindow == prev.noWindowDigest:
			headerDiff = "window_id"
			e.counters.headerDiffWindowID.Add(1)
		default:
			headerDiff = "other"
			e.counters.headerDiffOther.Add(1)
		}
	default:
		poolMiss = "pool_key_changed"
		e.counters.poolKeyChanged.Add(1)
	}
	// Cap sessionHistory to 2x maxPoolSize (floor 256) so recently retired sessions stay
	// attributable across reconnect bursts without unbounded map growth.
	maxHistory := max(256, e.maxPoolSize*2)
	if prev == nil && len(e.sessionHistory) >= maxHistory {
		var oldestKey webSocketSessionTrackKey
		var oldestAt time.Time
		for k, entry := range e.sessionHistory {
			if oldestAt.IsZero() || entry.updatedAt.Before(oldestAt) {
				oldestKey, oldestAt = k, entry.updatedAt
			}
		}
		delete(e.sessionHistory, oldestKey)
	}
	e.sessionHistory[trackKey] = &webSocketSessionTrack{
		keyDigest:       keyDigest,
		nonHeaderDigest: nonHeaderDigest,
		headersDigest:   key.Headers,
		noPortDigest:    noPort,
		noWindowDigest:  noWindow,
		updatedAt:       now,
	}
	e.mu.Unlock()
	return poolMiss, headerDiff
}

var webSocketPoolIdentityExcludedHeaders = canonicalHeaderSet(
	// Already represented as dedicated webSocketPoolKey fields.
	"Authorization",
	webSocketSessionHeader,
	webSocketAccountIDHeader,
	webSocketOriginatorHeader,
	webSocketUserAgentHeader,
	webSocketOrgHeader,
	webSocketProjectHeader,
	"OpenAI-Beta",

	// Protocol/request-shape headers do not affect the WebSocket session identity.
	"Accept",
	"Cache-Control",
	"Connection",
	IndependentRequestsHeader,
	WebSocketProgressHeader,
	WebSocketConnectionHeader,

	// Per-request observability headers must not shard the session pool.
	"Baggage",
	"Traceparent",
	"Tracestate",
	"Sentry-Trace",
	"Uber-Trace-Id",
	"X-Amzn-Trace-Id",
	"X-B3-Flags",
	"X-B3-ParentSpanId",
	"X-B3-Sampled",
	"X-B3-SpanId",
	"X-B3-TraceId",
	"X-Cloud-Trace-Context",
	"X-Client-Request-Id",
	"X-Codex-Turn-Metadata",
	"X-Correlation-Id",
	"X-Datadog-Parent-Id",
	"X-Datadog-Sampling-Priority",
	"X-Datadog-Trace-Id",
	"X-Request-Id",
	"X-Request-Start",
	"X-Span-Id",
	"X-Trace-Id",
)

func canonicalHeaderSet(keys ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		set[http.CanonicalHeaderKey(key)] = struct{}{}
	}
	return set
}

func authPoolIdentity(auth *httpclient.AuthConfig, headers http.Header) string {
	if auth != nil {
		return auth.Type + ":" + auth.HeaderKey + ":" + hashSecret(auth.APIKey)
	}
	return hashSecret(headers.Get("Authorization"))
}

func hashSecret(value string) string {
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func (e *WebSocketExecutor) oldestIdleLocked() *pooledWebSocketConn {
	var oldest *pooledWebSocketConn
	var oldestAt time.Time
	for _, pc := range e.pool {
		if pc == nil || len(pc.inFlight) > 0 {
			continue
		}
		_, last, _ := pc.poolState(time.Time{}, 0)
		if oldest == nil || last.Before(oldestAt) {
			oldest, oldestAt = pc, last
		}
	}
	return oldest
}

func (e *WebSocketExecutor) cleanupExpiredLocked(now time.Time) []*pooledWebSocketConn {
	var overflow []*pooledWebSocketConn
	for key, pc := range e.pool {
		if pc == nil {
			delete(e.pool, key)
			continue
		}
		if len(pc.inFlight) > 0 {
			continue
		}
		closed, lastUsedAt, expired := pc.poolState(now, e.maxLifetime)
		if closed || expired || (e.idleTTL > 0 && now.Sub(lastUsedAt) >= e.idleTTL) {
			if e.retireIdleLocked(pc, "expired") && !e.closeIdleAsyncLocked(pc) {
				overflow = append(overflow, pc)
			}
		}
	}
	return overflow
}

func (e *WebSocketExecutor) scheduleCleanupLocked(now time.Time) {
	if e.closed || e.cleanupScheduled || len(e.pool) == 0 || (e.idleTTL <= 0 && e.maxLifetime <= 0) {
		return
	}
	delay := e.nextCleanupDelayLocked(now)
	e.cleanupScheduled = true
	e.cleanupTimer = time.AfterFunc(delay, e.runScheduledCleanup)
}

func (e *WebSocketExecutor) runScheduledCleanup() {
	now := time.Now()
	e.mu.Lock()
	e.cleanupScheduled = false
	e.cleanupTimer = nil
	if e.closed {
		e.mu.Unlock()
		return
	}
	overflow := e.cleanupExpiredLocked(now)
	e.scheduleCleanupLocked(now)
	e.mu.Unlock()
	abortIdleSockets(overflow)
}

func (e *WebSocketExecutor) nextCleanupDelayLocked(now time.Time) time.Duration {
	var delay time.Duration
	for _, pc := range e.pool {
		if pc == nil || len(pc.inFlight) > 0 {
			continue
		}
		closed, lastUsedAt, expired := pc.poolState(now, e.maxLifetime)
		if closed || expired {
			return minWebSocketCleanupDelay
		}
		if e.idleTTL > 0 {
			remaining := e.idleTTL - now.Sub(lastUsedAt)
			if remaining <= 0 {
				return minWebSocketCleanupDelay
			}
			if delay == 0 || remaining < delay {
				delay = remaining
			}
		}
		if e.maxLifetime > 0 {
			remaining := e.maxLifetime - now.Sub(pc.createdAt)
			if remaining <= 0 {
				return minWebSocketCleanupDelay
			}
			if delay == 0 || remaining < delay {
				delay = remaining
			}
		}
	}
	if delay <= 0 {
		if e.idleTTL > 0 {
			return e.idleTTL
		}
		if e.maxLifetime > 0 {
			return e.maxLifetime
		}
		return minWebSocketCleanupDelay
	}
	if delay < minWebSocketCleanupDelay {
		return minWebSocketCleanupDelay
	}
	return delay
}

func (e *WebSocketExecutor) evict(pc *pooledWebSocketConn) {
	if pc == nil {
		return
	}
	e.mu.Lock()
	retire := e.retireLocked(pc, "evicted")
	e.mu.Unlock()
	if retire {
		pc.terminate()
	}
}

func (pc *pooledWebSocketConn) claimLease(now time.Time, maxLifetime time.Duration, request *httpclient.Request) (used, ok bool) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.unusable || pc.closed || pc.heartbeat.suspect || maxLifetime > 0 && now.Sub(pc.createdAt) >= maxLifetime {
		return false, false
	}
	// A read failure during encoding belongs to the current turn, but
	// readerLease must remain nil until we actually start the write.
	pc.beginTurnLocked(request)
	return pc.used, true
}

func (pc *pooledWebSocketConn) poolState(now time.Time, maxLifetime time.Duration) (closed bool, lastUsedAt time.Time, expired bool) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.unusable || pc.closed, pc.lastUsedAt, maxLifetime > 0 && now.Sub(pc.createdAt) >= maxLifetime
}

func (pc *pooledWebSocketConn) isClosed() bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.replaceableLocked()
}

// A suspect active turn still owns its slot until its own probe completes.
func (pc *pooledWebSocketConn) replaceableLocked() bool {
	return pc.unusable || pc.closed || pc.heartbeat.suspect && pc.readerLease == nil
}

// A waiter can claim inFlight without e.mu. Its final eligibility check
// and idle eviction must agree under pc.mu before either side proceeds.
func (e *WebSocketExecutor) retireIdleLocked(pc *pooledWebSocketConn, reason string) bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return len(pc.inFlight) == 0 && e.markRetiredLocked(pc, reason)
}

func (e *WebSocketExecutor) retireLocked(pc *pooledWebSocketConn, reason string) bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return e.markRetiredLocked(pc, reason)
}

// Caller holds e.mu and pc.mu. The winner owns terminate, never the inFlight slot.
func (e *WebSocketExecutor) markRetiredLocked(pc *pooledWebSocketConn, reason string) bool {
	if pc.retired {
		return false
	}
	if e.pool[pc.key] == pc {
		delete(e.pool, pc.key)
	}
	pc.retired, pc.unusable, pc.closed = true, true, true
	pc.heartbeat.stop()
	pc.closeReason = reason
	if errors.Is(pc.readErr, httpclient.ErrWebSocketHeartbeatTimeout) {
		pc.closeReason = "heartbeat_timeout"
	} else if pc.heartbeat.writeFailed {
		pc.closeReason = "heartbeat_write_error"
	} else if pc.readErr != nil {
		pc.closeReason = "read_error"
	}
	if pc.lane != nil {
		pc.lane.ForgetLease(pc.origin)
	}
	pc.releaseRetainedBudgetsLocked()
	pc.lastInput = nil
	pc.lastInputCount = 0
	pc.lastEvidence = nil
	pc.lastResponseID = ""
	pc.historyLostReason = ""
	if pc.key.Slot == 0 && e.sessionHistory != nil {
		trackKey := sessionTrackKeyFor(pc.key)
		keyDigest, _ := poolKeyDigests(pc.key)
		if entry := e.sessionHistory[trackKey]; entry != nil && entry.keyDigest == keyDigest {
			entry.lastCloseReason = pc.closeReason
			entry.updatedAt = time.Now()
		}
	}
	return true
}

func (pc *pooledWebSocketConn) previousTurn() ([]json.RawMessage, string) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.lastInput, pc.lastResponseID
}

func (pc *pooledWebSocketConn) previousTurnState() ([]json.RawMessage, int, *webSocketHistoryEvidence, string, string) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	// rememberTurn / rememberEvidence publish immutable snapshots; replacing or
	// evicting the pooled turn never mutates retained JSON or evidence slices.
	return pc.lastInput, pc.lastInputCount, pc.lastEvidence, pc.lastResponseID, pc.historyLostReason
}

func (l *webSocketLease) release(evict bool) {
	l.returnSlot(evict, true)
}

func (l *webSocketLease) releaseWithReason(reason string) {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.pooled == nil {
			closeWebSocket(l.conn, l.trace, reason)
			return
		}
		l.owner.releasePooledWithReason(l.pooled, true, false, reason)
	})
}

func (l *webSocketLease) returnSlot(evict, used bool) {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.pooled == nil {
			closeWebSocket(l.conn, l.trace, "unpooled")
			return
		}
		l.owner.releasePooled(l.pooled, evict, used)
	})
}

func (e *WebSocketExecutor) releasePooled(pc *pooledWebSocketConn, evict, used bool) {
	e.releasePooledWithReason(pc, evict, used, "lease_ended")
}

func (e *WebSocketExecutor) releasePooledWithReason(pc *pooledWebSocketConn, evict, used bool, evictReason string) {
	e.mu.Lock()
	pc.mu.Lock()
	retire := false
	switch {
	case evict || pc.unusable || pc.closed:
		retire = e.markRetiredLocked(pc, evictReason)
	case e.closed:
		retire = e.markRetiredLocked(pc, "shutdown")
	default:
		now := time.Now()
		if used {
			pc.lastUsedAt, pc.used = now, true
		}
		// A rejected contender never owned the incumbent's suspect timer.
		if pc.readerLease != nil || pc.heartbeat.timer == nil {
			pc.heartbeat.stop()
			e.scheduleHeartbeatLocked(pc, nil, now.Add(e.heartbeatTiming.idle))
		}
		pc.closeTrace = nil
	}
	pc.readerLease = nil
	pc.mu.Unlock()
	// Hand off the slot before Close inspects the pool, or shutdown can miss
	// a socket in the gap between completing a turn and becoming idle.
	<-pc.inFlight
	e.scheduleCleanupLocked(time.Now())
	e.mu.Unlock()
	if retire {
		pc.terminate()
	}
}

func toWebSocketURL(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("invalid websocket request url: %w", err)
	}

	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "wss", "ws":
	default:
		return "", fmt.Errorf("unsupported websocket request scheme %q", u.Scheme)
	}

	return u.String(), nil
}

var errWebSocketReconnectRequired = errors.New("websocket session context changed; reconnect and send full context")

func supportsIndependentRequests(wsURL string, handshake http.Header) bool {
	return handshake.Get(IndependentRequestsHeader) == "1" ||
		wsURL == "wss://api.openai.com/v1/responses" || wsURL == "wss://api.openai.com:443/v1/responses"
}

type webSocketCreatePayload map[string]json.RawMessage

func (lease *webSocketLease) independentRequest(reason string) (string, error) {
	if lease.reused && !lease.pooled.independentRequests {
		return reason, errWebSocketReconnectRequired
	}
	return reason, nil
}

func recordTimingPrefix(timing *httpclient.WebSocketTimings, mode, outcome, mismatchAt string, mismatchIdx int, savedBytes int) bool {
	if timing == nil || timing.PrefixOutcome != "" {
		return false
	}
	timing.PrefixMode = mode
	timing.PrefixOutcome = outcome
	timing.MismatchAt = mismatchAt
	if mismatchIdx >= 0 {
		timing.MismatchIndex = new(mismatchIdx)
	}
	if savedBytes > 0 {
		timing.ShadowSavedBytes = savedBytes
	}
	return true
}

func prepareWebSocketPayloadForLease(payload webSocketCreatePayload, lease *webSocketLease, skipPrefixMatch bool) (string, error) {
	return prepareWebSocketPayloadForLeaseWithTiming(payload, lease, skipPrefixMatch, nil, nil)
}

func prepareWebSocketPayloadForLeaseWithTiming(payload webSocketCreatePayload, lease *webSocketLease, skipPrefixMatch bool, timing *httpclient.WebSocketTimings, carriedEvidence *webSocketHistoryEvidence) (string, error) {
	if explicitID := explicitPreviousResponseID(payload); explicitID != "" {
		if lease.pooled == nil || !lease.reused {
			return "continuation_unavailable", shared.ResponsesRecoveryError()
		}
		lease.pooled.mu.Lock()
		valid := !lease.pooled.unusable && !lease.pooled.closed && !lease.pooled.heartbeat.suspect && lease.pooled.generation == lease.generation && lease.pooled.lastResponseID == explicitID
		lease.pooled.mu.Unlock()
		if !valid {
			return "continuation_unavailable", shared.ResponsesRecoveryError()
		}
		return "explicit_previous_id", nil
	}
	if lease.pooled == nil {
		return lease.poolBypass, nil
	}
	if lease.native {
		if skipPrefixMatch {
			// A reconstructed transcript starts a new root. Some compatible
			// peers append even a full input on an existing socket.
			return lease.independentRequest("restored_history")
		}
		return "native_request", nil
	}
	if lease.pooled.key.Slot != 0 {
		// 并发分支可能属于不同任务，不用旧分支的前缀推断续接编号。
		// Explicitly leave nextEvidence nil so parallel slots never retain evidence.
		return lease.independentRequest("parallel_full_input")
	}

	// A provider-managed conversation supplies history outside the input array.
	// It cannot serve as the basis for an inferred previous_response_id.
	if raw := payload["conversation"]; len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
		return lease.independentRequest("provider_conversation")
	}
	var fullInput []json.RawMessage
	input := payload["input"]
	if len(input) == 0 || input[0] != '[' || json.Unmarshal(input, &fullInput) != nil {
		recordTimingPrefix(timing, "", "mismatch", "non_array_input", -1, 0)
		return lease.independentRequest("non_array_input")
	}
	maxRetained := 0
	if lease.owner != nil {
		maxRetained = lease.owner.maxRetainedInput
	}
	fullInputSize := rawMessagesSize(fullInput)
	exceedsRetained := maxRetained > 0 && fullInputSize > maxRetained
	if !exceedsRetained {
		lease.nextFullInput = fullInput
	}
	hybridEnabled := largeHistoryEnabled(lease.largeHistoryMode)
	shadow := lease.largeHistoryMode == httpclient.ResponsesWSLargeHistoryShadow
	if carriedEvidence != nil && hybridEnabled && carriedEvidence.shadow == shadow {
		lease.nextEvidence = carriedEvidence
	}
	if exceedsRetained && !hybridEnabled {
		lease.historyLostReason = "history_exceeded_limit"
	}
	ensureNextEvidence := func() {
		if exceedsRetained && hybridEnabled && lease.nextEvidence == nil {
			ev, lost := buildHistoryEvidence(fullInput, maxRetained, shadow)
			lease.nextEvidence = ev
			if ev == nil && lost != "" {
				lease.historyLostReason = lost
			}
		}
	}
	if !lease.reused {
		ensureNextEvidence()
		return "first_use", nil
	}

	previousInput, previousInputCount, previousEvidence, previousResponseID, historyLostReason := lease.pooled.previousTurnState()
	if previousResponseID == "" || (len(previousInput) == 0 && previousEvidence == nil) {
		ensureNextEvidence()
		if lease.owner != nil {
			lease.owner.counters.historyUnavailable.Add(1)
		}
		unavailableReason := "history_unavailable"
		if historyLostReason != "" {
			unavailableReason = historyLostReason
		}
		recordTimingPrefix(timing, "", unavailableReason, "", -1, 0)
		return lease.independentRequest(unavailableReason)
	}

	if skipPrefixMatch {
		// Forced recovery sends full history on this turn, but still records fresh
		// prefix evidence on completion so the following turn can resume deltas.
		ensureNextEvidence()
		return lease.independentRequest("restored_history")
	}

	// Path 1: Previous turn kept raw items (<= 16 MiB).
	if len(previousInput) > 0 {
		suffix, matched, mismatchAt, mismatchIdx := matchRawInputPrefix(previousInput, fullInput, previousInputCount)
		switch {
		case !matched:
			ensureNextEvidence()
			if lease.owner != nil {
				lease.owner.counters.prefixMismatch.Add(1)
			}
			if recordTimingPrefix(timing, "raw", "mismatch", mismatchAt, mismatchIdx, 0) &&
				mismatchIdx >= 0 && mismatchIdx < len(previousInput) && mismatchIdx < len(fullInput) {
				timing.MismatchDetail = historyMismatchDetail(previousInput[mismatchIdx], fullInput[mismatchIdx])
			}
			return lease.independentRequest("history_changed")
		case suffixStartsWithResponseOutput(suffix):
			ensureNextEvidence()
			if lease.owner != nil {
				lease.owner.counters.prefixMismatch.Add(1)
			}
			recordTimingPrefix(timing, "raw", "mismatch", "suffix_starts_with_output", len(previousInput), 0)
			return lease.independentRequest("suffix_starts_with_output")
		default:
			encoded, err := MarshalWireJSON(suffix)
			if err != nil {
				return "", err
			}
			if exceedsRetained && hybridEnabled && lease.nextEvidence == nil {
				// Transition from <= 16 MiB to > 16 MiB: build lightweight evidence
				// outside pool locks so the stream does not pin the large slice.
				base, lost := buildHistoryEvidence(previousInput, maxRetained, shadow)
				if base != nil {
					lease.nextEvidence, lost = appendHistoryEvidence(base, suffix, len(fullInput), maxRetained, shadow)
				}
				if lease.nextEvidence == nil && lost != "" {
					lease.historyLostReason = lost
				}
			}
			id, _ := json.Marshal(previousResponseID) // A Go string is always JSON encodable.
			payload["input"], payload["previous_response_id"] = encoded, id
			if lease.owner != nil {
				lease.owner.counters.prefixMatched.Add(1)
			}
			recordTimingPrefix(timing, "raw", "matched", "", -1, 0)
			return "matched_prefix", nil
		}
	}

	// Path 2: Previous turn kept hybrid per-item evidence (> 16 MiB).
	if !hybridEnabled {
		if lease.owner != nil {
			lease.owner.counters.historyUnavailable.Add(1)
		}
		recordTimingPrefix(timing, "", "history_unavailable", "", -1, 0)
		return lease.independentRequest("history_unavailable")
	}
	modeLabel := "hybrid"
	if shadow {
		modeLabel = "hybrid_shadow"
	}
	suffix, matched, mismatchAt, mismatchIdx := matchHistoryEvidence(previousEvidence, fullInput)
	switch {
	case !matched:
		ensureNextEvidence()
		if lease.owner != nil {
			lease.owner.counters.prefixMismatch.Add(1)
		}
		if recordTimingPrefix(timing, modeLabel, "mismatch", mismatchAt, mismatchIdx, 0) &&
			mismatchIdx >= 0 && mismatchIdx < len(previousEvidence.items) && mismatchIdx < len(fullInput) {
			timing.MismatchDetail = historyMismatchDetail(previousEvidence.items[mismatchIdx].raw, fullInput[mismatchIdx])
		}
		return lease.independentRequest("history_changed")
	case suffixStartsWithResponseOutput(suffix):
		if lease.nextEvidence == nil {
			var lost string
			lease.nextEvidence, lost = appendHistoryEvidence(previousEvidence, suffix, len(fullInput), maxRetained, shadow)
			if lease.nextEvidence == nil && lost != "" {
				lease.historyLostReason = lost
			}
		}
		if lease.owner != nil {
			lease.owner.counters.prefixMismatch.Add(1)
		}
		recordTimingPrefix(timing, modeLabel, "mismatch", "suffix_starts_with_output", len(previousEvidence.items), 0)
		return lease.independentRequest("suffix_starts_with_output")
	default:
		encoded, err := MarshalWireJSON(suffix)
		if err != nil {
			return "", err
		}
		// Incrementally extend the verified prefix evidence without re-hashing
		// the large history or pinning the multi-megabyte request body.
		if lease.nextEvidence == nil {
			var lost string
			lease.nextEvidence, lost = appendHistoryEvidence(previousEvidence, suffix, len(fullInput), maxRetained, shadow)
			if lease.nextEvidence == nil && lost != "" {
				lease.historyLostReason = lost
			}
		}
		lease.nextFullInput = nil
		if shadow {
			// Logical pre-optimization prefix bytes (does not subtract wire PNG recompression).
			saved := max(0, len(input)-len(encoded))
			if lease.owner != nil {
				lease.owner.counters.prefixShadowMatched.Add(1)
			}
			recordTimingPrefix(timing, modeLabel, "shadow_matched", "", -1, saved)
			return lease.independentRequest("shadow_matched")
		}
		id, _ := json.Marshal(previousResponseID) // A Go string is always JSON encodable.
		payload["input"], payload["previous_response_id"] = encoded, id
		if lease.owner != nil {
			lease.owner.counters.prefixMatched.Add(1)
		}
		recordTimingPrefix(timing, modeLabel, "matched", "", -1, 0)
		return "matched_prefix", nil
	}
}

func explicitPreviousResponseID(payload webSocketCreatePayload) string {
	var id string
	if raw := payload["previous_response_id"]; len(raw) > 0 {
		_ = json.Unmarshal(raw, &id)
	}
	return strings.TrimSpace(id)
}

func suffixStartsWithResponseOutput(suffix []json.RawMessage) bool {
	if len(suffix) == 0 {
		return false
	}

	var item struct {
		Type string `json:"type"`
		Role string `json:"role"`
	}
	if err := json.Unmarshal(suffix[0], &item); err != nil {
		return false
	}

	switch item.Type {
	case "reasoning", "function_call", "custom_tool_call":
		return true
	}
	return item.Role == "assistant"
}

func jsonRawEqual(a, b json.RawMessage) bool {
	return bytes.Equal(a, b) || equalJSONValues(string(a), string(b))
}

func rawMessagesSize(messages []json.RawMessage) int {
	total := 0
	for _, msg := range messages {
		total += len(msg)
	}
	return total
}

func buildWebSocketCreatePayload(body []byte) (webSocketCreatePayload, error) {
	payload := make(webSocketCreatePayload)
	if len(body) > 0 {
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("failed to decode responses request body: %w", err)
		}
		if payload == nil {
			return nil, errors.New("expected a responses request object")
		}
	}

	payload["type"] = json.RawMessage(`"response.create"`)
	delete(payload, "stream")
	delete(payload, "background")

	return payload, nil
}

func applyWebSocketAuth(headers http.Header, auth *httpclient.AuthConfig) error {
	switch auth.Type {
	case httpclient.AuthTypeBearer:
		headers.Set("Authorization", "Bearer "+auth.APIKey)
	case httpclient.AuthTypeAPIKey:
		if auth.HeaderKey == "" {
			return fmt.Errorf("api key header is required")
		}
		headers.Set(auth.HeaderKey, auth.APIKey)
	default:
		return fmt.Errorf("unsupported auth type %q", auth.Type)
	}

	return nil
}

// 部分上游会拒绝会话标识冲突的握手。只在握手副本中统一已有的别名，保留 HTTP 回退所用的请求头。
func setWebSocketLaneSession(headers http.Header, laneID string) {
	for key := range headers {
		switch canonical := http.CanonicalHeaderKey(key); canonical {
		case webSocketSessionHeader:
			delete(headers, key)
		case "Session-Id", "X-Session-Id":
			if key != canonical {
				delete(headers, key)
			}
			headers.Set(canonical, laneID)
		}
	}
	headers.Set(webSocketSessionHeader, laneID)
}

func managedWebSocketHeaders() map[string]struct{} {
	return map[string]struct{}{
		IndependentRequestsHeader: {},
		WebSocketProgressHeader:   {},
		WebSocketConnectionHeader: {},
		"Content-Length":          {},
		"Content-Type":            {},
		"Host":                    {},
	}
}

func newWebSocketDialError(request *httpclient.Request, resp *http.Response, err error) error {
	if resp == nil {
		return fmt.Errorf("websocket dial failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, readErr := io.ReadAll(httpclient.ObserveFirstByte(resp.Body, request.OnFirstResponseByte))
	if readErr != nil {
		return fmt.Errorf("websocket dial failed: %w", err)
	}

	return &httpclient.Error{
		Method:     http.MethodGet,
		URL:        request.URL,
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
		Body:       body,
		Headers:    resp.Header,
	}
}

type webSocketStream struct {
	historyOutput       HistoryOutput
	evidence            webSocketEvidence
	ctx                 context.Context
	lease               *webSocketLease
	done                chan struct{}
	doneOnce            sync.Once
	mu                  sync.Mutex
	current             *httpclient.StreamEvent
	err                 error
	closed              bool
	sawEvent            bool
	receivedEvent       bool
	sentDelta           bool
	terminal            bool
	onFirstResponseByte func(time.Time)
}

func observeWebSocketClose(policy *httpclient.ResponsesWebSocketPolicy, err error, phase string) {
	if policy == nil || policy.ObserveFailure == nil || errors.Is(err, context.Canceled) || errors.Is(err, shared.ErrResponsesContinuationUnavailable) {
		return
	}
	failure := &httpclient.WebSocketFailure{Phase: phase, SeenEvent: phase == "streaming", Reason: "connection_closed"}
	if errors.Is(err, httpclient.ErrWebSocketHeartbeatTimeout) {
		failure.Reason = "heartbeat_timeout"
	} else if closed, ok := errors.AsType[*websocket.CloseError](err); ok {
		failure.CloseCode = closed.Code
	} else if _, ok := errors.AsType[*webSocketHandshakeError](err); ok {
		// The handshake status belongs to HTTP, not a WS error frame.
		failure.Reason = "handshake_failed"
	} else {
		failure.Reason = "transport_failure"
	}
	policy.ObserveFailure(failure)
}

func (s *webSocketStream) failurePhase() string {
	if s.hasSeenEvent() {
		return "streaming"
	}
	return "awaiting_event"
}

func (s *webSocketStream) Next() bool {
	if s.contextCancelled() {
		return false
	}
	if s.isClosed() {
		return false
	}

	s.mu.Lock()
	lease := s.lease
	s.mu.Unlock()
	// ReadMessage itself is NextReader + ReadAll. Observe the payload while it
	// arrives, before waiting for the final WebSocket fragment of this event.
	reader, consumed, err := lease.nextReader()
	if consumed != nil {
		defer close(consumed)
	}
	var msg []byte
	if err == nil {
		if observer := s.onFirstResponseByte; observer != nil {
			reader = httpclient.ObserveFirstByte(io.NopCloser(reader), func(at time.Time) {
				observer(at)
				s.onFirstResponseByte = nil
			})
		}
		msg, err = io.ReadAll(reader)
	}
	if err != nil {
		if closed, ok := errors.AsType[*websocket.CloseError](err); ok && closed.Code == websocket.CloseInternalServerErr {
			// Close reasons are untrusted free text, including in raw middleware logs.
			err = &websocket.CloseError{Code: closed.Code}
		}
		if !s.hasSeenEvent() {
			err = fmt.Errorf("websocket closed before response event: %w", err)
		}
		if websocket.IsCloseError(err, websocket.CloseNormalClosure) || strings.Contains(err.Error(), "use of closed network connection") {
			err = fmt.Errorf("websocket closed before response completed: %w", err)
		}
		s.finishWithReadError(true, err)
		return false
	}

	typ := streamEventType(msg)
	if typ != "" && !s.receivedEvent {
		s.receivedEvent = true
		at := time.Now()
		lease.trace.ObserveWebSocketEvent(at)
		if lease.heartbeatScope != "" && strings.HasPrefix(typ, "response.") {
			heartbeatScopes.businessFrame(lease.heartbeatScope, at)
		}
	}
	if !s.lease.native && (len(s.lease.nextFullInput) > 0 || s.lease.nextEvidence != nil) {
		s.historyOutput.Observe(typ, msg, nil)
	}
	var frame webSocketErrorFrame
	if typ == "error" {
		frame = s.inspectErrorFrame(msg)
	}
	if frame.peerClosed {
		reportWebSocketFailure(s.evidence.policy, "model", &websocket.CloseError{Code: websocket.CloseInternalServerErr})
	} else {
		s.evidence.event(typ, msg)
	}
	if typ == "error" {
		phase := s.failurePhase()
		reason := frame.decision(s.sentDelta, phase == "streaming")
		if policy := s.evidence.policy; policy != nil && policy.ObserveFailure != nil {
			failure := &httpclient.WebSocketFailure{
				Status: frame.status.code, Phase: phase, Reason: reason, SeenEvent: phase == "streaming",
				HasResponse: frame.hasResponse, HasUsage: frame.hasUsage,
			}
			if frame.peerClosed {
				failure.CloseCode = websocket.CloseInternalServerErr
			}
			policy.ObserveFailure(failure)
		}
		if frame.peerClosed {
			s.finish(true)
			return false
		}
		if frame.history || frame.status.code == http.StatusConflict {
			if reason == "continuation_rejected" {
				if s.lease != nil && s.lease.owner != nil {
					s.lease.owner.counters.upstreamRejected.Add(1)
				}
				s.setErr(errors.Join(ErrWebSocketErrorFrame, shared.RejectedContinuation(frame.status.code)))
			} else {
				cause := topLevelWebSocketError(msg, frame)
				if shared.IsResponsesRecoveryError(cause) {
					cause = errors.Join(shared.ErrResponsesContinuationUnavailable, cause)
				}
				s.setErr(pipeline.WrapUpstreamError(cause))
			}
			s.finish(true)
			return false
		}
		msg = normalizeWebSocketEvent(msg)
	} else if typ == "response.failed" || (typ == "response.completed" || typ == "response.done") && gjson.GetBytes(msg, "response.status").Str == "failed" {
		if policy := s.evidence.policy; policy != nil && policy.ObserveFailure != nil {
			phase := s.failurePhase()
			status := eventErrorStatus(msg, gjson.GetBytes(msg, "response.error"))
			policy.ObserveFailure(&httpclient.WebSocketFailure{
				Status: status.code, Phase: phase, SeenEvent: phase == "streaming", Reason: "failed_response",
				HasResponse: gjson.GetBytes(msg, "response").Exists(),
				HasUsage:    gjson.GetBytes(msg, "usage").Exists() || gjson.GetBytes(msg, "response.usage").Exists(),
			})
		}
	}
	s.setCurrent(&httpclient.StreamEvent{Type: typ, Data: msg})
	if isTerminalWebSocketEvent(typ) {
		s.markTerminal()
		// Only top-level `error` events are transport failures. Response-level
		// terminal events are yielded and then close the stream normally so the
		// non-streaming Do path can aggregate their response object.
		evict := terminalWebSocketEventEvicts(typ)
		if typ == "response.completed" || typ == "response.done" {
			responseID := responseIDFromWebSocketEvent(msg)
			if responseID == "" {
				evict = true
			} else {
				s.rememberCompletedTurn(responseID, msg)
			}
		}
		s.finish(evict)
	}

	return true
}

// Legacy stream consumers read flat error fields. Do not re-encode the
// envelope: duplicate status fields must remain visible to billing.
func normalizeWebSocketEvent(raw []byte) []byte {
	detail := gjson.GetBytes(raw, "error")
	for _, key := range []string{"code", "message", "param"} {
		current := gjson.GetBytes(raw, key)
		if current.Exists() && current.Type != gjson.Null && (current.Type != gjson.String || current.Str != "") {
			continue
		}
		value := detail.Get(key)
		if key == "code" && value.Type == gjson.Null {
			value = detail.Get("type")
		}
		if value.Type == gjson.String {
			raw, _ = sjson.SetRawBytes(raw, key, []byte(value.Raw))
		}
	}
	return raw
}

func (s *webSocketStream) Current() *httpclient.StreamEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

func (s *webSocketStream) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *webSocketStream) Close() error {
	s.finish(true)
	return nil
}

func (s *webSocketStream) contextCancelled() bool {
	select {
	case <-s.ctx.Done():
		s.setContextErr()
		s.finish(true)
		return true
	default:
		return false
	}
}

func (s *webSocketStream) setContextErr() {
	s.mu.Lock()
	if s.err == nil && !s.terminal {
		s.err = s.ctx.Err()
	}
	s.mu.Unlock()
}

func (s *webSocketStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err != nil || s.closed
}

func (s *webSocketStream) setCurrent(event *httpclient.StreamEvent) {
	s.mu.Lock()
	s.current = event
	s.sawEvent = true
	s.mu.Unlock()
}

func (s *webSocketStream) hasSeenEvent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sawEvent
}

func (s *webSocketStream) markTerminal() {
	s.mu.Lock()
	s.terminal = true
	s.mu.Unlock()
}

// Keep validation and publication together: the cancellation goroutine may
// finish the lease while the model observer is still processing this frame.
func (s *webSocketStream) inspectErrorFrame(msg []byte) webSocketErrorFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	frame := inspectWebSocketErrorFrame(msg)
	if frame.peerClosed && !s.closed && !s.terminal {
		s.err = pipeline.WrapUpstreamError(topLevelWebSocketError(msg, frame))
	}
	return frame
}

func (s *webSocketStream) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.err != nil {
		return
	}
	if ctxErr := s.ctx.Err(); ctxErr != nil && !s.terminal {
		s.err = fmt.Errorf("%w: %w", httpclient.ErrRequestMayHaveExecuted, ctxErr)
	} else {
		if !errors.Is(err, shared.ErrUpstreamContinuationRejected) && !errors.Is(err, httpclient.ErrRequestMayHaveExecuted) {
			err = fmt.Errorf("%w: %w", httpclient.ErrRequestMayHaveExecuted, err)
		}
		s.err = err
	}
}

func (s *webSocketStream) finish(evict bool) {
	s.finishWithReadError(evict, nil)
}

// Cancellation may race the reader's wakeup. The socket verdict belongs
// only to its current turn and cannot override an accepted terminal event.
func (s *webSocketStream) finalReadErrorLocked(readErr error) error {
	if s.terminal {
		return nil
	}
	if s.lease != nil && s.lease.pooled != nil {
		pc := s.lease.pooled
		pc.mu.Lock()
		if pc.readerLease == s.lease {
			pc.heartbeat.stop()
			if errors.Is(pc.readErr, httpclient.ErrWebSocketHeartbeatTimeout) {
				readErr = pc.readErr
			} else if closed, ok := pc.readErr.(*websocket.CloseError); ok && closed.Code == websocket.CloseInternalServerErr {
				readErr = closed
			}
		}
		pc.mu.Unlock()
	}
	if readErr == nil || s.ctx.Err() == nil || errors.Is(readErr, httpclient.ErrWebSocketHeartbeatTimeout) {
		return readErr
	}
	if closed, ok := errors.AsType[*websocket.CloseError](readErr); ok && closed.Code == websocket.CloseInternalServerErr {
		return readErr
	}
	// Local cancellation commonly surfaces as a secondary socket error.
	return nil
}

// The reader and cancellation path can discover the same fault. Only the
// winner publishes its verdict and both observations before releasing the lease.
func (s *webSocketStream) finishWithReadError(evict bool, readErr error) {
	s.doneOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		timedOut := false
		readErr = s.finalReadErrorLocked(readErr)
		if readErr != nil {
			s.err = readErr
			if !errors.Is(readErr, httpclient.ErrRequestMayHaveExecuted) {
				s.err = fmt.Errorf("%w: %w", httpclient.ErrRequestMayHaveExecuted, readErr)
			}
		} else if !s.terminal && (s.err == nil || errors.Is(s.err, context.Canceled) || errors.Is(s.err, context.DeadlineExceeded)) {
			var cause error
			if ctxErr := s.ctx.Err(); ctxErr != nil {
				s.err = errors.Join(httpclient.ErrRequestMayHaveExecuted, ctxErr)
				cause = context.Cause(s.ctx)
				timedOut = errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(cause, pipeline.ErrStreamFirstEventTimeout) || errors.Is(cause, pipeline.ErrNonStreamResponseTimeout)
			} else if s.err == nil {
				// The downstream timer can close the socket before the execution
				// context's independent timer fires at the same deadline.
				if deadline, ok := s.ctx.Deadline(); ok && !time.Now().Before(deadline) {
					cause = context.DeadlineExceeded
					timedOut = true
				}
			}
			if timedOut {
				s.err = errors.Join(httpclient.ErrRequestMayHaveExecuted, cause)
			}
		}
		lease := s.lease
		s.mu.Unlock()
		if policy := s.evidence.policy; readErr != nil {
			observeWebSocketClose(policy, readErr, s.failurePhase())
			reportWebSocketFailure(policy, "model", readErr)
		} else if timedOut && policy != nil && policy.ObserveFailure != nil {
			phase := s.failurePhase()
			policy.ObserveFailure(&httpclient.WebSocketFailure{Phase: phase, SeenEvent: phase == "streaming", Reason: "response_timeout"})
		}
		lease.release(evict)
		close(s.done)
	})
}

func responseIDFromWebSocketEvent(raw []byte) string {
	var payload struct {
		Type     string `json:"type"`
		Response struct {
			ID     string  `json:"id"`
			Status *string `json:"status"`
		} `json:"response"`
	}
	if json.Unmarshal(raw, &payload) != nil || (payload.Type != "response.completed" && payload.Type != "response.done") {
		return ""
	}
	if status := payload.Response.Status; status != nil && *status != "completed" {
		return ""
	}
	return strings.TrimSpace(payload.Response.ID)
}

func streamEventType(raw []byte) string {
	var payload struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return ""
	}
	return payload.Type
}

func isTerminalWebSocketEvent(eventType string) bool {
	switch eventType {
	case "response.completed", "response.done", "response.failed", "response.cancelled", "response.canceled", "response.incomplete", "error":
		return true
	default:
		return false
	}
}

func terminalWebSocketEventEvicts(eventType string) bool {
	switch eventType {
	case "response.failed", "response.cancelled", "response.canceled", "response.incomplete", "error":
		return true
	default:
		return false
	}
}
