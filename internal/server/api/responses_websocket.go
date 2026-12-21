package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/lifecycle"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const (
	responseCreateWebSocketEventType   = "response.create"
	responsesWebSocketMaxMessageSize   = 128 << 20 // 128 MiB
	responsesWebSocketIdleTimeout      = 5 * time.Minute
	responsesWebSocketPingInterval     = responsesWebSocketIdleTimeout / 2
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
	requestTimeout time.Duration,
	process responsesWebSocketProcessFunc,
	transformError responsesWebSocketErrorFunc,
) {
	if !websocket.IsWebSocketUpgrade(c.Request) {
		JSONError(c, http.StatusBadRequest, errors.New("websocket upgrade required"))
		return
	}

	ctx, cancelSession := context.WithCancel(responses.WithTransportSession(shared.WithResponsesWebSocket(c.Request.Context())))
	defer cancelSession()
	if _, ok := shared.GetSessionID(ctx); !ok {
		ctx = shared.WithSessionID(ctx, "responses-ws-"+uuid.NewString())
	}
	c.Request = c.Request.WithContext(ctx)

	responseHeaders := c.Writer.Header().Clone()
	responseHeaders.Set(responses.IndependentRequestsHeader, "1")
	if c.Request.Header.Get(responses.WebSocketProgressHeader) == "1" {
		responseHeaders.Set(responses.WebSocketProgressHeader, "1")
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
	if manager := lifecycle.FromContext(ctx); manager != nil {
		// Upgraded sockets outlive http.Server.Shutdown. Wake the handler so
		// it can join active turns and retire every upstream lane.
		stop := context.AfterFunc(manager.Context(), func() {
			cancelSession()
			_ = conn.Close()
		})
		defer stop()
	}
	writer := &responsesWebSocketWriter{conn: conn}

	conn.SetReadLimit(responsesWebSocketMaxMessageSize)
	if err := conn.SetReadDeadline(time.Now().Add(responsesWebSocketIdleTimeout)); err != nil {
		log.Warn(ctx, "Failed to set Responses WebSocket read deadline", log.Cause(err))
		return
	}
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(responsesWebSocketIdleTimeout))
	})

	pingDone := make(chan struct{})
	defer close(pingDone)
	go runResponsesWebSocketPings(ctx, conn, pingDone)

	dispatcher := newResponsesWebSocketDispatcher(ctx, cancelSession, conn, writer, c.Request, requestTimeout, process, transformError)
	defer dispatcher.wait()
	for {
		messageType, reader, readErr := conn.NextReader()
		var message []byte
		var lease *httpclient.BodyLease
		if readErr == nil {
			lease, _ = httpclient.BodyBudgetFromContext(ctx).Admit(ctx, 0)
			message, readErr = io.ReadAll(lease.Reader(reader, 0))
		}
		if readErr != nil {
			lease.Release()
		}
		if errors.Is(readErr, httpclient.ErrBodyBudget) {
			if err := writeResponsesWebSocketError(writer, responsesBodyCapacityError(), ""); err != nil {
				return
			}
			continue
		}
		if readErr != nil {
			if !websocket.IsCloseError(readErr, websocket.CloseNormalClosure, websocket.CloseGoingAway) &&
				!errors.Is(readErr, io.EOF) && ctx.Err() == nil {
				log.Warn(ctx, "Failed to read Responses WebSocket message", log.Cause(readErr))
			}
			return
		}
		if err := conn.SetReadDeadline(time.Now().Add(responsesWebSocketIdleTimeout)); err != nil {
			lease.Release()
			log.Warn(ctx, "Failed to refresh Responses WebSocket read deadline", log.Cause(err))
			return
		}

		if messageType != websocket.TextMessage {
			lease.Release()
			if err := writeResponsesWebSocketError(writer, invalidResponsesWebSocketRequest("response.create must be sent as a text message", ""), ""); err != nil {
				return
			}
			continue
		}
		frame, envelopeErr := parseResponsesFrame(message)
		frame.lease = lease
		if envelopeErr == nil && frame.kind == "response.interrupt" {
			lease.Release()
			if err := dispatcher.handleInterrupt(message); err != nil {
				return
			}
			continue
		}
		streamID := frame.streamID
		if envelopeErr != nil {
			lease.Release()
			if err := writeResponsesWebSocketError(writer, envelopeErr, ""); err != nil {
				return
			}
			continue
		}

		lane, laneErr := dispatcher.lane(streamID)
		if laneErr != nil {
			lease.Release()
			if err := writeResponsesWebSocketError(writer, laneErr, streamID); err != nil {
				return
			}
			continue
		}
		if !dispatcher.reserve(len(message)) {
			lease.Release()
			if err := writeResponsesWebSocketError(writer, responsesWebSocketQueueLimitError(), streamID); err != nil {
				return
			}
			continue
		}

		dispatcher.dispatch(lane, frame)
	}
}

