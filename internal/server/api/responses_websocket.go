package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-json-experiment/json/jsontext"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/lifecycle"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const (
	responseCreateWebSocketEventType   = "response.create"
	responsesWebSocketMaxMessageSize   = 128 << 20 // 128 MiB
	responsesWebSocketEventLimit       = 64 << 20
	responsesWebSocketIdleTimeout      = 5 * time.Minute
	responsesWebSocketPingWriteTimeout = 10 * time.Second
	responsesWebSocketWriteTimeout     = 10 * time.Second
	responsesWebSocketMaxActive        = 16
	responsesWebSocketMaxPending       = 64
	responsesWebSocketMaxNamedStreams  = 32
)

type responsesWebSocketProcessFunc func(context.Context, *httpclient.Request) (orchestrator.ChatCompletionResult, error)

type responsesWebSocketErrorFunc func(context.Context, error) *httpclient.Error

// serveResponsesWebSocket implements the downstream Responses WebSocket mode.
func serveResponsesWebSocket(
	c *gin.Context,
	cache *responsesWebSocketCache,
	requestTimeout time.Duration,
	process responsesWebSocketProcessFunc,
	transformError responsesWebSocketErrorFunc,
) {
	if !websocket.IsWebSocketUpgrade(c.Request) {
		JSONError(c, http.StatusBadRequest, errors.New("websocket upgrade required"))
		return
	}

	manager := lifecycle.FromContext(c.Request.Context())
	if manager != nil {
		release := manager.TrackHandler()
		if release == nil {
			JSONError(c, http.StatusServiceUnavailable, errors.New("server is draining"))
			return
		}
		defer release()
	}

	parentCtx := c.Request.Context()
	ctx, cancelSession := context.WithCancel(responses.WithTransportSession(shared.WithResponsesWebSocket(parentCtx)))
	defer cancelSession()
	if _, ok := shared.GetSessionID(ctx); !ok {
		ctx = shared.WithSessionID(ctx, "responses-ws-"+uuid.NewString())
	}
	c.Request = c.Request.WithContext(ctx)

	if err := cache.refresh(ctx); err != nil {
		log.Error(ctx, "Failed to load Responses WebSocket settings", log.Cause(err))
		JSONError(c, http.StatusServiceUnavailable, errors.New("Responses WebSocket settings unavailable"))
		return
	}
	responseHeaders := c.Writer.Header().Clone()
	responseHeaders.Set(responses.IndependentRequestsHeader, "1")
	// Codex compares the whole serialized message before fragmenting it.
	// Advertise the JSON admission limit, not the larger raw read buffer.
	responseHeaders.Set(responses.MaxMessageBytesHeader, strconv.Itoa(min(responsesWebSocketMaxMessageSize, httpclient.MaxRequestBodySize())))
	if c.Request.Header.Get(responses.WebSocketProgressHeader) == "1" {
		responseHeaders.Set(responses.WebSocketProgressHeader, "1")
	}
	connectionID := strings.ReplaceAll(uuid.NewString(), "-", "")
	responseHeaders.Del(responses.WebSocketConnectionHeader)
	if c.Request.Header.Get(responses.WebSocketConnectionHeader) == "1" {
		responseHeaders.Set(responses.WebSocketConnectionHeader, connectionID)
	}
	if c.Request.Header.Get(httpclient.AcceptBillingTierHeader) == "1" {
		responseHeaders.Set(httpclient.BillingTierAckHeader, "1")
	}
	upgrader := new(websocket.Upgrader)
	conn, err := upgrader.Upgrade(c.Writer, c.Request, responseHeaders)
	if err != nil {
		log.Warn(ctx, "Failed to upgrade Responses WebSocket", log.Cause(err))
		return
	}
	defer conn.Close()
	observation := &responsesWebSocketObservation{connectionID: connectionID}
	writer := &responsesWebSocketWriter{conn: responsesClientConn{conn}, observation: observation}
	dispatcher := newResponsesWebSocketDispatcher(ctx, cancelSession, conn, writer, c.Request, requestTimeout, process, transformError, cache)
	observation.dispatcher = dispatcher
	if manager != nil {
		// Upgraded sockets outlive http.Server.Shutdown. Record who stopped
		// the socket before its forced close wakes the reader.
		stop := context.AfterFunc(manager.Context(), func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Error(parentCtx, "Panic while stopping Responses WebSocket", log.Any("panic", recovered))
				}
			}()
			observation.stopping("server_shutdown")
			cancelSession()
			_ = conn.Close()
		})
		defer stop()
	}
	pingDone := make(chan struct{})
	var pings sync.WaitGroup
	defer func() {
		cancelSession()
		close(pingDone)
		pings.Wait()
		dispatcher.wait()
		observation.report(parentCtx)
	}()

	conn.SetReadLimit(responsesWebSocketMaxMessageSize)
	if err := conn.SetReadDeadline(time.Now().Add(responsesWebSocketIdleTimeout)); err != nil {
		observation.failed("read", err)
		return
	}
	conn.SetPongHandler(func(string) error {
		observation.pong()
		return conn.SetReadDeadline(time.Now().Add(responsesWebSocketIdleTimeout))
	})

	pings.Go(func() { runResponsesWebSocketPings(ctx, conn, pingDone, cache, observation) })

	if manager != nil {
		drainDone := make(chan struct{})
		stop := context.AfterFunc(manager.DrainContext(), func() {
			defer close(drainDone)
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Error(parentCtx, "Panic while draining Responses WebSocket", log.Any("panic", recovered))
				}
			}()
			dispatcher.beginDrain()
		})
		defer func() {
			if !stop() {
				<-drainDone
			}
		}()
	}
	var turnSequence uint64
	for {
		messageType, reader, readErr := conn.NextReader()
		var message []byte
		var lease *httpclient.BodyLease
		if readErr == nil {
			lease, _ = httpclient.BodyBudgetFromContext(ctx).Admit(ctx, 0)
			message, readErr = io.ReadAll(lease.Reader(reader, 0))
		}
		if readErr != nil {
			if !errors.Is(readErr, httpclient.ErrBodyBudget) {
				observation.failed("read", readErr)
				cancelSession()
			}
			lease.Release()
		}
		if errors.Is(readErr, httpclient.ErrBodyBudget) {
			if err := writeResponsesWebSocketError(writer, responsesBodyCapacityError(), ""); err != nil {
				return
			}
			continue
		}
		if readErr != nil {
			return
		}
		observation.message()
		if err := conn.SetReadDeadline(time.Now().Add(responsesWebSocketIdleTimeout)); err != nil {
			lease.Release()
			observation.failed("read", err)
			cancelSession()
			return
		}

		if messageType != websocket.TextMessage {
			log.Info(contexts.WithResponsesWebSocketTurn(ctx, contexts.ResponsesWebSocketTurn{ConnectionID: connectionID}), "Rejected Responses WebSocket message", log.String("reason", "non_text_message"))
			lease.Release()
			if err := writeResponsesWebSocketError(writer, invalidResponsesWebSocketRequest("response.create must be sent as a text message", ""), ""); err != nil {
				return
			}
			continue
		}
		frame, envelopeErr := parseResponsesFrame(message)
		frame.lease = lease
		frame.turn.ConnectionID = connectionID
		if frame.kind == responseCreateWebSocketEventType {
			turnSequence++
			frame.turn.Sequence = turnSequence
			if frame.streamID != "" {
				sum := sha256.Sum256([]byte(connectionID + "\x00" + frame.streamID))
				frame.turn.StreamIDHash = hex.EncodeToString(sum[:16])
			}
		}
		if envelopeErr == nil && frame.kind == "response.interrupt" {
			lease.Release()
			if err := dispatcher.handleInterrupt(message); err != nil {
				return
			}
			continue
		}
		streamID := frame.streamID
		turnCtx := contexts.WithResponsesWebSocketTurn(ctx, frame.turn)
		if frame.kind == responseCreateWebSocketEventType {
			log.Debug(turnCtx, "Received Responses WebSocket create")
		}
		if envelopeErr != nil {
			log.Info(turnCtx, "Rejected Responses WebSocket message", log.String("reason", "invalid_envelope"))
			lease.Release()
			if err := writeResponsesWebSocketError(writer, envelopeErr, ""); err != nil {
				return
			}
			continue
		}

		if err := cache.refresh(ctx); err != nil {
			log.Warn(turnCtx, "Rejected Responses WebSocket create", log.String("reason", "settings_unavailable"), log.Cause(err))
			lease.Release()
			if writeErr := writeResponsesWebSocketError(writer, transformResponsesWebSocketError(ctx, err, transformError), streamID); writeErr != nil {
				return
			}
			continue
		}
		lane, laneErr := dispatcher.lane(streamID)
		if laneErr != nil {
			log.Info(turnCtx, "Rejected Responses WebSocket create", log.String("reason", "stream_limit"))
			lease.Release()
			if err := writeResponsesWebSocketError(writer, laneErr, streamID); err != nil {
				return
			}
			continue
		}
		dispatcher.drainMu.Lock()
		if dispatcher.draining || manager != nil && manager.DrainContext().Err() != nil {
			dispatcher.drainMu.Unlock()
			log.Info(turnCtx, "Rejected Responses WebSocket create", log.String("reason", "server_draining"))
			lease.Release()
			if err := writeResponsesWebSocketError(writer, &httpclient.Error{
				StatusCode: http.StatusServiceUnavailable,
				Body:       []byte(`{"error":{"type":"server_error","code":"server_draining","message":"Server is draining. This request was not accepted."}}`),
			}, streamID); err != nil {
				return
			}
			continue
		}
		if !dispatcher.reserve(len(message)) {
			dispatcher.drainMu.Unlock()
			log.Info(turnCtx, "Rejected Responses WebSocket create", log.String("reason", "queue_limit"))
			dispatcher.rejectQueued(lane, frame)
			lease.Release()
			if err := writeResponsesWebSocketError(writer, responsesWebSocketQueueLimitError(), streamID); err != nil {
				return
			}
			continue
		}

		dispatcher.dispatch(lane, frame)
		dispatcher.drainMu.Unlock()
	}
}

