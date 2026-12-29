package orchestrator

import (
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

func wsHealthAttempt(service *biz.ChannelService, candidate *ChannelModelsCandidate, generation uint64, connection string) *PersistentOutboundTransformer {
	trace := new(httpclient.TransportTrace)
	trace.RecordWebSocket(httpclient.WebSocketTimings{Connection: connection, Generation: generation})
	return &PersistentOutboundTransformer{state: &PersistenceState{
		ChannelService: service, CurrentCandidate: candidate, OriginalModel: "alias",
		ExecutionTransport: &executionTransport{channelID: candidate.Channel.ID, trace: trace},
		RoutingPolicy:      EffectiveRoutingPolicy{LoadBalancerStrategy: biz.LoadBalancerStrategyCircuitBreaker},
	}}
}

func TestWebSocketRouteHealthBreakerAndTidegate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		svc := new(biz.ChannelService)
		candidate := healthGateSelectorCandidate(42, 0, "upstream")
		breaker := biz.NewModelCircuitBreaker()
		gate := &tgCircuit{threshold: 5, window: time.Minute, pause: time.Minute}
		timeout := errors.Join(httpclient.ErrRequestMayHaveExecuted, pipeline.ErrStreamFirstEventTimeout)
		fail := func(generation uint64, err error, want int, state biz.CircuitBreakerState) {
			t.Helper()
			out := wsHealthAttempt(svc, candidate, generation, "reused")
			tracker := withModelCircuitBreaker(out, breaker)
			_, requestErr := tracker.OnOutboundRawRequest(ctx, &httpclient.Request{})
			require.NoError(t, requestErr)
			primary := &tgOutbound{PersistentOutboundTransformer: out, gate: gate, ticket: gate.enter(ctx), active: true, onPrimary: true}
			tracker.OnOutboundRawError(ctx, err)
			primary.FinishDispatchAttempt(err)
			primary.finishPreviousPrimary(ctx)
			stats := breaker.GetModelCircuitBreakerStats(ctx, 42, "alias")
			require.Equal(t, want, stats.ConsecutiveFailures)
			require.Equal(t, state, stats.State)
		}
		fail(1, timeout, 0, biz.StateClosed)
		time.Sleep(4 * time.Minute)
		fail(2, timeout, 1, biz.StateClosed)
		fail(1, timeout, 1, biz.StateClosed)
		fail(2, timeout, 1, biz.StateClosed)
		fail(3, httpclient.ErrWebSocketHeartbeatTimeout, 2, biz.StateClosed)
		fail(4, timeout, 3, biz.StateHalfOpen)
		fail(5, timeout, 4, biz.StateHalfOpen)
		require.Equal(t, tgNormal, gate.enter(ctx).phase)
		fail(6, timeout, 5, biz.StateOpen)
		require.Equal(t, tgBypass, gate.enter(ctx).phase)
		time.Sleep(biz.DefaultModelCircuitBreakerPolicy().ProbeInterval + time.Second)
		fail(6, timeout, 5, biz.StateOpen)
		require.True(t, breaker.TryBeginProbe(ctx, 42, "alias"), "duplicate must release the probe without extending backoff")
		breaker.EndProbe(42, "alias")
		require.Equal(t, tgProbe, gate.enter(ctx).phase)
	})
}