type responsesWebSocketWriter struct {
	conn responsesWebSocketMessageWriter
	mu   sync.Mutex
}

type responsesWebSocketMessageWriter interface {
	SetWriteDeadline(time.Time) error
	WriteMessage(int, []byte) error
}

type responsesWebSocketLane struct {
	session responsesWebSocketSession
	tail    <-chan struct{}
	owner   *shared.ResponsesLane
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
	responsesMu    sync.Mutex
	responses      map[string]*responsesWebSocketResponse
	lastResponse   map[string]string
	queueBudget    *shared.ResponsesBudget
	retainedBudget *shared.ResponsesBudget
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
		retainedBudget: shared.NewResponsesBudget(64 << 20),
	}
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
	lane := &responsesWebSocketLane{tail: ready}
	lane.owner = shared.NewResponsesLane("responses-lane-"+uuid.NewString(), d.retainedBudget)
	lane.session.budget = d.retainedBudget
	d.lanes[streamID] = lane
	if streamID != "" {
		d.namedStreams++
	}

	return lane, nil
}

func (d *responsesWebSocketDispatcher) dispatch(lane *responsesWebSocketLane, frame responsesFrame) {
	bodyRead := time.Now()
	previous := lane.tail
	done := make(chan struct{})
	lane.tail = done
	d.wg.Go(func() {
		// The next turn may need this turn's capacity as soon as it wakes.
		defer close(done)
		defer frame.lease.Release()
		defer func() { <-d.pending }()
		defer d.queueBudget.Replace(len(frame.raw), 0)
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Error(d.ctx, "Panic while processing Responses WebSocket request", log.Any("panic", recovered))
				d.closeOnce.Do(func() {
					d.cancel()
					_ = d.conn.Close()
				})
			}
		}()

		select {
		case <-previous:
		case <-d.ctx.Done():
			return
		}
		select {
		case d.active <- struct{}{}:
			defer func() { <-d.active }()
		case <-d.ctx.Done():
			return
		}

		if err := d.processMessage(lane, frame, bodyRead); err != nil {
			if !errors.Is(err, context.Canceled) && d.ctx.Err() == nil {
				log.Warn(d.ctx, "Failed to write Responses WebSocket result", log.Cause(err))
			}
			d.closeOnce.Do(func() {
				d.cancel()
				_ = d.conn.Close()
			})
		}
	})
}