var errResponsesMessageTooLarge = errors.New("response event exceeds the client's 64 MiB message limit")

type responsesClientConn struct{ *websocket.Conn }

func (c responsesClientConn) WriteMessage(kind int, data []byte) error {
	// Gorilla's server WriteMessage fast path always emits a single frame.
	// Codex can read a 64 MiB event, but each frame must fit in 16 MiB.
	if len(data) <= 16<<20 {
		return c.Conn.WriteMessage(kind, data)
	}
	w, err := c.NextWriter(kind)
	if err != nil {
		return err
	}
	for len(data) > 0 {
		n := min(len(data), 1<<20)
		if _, err := w.Write(data[:n]); err != nil {
			return err
		}
		data = data[n:]
	}
	return w.Close()
}

type responsesWebSocketWriter struct {
	conn        responsesWebSocketMessageWriter
	mu          sync.Mutex
	observation *responsesWebSocketObservation
}

type responsesWebSocketMessageWriter interface {
	SetWriteDeadline(time.Time) error
	WriteMessage(int, []byte) error
}

type responsesWebSocketLane struct {
	index     int
	idleBytes int64
	queued    int
	last      time.Time
	session   responsesWebSocketSession
	tail      <-chan struct{}
	owner     *shared.ResponsesLane
	// A client can respond to the terminal before Deliver publishes its
	// snapshot. This ID permits queuing a rejection, never continuation.
	publishing atomic.Pointer[string]
	// Only the socket reader enqueues work. Deduplicate each possible
	// reference independently while an old and new ID coexist.
	rejectedParent     string
	rejectedPublishing string
	rejectedWarmup     string
}

