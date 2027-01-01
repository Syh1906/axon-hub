package orchestrator

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/dumper"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/pkg/xcontext"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// ErrStreamIncomplete reports an upstream stream that ended without a terminal
// event and without an aggregated complete response. The same value is persisted
// on the request and delivered to the client, so both sides agree on the reason.
var ErrStreamIncomplete = errors.New("stream ended without terminal event or completed response")

type streamTerminalState string

const (
	streamTerminalNone       streamTerminalState = ""
	streamTerminalCompleted  streamTerminalState = "completed"
	streamTerminalFailed     streamTerminalState = "failed"
	streamTerminalIncomplete streamTerminalState = "incomplete"
	streamTerminalCanceled   streamTerminalState = "canceled"
)

// InboundPersistentStream wraps a stream and tracks all responses for final saving to database.
// It implements the streams.Stream interface and handles persistence in the Close method.
//
//nolint:containedctx // Checked.
type InboundPersistentStream struct {
	streamHistory

	ctx             context.Context
	stream          streams.Stream[*httpclient.StreamEvent]
	request         *ent.Request
	requestExec     *ent.RequestExecution
	requestService  *biz.RequestService
	transformer     transformer.Inbound
	perf            *biz.PerformanceRecord
	terminalState   streamTerminalState
	outcome         streamOutcome
	closed          bool
	closeMu         sync.Mutex
	stateMu         sync.Mutex
	closeDone       chan struct{}
	state           *PersistenceState
	terminalTracker *StreamTerminalTracker
	lifecycle       *streamLifecycle
}

var _ streams.Stream[*httpclient.StreamEvent] = (*InboundPersistentStream)(nil)

func NewInboundPersistentStream(
	ctx context.Context,
	stream streams.Stream[*httpclient.StreamEvent],
	request *ent.Request,
	requestExec *ent.RequestExecution,
	requestService *biz.RequestService,
	transformer transformer.Inbound,
	perf *biz.PerformanceRecord,
	state *PersistenceState,
) *InboundPersistentStream {
	s := &InboundPersistentStream{
		ctx:             ctx,
		stream:          stream,
		request:         request,
		requestExec:     requestExec,
		requestService:  requestService,
		transformer:     transformer,
		perf:            perf,
		streamHistory:   newStreamHistory(state, transformer),
		closed:          false,
		closeDone:       make(chan struct{}),
		state:           state,
		terminalTracker: state.streamTerminalTracker(request),
		lifecycle:       streamLifecycleFromContext(ctx),
	}

	return s
}

func (ts *InboundPersistentStream) aggregate(ctx context.Context) ([]byte, llm.ResponseMeta, error) {
	if ts.incremental != nil {
		return ts.incremental.Result()
	}
	return ts.transformer.AggregateStreamChunks(ctx, ts.responseChunks)
}

func (ts *InboundPersistentStream) Next() bool {
	return ts.stream.Next()
}

func (ts *InboundPersistentStream) ExpectedStreamChoices() int {
	return ts.terminalTracker.expectedChoices
}

func (ts *InboundPersistentStream) Current() *httpclient.StreamEvent {
	event := ts.stream.Current()
	if event != nil {
		ts.add(ts.ctx, event)
		ts.state.observeStreamTerminal(event)
		if ts.terminalState == streamTerminalNone {
			if event.CleanEOFCompletionEvidence {
				ts.state.CleanEOFCompletionEvidence = true
			}
			if ts.terminalTracker.Observe(event) {
				ts.stateMu.Lock()
				ts.terminalState = ts.terminalTracker.TerminalState()
				ts.terminalState = ts.finalTerminalState()
				ts.outcome.observeTerminalEvent(ts.terminalState, event)
				ts.stateMu.Unlock()
			}
		}
	}

	return event
}

// IsTerminalStreamEvent classifies one event with the default single-choice
// contract. Stream consumers use StreamTerminalTracker for multi-choice streams.
func IsTerminalStreamEvent(event *httpclient.StreamEvent) bool {
	return NewStreamTerminalTracker(1).Observe(event)
}

