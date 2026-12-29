package orchestrator

import (
	"context"
	"errors"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

func withModelCircuitBreaker(outbound *PersistentOutboundTransformer, modelCircuitBreaker *biz.ModelCircuitBreaker) pipeline.Middleware {
	return &modelCircuitBreakerTracker{
		outbound:            outbound,
		modelCircuitBreaker: modelCircuitBreaker,
	}
}

type modelCircuitBreakerTracker struct {
	pipeline.DummyMiddleware

	outbound            *PersistentOutboundTransformer
	modelCircuitBreaker *biz.ModelCircuitBreaker

	probeActive    bool
	probeChannelID int
	probeModelID   string
}

func (m *modelCircuitBreakerTracker) Name() string {
	return "model-circuit-breaker-tracker"
}

func (m *modelCircuitBreakerTracker) OnOutboundRawRequest(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
	if m.outbound == nil || m.outbound.state == nil ||
		m.outbound.state.RoutingPolicy.LoadBalancerStrategy != biz.LoadBalancerStrategyCircuitBreaker ||
		m.modelCircuitBreaker == nil {
		return request, nil
	}

	channel := m.outbound.GetCurrentChannel()
	modelID := m.outbound.GetRequestedModel()
	if channel == nil || modelID == "" {
		return request, nil
	}

	stats := m.modelCircuitBreaker.GetModelCircuitBreakerStats(ctx, channel.ID, modelID)
	if stats == nil || stats.State != biz.StateOpen {
		return request, nil
	}

	if !m.modelCircuitBreaker.TryBeginProbe(ctx, channel.ID, modelID) {
		log.Debug(ctx, "skipping candidate by circuit breaker: probe conditions not met or another probe in progress",
			log.Int("channel_id", channel.ID),
			log.String("model_id", modelID),
		)

		return nil, errSkipCandidateByCircuitBreaker
	}

	m.probeActive = true
	m.probeChannelID = channel.ID
	m.probeModelID = modelID

	return request, nil
}

func (m *modelCircuitBreakerTracker) OnOutboundLlmResponse(ctx context.Context, response *llm.Response) (*llm.Response, error) {
	if !m.shouldTrack() {
		return response, nil
	}
	if m.outbound.state.ResponseTerminalError != nil {
		m.OnOutboundRawError(ctx, m.outbound.state.ResponseTerminalError)
	} else if m.outbound.state.video != nil {
		// A successful video round can start another request without returning
		// a final response, so it must release its probe before nextRound.
		m.recordSuccess(ctx)
	}
	return response, nil
}

func (m *modelCircuitBreakerTracker) OnInboundRawResponse(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	if m.shouldTrack() {
		state := m.outbound.state
		if state.ResponseTerminalError == nil && state.video == nil && state.streamHealth == noHealthStream {
			m.recordSuccess(ctx)
		}
	}
	return response, nil
}

func (m *modelCircuitBreakerTracker) recordSuccess(ctx context.Context) {
	m.releaseProbeLease()
	channel := m.outbound.GetCurrentChannel()
	modelID := m.outbound.GetRequestedModel()
	if channel != nil && modelID != "" {
		m.modelCircuitBreaker.RecordSuccess(ctx, channel.ID, modelID)
	}
}

func (m *modelCircuitBreakerTracker) OnOutboundRawError(ctx context.Context, err error) {
	if isLocalAdmissionError(err) {
		m.releaseProbeLease()
		return
	}
	if !m.shouldTrack() {
		return
	}

	// Capture whether this attempt was an active probe BEFORE releasing the lease,
	// so RecordError can decide whether to apply exponential backoff.
	wasProbe := m.probeActive
	m.releaseProbeLease()

	fault := routeFault(ctx, m.outbound.state, err)
	if fault.generation != 0 {
		if fault.outcome(m.outbound.state.ChannelService, biz.WebSocketHealthBreaker) != biz.HealthGateOutcomeFailure {
			return
		}
	} else if errors.Is(err, context.Canceled) || invalidResponsesContinuation(err) {
		return
	}

	// Local skips never reached upstream — must not count as model errors.
	if errors.Is(err, errSkipCandidateByCircuitBreaker) || isChannelQueueError(err) || isChannelCooldownError(err) || biz.IsBudgetDenied(err) {
		return
	}

	channel := m.outbound.GetCurrentChannel()
	modelID := m.outbound.GetRequestedModel()
	if channel == nil || modelID == "" {
		return
	}
	m.modelCircuitBreaker.RecordError(ctx, channel.ID, modelID, wasProbe)
}

func (m *modelCircuitBreakerTracker) OnOutboundLlmStream(ctx context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*llm.Response], error) {
	if !m.shouldTrack() {
		return stream, nil
	}

	channelID := 0
	modelID := m.outbound.GetRequestedModel()
	if channel := m.outbound.GetCurrentChannel(); channel != nil {
		channelID = channel.ID
	}

	ws := routeWebSocket(m.outbound.state)
	return &probeReleasingStream{
		ctx:                 ctx,
		stream:              stream,
		state:               m.outbound.state,
		channelID:           channelID,
		modelID:             modelID,
		tracker:             m,
		webSocket:           ws != nil && ws.Connection != "",
		released:            false,
		modelCircuitBreaker: m.modelCircuitBreaker,
	}, nil
}

