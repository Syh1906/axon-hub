package orchestrator

import (
	"context"
	"errors"
	"net"

	"github.com/gorilla/websocket"

	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type responsesHealthMiddleware struct{ pipeline.Middleware }

func withoutResponsesRecoveryPenalty(m pipeline.Middleware) pipeline.Middleware {
	return &responsesHealthMiddleware{Middleware: m}
}

func (m *responsesHealthMiddleware) OnOutboundRawError(ctx context.Context, err error) {
	if shared.IsResponsesRecoveryError(err) {
		if tracker, ok := m.Middleware.(*modelCircuitBreakerTracker); ok {
			tracker.releaseProbeLease()
		}
		return
	}
	m.Middleware.OnOutboundRawError(ctx, err)
}

type webSocketRouteFault struct {
	key        biz.ChannelModelKey
	generation uint64
	eligible   bool
}

func (f webSocketRouteFault) outcome(svc *biz.ChannelService, consumer biz.WebSocketHealthConsumer) biz.HealthGateOutcome {
	return svc.WebSocketRouteFailure(f.key, f.generation, f.eligible, consumer)
}

func routeModelKey(state *PersistenceState, channelID int) biz.ChannelModelKey {
	out := PersistentOutboundTransformer{state: state}
	model := out.GetCurrentModelID()
	if model == "" {
		model = state.OriginalModel
	}
	return biz.ChannelModelKey{ChannelID: channelID, ModelID: model}
}

func routeWebSocket(state *PersistenceState) *httpclient.WebSocketTimings {
	if state.ExecutionTransport == nil {
		return nil
	}
	timing := state.ExecutionTransport.trace.Snapshot()
	if timing.HTTPObserved {
		return nil
	}
	return timing.WebSocket
}

// Only a positively identified connection fault can spend grace. The replay
// barrier also accompanies ordinary model errors and is not a health signal.
func routeFault(ctx context.Context, state *PersistenceState, err error) webSocketRouteFault {
	if err == nil || currentWSProbe(ctx) != nil || healthGateClientCanceled(titleHealthContext(ctx, err)) {
		return webSocketRouteFault{}
	}
	return dispatchRouteFault(state, err)
}

func dispatchRouteFault(state *PersistenceState, err error) webSocketRouteFault {
	if err == nil {
		return webSocketRouteFault{}
	}
	ws := routeWebSocket(state)
	if ws == nil || isLocalAdmissionError(err) || invalidResponsesContinuation(err) {
		return webSocketRouteFault{}
	}
	generation := ws.Generation
	if ws.Connection == "unpooled" && state.ExecutionTransport.executionID > 0 {
		// A direct socket belongs to exactly one execution and never enters
		// the generation allocator. Use the high half of the ID space for it.
		generation = ^uint64(state.ExecutionTransport.executionID)
	}
	if generation == 0 {
		return webSocketRouteFault{}
	}
	status, err := tgUpstreamResult(err)
	timeout := errors.Is(err, pipeline.ErrStreamFirstEventTimeout) || errors.Is(err, pipeline.ErrNonStreamResponseTimeout) ||
		errors.Is(err, httpclient.ErrWebSocketHeartbeatTimeout)
	if !timeout && errors.Is(err, context.Canceled) {
		return webSocketRouteFault{}
	}
	var failure *httpclient.WebSocketFailure
	if state.RequestExec != nil {
		failure = state.RequestExec.Selection.WebSocketFailure()
	}
	closeErr, closed := errors.AsType[*websocket.CloseError](err)
	serverError := closed && closeErr.Code == websocket.CloseInternalServerErr ||
		failure != nil && failure.CloseCode == websocket.CloseInternalServerErr
	writeFailed := failure != nil && failure.Phase == "write_unknown" ||
		ws.Write != nil && ws.Write.Flushed < ws.Write.Submitted && errors.Is(err, httpclient.ErrRequestMayHaveExecuted)
	netErr, network := errors.AsType[net.Error](err)
	timeout = timeout || status == 0 && network && netErr.Timeout()
	// A response.failed event may become a synthetic 502, even for a
	// context-length error. Only the reader can attest a forwarded 1011.
	if !serverError && !writeFailed && !timeout && !closed && !isRetryableTransportError(err) {
		return webSocketRouteFault{}
	}
	return webSocketRouteFault{
		key:        routeModelKey(state, state.ExecutionTransport.channelID),
		generation: generation,
		eligible:   ws.Connection == "reused" && !serverError && (timeout || writeFailed),
	}
}