func isResponsesTerminalEvent(eventType string) bool {
	return eventType == "error" || isResponsesFinalEnvelope(eventType)
}

// A standalone error ends the stream but has no response object for billing.
func isResponsesFinalEnvelope(eventType string) bool {
	switch eventType {
	case "response.done", "response.completed", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		return true
	default:
		return false
	}
}

func classifyStreamTerminalEvent(event *httpclient.StreamEvent) streamTerminalState {
	if !IsTerminalStreamEvent(event) {
		return streamTerminalNone
	}
	return classifyAcceptedTerminalEvent(event)
}

func classifyAcceptedTerminalEvent(event *httpclient.StreamEvent) streamTerminalState {
	const responseStatusCanceledBritish = "cancelled" //nolint:misspell // OpenAI protocol spelling.

	eventType := event.Type
	jsonEventType := gjson.GetBytes(event.Data, "type").String()
	responseStatus := gjson.GetBytes(event.Data, "response.status").String()

	// Standalone errors can arrive before response.created and have no response status.
	if eventType == "error" || jsonEventType == "error" {
		return streamTerminalFailed
	}

	if eventType == "response.cancelled" || jsonEventType == "response.cancelled" ||
		eventType == "response.canceled" || jsonEventType == "response.canceled" ||
		responseStatus == responseStatusCanceledBritish || responseStatus == "canceled" {
		return streamTerminalCanceled
	}
	if eventType == "response.failed" || jsonEventType == "response.failed" || responseStatus == "failed" {
		return streamTerminalFailed
	}
	if eventType == "response.incomplete" || jsonEventType == "response.incomplete" || responseStatus == "incomplete" {
		return streamTerminalIncomplete
	}

	for _, choice := range gjson.GetBytes(event.Data, "choices").Array() {
		switch choice.Get("finish_reason").String() {
		case "error":
			return streamTerminalFailed
		case responseStatusCanceledBritish, "canceled":
			return streamTerminalCanceled
		}
	}
	return streamTerminalCompleted
}

// streamTerminalErrorMessage is called for a non-successful terminal event.
func streamTerminalErrorMessage(event *httpclient.StreamEvent, state streamTerminalState) string {
	for _, path := range []string{
		"response.error.message",
		"error.message",
		"response.incomplete_details.reason",
	} {
		if message := gjson.GetBytes(event.Data, path).String(); message != "" {
			return message
		}
	}

	// Compatible providers may use response.completed for abnormal outcomes.
	// Report the classified outcome rather than a misleading event type.
	return string(state)
}

func hasNonEmptyJSONStringField(data []byte, arrayPath, field string) bool {
	arr := gjson.GetBytes(data, arrayPath)
	if !arr.IsArray() {
		return false
	}

	completed := false
	arr.ForEach(func(_, item gjson.Result) bool {
		value := item.Get(field)
		completed = value.Type == gjson.String && value.String() != ""

		return !completed
	})

	return completed
}

func (ts *InboundPersistentStream) Err() error {
	if ts.lifecycle != nil && requestWasInterrupted(ts.ctx) {
		return biz.ErrRequestInterrupted
	}
	if ts.state.StreamTerminalError != nil {
		return ts.state.StreamTerminalError
	}
	return ts.stream.Err()
}

func (ts *InboundPersistentStream) Deliver(ctx context.Context, write func() (bool, error)) (deliveryErr error) {
	defer func() {
		if deliveryErr == nil {
			return
		}
		ts.stateMu.Lock()
		ts.outcome.observeDeliveryError(deliveryErr)
		ts.stateMu.Unlock()
	}()
	if ts.lifecycle != nil {
		terminal, err := deliverAndTrack(write, func(write func() (bool, error)) error {
			return ts.lifecycle.Deliver(ctx, write)
		})
		if err == nil && terminal {
			ts.AcknowledgeDelivery()
		}
		return err
	}
	if boundary, ok := ts.stream.(streams.DeliveryBoundary); ok {
		terminal, err := deliverAndTrack(write, func(write func() (bool, error)) error {
			return boundary.Deliver(ctx, write)
		})
		if err == nil && terminal {
			ts.AcknowledgeDelivery()
		}
		return err
	}
	terminal, err := write()
	if err == nil && terminal {
		ts.AcknowledgeDelivery()
	}
	return err
}

