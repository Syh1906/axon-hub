package orchestrator

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const errorMatchBodyLimit = 8 * 1024

type streamHealthPhase uint8

const (
	noHealthStream streamHealthPhase = iota
	pendingHealthStream
	acceptedHealthStream
)

// withPerformanceRecording creates a unified middleware that handles all performance tracking.
// It initializes metrics, tracks first token in streams, and records final metrics.
func withPerformanceRecording(outbound *PersistentOutboundTransformer) pipeline.Middleware {
	return &performanceRecording{
		outbound: outbound,
	}
}

// performanceRecording is a unified middleware that handles all performance tracking.
type performanceRecording struct {
	pipeline.DummyMiddleware

	outbound *PersistentOutboundTransformer
}

func (m *performanceRecording) Name() string {
	return "record-performance"
}

func (m *performanceRecording) OnInboundLlmRequest(ctx context.Context, request *llm.Request) (*llm.Request, error) {
	if m.outbound.state.Perf == nil {
		m.outbound.state.Perf = &biz.PerformanceRecord{}
	}

	if request.Stream != nil {
		m.outbound.state.Perf.Stream = *request.Stream
	} else {
		m.outbound.state.Perf.Stream = false
	}

	return request, nil
}

func (m *performanceRecording) OnOutboundRawRequest(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
	// Initialize performance metrics at the start of request
	channel := m.outbound.GetCurrentChannel()
	if channel == nil {
		return request, nil
	}

	// Preserve Stream flag from existing PerformanceRecord (set in OnInboundLlmRequest)
	var streamFlag bool
	if m.outbound.state.Perf != nil {
		streamFlag = m.outbound.state.Perf.Stream
	}

	// Create a new PerformanceRecord instance for each request.
	perf := biz.PerformanceRecord{}
	perf.StartTime = time.Now()
	perf.ChannelID = channel.ID
	perf.Success = false
	perf.RequestCompleted = false
	perf.Stream = streamFlag

	// Get the API key used for this request from context (set by TraceStickyKeyProvider).
	// OAuth channels authenticate from Credentials.OAuth and never pass through the
	// key provider, so they carry no context key. Identify them by the fixed OAuth
	// credential ref instead, which lets auto-disable and scheduled recovery treat an
	// OAuth channel as an ordinary one-credential channel.
	if apiKey, ok := contexts.GetChannelAPIKey(ctx); ok {
		perf.APIKey = apiKey
	} else if channel.Credentials.IsOAuth() {
		perf.APIKey = objects.OAuthCredentialRef
	}

	m.outbound.state.Perf = &perf
	m.outbound.state.streamHealth = noHealthStream
	request.OnFirstResponseByte = perf.MarkFirstByte

	log.Debug(ctx, "Started performance tracking",
		log.Int("channel_id", channel.ID),
		log.String("channel_name", channel.Name),
	)

	return request, nil
}

func (m *performanceRecording) OnOutboundRawResponse(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	return response, nil
}

func (m *performanceRecording) OnOutboundLlmResponse(ctx context.Context, response *llm.Response) (*llm.Response, error) {
	if m.outbound.state.Perf == nil {
		return response, nil
	}
	if hasMeaningfulStreamOutput(response) {
		m.outbound.state.attemptClock.FirstContent()
	}
	if m.outbound.state.ResponseTerminalError != nil {
		// A WS terminal aggregated into HTTP 200 bypasses the raw error middleware.
		if !shared.IsResponsesRecoveryError(m.outbound.state.ResponseTerminalError) {
			m.OnOutboundRawError(ctx, m.outbound.state.ResponseTerminalError)
		}
	} else {
		if response != nil && response.Usage != nil {
			if tokenCount := response.Usage.GetCompletionTokens(); tokenCount != nil && *tokenCount > 0 {
				m.outbound.state.Perf.CompletionTokens = *tokenCount
			}
		}

		// Video analysis can advance to another paid round without invoking
		// the final response middleware. Each round still owns its sample.
		m.outbound.state.Perf.MarkSuccess()
		if m.outbound.state.video != nil && currentWSProbe(ctx) == nil {
			m.outbound.state.ChannelService.AsyncRecordPerformance(ctx, m.outbound.state.Perf)
		}
	}

	return response, nil
}