func (d *responsesWebSocketDispatcher) processMessage(lane *responsesWebSocketLane, frame responsesFrame, bodyRead time.Time) error {
	streamID := frame.streamID
	request, warmup, requestErr := lane.session.prepareFrame(d.rawRequest, frame)
	defer lane.session.releaseConsumedWarmup()
	if requestErr != nil {
		return writeResponsesWebSocketError(d.writer, requestErr, streamID)
	}
	if warmup != nil {
		return writeResponsesWebSocketWarmup(d.writer, warmup, streamID)
	}

	requestCtx, clock := contexts.WithRequestClock(shared.WithResponsesLane(d.ctx, lane.owner), bodyRead)
	// 控制帧没有 stream_id，仅用于协商过的默认流，不传响应编号、正文或工具参数。
	if streamID == "" && d.rawRequest.Header.Get(responses.WebSocketProgressHeader) == "1" {
		clock.OnReasoningChange(func(active bool) {
			signal := httpclient.WebSocketReasoningSignal
			if !active {
				signal = httpclient.WebSocketReasoningReset
			}
			if err := d.conn.WriteControl(websocket.PongMessage, []byte(signal), time.Now().Add(responsesWebSocketPingWriteTimeout)); err != nil {
				log.Debug(d.ctx, "发送推理进度失败", log.Cause(err))
			}
		})
	}
	var cancel context.CancelFunc
	if d.requestTimeout > 0 {
		requestCtx, cancel = context.WithTimeout(requestCtx, d.requestTimeout)
	} else {
		requestCtx, cancel = context.WithCancel(requestCtx)
	}
	defer cancel()
	if request.RawRequest != nil {
		request.RawRequest = request.RawRequest.WithContext(requestCtx)
	}

	result, processErr := d.process(requestCtx, request)
	defer reportRequestTiming(requestCtx, clock, result.RequestID, processErr != nil)
	if processErr != nil {
		lane.owner.RetireLeases()
		httpErr := transformResponsesWebSocketError(requestCtx, processErr, d.transformError)
		return writeResponsesWebSocketError(d.writer, httpErr, streamID)
	}

	response := &responsesWebSocketResponse{dispatcher: d, streamID: streamID, cancel: cancel}
	defer response.finish()
	return writeResponsesWebSocketResult(requestCtx, d.writer, result, d.transformError, streamID, response)
}

func (d *responsesWebSocketDispatcher) wait() {
	d.cancel()
	d.wg.Wait()
	for _, lane := range d.lanes {
		lane.owner.Close()
		lane.session.releaseWarmup()
	}
}

func runResponsesWebSocketPings(ctx context.Context, conn *websocket.Conn, done <-chan struct{}) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Error(ctx, "Panic while sending Responses WebSocket pings", log.Any("panic", recovered))
		}
	}()

	ticker := time.NewTicker(responsesWebSocketPingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			deadline := time.Now().Add(responsesWebSocketPingWriteTimeout)
			if err := conn.WriteControl(websocket.PingMessage, nil, deadline); err != nil {
				return
			}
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
	warmupID      string
	warmupPayload map[string]json.RawMessage
	budget        *shared.ResponsesBudget
	warmupBytes   int
	warmupLease   *httpclient.BodyLease
}

type responsesWebSocketWarmup struct {
	ID                 string
	Model              string
	PreviousResponseID string
}