func deliverAndTrack(write func() (bool, error), deliver func(func() (bool, error)) error) (bool, error) {
	terminal := false
	err := deliver(func() (bool, error) {
		var writeErr error
		terminal, writeErr = write()
		return terminal, writeErr
	})
	return terminal, err
}

func (ts *InboundPersistentStream) AcknowledgeDelivery() {
	ts.stateMu.Lock()
	defer ts.stateMu.Unlock()
	if ts.lifecycle != nil {
		ts.lifecycle.AcknowledgeDelivery()
		if !ts.lifecycle.DeliveryAcknowledged() {
			return
		}
	}
	ts.outcome.observeDeliveryAcknowledgement()
	ts.state.DeliveryAcknowledged = true
}

func (ts *InboundPersistentStream) DeliveryAcknowledged() bool {
	if ts.lifecycle != nil {
		return ts.lifecycle.DeliveryAcknowledged()
	}

	return ts.state != nil && ts.state.DeliveryAcknowledged
}

func (ts *InboundPersistentStream) WaitForFinalization() {
	if ts.lifecycle != nil {
		ts.lifecycle.WaitForFinalization()
	}
}

func (ts *InboundPersistentStream) finalTerminalState() streamTerminalState {
	// Generic finish_reason/message_stop events can lose the provider's failure
	// or cancellation. Preserve that outcome even if the client disconnects
	// before the converted terminal event is consumed. A successful provider
	// outcome must not hide a downstream transformation failure.
	switch ts.state.OutboundStreamTerminal {
	case streamTerminalFailed, streamTerminalIncomplete, streamTerminalCanceled:
		return ts.state.OutboundStreamTerminal
	default:
		return ts.terminalState
	}
}