func (m *performanceRecording) OnInboundRawResponse(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	state := m.outbound.state
	if state.streamHealth == pendingHealthStream {
		// Auto-aggregation validates the final body before closing its stream.
		state.streamHealth = acceptedHealthStream
	} else if state.streamHealth == noHealthStream && state.Perf != nil && state.Perf.Success && currentWSProbe(ctx) == nil {
		if state.video == nil {
			state.ChannelService.AsyncRecordPerformance(ctx, state.Perf)
		}
		state.ChannelService.WebSocketRouteSuccess(routeModelKey(state, state.Perf.ChannelID))
	}
	return response, nil
}

func (m *performanceRecording) OnInboundRawStream(_ context.Context, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
	state := m.outbound.state
	if state.Perf != nil && state.Perf.Stream {
		state.streamHealth = acceptedHealthStream
	}
	return stream, nil
}

func (m *performanceRecording) OnOutboundRawStream(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
	return stream, nil
}

func (m *performanceRecording) OnOutboundLlmStream(ctx context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*llm.Response], error) {
	m.outbound.state.streamHealth = pendingHealthStream
	return &recordPerformanceStream{
		stream: stream,
		state:  m.outbound.state,
		onClose: func() {
			state := m.outbound.state
			if state.Perf != nil && !state.Perf.Success && currentWSProbe(ctx) == nil {
				err := stream.Err()
				if err == nil {
					err = state.StreamTerminalError
				}
				if fault := routeFault(ctx, state, err); fault.generation != 0 {
					recordWebSocketPerformance(ctx, state, fault, err)
					return
				}
			}
			enqueueCompletedPerformance(ctx, state)
		},
	}, nil
}

func (m *performanceRecording) OnOutboundRawError(ctx context.Context, err error) {
	if isLocalAdmissionError(err) {
		return
	}
	// Record performance metrics for failed requests
	if m.outbound.state.Perf == nil {
		return
	}

	perf := m.outbound.state.Perf
	fault := routeFault(ctx, m.outbound.state, err)
	if fault.generation != 0 {
		recordWebSocketPerformance(ctx, m.outbound.state, fault, err)
		return
	}
	if errors.Is(err, context.Canceled) {
		perf.MarkCanceled()
	} else {
		errorCode := ExtractErrorCode(err)
		perf.MarkFailedWithMessage(errorCode, extractErrorMessageForMatching(err))
	}

	if currentWSProbe(ctx) == nil {
		m.outbound.state.ChannelService.AsyncRecordPerformance(ctx, perf)
	}
}

func recordWebSocketPerformance(ctx context.Context, state *PersistenceState, fault webSocketRouteFault, err error) {
	// Finish the attempt even when its fault is discounted. Otherwise the
	// credential-rule compensation path treats it as an unrecorded failure.
	if !state.Perf.RequestCompleted {
		state.Perf.MarkFailedWithMessage(ExtractErrorCode(err), extractErrorMessageForMatching(err))
	}
	if fault.outcome(state.ChannelService, biz.WebSocketHealthPerformance) == biz.HealthGateOutcomeFailure {
		state.ChannelService.AsyncRecordPerformance(ctx, state.Perf)
	}
}

// recordPerformanceStream records performance metrics for a stream of responses.
type recordPerformanceStream struct {
	stream  streams.Stream[*llm.Response]
	state   *PersistenceState
	onClose func()
	closed  bool

	firstTokenSet     bool
	reasoningStartSet bool
	reasoningEndSet   bool
}

func (s *recordPerformanceStream) Current() *llm.Response {
	event := s.stream.Current()
	if event == nil {
		return event
	}

	if !s.firstTokenSet && s.state.Perf != nil && hasMeaningfulStreamOutput(event) {
		if exec := s.state.RequestExec; exec != nil {
			s.state.attemptClock.ObserveNormalizedOutput(llm.APIFormat(exec.Format))
		}
		s.state.Perf.MarkFirstToken()
		s.state.attemptClock.FirstContent()
		s.firstTokenSet = true
	}

	if s.state.Perf != nil && len(event.Choices) > 0 {
		delta := event.Choices[0].Delta
		if delta != nil {
			if delta.ReasoningContent != nil && *delta.ReasoningContent != "" {
				if !s.reasoningStartSet {
					s.state.Perf.MarkReasoningStart()
					s.reasoningStartSet = true
				}
			} else if (delta.Content.Content != nil && *delta.Content.Content != "") || len(delta.Content.MultipleContent) > 0 || len(delta.ToolCalls) > 0 {
				if s.reasoningStartSet && !s.reasoningEndSet {
					s.state.Perf.MarkReasoningEnd()
					s.reasoningEndSet = true
				}
			}
		}
	}

	if tokenCount := event.Usage.GetCompletionTokens(); tokenCount != nil && *tokenCount > 0 {
		s.state.Perf.CompletionTokens = *tokenCount
	}

	return event
}