type responsesWebSocketDispatcher struct {
	ctx            context.Context
	cancel         context.CancelFunc
	conn           *websocket.Conn
	writer         *responsesWebSocketWriter
	rawRequest     *http.Request
	requestTimeout time.Duration
	process        responsesWebSocketProcessFunc
	transformError responsesWebSocketErrorFunc
	active         chan struct{}
	pending        chan struct{}
	lanes          map[string]*responsesWebSocketLane
	namedStreams   int
	wg             sync.WaitGroup
	closeOnce      sync.Once
	// Serializes create admission with draining; pending includes active and queued turns.
	drainMu        sync.Mutex
	draining       bool
	responsesMu    sync.Mutex
	responses      map[string]*responsesWebSocketResponse
	lastResponse   map[string]string
	queueBudget    *shared.ResponsesBudget
	retainedBudget *shared.ResponsesBudget
	cache          *responsesWebSocketCache
}

func newResponsesWebSocketDispatcher(
	ctx context.Context,
	cancel context.CancelFunc,
	conn *websocket.Conn,
	writer *responsesWebSocketWriter,
	rawRequest *http.Request,
	requestTimeout time.Duration,
	process responsesWebSocketProcessFunc,
	transformError responsesWebSocketErrorFunc,
	cache *responsesWebSocketCache,
) *responsesWebSocketDispatcher {
	return &responsesWebSocketDispatcher{
		ctx:            ctx,
		cancel:         cancel,
		conn:           conn,
		writer:         writer,
		rawRequest:     rawRequest,
		requestTimeout: requestTimeout,
		process:        process,
		transformError: transformError,
		active:         make(chan struct{}, responsesWebSocketMaxActive),
		pending:        make(chan struct{}, responsesWebSocketMaxPending),
		lanes:          make(map[string]*responsesWebSocketLane),
		responses:      make(map[string]*responsesWebSocketResponse),
		lastResponse:   make(map[string]string),
		queueBudget:    shared.NewResponsesBudget(128 << 20),
		retainedBudget: shared.NewConnectionBudget(64<<20, cache.adjust, cache.expire),
		cache:          cache,
	}
}

func (d *responsesWebSocketDispatcher) beginDrain() {
	d.drainMu.Lock()
	d.draining = true
	idle := len(d.pending) == 0
	d.drainMu.Unlock()
	if idle {
		d.closeDrained()
	}
}

func (d *responsesWebSocketDispatcher) finishTurn() {
	d.drainMu.Lock()
	idle := d.draining && len(d.pending) == 0
	d.drainMu.Unlock()
	if idle {
		d.closeDrained()
	}
}

func (d *responsesWebSocketDispatcher) closeDrained() {
	d.closeOnce.Do(func() {
		d.writer.observation.stopping("server_draining")
		d.cancel()
		if err := d.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, "server draining"), time.Now().Add(time.Second)); err != nil {
			log.Debug(d.ctx, "Failed to send drained WebSocket close", log.Cause(err))
		}
		_ = d.conn.Close()
	})
}

func (d *responsesWebSocketDispatcher) reserve(size int) bool {
	if !d.queueBudget.Replace(0, size) {
		return false
	}
	select {
	case d.pending <- struct{}{}:
		return true
	default:
		d.queueBudget.Replace(size, 0)
		return false
	}
}

func (d *responsesWebSocketDispatcher) lane(streamID string) (*responsesWebSocketLane, *httpclient.Error) {
	if lane := d.lanes[streamID]; lane != nil {
		return lane, nil
	}
	if streamID != "" && d.namedStreams >= responsesWebSocketMaxNamedStreams {
		return nil, responsesWebSocketRequestError(
			"This WebSocket connection has reached its maximum number of distinct stream IDs (32). Reuse an existing stream_id or open a new WebSocket connection.",
			"stream_id",
			"websocket_stream_limit_reached",
		)
	}

	ready := make(chan struct{})
	close(ready)
	lane := &responsesWebSocketLane{tail: ready, index: -1}
	lane.owner = shared.NewResponsesLane("responses-lane-"+uuid.NewString(), d.retainedBudget)
	lane.session.budget = d.retainedBudget
	d.lanes[streamID] = lane
	if streamID != "" {
		d.namedStreams++
	}

	return lane, nil
}

func (d *responsesWebSocketDispatcher) rejectQueued(lane *responsesWebSocketLane, frame responsesFrame) {
	id := frame.rejectedParent()
	if id == "" || id == lane.rejectedParent || id == lane.rejectedPublishing || id == lane.rejectedWarmup {
		return
	}
	// Check the pending handoff first: once cleared, any successful
	// publication is already visible in Record.
	if pending := lane.publishing.Load(); pending != nil && *pending == id {
		lane.rejectedPublishing = *pending
	} else if parent := lane.owner.Record().ID; parent == id {
		lane.rejectedParent = parent
	} else if warmup := lane.session.currentWarmup(); warmup == id {
		lane.rejectedWarmup = warmup
	} else {
		return
	}
	d.cache.pin(lane)
	previous := lane.tail
	done := make(chan struct{})
	lane.tail = done
	d.wg.Go(func() {
		defer close(done)
		defer d.cache.unpin(lane)
		// Wait for already accepted work, without blocking interrupts on
		// the socket reader. The ID may have been superseded in the meantime.
		<-previous
		lane.rejectParent(id)
	})
}

func (d *responsesWebSocketDispatcher) dispatch(lane *responsesWebSocketLane, frame responsesFrame) {
	lane.rejectedParent, lane.rejectedPublishing, lane.rejectedWarmup = "", "", ""
	bodyRead := time.Now()
	var turnDeadline time.Time
	if d.requestTimeout > 0 {
		turnDeadline = bodyRead.Add(d.requestTimeout)
	}
	d.cache.pin(lane)
	previous := lane.tail
	done := make(chan struct{})
	lane.tail = done
	d.wg.Go(func() {
		defer d.finishTurn()
		// The next turn may need this turn's capacity as soon as it wakes.
		defer close(done)
		defer d.cache.unpin(lane)
		defer frame.lease.Release()
		defer func() { <-d.pending }()
		defer d.queueBudget.Replace(len(frame.raw), 0)
		var err error
		acquired := false
		defer func() {
			recovered := recover()
			if recovered != nil {
				log.Error(contexts.WithResponsesWebSocketTurn(d.ctx, frame.turn), "Panic while processing Responses WebSocket request", log.Any("panic", recovered))
			} else if err != nil && !errors.Is(err, context.Canceled) && d.ctx.Err() == nil {
				log.Warn(contexts.WithResponsesWebSocketTurn(d.ctx, frame.turn), "Failed to write Responses WebSocket result", log.Cause(err))
			}
			// Publish cancellation before returning capacity to a waiting lane.
			if err != nil || recovered != nil {
				d.closeOnce.Do(func() {
					d.cancel()
					_ = d.conn.Close()
				})
			}
			if acquired {
				<-d.active
			}
		}()

		// Even a canceled waiter must not signal its successor while the
		// preceding turn still owns this lane.
		<-previous
		defer func() { lane.session.previous = "" }()
		err = d.processQueuedMessage(lane, frame, bodyRead, turnDeadline, &acquired)
	})
}