func (s *responsesWebSocketSession) prepareFrame(rawRequest *http.Request, frame responsesFrame) (*httpclient.Request, *responsesWebSocketWarmup, *httpclient.Error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(frame.raw, &payload); err != nil {
		return nil, nil, invalidResponsesWebSocketRequest("invalid response.create JSON payload", "")
	}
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

	previousResponseID := responseWebSocketStringField(payload, "previous_response_id")
	mergeWarmup := s.warmupID != "" && previousResponseID == s.warmupID
	var reserved int
	// Until the merged turn is admitted, its pre-existing warmup remains usable.
	defer func() {
		if reserved > 0 {
			s.budget.Replace(reserved, 0)
		}
	}()
	if mergeWarmup {
		size := responsesWarmupBytes(payload) + s.warmupBytes
		if size > 64<<20 || !s.budget.Replace(0, size) {
			return nil, nil, responsesWebSocketRetentionLimitError()
		}
		reserved = size
		if err := frame.lease.Cover(s.warmupLease, int64(size)); err != nil {
			return nil, nil, responsesBodyCapacityError()
		}
		var err error
		payload, err = mergeResponsesWebSocketWarmup(s.warmupPayload, payload)
		if err != nil {
			return nil, nil, invalidResponsesWebSocketRequest(err.Error(), "input")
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
		if extra := size - (s.warmupBytes + reserved); extra > 0 {
			if !s.budget.Replace(0, extra) {
				return nil, nil, responsesWebSocketRetentionLimitError()
			}
			reserved += extra
		}
		held, err := frame.lease.Retain(s.warmupLease, int64(size))
		if err != nil {
			return nil, nil, responsesBodyCapacityError()
		}
		s.budget.Replace(s.warmupBytes+reserved, size)
		reserved = 0
		s.warmupBytes = size
		s.warmupID = id
		s.warmupPayload = payload
		s.warmupLease = held

		return nil, &responsesWebSocketWarmup{
			ID:                 id,
			Model:              model,
			PreviousResponseID: responseWebSocketStringField(payload, "previous_response_id"),
		}, nil
	}

	payload["stream"] = json.RawMessage("true")

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, invalidResponsesWebSocketRequest("failed to encode response.create payload", "")
	}

	request := rawRequest.Clone(rawRequest.Context())
	request.Method = http.MethodPost
	request.Header = responseWebSocketRequestHeaders(rawRequest.Header)

	genericRequest, err := httpclient.NewJSONRequest(request, body)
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
		s.budget.Replace(s.warmupBytes, 0)
		s.warmupBytes, reserved = reserved, 0
		s.warmupID, s.warmupPayload = "", nil
	}

	return genericRequest, nil, nil
}

func mergeResponsesWebSocketWarmup(
	base map[string]json.RawMessage,
	continuation map[string]json.RawMessage,
) (map[string]json.RawMessage, error) {
	merged := maps.Clone(base)
	for key, value := range continuation {
		if key == "input" || key == "previous_response_id" {
			continue
		}
		merged[key] = value
	}

	baseInput, baseHasInput := base["input"]
	continuationInput, continuationHasInput := continuation["input"]
	switch {
	case baseHasInput && continuationHasInput:
		items, err := appendResponsesWebSocketInput(baseInput, continuationInput)
		if err != nil {
			return nil, err
		}
		merged["input"] = items
	case continuationHasInput:
		merged["input"] = continuationInput
	}

	if previous, ok := base["previous_response_id"]; ok {
		merged["previous_response_id"] = previous
	} else {
		delete(merged, "previous_response_id")
	}

	return merged, nil
}

func appendResponsesWebSocketInput(first, second json.RawMessage) (json.RawMessage, error) {
	firstItems, err := responsesWebSocketInputItems(first)
	if err != nil {
		return nil, err
	}
	secondItems, err := responsesWebSocketInputItems(second)
	if err != nil {
		return nil, err
	}

	items := append(firstItems, secondItems...)
	return json.Marshal(items)
}