// hasMeaningfulStreamOutput reports whether a normalized stream event contains
// model output. Provider lifecycle events (for example Anthropic's
// message_start) may carry usage snapshots but do not count as the first token.
func hasMeaningfulStreamOutput(event *llm.Response) bool {
	if event == nil {
		return false
	}

	for _, choice := range event.Choices {
		delta := choice.Delta
		if delta == nil {
			delta = choice.Message
		}
		if delta == nil {
			continue
		}

		if delta.Content.Content != nil && *delta.Content.Content != "" ||
			slices.ContainsFunc(delta.Content.MultipleContent, func(part llm.MessageContentPart) bool {
				return part.Type != "text" || part.Text != nil && *part.Text != ""
			}) ||
			slices.ContainsFunc(delta.ToolCalls, func(call llm.ToolCall) bool {
				return call.Function.Arguments != "" || call.ResponseCustomToolCall != nil && call.ResponseCustomToolCall.Input != ""
			}) ||
			delta.ReasoningContent != nil && *delta.ReasoningContent != "" ||
			delta.Reasoning != nil && *delta.Reasoning != "" ||
			slices.ContainsFunc(delta.ReasoningItems, func(item llm.ReasoningItem) bool { return item.Content != "" }) ||
			len(delta.InlineToolResults) > 0 ||
			delta.Audio != nil && (delta.Audio.Data != "" || delta.Audio.Transcript != "") ||
			delta.Refusal != "" {
			return true
		}
	}

	return false
}

func (s *recordPerformanceStream) Next() bool {
	return s.stream.Next()
}

func (s *recordPerformanceStream) Close() error {
	if s.closed {
		return nil
	}

	s.closed = true
	if s.onClose != nil {
		s.onClose()
	}

	return s.stream.Close()
}

// enqueueCompletedPerformance submits a completed stream only after its normalized
// events have been consumed, so final usage is visible to the metrics worker.
func enqueueCompletedPerformance(ctx context.Context, state *PersistenceState) {
	if currentWSProbe(ctx) != nil || state == nil || state.Perf == nil || !state.Perf.RequestCompleted || state.ChannelService == nil {
		return
	}

	// Pre-read closes the chain before reporting ErrEmptyResponse. In that
	// interval a completed provider envelope is not yet a successful sample.
	if state.streamHealth == pendingHealthStream {
		return
	}
	if state.Perf.Success && state.StreamTerminalError == nil &&
		(state.StreamCompleted || state.OutboundStreamTerminal == streamTerminalCompleted) {
		state.ChannelService.WebSocketRouteSuccess(routeModelKey(state, state.Perf.ChannelID))
	}
	state.ChannelService.AsyncRecordPerformance(ctx, state.Perf)
}

func (s *recordPerformanceStream) Err() error {
	return s.stream.Err()
}

// ExtractErrorCode extracts HTTP error code from error.
func ExtractErrorCode(err error) int {
	// Check if error is an HTTP error
	httpErr := &httpclient.Error{}
	if errors.As(err, &httpErr) {
		code := httpErr.StatusCode
		return code
	}

	// Default to 500
	return 500
}

func extractErrorMessageForMatching(err error) string {
	message := ExtractErrorMessage(err)
	httpErr := &httpclient.Error{}
	if !errors.As(err, &httpErr) || len(httpErr.Body) == 0 {
		return message
	}

	body := httpErr.Body
	if len(body) > errorMatchBodyLimit {
		body = body[:errorMatchBodyLimit]
	}

	return message + "\n" + string(body)
}

type NoopPerformanceRecording struct {
	pipeline.DummyMiddleware
}

func (m *NoopPerformanceRecording) Name() string {
	return "noop-performance"
}