func (d *responsesWebSocketDispatcher) processQueuedMessage(lane *responsesWebSocketLane, frame responsesFrame, bodyRead, turnDeadline time.Time, acquired *bool) error {
	turnCtx := d.ctx
	if !turnDeadline.IsZero() {
		var cancel context.CancelFunc
		turnCtx, cancel = context.WithDeadline(turnCtx, turnDeadline)
		defer cancel()
	}
	if d.ctx.Err() != nil {
		return nil
	}
	if turnCtx.Err() != nil {
		return d.expireQueuedMessage(lane, frame, bodyRead, turnDeadline)
	}
	select {
	case d.active <- struct{}{}:
		*acquired = true
	case <-turnCtx.Done():
		if d.ctx.Err() != nil {
			return nil
		}
		return d.expireQueuedMessage(lane, frame, bodyRead, turnDeadline)
	}
	// A ready slot and an expired deadline can win the select together.
	// Never spend a newly available slot after this turn's absolute budget.
	if d.ctx.Err() != nil {
		return nil
	}
	if !turnDeadline.IsZero() && !time.Now().Before(turnDeadline) {
		<-d.active
		*acquired = false
		return d.expireQueuedMessage(lane, frame, bodyRead, turnDeadline)
	}
	err := d.processMessage(turnCtx, lane, frame, bodyRead)
	if errors.Is(err, errResponsesMessageTooLarge) {
		// This turn may already have been billed. Fail just this lane;
		// never acknowledge the unwritten event or replay the turn.
		lane.rejectContinuation(http.StatusBadRequest)
		err = writeResponsesWebSocketError(d.writer, &httpclient.Error{
			StatusCode: http.StatusBadRequest,
			Body:       []byte(`{"error":{"type":"invalid_request_error","code":"response_too_large","message":"Response event exceeds 64 MiB. The upstream request may have completed; do not replay automatically."}}`),
		}, frame.streamID)
	}
	return err
}

func (d *responsesWebSocketDispatcher) expireQueuedMessage(lane *responsesWebSocketLane, frame responsesFrame, bodyRead, turnDeadline time.Time) error {
	if id := frame.rejectedParent(); id != "" {
		lane.rejectParent(id)
	}
	log.Info(contexts.WithResponsesWebSocketTurn(d.ctx, frame.turn), "Responses WebSocket request expired in queue",
		log.String("timeout_stage", "queue"), log.Bool("confirmed_unsent", true), log.Bool("may_have_executed", false),
		log.Int64("queue_wait_ms", time.Since(bodyRead).Milliseconds()), log.Time("turn_deadline", turnDeadline))
	return writeResponsesWebSocketError(d.writer, &httpclient.Error{
		StatusCode: http.StatusGatewayTimeout,
		Body:       []byte(`{"error":{"type":"server_error","code":"websocket_queue_timeout","message":"The request expired while waiting for a response slot. This request was not sent upstream."}}`),
	}, frame.streamID)
}

// Only admitted turns run here, in FIFO order. A rejected create must
// invalidate its own parent, never another stream's most recent response.
func (l *responsesWebSocketLane) rejectContinuation(status int) {
	if l == nil || status < 400 || status >= 600 || l.session.previous == "" {
		return
	}
	l.rejectParent(l.session.previous)
}

func (l *responsesWebSocketLane) rejectParent(id string) {
	if id == l.session.warmupID {
		l.session.releaseWarmup()
		return
	}
	l.owner.RejectParent(id)
}

func (r *responsesWebSocketResponse) writeError(writer *responsesWebSocketWriter, failure *httpclient.Error) error {
	r.lane.rejectContinuation(failure.StatusCode)
	return writeResponsesWebSocketFailure(writer, failure, r.streamID, true)
}