func responsesWebSocketInputItems(input json.RawMessage) ([]json.RawMessage, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(input, &items); err == nil {
		return items, nil
	}

	var text string
	if err := json.Unmarshal(input, &text); err != nil {
		return nil, fmt.Errorf("input must be a string or an array")
	}

	item, err := json.Marshal(gin.H{
		"type":    "message",
		"role":    "user",
		"content": text,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to encode warmup input: %w", err)
	}

	return []json.RawMessage{item}, nil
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
	result.Del(responses.WebSocketProgressHeader)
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
			if interrupted, err := control.writeInterruption(ctx, writer, result, transformError); interrupted {
				return err
			}
			if err := ctx.Err(); err != nil {
				if terminalSeen || errors.Is(err, context.Canceled) {
					return nil
				}
				return writeResponsesWebSocketError(writer, transformResponsesWebSocketError(ctx, err, transformError), streamID)
			}
			event := stream.Current()
			if event == nil || len(event.Data) == 0 {
				continue
			}
			data, err := withResponsesWebSocketStreamID(event.Data, streamID)
			if err != nil {
				return err
			}
			eventType := gjson.GetBytes(event.Data, "type").String()
			status := gjson.GetBytes(event.Data, "response.status").String()
			if err := writeStreamDelivery(ctx, stream, func() (bool, error) {
				if err := control.write(ctx, writer, data); err != nil {
					return false, err
				}
				terminal := !terminalSeen && terminalTracker.Observe(event)
				if terminal {
					terminalSeen = true
				}
				return terminal && (event.Type == "response.completed" || eventType == "response.completed") &&
					(event.Type == "response.completed" || event.Type == "") &&
					(eventType == "response.completed" || eventType == "") &&
					(status == "completed" || status == ""), nil
			}); err != nil {
				if errors.Is(err, biz.ErrRequestInterrupted) {
					return writeResponsesWebSocketError(writer, transformResponsesWebSocketError(ctx, err, transformError), streamID)
				}
				return err
			}
		}
		if interrupted, err := control.writeInterruption(ctx, writer, result, transformError); interrupted {
			return err
		}

		if err := stream.Err(); err != nil && !terminalSeen {
			return writeResponsesWebSocketError(writer, transformResponsesWebSocketError(ctx, err, transformError), streamID)
		}

		return nil
	}

	if result.ChatCompletion != nil {
		var response json.RawMessage
		if !json.Valid(result.ChatCompletion.Body) {
			return writeResponsesWebSocketError(writer, invalidResponsesWebSocketRequest("invalid Responses result", ""), streamID)
		}
		response = result.ChatCompletion.Body

		data, err := json.Marshal(gin.H{
			"type":            "response.completed",
			"sequence_number": 0,
			"response":        response,
		})
		if err != nil {
			return err
		}
		// 非流式结果也登记响应编号，以确认与完成事件交错到达的中断。
		if err := control.write(ctx, writer, data); err != nil {
			return err
		}
		contexts.GetRequestClock(ctx).Wrote(true)
		return nil
	}

	return writeResponsesWebSocketError(writer, invalidResponsesWebSocketRequest("Responses request returned no result", ""), streamID)
}

func transformResponsesWebSocketError(ctx context.Context, err error, transformError responsesWebSocketErrorFunc) *httpclient.Error {
	if errors.Is(err, shared.ErrResponsesContinuationUnavailable) {
		if recovery, ok := errors.AsType[*httpclient.Error](err); ok {
			return recovery
		}
	}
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

	return writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, gin.H{
		"type":   "error",
		"status": status,
		"error":  detail,
	}))
}

func responsesWebSocketEvent(streamID string, event gin.H) gin.H {
	if streamID != "" {
		event["stream_id"] = streamID
	}

	return event
}

func writeResponsesWebSocketMessage(writer *responsesWebSocketWriter, messageType int, data []byte) error {
	writer.mu.Lock()
	defer writer.mu.Unlock()

	if err := writer.conn.SetWriteDeadline(time.Now().Add(responsesWebSocketWriteTimeout)); err != nil {
		return err
	}

	return writer.conn.WriteMessage(messageType, data)
}

func writeResponsesWebSocketJSON(writer *responsesWebSocketWriter, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}

	return writeResponsesWebSocketMessage(writer, websocket.TextMessage, data)
}

func withResponsesWebSocketStreamID(data []byte, streamID string) ([]byte, error) {
	if streamID == "" {
		return data, nil
	}

	var event map[string]json.RawMessage
	if err := json.Unmarshal(data, &event); err != nil {
		return nil, fmt.Errorf("failed to decode Responses WebSocket event: %w", err)
	}
	encodedStreamID, err := json.Marshal(streamID)
	if err != nil {
		return nil, err
	}
	event["stream_id"] = encodedStreamID

	return json.Marshal(event)
}

func responsesBodyCapacityError() *httpclient.Error {
	return &httpclient.Error{StatusCode: http.StatusServiceUnavailable, Body: []byte(`{"error":{"code":"body_capacity_exhausted","message":"Gateway request body capacity is exhausted"}}`)}
}