func (m *modelCircuitBreakerTracker) shouldTrack() bool {
	return m.outbound != nil &&
		m.outbound.state != nil &&
		m.outbound.state.RoutingPolicy.LoadBalancerStrategy == biz.LoadBalancerStrategyCircuitBreaker &&
		m.modelCircuitBreaker != nil
}

func (m *modelCircuitBreakerTracker) releaseProbeLease() {
	if m.outbound == nil || m.outbound.state == nil || m.modelCircuitBreaker == nil {
		return
	}

	if !m.probeActive {
		return
	}

	m.modelCircuitBreaker.EndProbe(m.probeChannelID, m.probeModelID)
	m.probeActive = false
}

//nolint:containedctx // Checked.
type probeReleasingStream struct {
	ctx       context.Context
	stream    streams.Stream[*llm.Response]
	state     *PersistenceState
	tracker   *modelCircuitBreakerTracker
	webSocket bool
	released  bool
	hasUsage  bool
	recorded  bool

	modelCircuitBreaker *biz.ModelCircuitBreaker
	channelID           int
	modelID             string
}

func (s *probeReleasingStream) Next() bool {
	return s.stream.Next()
}

func (s *probeReleasingStream) Current() *llm.Response {
	event := s.stream.Current()
	if event == nil {
		return nil
	}

	// A Responses stream can report usage before a later disconnect.
	if s.webSocket || s.modelCircuitBreaker == nil {
		return event
	}

	if !s.hasUsage {
		tokenCount := event.Usage.GetCompletionTokens()
		s.hasUsage = tokenCount != nil && *tokenCount > 0
	}
	s.recordAcceptedUsage()
	return event
}

func (s *probeReleasingStream) recordAcceptedUsage() {
	if s.hasUsage && !s.recorded && s.state.streamHealth != pendingHealthStream && s.channelID != 0 && s.modelID != "" {
		s.modelCircuitBreaker.RecordSuccess(s.ctx, s.channelID, s.modelID)
		s.recorded = true
	}
}

func (s *probeReleasingStream) Err() error {
	return s.stream.Err()
}

func (s *probeReleasingStream) Close() error {
	if s.released {
		return nil
	}
	s.released = true
	if s.state.streamHealth == pendingHealthStream {
		// Pre-read closes before notifying raw error middleware. The latter
		// owns the probe so an empty probe failure still advances backoff.
		return s.stream.Close()
	}
	if !s.webSocket {
		// Pre-read may have consumed the only usage chunk before acceptance.
		s.recordAcceptedUsage()
		s.tracker.releaseProbeLease()
		return s.stream.Close()
	}
	defer s.tracker.releaseProbeLease()
	closeErr := s.stream.Close()
	err := s.stream.Err()
	if err == nil {
		err = s.state.StreamTerminalError
	}
	if err == nil {
		err = closeErr
	}
	if err == nil && (s.state.StreamCompleted || s.state.OutboundStreamTerminal == streamTerminalCompleted) && s.channelID != 0 && s.modelID != "" {
		s.modelCircuitBreaker.RecordSuccess(s.ctx, s.channelID, s.modelID)
	} else if fault := routeFault(s.ctx, s.state, err); fault.generation != 0 &&
		fault.outcome(s.state.ChannelService, biz.WebSocketHealthBreaker) == biz.HealthGateOutcomeFailure {
		s.modelCircuitBreaker.RecordError(s.ctx, s.channelID, s.modelID, s.tracker.probeActive)
	}
	return closeErr
}