func (d *responsesWebSocketDispatcher) processMessage(turnCtx context.Context, lane *responsesWebSocketLane, frame responsesFrame, bodyRead time.Time) error {
	streamID := frame.streamID
	request, warmup, requestErr := lane.session.prepareFrame(d.rawRequest, frame)
	if requestErr != nil {
		lane.rejectContinuation(requestErr.StatusCode)
		return writeResponsesWebSocketError(d.writer, requestErr, streamID)
	}
	if warmup != nil {
		return writeResponsesWebSocketWarmup(d.writer, warmup, streamID)
	}

	lane.owner.BeginUpload(len(frame.raw), lane.session.uploadMode, d.cache.policy.Load().CacheEnabled)
	turnCtx = contexts.WithResponsesWebSocketTurn(turnCtx, frame.turn)
	requestCtx, clock := contexts.WithRequestClock(shared.WithResponsesLane(turnCtx, lane.owner), bodyRead)
	// 控制帧没有 stream_id，仅用于协商过的默认流，不传响应编号、正文或工具参数。
	if streamID == "" && d.rawRequest.Header.Get(responses.WebSocketProgressHeader) == "1" {
		clock.OnReasoningChange(func(active bool) {
			signal := httpclient.WebSocketReasoningSignal
			if !active {
				signal = httpclient.WebSocketReasoningReset
			}
			if err := d.conn.WriteControl(websocket.PongMessage, []byte(signal), time.Now().Add(responsesWebSocketPingWriteTimeout)); err != nil {
				d.writer.observation.progressFailed(err)
				log.Debug(requestCtx, "发送推理进度失败", log.Cause(err))
			}
		})
	}
	requestCtx, cancel := context.WithCancel(requestCtx)
	defer cancel()
	if request.RawRequest != nil {
		request.RawRequest = request.RawRequest.WithContext(requestCtx)
	}

	localOversize := false
	if lane.session.consumingWarmup {
		lane.owner.SetWarmupReservation(lane.session.warmupBytes)
		lane.session.warmupBytes = 0
		defer func() {
			reserved := lane.owner.TakeWarmupReservation()
			lane.session.warmupBytes = reserved
			if !localOversize {
				lane.session.releaseConsumedWarmup()
			}
		}()
	}
	result, processErr := d.process(requestCtx, request)
	defer reportRequestTiming(requestCtx, clock, result.RequestID, processErr != nil)
	localOversize = errors.Is(processErr, httpclient.ErrWebSocketMessageTooLarge) && httpclient.IsLocalWebSocketRejection(processErr)
	if lane.session.consumingWarmup && !localOversize {
		// The input no longer needs a retry copy. Its body and retention
		// reservations still cover the merged turn until delivery finishes.
		lane.session.setWarmupID("")
		lane.session.warmupPayload = nil
	}
	if processErr != nil {
		httpErr := transformResponsesWebSocketError(requestCtx, processErr, d.transformError)
		if !localOversize {
			if lane.session.previous == "" {
				lane.owner.RetireLeases()
			} else {
				lane.rejectContinuation(httpErr.StatusCode)
			}
		}
		// Only a local pre-send miss or an explicit WS refusal can authorize
		// recovery at the next gateway. HTTP statuses and reply rules cannot.
		localMiss := errors.Is(processErr, httpclient.ErrContinuationUnavailable) ||
			errors.Is(processErr, shared.ErrResponsesContinuationUnavailable) && !pipeline.IsUpstreamError(processErr)
		blockReplay := errors.Is(processErr, httpclient.ErrRequestMayHaveExecuted) ||
			!localMiss && !errors.Is(processErr, shared.ErrUpstreamContinuationRejected)
		return writeResponsesWebSocketFailure(d.writer, httpErr, streamID, blockReplay)
	}

	response := &responsesWebSocketResponse{dispatcher: d, lane: lane, streamID: streamID, cancel: cancel}
	defer response.finish()
	defer lane.publishing.Store(nil)
	return writeResponsesWebSocketResult(requestCtx, d.writer, result, d.transformError, streamID, response)
}

func (d *responsesWebSocketDispatcher) wait() {
	d.cancel()
	d.wg.Wait()
	for _, lane := range d.lanes {
		d.cache.detach(lane)
	}
}

func runResponsesWebSocketPings(ctx context.Context, conn interface {
	WriteControl(int, []byte, time.Time) error
}, done <-chan struct{}, cache *responsesWebSocketCache, observation *responsesWebSocketObservation,
) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Error(ctx, "Panic while sending Responses WebSocket pings", log.Any("panic", recovered))
		}
	}()

	policy := cache.policy.Load()
	ticker := time.NewTicker(time.Duration(policy.PingSeconds) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			deadline := time.Now().Add(responsesWebSocketPingWriteTimeout)
			err := conn.WriteControl(websocket.PingMessage, nil, deadline)
			observation.ping(err)
			if err != nil {
				return
			}
			if err := cache.refresh(ctx); err != nil && ctx.Err() == nil {
				log.Warn(ctx, "Failed to refresh Responses WebSocket settings", log.Cause(err))
			}
		case <-policy.pingChanged:
			policy = cache.policy.Load()
			ticker.Reset(time.Duration(policy.PingSeconds) * time.Second)
		case <-done:
			return
		case <-ctx.Done():
			return
		}
	}
}

type responsesFrame struct {
	lease          *httpclient.BodyLease
	raw            []byte
	kind, streamID string
	turn           contexts.ResponsesWebSocketTurn
}

const maxResponsesStreamID = 256

// Only the event type and the short, ASCII stream ID are needed to enqueue a
// frame. Keep exact JSON member names and last-member-wins decoding without
// copying large values such as input or tools into the queue.
type responsesRoutingString string

func (s *responsesRoutingString) UnmarshalJSON(raw []byte) error {
	*s = ""
	// Each permitted ASCII character can also be spelled as a six-byte escape.
	if len(raw) <= 2+6*maxResponsesStreamID && raw[0] == '"' {
		return json.Unmarshal(raw, (*string)(s))
	}
	return nil
}

func parseResponsesFrame(message []byte) (responsesFrame, *httpclient.Error) {
	f := responsesFrame{raw: message}
	var routing map[string]responsesRoutingString
	if json.Unmarshal(message, &routing) != nil || routing == nil {
		return f, invalidResponsesWebSocketRequest("invalid response.create JSON payload", "")
	}
	f.kind = string(routing["type"])
	if f.kind != responseCreateWebSocketEventType && f.kind != "response.interrupt" {
		return f, invalidResponsesWebSocketRequest("expected a response.create event", "type")
	}
	if id, ok := routing["stream_id"]; ok && f.kind == responseCreateWebSocketEventType {
		if !validResponsesWebSocketStreamID(string(id)) {
			return f, responsesWebSocketRequestError("The 'stream_id' field must be a non-empty string with at most 256 characters and may only contain letters, numbers, underscores, hyphens, and periods.", "stream_id", "invalid_stream_id")
		}
		f.streamID = string(id)
	}
	return f, nil
}