func TestWebSocketRouteHealthScopesAndNeutralAttempts(t *testing.T) {
	svc := new(biz.ChannelService)
	breaker := biz.NewModelCircuitBreaker()
	fail := func(channel int, model string, generation uint64, cause error) {
		out := wsHealthAttempt(svc, healthGateSelectorCandidate(channel, 0, model), generation, "reused")
		withModelCircuitBreaker(out, breaker).OnOutboundRawError(t.Context(), cause)
	}
	timeout := pipeline.ErrStreamFirstEventTimeout
	fail(7, "alpha", 1, timeout)
	fail(7, "beta", 2, timeout)
	fail(8, "alpha", 3, timeout)
	require.Zero(t, breaker.GetModelCircuitBreakerStats(t.Context(), 7, "alias").ConsecutiveFailures)
	require.Zero(t, breaker.GetModelCircuitBreakerStats(t.Context(), 8, "alias").ConsecutiveFailures)
	fail(7, "alpha", 4, errors.Join(httpclient.ErrRequestNotSent, httpclient.ErrWebSocketMessageTooLarge))
	fail(7, "alpha", 5, errors.Join(httpclient.ErrRequestNotSent, httpclient.ErrHTTPUploadBudget))
	fail(7, "alpha", 6, timeout)
	require.Equal(t, 1, breaker.GetModelCircuitBreakerStats(t.Context(), 7, "alias").ConsecutiveFailures)
}

func TestWebSocketRouteHealthFirstFailureEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, connection string
		err              error
		write            bool
		want             int
	}{
		{"fresh timeout", "new", pipeline.ErrStreamFirstEventTimeout, false, 1},
		{"old write failed", "reused", errors.Join(httpclient.ErrRequestMayHaveExecuted, io.ErrClosedPipe), true, 0},
		{"close 1011 during write", "reused", errors.Join(httpclient.ErrRequestMayHaveExecuted, &websocket.CloseError{Code: 1011}), true, 1},
		{"forwarded close", "reused", &httpclient.Error{StatusCode: 502, Body: []byte(`{"error":{"code":"upstream_websocket_closed_1011"}}`)}, false, 1},
		{"replay barrier alone", "reused", httpclient.ErrRequestMayHaveExecuted, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := new(biz.ChannelService)
			candidate := healthGateSelectorCandidate(7, 0, "upstream")
			out := wsHealthAttempt(svc, candidate, 1, tc.connection)
			if tc.name == "forwarded close" {
				selection := new(objects.RequestExecutionSelection)
				selection.ObserveWebSocketFailure()(&httpclient.WebSocketFailure{Status: 502, CloseCode: websocket.CloseInternalServerErr, Reason: "connection_closed"})
				out.state.RequestExec = &ent.RequestExecution{Selection: selection}
			}
			if tc.write {
				out.state.ExecutionTransport.trace.RecordWebSocket(httpclient.WebSocketTimings{Connection: tc.connection, Generation: 1, Write: &httpclient.WebSocketWriteTiming{Submitted: 100}})
			}
			breaker := biz.NewModelCircuitBreaker()
			withModelCircuitBreaker(out, breaker).OnOutboundRawError(t.Context(), tc.err)
			require.Equal(t, tc.want, breaker.GetModelCircuitBreakerStats(t.Context(), 7, "alias").ConsecutiveFailures)
			if tc.err != httpclient.ErrRequestMayHaveExecuted {
				second := wsHealthAttempt(svc, candidate, 2, "reused")
				withModelCircuitBreaker(second, breaker).OnOutboundRawError(t.Context(), pipeline.ErrNonStreamResponseTimeout)
				require.Equal(t, tc.want+1, breaker.GetModelCircuitBreakerStats(t.Context(), 7, "alias").ConsecutiveFailures)
			}
		})
	}
}

