package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

func TestHealthGateStreamClosePreservesCancellationCause(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*testing.T, *streamLifecycle)
		want biz.HealthGateOutcome
	}{
		{"upstream ended without output", nil, biz.HealthGateOutcomeFailure},
		{"admin interruption", func(t *testing.T, owner *streamLifecycle) {
			require.True(t, owner.Interrupt())
		}, biz.HealthGateOutcomeNeutral},
		{"client write failed before terminal", func(t *testing.T, owner *streamLifecycle) {
			writeErr := errors.New("failed to write first event")
			require.ErrorIs(t, owner.Deliver(t.Context(), func() (bool, error) { return false, writeErr }), writeErr)
		}, biz.HealthGateOutcomeNeutral},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, ctx := newStreamLifecycle(t.Context())
			defer owner.Close()
			state := &PersistenceState{
				RoutingPolicy:    EffectiveRoutingPolicy{LoadBalancerStrategy: biz.LoadBalancerStrategyHealthGated},
				CurrentCandidate: healthGateSelectorCandidate(1, 0, "model"),
			}
			tracker := withHealthGate(&PersistentOutboundTransformer{state: state}, biz.NewHealthGate(nil), biz.DefaultHealthGatePolicy())
			_, err := tracker.OnOutboundRawRequest(ctx, &httpclient.Request{})
			require.NoError(t, err)
			stream, err := tracker.OnOutboundLlmStream(ctx, streams.SliceStream([]*llm.Response{}))
			require.NoError(t, err)
			require.NoError(t, tracker.finalize(ctx, nil, true))
			if tc.stop != nil {
				tc.stop(t, owner)
			}
			owner.Close()
			require.NoError(t, stream.Close())
			require.Equal(t, tc.want, tracker.lastOutcome)
		})
	}
}

func TestHealthGateOutcome_Boundaries(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		outcome biz.HealthGateOutcome
	}{
		{"upstream 500", &httpclient.Error{StatusCode: 500}, biz.HealthGateOutcomeFailure},
		{"upstream 503", &httpclient.Error{StatusCode: 503}, biz.HealthGateOutcomeFailure},
		{"unauthorized", &httpclient.Error{StatusCode: 401}, biz.HealthGateOutcomeFailure},
		{"forbidden", &llm.ResponseError{StatusCode: 403}, biz.HealthGateOutcomeFailure},
		{"request timeout", &httpclient.Error{StatusCode: 408}, biz.HealthGateOutcomeFailure},
		{"rate limit", &httpclient.Error{StatusCode: 429}, biz.HealthGateOutcomeNeutral},
		{"provider stream interruption", &llm.ResponseError{Detail: llm.ErrorDetail{Code: "upstream_stream_read_error"}}, biz.HealthGateOutcomeFailure},
		{"bad request", &httpclient.Error{StatusCode: 400}, biz.HealthGateOutcomeNeutral},
		{"not found", &httpclient.Error{StatusCode: 404}, biz.HealthGateOutcomeNeutral},
		{"unprocessable", &httpclient.Error{StatusCode: 422}, biz.HealthGateOutcomeNeutral},
		{"breaker skip", errSkipCandidateByCircuitBreaker, biz.HealthGateOutcomeNeutral},
		{"health skip", errSkipCandidateByHealthGate, biz.HealthGateOutcomeNeutral},
		{"empty response", pipeline.ErrEmptyResponse, biz.HealthGateOutcomeFailure},
		{"empty stream", pipeline.ErrEmptyStreamChunks, biz.HealthGateOutcomeFailure},
		{"queue full", asChannelQueueError(stickyTestCandidate(1, 0).Channel, ErrChannelQueueFull), biz.HealthGateOutcomeNeutral},
		{"local RPM exhausted", newLocalRPMExhaustedError(stickyTestCandidate(1, 0).Channel, 1), biz.HealthGateOutcomeNeutral},
		{"empty aggregated", pipeline.ErrEmptyAggregatedBody, biz.HealthGateOutcomeFailure},
		{"stream timeout", pipeline.ErrStreamFirstEventTimeout, biz.HealthGateOutcomeFailure},
		{"response timeout", pipeline.ErrNonStreamResponseTimeout, biz.HealthGateOutcomeFailure},
		{"upload timeout", pipeline.ErrRequestUploadTimeout, biz.HealthGateOutcomeFailure},
		{"deadline", context.DeadlineExceeded, biz.HealthGateOutcomeFailure},
		{"network", &net.DNSError{Err: "failed"}, biz.HealthGateOutcomeFailure},
		{"unknown local", errors.New("local conversion"), biz.HealthGateOutcomeNeutral},
		{"canceled", context.Canceled, biz.HealthGateOutcomeNeutral},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.outcome, classifyHealthGateOutcome(context.Background(), fmt.Errorf("wrapped: %w", tc.err)))
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.Equal(t, biz.HealthGateOutcomeNeutral, classifyHealthGateOutcome(ctx, context.DeadlineExceeded))
	timeoutCtx, endTimeout := context.WithCancelCause(context.Background())
	endTimeout(pipeline.ErrNonStreamResponseTimeout)
	require.Equal(t, biz.HealthGateOutcomeFailure, classifyHealthGateOutcome(timeoutCtx, context.Canceled))
	streamCtx, endStream := context.WithCancelCause(context.Background())
	endStream(pipeline.ErrStreamFirstEventTimeout)
	require.Equal(t, biz.HealthGateOutcomeFailure, classifyHealthGateOutcome(streamCtx, context.Canceled))
	require.Equal(t, biz.HealthGateOutcomeSuccess, classifyHealthGateOutcome(context.Background(), nil))
}