func (ts *InboundPersistentStream) Close() error {
	ts.closeMu.Lock()
	if ts.closed {
		done := ts.closeDone
		ts.closeMu.Unlock()
		<-done
		return nil
	}
	ts.closed = true
	ts.closeMu.Unlock()
	defer close(ts.closeDone)
	defer ts.releaseHistory()
	if !ts.state.publishesRequest() {
		// Losing speculative attempts still close their execution/accounting
		// stream, but may not replace the logical request's winning outcome.
		return ts.stream.Close()
	}

	// Capture the actual downstream cancellation before cleanup cancels the
	// execution context itself. Cleanup is not evidence of a client disconnect.
	deliveryCtx := ts.ctx
	if ts.lifecycle != nil {
		deliveryCtx = ts.lifecycle.downstream
	}
	ts.stateMu.Lock()
	if ts.lifecycle != nil {
		ts.outcome.observeDeliveryError(ts.lifecycle.DeliveryError())
	}
	ts.outcome.observeDeliveryError(deliveryCtx.Err())
	ts.stateMu.Unlock()

	// Drain the provider tail first. Closing the transformed chain also settles
	// health and session ownership, which need the final delivery decision below.
	if ts.lifecycle != nil {
		ts.lifecycle.Close()
	}

	ts.stateMu.Lock()
	defer ts.stateMu.Unlock()

	if ts.lifecycle != nil && ts.lifecycle.DeliveryAcknowledged() {
		ts.outcome.observeDeliveryAcknowledgement()
		ts.state.DeliveryAcknowledged = true
	}
	ctx := ts.ctx

	if requestWasInterrupted(ctx) && !ts.outcome.deliveryAcknowledged {
		ts.terminalState = streamTerminalCanceled
		ts.outcome.observeDeliveryError(biz.ErrRequestInterrupted)
		closeErr := ts.stream.Close()
		if ts.request != nil {
			persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
			defer cancel()
			if err := ts.requestService.UpdateRequestStatusFromError(persistCtx, ts.request, biz.ErrRequestInterrupted, adminInterruptFailure(), ts.responseChunks...); err != nil {
				log.Warn(ctx, "Failed to persist interrupted request", log.Cause(err))
			}
		}
		publishRequestFailed(context.WithoutCancel(ctx), ts.state, biz.ErrRequestInterrupted)
		return closeErr
	}

	streamErr := ts.Err()
	ctxErr := ctx.Err()
	ts.outcome.observeTransportError(streamErr)
	ts.outcome.observeContextError(ctxErr)
	ts.terminalState = ts.finalTerminalState()
	hasTerminal := ts.terminalState != streamTerminalNone

	// Without a terminal event, only a validated aggregate can prove completion.
	// Reuse the result for persistence.
	var responseBody []byte
	var meta llm.ResponseMeta
	var aggErr error
	if ts.count > 0 && !hasTerminal {
		responseBody, meta, aggErr = ts.aggregate(context.WithoutCancel(ctx))
		aggregatedCompleted := isCompletedAggregated(meta)
		if ts.request != nil && ts.request.Format == llm.APIFormatOpenAIChatCompletion.String() &&
			(streamErr != nil || ctxErr != nil) {
			if ts.state.CleanEOFCompletionEvidence {
				aggregatedCompleted = aggregatedCompleted && ts.terminalTracker.AllChoicesObserved()
			} else {
				aggregatedCompleted = aggregatedCompleted && ts.terminalTracker.AllChoicesFinished()
			}
		}
		if aggErr == nil && meta.ID != "" && len(responseBody) > 0 && aggregatedCompleted {
			log.Debug(ctx, "Stream has valid complete response without terminal event, treating as completed")
			if streamErr != nil || ctxErr != nil {
				ts.outcome.observeValidatedCompletion()
			} else {
				ts.outcome.observeAggregatedCompletion(true)
			}
		}
	}
	decision := ts.outcome.deliveryDecision()
	deliveryBlocked := ts.terminalState == streamTerminalCompleted && !ts.outcome.deliveryAcknowledged
	switch {
	case hasTerminal && ts.terminalState != streamTerminalCompleted:
		// A provider failure may arrive after the converted stop was written.
		decision.state = ts.terminalState
		if streamErr != nil && ts.outcome.terminalState != ts.terminalState {
			decision.cause = streamErr
		}
	case decision.state == streamTerminalCompleted && errors.Is(streamErr, ErrStreamIncomplete):
		// An acknowledged synthetic stop cannot complete a truncated source.
		decision = streamOutcomeDecision{state: streamTerminalIncomplete, cause: streamErr}
		hasTerminal = false
	}
	ts.terminalState = decision.state
	ts.state.StreamCompleted = ts.terminalState == streamTerminalCompleted
	closeErr := ts.stream.Close()
	log.Debug(ctx, "Closing persistent stream", log.Int("chunk_count", ts.count), log.String("terminal_state", string(ts.terminalState)))

	// Preserve structured provider failures, but record a failed terminal write
	// as a delivery error even if the provider completed successfully.
	switch {
	case hasTerminal && !deliveryBlocked:
		ts.persistResponseChunks(ctx)
	case ts.state.StreamCompleted:
		ts._persistResponse(context.WithoutCancel(ctx), responseBody, meta)
	case ts.request != nil:
		if err := ts.persistStreamFailure(context.WithoutCancel(ctx), decision.cause); err != nil {
			log.Warn(ctx, "Failed to update request status from error", log.Cause(err))
		}
	}

	if !ts.state.StreamCompleted {
		publishRequestFailed(context.WithoutCancel(ctx), ts.state, decision.cause)
	}
	return closeErr
}

