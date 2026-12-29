package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type localRejectionRetryOutbound struct {
	*mockOutbound
	beforeRetry func(error) error
}

func (o *localRejectionRetryOutbound) BeforeUpstreamRetry(_ context.Context, err error) error {
	return o.beforeRetry(err)
}

func TestLocalWebSocketRejectionIsNotUpstream(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, tc := range []struct {
			name   string
			code   string
			status int
			cause  error
		}{
			{"size", "websocket_message_too_large", 413, httpclient.ErrWebSocketMessageTooLarge},
			{"protection", "websocket_dial_protected", 503, httpclient.ErrWebSocketDialProtected},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, streaming), func(t *testing.T) {
				local := &llm.ResponseError{StatusCode: tc.status, Detail: llm.ErrorDetail{Code: tc.code}, Cause: errors.Join(httpclient.ErrRequestNotSent, tc.cause)}
				// An attached wire diagnostic must not trigger provider decoding.
				cause := errors.Join(local, &httpclient.Error{StatusCode: tc.status})
				dispatches, switches, retryRules := 0, 0, 0
				outbound := &localRejectionRetryOutbound{
					mockOutbound: &mockOutbound{
						transformError: func(context.Context, *httpclient.Error) *llm.ResponseError {
							t.Fatal("a local rejection must not be decoded as an upstream response")
							return nil
						},
						canRetry: func(err error) bool {
							require.False(t, IsUpstreamError(err))
							require.ErrorIs(t, err, local)
							return false
						},
						hasMoreChannels: func() bool { return switches == 0 },
						nextChannel:     func(context.Context) error { switches++; return nil },
					},
					beforeRetry: func(err error) error { retryRules++; return errors.New("rewritten upstream error") },
				}
				p := &pipeline{
					Inbound: &mockInbound{transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
						return &llm.Request{Stream: new(streaming)}, nil
					}},
					Outbound: outbound, maxSameChannelRetries: 1, maxChannelRetries: 1,
					Executor: &mockExecutor{
						do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) {
							dispatches++
							return nil, cause
						},
						doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
							dispatches++
							return nil, cause
						},
					},
				}
				_, err := p.Process(t.Context(), &httpclient.Request{})
				require.ErrorIs(t, err, local)
				require.ErrorIs(t, err, tc.cause)
				require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
				require.False(t, IsUpstreamError(err))
				require.Zero(t, retryRules)
				require.Equal(t, 1, switches, "existing cross-channel failover remains allowed")
				require.Equal(t, 2, dispatches)
			})
		}
	}
}

func TestPossiblyExecutedContinuationReportsUnknownOutcomeFirst(t *testing.T) {
	for _, requestType := range []llm.RequestType{llm.RequestTypeChat, llm.RequestTypeVideo} {
		for _, marker := range []error{httpclient.ErrContinuationUnavailable, httpclient.ErrContinuationRestoreFailed, shared.ErrUpstreamContinuationRejected} {
			t.Run(fmt.Sprintf("%s/%s", requestType, marker), func(t *testing.T) {
				cause := errors.Join(marker, httpclient.ErrRequestNotSent, httpclient.ErrRequestMayHaveExecuted)
				calls, recoveries := 0, 0
				var reasons []string
				outbound := &continuationRecoveryOutbound{
					mockOutbound: &mockOutbound{
						canRetry:        func(error) bool { t.Fatal("unknown outcome cannot retry"); return true },
						hasMoreChannels: func() bool { t.Fatal("unknown outcome cannot fail over"); return true },
					},
					prepareContinuationRecovery: func(context.Context) (bool, error) { recoveries++; return true, nil },
					onRetryStopped:              func(_ context.Context, reason string) { reasons = append(reasons, reason) },
				}
				p := &pipeline{
					Inbound: &mockInbound{transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
						return &llm.Request{RequestType: requestType}, nil
					}},
					Outbound: outbound, maxChannelRetries: 2, maxSameChannelRetries: 2,
					Executor: &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) { calls++; return nil, cause }},
				}
				_, err := p.Process(t.Context(), &httpclient.Request{})
				require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
				require.Equal(t, []string{"upstream_outcome_unknown"}, reasons)
				require.Equal(t, 1, calls)
				require.Zero(t, recoveries)
				if requestType == llm.RequestTypeVideo {
					var response *llm.ResponseError
					require.ErrorAs(t, err, &response)
					require.Equal(t, llm.ErrCodeVideoCreateOutcomeUnknown, response.Detail.Code)
				}
			})
		}
	}
}

func TestVideoContradictoryEvidenceFencesReplay(t *testing.T) {
	for _, status := range []int{400, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			unsafe := false
			cause := errors.Join(httpclient.ErrRequestNotSent, httpclient.ErrRequestMayHaveExecuted, &httpclient.Error{StatusCode: status})
			p := &pipeline{Outbound: &mockOutbound{}}
			raw := &httpclient.Request{Method: http.MethodPost, RequestType: "video", OnReplayUnsafe: func() { unsafe = true }}
			_, err := p.notStream(t.Context(), &mockExecutor{do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) { return nil, cause }}, raw)
			require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			require.True(t, unsafe, "contradictory evidence overrides both an unsent marker and a rejection status")
		})
	}
}