func TestWebSocketRouteHealthBusinessErrorsKeepNativeVerdicts(t *testing.T) {
	ctx := t.Context()
	svc := new(biz.ChannelService)
	candidate := healthGateSelectorCandidate(42, 0, "upstream")
	out := wsHealthAttempt(svc, candidate, 1, "reused")
	breaker := biz.NewModelCircuitBreaker()
	tracker := withModelCircuitBreaker(out, breaker)
	gate := &tgCircuit{threshold: 1, window: time.Minute, pause: time.Minute}
	notify := func(err error) {
		tracker.OnOutboundRawError(ctx, err)
		primary := &tgOutbound{PersistentOutboundTransformer: out, gate: gate, ticket: gate.enter(ctx), active: true, onPrimary: true}
		primary.FinishDispatchAttempt(err)
		primary.finishPreviousPrimary(ctx)
	}
	terminal := streamTerminalError(&httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"context_length_exceeded"}}}`)})
	require.Equal(t, 502, ExtractStatusCodeFromError(terminal))
	notify(errors.Join(httpclient.ErrRequestMayHaveExecuted, terminal))
	require.Equal(t, tgNormal, gate.enter(ctx).phase, "context length is not a Tidegate outage")
	notify(&httpclient.Error{StatusCode: 503})
	require.Equal(t, tgBypass, gate.enter(ctx).phase, "a real business 503 keeps its own verdict on the same generation")
	require.Equal(t, 2, breaker.GetModelCircuitBreakerStats(ctx, 42, "alias").ConsecutiveFailures)
	next := wsHealthAttempt(svc, candidate, 2, "reused")
	withModelCircuitBreaker(next, breaker).OnOutboundRawError(ctx, pipeline.ErrStreamFirstEventTimeout)
	require.Equal(t, 2, breaker.GetModelCircuitBreakerStats(ctx, 42, "alias").ConsecutiveFailures, "business failures must not consume physical grace")
}

func TestWebSocketRouteHealthEmptyResponseDoesNotRestoreGrace(t *testing.T) {
	ctx, client, state := newUpstreamModelPersistenceTest(t)
	svc := biz.NewChannelServiceForTest(client)
	t.Cleanup(svc.Stop)
	id := state.Request.ChannelID
	candidate := healthGateSelectorCandidate(id, 0, "upstream")
	svc.SetEnabledChannelsForTest([]*biz.Channel{candidate.Channel})
	breaker := biz.NewModelCircuitBreaker()
	fail := func(generation uint64) {
		out := wsHealthAttempt(svc, candidate, generation, "reused")
		withModelCircuitBreaker(out, breaker).OnOutboundRawError(ctx, pipeline.ErrStreamFirstEventTimeout)
	}
	fail(1)
	out := wsHealthAttempt(svc, candidate, 2, "new")
	perf := withoutResponsesRecoveryPenalty(withPerformanceRecording(out))
	_, err := perf.OnOutboundRawRequest(ctx, &httpclient.Request{})
	require.NoError(t, err)
	_, err = perf.OnOutboundLlmResponse(ctx, &llm.Response{})
	require.NoError(t, err)
	perf.OnOutboundRawError(ctx, pipeline.ErrEmptyResponse)
	fail(3)
	require.Equal(t, 1, breaker.GetModelCircuitBreakerStats(ctx, id, "alias").ConsecutiveFailures)
}

type wsInterruptedResponseStream struct {
	streams.Stream[*llm.Response]
	cause error
}

func (s wsInterruptedResponseStream) Err() error { return s.cause }

func TestWebSocketRouteHealthBreakerRejectsPartialSuccess(t *testing.T) {
	ctx := t.Context()
	svc := new(biz.ChannelService)
	breaker := biz.NewModelCircuitBreaker()
	candidate := healthGateSelectorCandidate(17, 0, "upstream")
	fail := func(generation uint64) {
		t.Helper()
		out := wsHealthAttempt(svc, candidate, generation, "reused")
		tracker := withModelCircuitBreaker(out, breaker)
		err := errors.Join(httpclient.ErrRequestMayHaveExecuted, &websocket.CloseError{Code: websocket.CloseInternalServerErr})
		source := wsInterruptedResponseStream{streams.SliceStream([]*llm.Response{{Usage: &llm.Usage{CompletionTokens: 2}}}), err}
		stream, wrapErr := tracker.OnOutboundLlmStream(ctx, source)
		require.NoError(t, wrapErr)
		require.True(t, stream.Next())
		stream.Current()
		require.NoError(t, stream.Close())
		tracker.OnOutboundRawError(ctx, err)
	}
	fail(1)
	fail(2)
	require.Equal(t, 2, breaker.GetModelCircuitBreakerStats(ctx, 17, "alias").ConsecutiveFailures)
	out := wsHealthAttempt(svc, candidate, 3, "new")
	stream, err := withModelCircuitBreaker(out, breaker).OnOutboundLlmStream(ctx, streams.SliceStream([]*llm.Response{}))
	require.NoError(t, err)
	out.state.StreamCompleted = true
	require.NoError(t, stream.Close())
	require.Zero(t, breaker.GetModelCircuitBreakerStats(ctx, 17, "alias").ConsecutiveFailures)
}

func TestWebSocketRouteHealthCommittedStreamAndPerformance(t *testing.T) {
	ctx, client, state := newUpstreamModelPersistenceTest(t)
	svc := biz.NewChannelServiceForTest(client)
	t.Cleanup(svc.Stop)
	id := state.Request.ChannelID
	candidate := healthGateSelectorCandidate(id, 0, "upstream")
	svc.SetEnabledChannelsForTest([]*biz.Channel{candidate.Channel})
	now := time.Unix(1000, 0)
	gate := biz.NewHealthGate(func() time.Time { return now })
	policy := biz.DefaultHealthGatePolicy()
	policy.FailureThreshold = 2
	cfg := healthGateResolver(biz.ResolveHealthGateConfig(policy, candidate.Channel))
	key := biz.HealthGateKey{ChannelID: id, ActualModel: "upstream"}
	fail := func(generation uint64, cause error, committed bool, want biz.HealthGateOutcome) {
		t.Helper()
		out := wsHealthAttempt(svc, candidate, generation, "reused")
		out.state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyHealthGated
		tracker := withHealthGate(out, gate, policy)
		performance := withPerformanceRecording(out)
		raw, err := performance.OnOutboundRawRequest(ctx, &httpclient.Request{})
		require.NoError(t, err)
		_, err = tracker.OnOutboundRawRequest(ctx, raw)
		require.NoError(t, err)
		if committed {
			response := &llm.Response{Choices: []llm.Choice{{Delta: &llm.Message{Content: llm.MessageContent{Content: new("partial")}}}}, Usage: &llm.Usage{CompletionTokens: 1}}
			source := wsInterruptedResponseStream{streams.SliceStream([]*llm.Response{response}), cause}
			stream, err := tracker.OnOutboundLlmStream(ctx, source)
			require.NoError(t, err)
			stream, err = performance.OnOutboundLlmStream(ctx, stream)
			require.NoError(t, err)
			require.NoError(t, tracker.finalize(ctx, nil, true))
			require.True(t, stream.Next())
			stream.Current()
			require.False(t, stream.Next())
			require.ErrorIs(t, stream.Err(), cause)
			require.NoError(t, stream.Close())
		} else {
			tracker.OnOutboundRawError(ctx, cause)
			performance.OnOutboundRawError(ctx, cause)
			final := tracker.finalize(ctx, cause, false)
			if tracker.lastResort {
				require.Equal(t, 503, ExtractStatusCodeFromError(final))
			} else {
				require.ErrorIs(t, final, cause)
			}
		}
		require.Equal(t, want, tracker.lastOutcome)
		require.True(t, out.state.Perf.RequestCompleted, "credential-rule compensation must not re-count discounted faults")
		require.False(t, out.state.Perf.Success)
	}
	// A failed terminal after partial output remains unstable, and a business
	// failure on the same socket must not suppress the next performance sample.
	terminal := &llm.ResponseError{StatusCode: 502, Detail: llm.ErrorDetail{Code: "context_length_exceeded"}}
	out := wsHealthAttempt(svc, candidate, 7, "reused")
	out.state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyHealthGated
	tracker := withHealthGate(out, gate, policy)
	_, err := tracker.OnOutboundRawRequest(ctx, &httpclient.Request{})
	require.NoError(t, err)
	stream, err := tracker.OnOutboundLlmStream(ctx, streams.SliceStream([]*llm.Response{{Choices: []llm.Choice{{Delta: &llm.Message{Content: llm.MessageContent{Content: new("partial")}}}}}}))
	require.NoError(t, err)
	require.NoError(t, tracker.finalize(ctx, nil, true))
	require.True(t, stream.Next())
	stream.Current()
	out.state.StreamTerminalError = terminal
	require.NoError(t, stream.Close())
	require.Equal(t, biz.HealthGateOutcomeUnstable, tracker.lastOutcome)
	performance := withPerformanceRecording(out)
	for _, businessErr := range []error{terminal, &httpclient.Error{StatusCode: 503}} {
		_, err := performance.OnOutboundRawRequest(ctx, &httpclient.Request{})
		require.NoError(t, err)
		performance.OnOutboundRawError(ctx, businessErr)
	}
	fail(1, pipeline.ErrStreamFirstEventTimeout, false, biz.HealthGateOutcomeUnstable)
	now = now.Add(240 * time.Second)
	fail(2, httpclient.ErrWebSocketHeartbeatTimeout, true, biz.HealthGateOutcomeFailure)
	fail(2, httpclient.ErrWebSocketHeartbeatTimeout, false, biz.HealthGateOutcomeNeutral)
	require.Equal(t, 1, healthGateSnapshot(t, gate, id, cfg)[0].ConsecutiveFailures)
	fail(3, &websocket.CloseError{Code: websocket.CloseInternalServerErr}, true, biz.HealthGateOutcomeFailure)
	require.Equal(t, biz.HealthGateStateOpen, healthGateInspect(t, gate, key, cfg).State)
	candidate.healthGate = &healthGateCandidateInfo{lastResort: true}
	fail(3, &websocket.CloseError{Code: websocket.CloseInternalServerErr}, false, biz.HealthGateOutcomeNeutral)
	require.False(t, healthGateInspect(t, gate, key, cfg).ProbeBusy)

	// The performance subscriber runs for adaptive routing too. Switching
	// strategies alone does not recreate grace; only a completed request does.
	adaptive := wsHealthAttempt(svc, candidate, 4, "reused")
	adaptive.state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyAdaptive
	perf := withPerformanceRecording(adaptive)
	_, err = perf.OnOutboundRawRequest(ctx, &httpclient.Request{})
	require.NoError(t, err)
	perf.OnOutboundRawError(ctx, pipeline.ErrStreamFirstEventTimeout)
	require.True(t, adaptive.state.Perf.RequestCompleted)
	adaptive = wsHealthAttempt(svc, candidate, 6, "new")
	adaptive.state.RoutingPolicy.LoadBalancerStrategy = biz.LoadBalancerStrategyAdaptive
	perf = withPerformanceRecording(adaptive)
	_, err = perf.OnOutboundRawRequest(ctx, &httpclient.Request{})
	require.NoError(t, err)
	_, err = perf.OnOutboundLlmResponse(ctx, &llm.Response{Choices: []llm.Choice{{Message: &llm.Message{Content: llm.MessageContent{Content: new("complete")}}}}})
	require.NoError(t, err)
	_, err = perf.OnInboundRawResponse(ctx, &httpclient.Response{StatusCode: 200})
	require.NoError(t, err)
	fail(2, httpclient.ErrWebSocketHeartbeatTimeout, false, biz.HealthGateOutcomeNeutral)
	fail(5, pipeline.ErrStreamFirstEventTimeout, false, biz.HealthGateOutcomeUnstable)
	require.False(t, healthGateInspect(t, gate, key, cfg).ProbeBusy)
	require.Eventually(t, func() bool {
		metrics, err := svc.GetChannelMetrics(ctx, id)
		return err == nil && metrics.SuccessCount == 1 && metrics.FailureCount == 5
	}, 2*time.Second, time.Millisecond)
}