// A rejected frame has no decoded payload. Unlike stream_id, a provider's
// response ID has no routing length limit. Match the last exact key without
// copying the rest of a large frame or treating differently cased keys as IDs.
func (f responsesFrame) rejectedParent() string {
	d := jsontext.NewDecoder(bytes.NewBuffer(f.raw), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	if _, err := d.ReadToken(); err != nil {
		return ""
	}
	var id string
	for d.PeekKind() != '}' {
		key, err := d.ReadToken()
		if err != nil {
			return ""
		}
		if key.String() != "previous_response_id" {
			if d.SkipValue() != nil {
				return ""
			}
			continue
		}
		value, err := d.ReadValue()
		if err != nil {
			return ""
		}
		id = ""
		_ = json.Unmarshal(value, &id)
	}
	return id
}

func validResponsesWebSocketStreamID(streamID string) bool {
	if streamID == "" || len(streamID) > maxResponsesStreamID {
		return false
	}
	for _, char := range streamID {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '_' || char == '-' || char == '.' {
			continue
		}
		return false
	}

	return true
}

type responsesWebSocketSession struct {
	previous        string
	uploadMode      string
	warmupAt        time.Time
	warmupMu        sync.Mutex // the reader checks the published ID on queue rejection
	warmupID        string
	warmupPayload   map[string]json.RawMessage
	budget          *shared.ResponsesBudget
	warmupBytes     int
	warmupLease     *httpclient.BodyLease
	consumingWarmup bool
}

func (s *responsesWebSocketSession) currentWarmup() string {
	s.warmupMu.Lock()
	defer s.warmupMu.Unlock()
	return s.warmupID
}

func (s *responsesWebSocketSession) setWarmupID(id string) {
	s.warmupMu.Lock()
	s.warmupID = id
	s.warmupMu.Unlock()
}

type responsesWebSocketWarmup struct {
	ID                 string
	Model              string
	PreviousResponseID string
}

func (s *responsesWebSocketSession) prepareFrame(rawRequest *http.Request, frame responsesFrame) (*httpclient.Request, *responsesWebSocketWarmup, *httpclient.Error) {
	s.consumingWarmup = false
	if len(frame.raw) > httpclient.MaxRequestBodySize() {
		s.previous = frame.rejectedParent()
		return nil, nil, responsesWebSocketRequestError("WebSocket message too large; compact the conversation before retrying.", "input", "request_too_large")
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(frame.raw, &payload); err != nil {
		return nil, nil, invalidResponsesWebSocketRequest("invalid response.create JSON payload", "")
	}
	s.previous = responseWebSocketStringField(payload, "previous_response_id")
	generate := true
	if rawGenerate, ok := payload["generate"]; ok {
		if err := json.Unmarshal(rawGenerate, &generate); err != nil {
			return nil, nil, invalidResponsesWebSocketRequest("generate must be a boolean", "generate")
		}
	}
	delete(payload, "type")
	delete(payload, "generate")
	delete(payload, "background")
	delete(payload, "stream_id")

	mergeWarmup := s.warmupID != "" && s.previous == s.warmupID
	if mergeWarmup {
		var failure *httpclient.Error
		payload, failure = s.mergeWarmup(payload, frame.lease, generate)
		if failure != nil {
			return nil, nil, failure
		}
	}

	if !generate {
		model := responseWebSocketStringField(payload, "model")
		if model == "" {
			return nil, nil, invalidResponsesWebSocketRequest("model is required", "model")
		}

		id := "resp_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if s.budget == nil {
			s.budget = shared.NewResponsesBudget(64 << 20)
		}
		size := responsesWarmupBytes(payload)
		extra := max(0, size-s.warmupBytes)
		if !s.budget.Replace(0, extra) {
			return nil, nil, responsesWebSocketRetentionLimitError()
		}
		held, err := frame.lease.Retain(s.warmupLease, int64(size))
		if err != nil {
			s.budget.Replace(extra, 0)
			return nil, nil, responsesBodyCapacityError()
		}
		s.budget.Replace(s.warmupBytes+extra, size)
		s.warmupBytes = size
		s.setWarmupID(id)
		s.warmupAt = time.Now()
		s.warmupPayload = payload
		s.warmupLease = held

		return nil, &responsesWebSocketWarmup{
			ID:                 id,
			Model:              model,
			PreviousResponseID: responseWebSocketStringField(payload, "previous_response_id"),
		}, nil
	}

	switch {
	case mergeWarmup:
		s.uploadMode = "warmup"
	case s.previous != "":
		s.uploadMode = "delta"
	default:
		s.uploadMode = "full"
	}
	payload["stream"] = json.RawMessage("true")

	body, err := responses.MarshalWireJSON(payload)
	if err != nil {
		return nil, nil, invalidResponsesWebSocketRequest("failed to encode response.create payload", "")
	}

	request := rawRequest.Clone(rawRequest.Context())
	request.Method = http.MethodPost
	request.Header = responseWebSocketRequestHeaders(rawRequest.Header)

	genericRequest, err := httpclient.NewJSONRequest(request, body)
	if errors.Is(err, httpclient.ErrRequestBodyTooLarge) {
		return nil, nil, responsesWebSocketRequestError("Request body too large; compact the conversation before retrying.", "input", "request_too_large")
	}
	if err != nil {
		return nil, nil, invalidResponsesWebSocketRequest(fmt.Sprintf("failed to read response.create payload: %v", err), "")
	}

	genericRequest.JSONBody = frame.raw
	var warmupCredit *httpclient.BodyLease
	if mergeWarmup {
		warmupCredit = s.warmupLease
	}
	if err := frame.lease.Cover(warmupCredit, int64(len(body))); err != nil {
		return nil, nil, responsesBodyCapacityError()
	}
	if mergeWarmup {
		s.consumingWarmup = true
		s.previous = responseWebSocketStringField(payload, "previous_response_id")
	}

	return genericRequest, nil, nil
}

func (s *responsesWebSocketSession) mergeWarmup(continuation map[string]json.RawMessage, lease *httpclient.BodyLease, generate bool) (map[string]json.RawMessage, *httpclient.Error) {
	merged := maps.Clone(s.warmupPayload)
	for key, value := range continuation {
		if key != "input" && key != "previous_response_id" {
			merged[key] = value
		}
	}
	base, next := merged["input"], continuation["input"]
	var first, second responsesInputItems
	join := base != nil && next != nil
	size := len(base)
	if join {
		if !first.parse(base) || !second.parse(next) {
			return nil, invalidResponsesWebSocketRequest("input must be a string or an array", "input")
		}
		// Codex commonly consumes a warm-up with input: []. RawMessages are
		// immutable, so only a genuine append needs a second array buffer.
		switch {
		case len(second.raw) == 0 && base[0] == '[':
			join = false
		case len(first.raw) == 0 && next[0] == '[':
			join = false
			merged["input"], size = next, len(next)
		default:
			size = first.size() + second.size() + 2
			if len(first.raw) > 0 && len(second.raw) > 0 {
				size++
			}
		}
	} else if next != nil {
		merged["input"] = next
		size = len(next)
	}
	// Reject before allocating the joined array. Count overridden fields once
	// and use the two existing body leases as credit. The final wire size is
	// checked separately after encoding keys, separators and stream metadata.
	total := responsesWarmupBytes(merged) - len(merged["input"]) + size
	if total > httpclient.MaxRequestBodySize() {
		if !generate {
			return nil, responsesWebSocketRetentionLimitError()
		}
		return nil, responsesWebSocketRequestError("Request body too large; compact the conversation before retrying.", "input", "request_too_large")
	}
	if err := lease.Cover(s.warmupLease, int64(total)); err != nil {
		return nil, responsesBodyCapacityError()
	}
	if !join {
		return merged, nil
	}
	items := make([]byte, 1, size)
	items[0] = '['
	items = first.appendTo(items)
	if len(first.raw) > 0 && len(second.raw) > 0 {
		items = append(items, ',')
	}
	items = second.appendTo(items)
	merged["input"] = append(items, ']')
	return merged, nil
}

const responsesUserInputPrefix = `{"type":"message","role":"user","content":`

type responsesInputItems struct {
	raw  []byte
	text bool
}

// The create envelope already validated each RawMessage. Borrow array
// contents and wrap string inputs only when writing the joined array.
func (items *responsesInputItems) parse(input json.RawMessage) bool {
	switch input[0] {
	case '[':
		items.raw = bytes.TrimSpace(input[1 : len(input)-1])
	case '"':
		items.raw, items.text = input, true
	case 'n':
		// null contributes no items.
	default:
		return false
	}
	return true
}

func (items responsesInputItems) size() int {
	if items.text {
		return len(responsesUserInputPrefix) + len(items.raw) + 1
	}
	return len(items.raw)
}

func (items responsesInputItems) appendTo(dst []byte) []byte {
	if items.text {
		dst = append(dst, responsesUserInputPrefix...)
		dst = append(dst, items.raw...)
		return append(dst, '}')
	}
	return append(dst, items.raw...)
}

func responseWebSocketStringField(payload map[string]json.RawMessage, key string) string {
	var value string
	_ = json.Unmarshal(payload[key], &value)
	return value
}

func writeResponsesWebSocketWarmup(writer *responsesWebSocketWriter, warmup *responsesWebSocketWarmup, streamID string) error {
	if warmup == nil {
		return nil
	}

	createdAt := time.Now().Unix()
	response := gin.H{
		"id":         warmup.ID,
		"object":     "response",
		"created_at": createdAt,
		"model":      warmup.Model,
		"status":     "in_progress",
		"output":     []any{},
	}
	if warmup.PreviousResponseID != "" {
		response["previous_response_id"] = warmup.PreviousResponseID
	}

	if err := writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, gin.H{
		"type":            "response.created",
		"sequence_number": 0,
		"response":        response,
	})); err != nil {
		return err
	}
	if err := writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, gin.H{
		"type":            "response.in_progress",
		"sequence_number": 1,
		"response":        response,
	})); err != nil {
		return err
	}

	response["status"] = "completed"
	return writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, gin.H{
		"type":            "response.completed",
		"sequence_number": 2,
		"response":        response,
	}))
}