func (ts *InboundPersistentStream) persistResponseChunks(ctx context.Context) {
	defer func() {
		if cause := recover(); cause != nil {
			log.Warn(ctx, "Failed to persist inbound response chunks", log.Any("cause", cause))
		}
	}()

	// Use context without cancellation to ensure persistence even if client canceled
	persistCtx := context.WithoutCancel(ctx)

	// Aggregate stream chunks first, then delegate to _persistResponse
	responseBody, meta, err := ts.aggregate(persistCtx)
	if err != nil {
		log.Warn(persistCtx, "Failed to aggregate chunks for main request", log.Cause(err))
		dumper.DumpStreamEvents(persistCtx, ts.responseChunks, "response_chunks.json")
	}

	ts._persistResponse(persistCtx, responseBody, meta)
}

// _persistResponse performs the actual persistence with pre-aggregated data.
// This avoids redundant aggregation when the data is already available.
func (ts *InboundPersistentStream) _persistResponse(ctx context.Context, responseBody []byte, meta llm.ResponseMeta) {
	if ts.request == nil {
		return
	}

	metrics := ts.perf.LatencyMetrics()

	status := ts.terminalState.requestStatus()
	err := ts.requestService.UpdateRequestFinalized(ctx, ts.request, status, meta.ID, responseBody, metrics, ts.responseChunks...)
	if err != nil {
		log.Warn(ctx, "Failed to update finalized request", log.Cause(err), log.Any("status", status))
	}
	if status == request.StatusCompleted {
		if turn := geminiTurnFrom(ctx); err == nil && turn != nil && ts.requestExec != nil {
			turn.remember(ts.requestExec.ChannelID, responseBody)
		}
		publishRequestCompleted(ctx, ts.state, meta.Usage, true, metrics)
	}
}

func (s streamTerminalState) requestStatus() request.Status {
	switch s {
	case streamTerminalFailed, streamTerminalIncomplete:
		return request.StatusFailed
	case streamTerminalCanceled:
		return request.StatusCanceled
	default:
		return request.StatusCompleted
	}
}

// PersistentInboundTransformer wraps an inbound transformer with enhanced capabilities.
type PersistentInboundTransformer struct {
	wrapped transformer.Inbound
	state   *PersistenceState
}

func (p *PersistentInboundTransformer) TransformError(ctx context.Context, rawErr error) *httpclient.Error {
	return p.wrapped.TransformError(ctx, rawErr)
}

func (p *PersistentInboundTransformer) TransformRequest(ctx context.Context, request *httpclient.Request) (*llm.Request, error) {
	start := time.Now()
	llmRequest, err := p.wrapped.TransformRequest(ctx, request)
	if p.state != nil {
		p.state.PhaseTiming.addInboundTransform(time.Since(start))
	}
	if err != nil {
		return nil, err
	}
	if shared.IsResponsesWebSocket(ctx) && llmRequest.APIFormat == llm.APIFormatOpenAIResponse {
		llmRequest.APIFormat = llm.APIFormatOpenAIResponseWebSocket
	}
	if c := p.state.ResponsesContinuation; c != nil && c.historyItems > 0 {
		responses.UseCurrentTurnEffort(llmRequest, c.historyItems)
	}

	llmRequest.RawRequest = request
	p.state.RawRequest = request
	p.state.LlmRequest = llmRequest
	p.state.OriginalRequestStream = llmRequest.Stream

	return llmRequest, nil
}

func (p *PersistentInboundTransformer) TransformResponse(ctx context.Context, response *llm.Response) (*httpclient.Response, error) {
	return p.wrapped.TransformResponse(ctx, response)
}

func (p *PersistentInboundTransformer) TransformStream(ctx context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*httpclient.StreamEvent], error) {
	channelStream, err := p.wrapped.TransformStream(ctx, stream)
	if err != nil {
		return nil, err
	}

	persistentStream := NewInboundPersistentStream(
		ctx,
		channelStream,
		p.state.Request,
		p.state.RequestExec,
		p.state.RequestService,
		p.wrapped,
		p.state.Perf,
		p.state,
	)

	return persistentStream, nil
}

func (p *PersistentInboundTransformer) AggregateStreamChunks(ctx context.Context, chunks []*httpclient.StreamEvent) ([]byte, llm.ResponseMeta, error) {
	return p.wrapped.AggregateStreamChunks(ctx, chunks)
}