func responseWebSocketRequestHeaders(headers http.Header) http.Header {
	result := headers.Clone()
	for key := range result {
		canonical := http.CanonicalHeaderKey(key)
		if canonical == "Connection" || canonical == "Upgrade" || strings.HasPrefix(canonical, "Sec-Websocket-") {
			result.Del(key)
		}
	}
	result.Del(responses.IndependentRequestsHeader)
	result.Del(responses.MaxMessageBytesHeader)
	result.Del(responses.WebSocketProgressHeader)
	result.Del(responses.WebSocketConnectionHeader)
	result.Del("Content-Encoding")
	result.Del("Content-Length")
	result.Set("Content-Type", "application/json")

	return result
}

func writeResponsesWebSocketResult(
	ctx context.Context,
	writer *responsesWebSocketWriter,
	result orchestrator.ChatCompletionResult,
	transformError responsesWebSocketErrorFunc,
	streamID string,
	control *responsesWebSocketResponse,
) error {
	if result.ChatCompletionStream != nil {
		stream := result.ChatCompletionStream
		defer stream.Close()

		terminalSeen := false
		terminalTracker := orchestrator.NewStreamTerminalTracker(streamExpectedChoices(stream))
		for stream.Next() {
			if err := ctx.Err(); err != nil {
				if interrupted, writeErr := control.writeInterruption(ctx, writer, result, transformError); interrupted {
					return writeErr
				}
				if terminalSeen || errors.Is(err, context.Canceled) {
					return nil
				}
				return control.writeError(writer, transformResponsesWebSocketError(ctx, err, transformError))
			}
			event := stream.Current()
			if event == nil || len(event.Data) == 0 {
				continue
			}
			writing := false
			if err := writeStreamDelivery(ctx, stream, func() (bool, error) {
				writing = true
				completed, err := control.write(ctx, writer, event)
				if err != nil {
					return false, err
				}
				terminal := !terminalSeen && terminalTracker.Observe(event)
				if terminal {
					terminalSeen = true
				}
				return terminal && completed, nil
			}); err != nil {
				// A turn can expire while waiting for delivery admission. Once a
				// socket write starts, failure may instead mean a partial frame.
				expired := !writing && errors.Is(err, context.DeadlineExceeded)
				if expired || errors.Is(err, context.Canceled) {
					if interrupted, writeErr := control.writeInterruption(ctx, writer, result, transformError); interrupted {
						return writeErr
					}
				}
				if expired && terminalSeen {
					return nil
				}
				if expired || errors.Is(err, biz.ErrRequestInterrupted) {
					return control.writeError(writer, transformResponsesWebSocketError(ctx, err, transformError))
				}
				return err
			}
		}
		if interrupted, err := control.writeInterruption(ctx, writer, result, transformError); interrupted {
			return err
		}

		if err := stream.Err(); err != nil && !terminalSeen {
			return control.writeError(writer, transformResponsesWebSocketError(ctx, err, transformError))
		}

		return nil
	}

	if result.ChatCompletion != nil {
		var response json.RawMessage
		if !json.Valid(result.ChatCompletion.Body) {
			return control.writeError(writer, invalidResponsesWebSocketRequest("invalid Responses result", ""))
		}
		response = result.ChatCompletion.Body

		data, err := responses.MarshalWireJSON(gin.H{
			"type":            "response.completed",
			"sequence_number": 0,
			"response":        response,
		})
		if err != nil {
			return err
		}
		// 非流式结果也登记响应编号，以确认与完成事件交错到达的中断。
		if _, err := control.write(ctx, writer, &httpclient.StreamEvent{Data: data}); err != nil {
			return err
		}
		contexts.GetRequestClock(ctx).Wrote(true)
		return nil
	}

	return control.writeError(writer, invalidResponsesWebSocketRequest("Responses request returned no result", ""))
}

func transformResponsesWebSocketError(ctx context.Context, err error, transformError responsesWebSocketErrorFunc) *httpclient.Error {
	if errors.Is(err, shared.ErrResponsesContinuationUnavailable) && !errors.Is(err, httpclient.ErrRequestMayHaveExecuted) {
		if recovery, ok := errors.AsType[*httpclient.Error](err); ok {
			return recovery
		}
	}
	// Stream reads bypass the pipeline's upstream wrapper; local failures must
	// remain outside the provider message policy.
	if closeErr, ok := errors.AsType[*websocket.CloseError](err); ok && closeErr.Code == websocket.CloseInternalServerErr &&
		!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		err = pipeline.WrapUpstreamError(err)
	}
	err = orchestrator.ClassifyUpstreamTransportError(err)
	if transformError != nil {
		if transformed := transformError(ctx, err); transformed != nil {
			return transformed
		}
	}

	return &httpclient.Error{
		Method:     "",
		URL:        "",
		StatusCode: http.StatusInternalServerError,
		Status:     http.StatusText(http.StatusInternalServerError),
		Body:       []byte(`{"error":{"message":"internal server error","type":"server_error"}}`),
		Headers:    nil,
	}
}

func invalidResponsesWebSocketRequest(message, param string) *httpclient.Error {
	return responsesWebSocketRequestError(message, param, "invalid_request_error")
}

func responsesWebSocketRequestError(message, param, code string) *httpclient.Error {
	detail := gin.H{
		"message": message,
		"type":    "invalid_request_error",
		"code":    code,
	}
	if param != "" {
		detail["param"] = param
	}

	body, _ := json.Marshal(gin.H{"error": detail})
	return &httpclient.Error{
		Method:     "",
		URL:        "",
		StatusCode: http.StatusBadRequest,
		Status:     http.StatusText(http.StatusBadRequest),
		Body:       body,
		Headers:    nil,
	}
}

func responsesWebSocketQueueLimitError() *httpclient.Error {
	httpErr := responsesWebSocketRequestError(
		"This WebSocket connection has reached its pending response limit (64) or queued raw-frame byte limit (128 MiB). Wait for an active response to finish before sending more response.create events.",
		"",
		"websocket_queue_limit_reached",
	)
	httpErr.StatusCode = http.StatusTooManyRequests
	httpErr.Status = http.StatusText(http.StatusTooManyRequests)

	return httpErr
}

func writeResponsesWebSocketError(writer *responsesWebSocketWriter, httpErr *httpclient.Error, streamID string) error {
	return writeResponsesWebSocketFailure(writer, httpErr, streamID, false)
}

func writeResponsesWebSocketFailure(writer *responsesWebSocketWriter, httpErr *httpclient.Error, streamID string, blockReplay bool) error {
	status := http.StatusInternalServerError
	if httpErr != nil && httpErr.StatusCode != 0 {
		status = httpErr.StatusCode
	}

	detail := map[string]any{
		"message": http.StatusText(status),
		"type":    "server_error",
	}
	if httpErr != nil && len(httpErr.Body) > 0 {
		var envelope struct {
			Error map[string]any `json:"error"`
		}
		if err := json.Unmarshal(httpErr.Body, &envelope); err == nil && len(envelope.Error) > 0 {
			detail = envelope.Error
		}
	}

	event := gin.H{"type": "error", "status": status, "error": detail}
	if detail["code"] == "previous_response_not_found" {
		// Preserve the ambiguity, not the provider's private output or usage.
		_, response := detail["response"]
		_, usage := detail["usage"]
		delete(detail, "response")
		delete(detail, "usage")
		if blockReplay || response || usage {
			event["response"] = nil
		}
	}
	return writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, event))
}

func responsesWebSocketEvent(streamID string, event gin.H) gin.H {
	if streamID != "" {
		event["stream_id"] = streamID
	}

	return event
}

func writeResponsesWebSocketMessage(writer *responsesWebSocketWriter, messageType int, data []byte) error {
	if len(data) > responsesWebSocketEventLimit {
		return errResponsesMessageTooLarge
	}
	writer.mu.Lock()
	defer writer.mu.Unlock()

	if err := writer.conn.SetWriteDeadline(time.Now().Add(responsesWebSocketWriteTimeout)); err != nil {
		writer.observation.failed("write", err)
		return err
	}

	err := writer.conn.WriteMessage(messageType, data)
	writer.observation.failed("write", err)
	return err
}

func writeResponsesWebSocketJSON(writer *responsesWebSocketWriter, value any) error {
	data, err := responses.MarshalWireJSON(value)
	if err != nil {
		return err
	}

	return writeResponsesWebSocketMessage(writer, websocket.TextMessage, data)
}

func responsesBodyCapacityError() *httpclient.Error {
	return &httpclient.Error{StatusCode: http.StatusServiceUnavailable, Body: []byte(`{"error":{"code":"body_capacity_exhausted","message":"Gateway request body capacity is exhausted"}}`)}
}
