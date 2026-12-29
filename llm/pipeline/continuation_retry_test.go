package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestConflictingDispatchMarkersSurviveHTTPConversion(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			calls := 0
			dispatch := func() error {
				calls++
				return errors.Join(httpclient.ErrRequestNotSent, &httpclient.Error{StatusCode: 503}, httpclient.ErrRequestMayHaveExecuted)
			}
			p := &pipeline{
				Inbound: &mockInbound{transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
					return &llm.Request{Stream: new(stream)}, nil
				}},
				Outbound: &mockOutbound{
					canRetry:        func(error) bool { return true },
					hasMoreChannels: func() bool { return true },
					transformError: func(_ context.Context, e *httpclient.Error) *llm.ResponseError {
						return &llm.ResponseError{StatusCode: e.StatusCode}
					},
				},
				Executor: &mockExecutor{
					do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) { return nil, dispatch() },
					doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
						return nil, dispatch()
					},
				},
				maxSameChannelRetries: 2, maxChannelRetries: 2,
			}
			_, err := p.Process(t.Context(), &httpclient.Request{})
			require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			require.NotErrorIs(t, err, httpclient.ErrRequestNotSent)
			var converted *llm.ResponseError
			require.ErrorAs(t, err, &converted)
			require.Equal(t, 503, converted.StatusCode)
			require.Equal(t, 1, calls)
		})
	}
}

func TestResponsesRecoveryStopsBothRetryBranches(t *testing.T) {
	retries, switches := 0, 0
	outbound := &mockOutbound{
		transformRequest: func(context.Context, *llm.Request) (*httpclient.Request, error) {
			return nil, shared.ResponsesRecoveryError()
		},
		canRetry:        func(error) bool { return true },
		prepareForRetry: func(context.Context) error { retries++; return nil },
		hasMoreChannels: func() bool { return true },
		nextChannel:     func(context.Context) error { switches++; return nil },
	}
	p := &pipeline{Inbound: &mockInbound{}, Outbound: outbound, maxChannelRetries: 2, maxSameChannelRetries: 2}

	_, err := p.Process(t.Context(), &httpclient.Request{})

	require.ErrorIs(t, err, shared.ErrResponsesContinuationUnavailable)
	require.Zero(t, retries)
	require.Zero(t, switches)
}

type continuationRecoveryOutbound struct {
	*mockOutbound
	prepareContinuationRecovery func(context.Context) (bool, error)
	onRetryStopped              func(context.Context, string)
}

func (o *continuationRecoveryOutbound) PrepareContinuationRecovery(ctx context.Context) (bool, error) {
	return o.prepareContinuationRecovery(ctx)
}

func (o *continuationRecoveryOutbound) OnRetryStopped(ctx context.Context, reason string) {
	if o.onRetryStopped != nil {
		o.onRetryStopped(ctx, reason)
	}
}

func TestContinuationRecoveryPolicy(t *testing.T) {
	preparationErr := errors.New("recovery budget rejected")
	secondErr := errors.New("retryable upstream failure")
	for _, tt := range []struct {
		name             string
		retriesDisabled  bool
		unavailable      bool
		unsupported      bool
		unsafe           bool
		canceled         bool
		cancelInPrepare  bool
		preparationErr   error
		secondErr        error
		wantCalls        int
		wantPreparations int
		wantStop         string
	}{
		{name: "available", wantCalls: 2, wantPreparations: 1},
		{name: "global retries disabled", retriesDisabled: true, wantCalls: 2, wantPreparations: 1},
		{name: "no snapshot", unavailable: true, wantCalls: 1, wantPreparations: 1, wantStop: "continuation_unavailable"},
		{name: "no recovery capability", unsupported: true, wantCalls: 1},
		{name: "preparation failure", preparationErr: preparationErr, wantCalls: 1, wantPreparations: 1, wantStop: "continuation_unavailable"},
		{name: "preparation canceled", preparationErr: context.Canceled, cancelInPrepare: true, wantCalls: 1, wantPreparations: 1, wantStop: "context_done"},
		{name: "second rejection", secondErr: errors.Join(shared.ErrUpstreamContinuationRejected, shared.ResponsesRecoveryError()), wantCalls: 2, wantPreparations: 1, wantStop: "continuation_unavailable"},
		{name: "second retryable failure", secondErr: secondErr, wantCalls: 2, wantPreparations: 1, wantStop: "retry_limit"},
		{name: "second dispatch stopped", secondErr: &DispatchStoppedError{Cause: secondErr}, wantCalls: 2, wantPreparations: 1},
		{name: "second event too large", secondErr: httpclient.ErrStreamEventTooLarge, wantCalls: 2, wantPreparations: 1, wantStop: "response_size_limit"},
		{name: "second precommit too large", secondErr: ErrPreCommitBufferExceeded, wantCalls: 2, wantPreparations: 1, wantStop: "response_size_limit"},
		{name: "second unsafe failure", secondErr: errors.Join(secondErr, httpclient.ErrRequestMayHaveExecuted), wantCalls: 2, wantPreparations: 1, wantStop: "upstream_outcome_unknown"},
		{name: "unsafe rejection", unsafe: true, wantCalls: 1, wantStop: "upstream_outcome_unknown"},
		{name: "canceled", canceled: true, wantCalls: 1, wantStop: "context_done"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			originalErr := fmt.Errorf("first continuation rejected: %w", errors.Join(shared.ErrUpstreamContinuationRejected, shared.ResponsesRecoveryError()))
			if tt.unsafe {
				originalErr = errors.Join(originalErr, httpclient.ErrRequestMayHaveExecuted)
			}
			calls, preparations, retries, switches := 0, 0, 0, 0
			var stopDecisions []string
			base := &mockOutbound{
				canRetry:        func(error) bool { return true },
				prepareForRetry: func(context.Context) error { retries++; return nil },
				hasMoreChannels: func() bool { return true },
				nextChannel:     func(context.Context) error { switches++; return nil },
				transformError: func(context.Context, *httpclient.Error) *llm.ResponseError {
					t.Fatal("decoding an HTTP error must not discard the continuation rejection marker")
					return nil
				},
			}
			outbound := &continuationRecoveryOutbound{
				mockOutbound: base,
				prepareContinuationRecovery: func(context.Context) (bool, error) {
					preparations++
					if tt.cancelInPrepare {
						cancel()
					}
					return !tt.unavailable, tt.preparationErr
				},
				onRetryStopped: func(_ context.Context, reason string) {
					stopDecisions = append(stopDecisions, fmt.Sprintf("%d:%s", calls, reason))
				},
			}
			p := &pipeline{
				Inbound: &mockInbound{}, Outbound: outbound,
				maxSameChannelRetries: 2, maxChannelRetries: 2,
				Executor: &mockExecutor{do: func(_ context.Context, req *httpclient.Request) (*httpclient.Response, error) {
					calls++
					if calls == 1 {
						req.OnReplayUnsafe()
						if tt.canceled {
							cancel()
						}
						return nil, originalErr
					}
					if tt.secondErr != nil {
						return nil, tt.secondErr
					}
					return &httpclient.Response{StatusCode: http.StatusOK}, nil
				}},
			}
			if tt.unsupported {
				p.Outbound = base
			}
			if tt.retriesDisabled {
				WithRetriesDisabled()(p)
				WithRetry(0, 0, 0)(p)
			}

			result, err := p.Process(ctx, &httpclient.Request{})

			switch {
			case tt.preparationErr != nil:
				require.Same(t, tt.preparationErr, err)
			case tt.secondErr != nil:
				require.ErrorIs(t, err, tt.secondErr)
				require.NotErrorIs(t, err, originalErr)
			case tt.unavailable || tt.unsupported || tt.unsafe || tt.canceled:
				require.ErrorIs(t, err, originalErr)
				require.ErrorIs(t, err, shared.ErrUpstreamContinuationRejected)
			default:
				require.NoError(t, err)
				require.NotNil(t, result.Response)
			}
			if tt.unsafe {
				require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			}
			require.Equal(t, tt.wantCalls, calls)
			require.Equal(t, tt.wantPreparations, preparations)
			if tt.wantStop == "" {
				require.Empty(t, stopDecisions)
			} else {
				require.Equal(t, []string{fmt.Sprintf("%d:%s", tt.wantCalls, tt.wantStop)}, stopDecisions)
			}
			require.Zero(t, retries)
			require.Zero(t, switches)
		})
	}
}

func TestContinuationRecoveryKeepsLocalCheckoutMiss(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			missing := errors.Join(httpclient.ErrRequestNotSent, shared.ResponsesRecoveryError())
			executor := &mockExecutor{
				do: func(context.Context, *httpclient.Request) (*httpclient.Response, error) { return nil, missing },
				doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
					return nil, missing
				},
			}
			in := &mockInbound{transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
				return &llm.Request{Stream: &stream}, nil
			}}
			p := NewFactory(executor).Pipeline(in, &mockOutbound{})
			_, err := p.Process(shared.WithResponsesWebSocket(t.Context()), &httpclient.Request{})
			require.ErrorIs(t, err, shared.ErrResponsesContinuationUnavailable)
			require.False(t, IsUpstreamError(err), "local checkout cannot become an upstream HTTP rejection")
			require.NotErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
		})
	}
}

func TestContinuationRejectionSurvivesExecutionPaths(t *testing.T) {
	for _, mode := range []string{"non-stream", "stream dispatch", "stream transform", "aggregate dispatch", "aggregate transform"} {
		for _, unsafe := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/unsafe=%t", mode, unsafe), func(t *testing.T) {
				rejection := fmt.Errorf("upstream rejected continuation: %w", errors.Join(shared.ErrUpstreamContinuationRejected, shared.ResponsesRecoveryError()))
				if unsafe {
					rejection = errors.Join(rejection, httpclient.ErrRequestMayHaveExecuted)
				}
				streaming := mode != "non-stream"
				aggregate := mode == "aggregate dispatch" || mode == "aggregate transform"
				outbound := &mockOutbound{
					transformRequest: func(_ context.Context, req *llm.Request) (*httpclient.Request, error) {
						if aggregate {
							req.Stream = lo.ToPtr(true)
						}
						return &httpclient.Request{ResponsesWebSocket: &httpclient.ResponsesWebSocketPolicy{}}, nil
					},
					transformStream: func(context.Context, *httpclient.Request, streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
						return nil, rejection
					},
					transformError: func(context.Context, *httpclient.Error) *llm.ResponseError {
						t.Fatal("error decoding must preserve continuation and unsafe markers")
						return nil
					},
				}
				p := &pipeline{
					Inbound: &mockInbound{}, Outbound: outbound, retriesDisabled: true,
					Executor: &mockExecutor{
						do: func(_ context.Context, req *httpclient.Request) (*httpclient.Response, error) {
							req.OnReplayUnsafe()
							return nil, rejection
						},
						doStream: func(_ context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
							req.OnReplayUnsafe()
							req.TransportTrace.RecordWebSocket(httpclient.WebSocketTimings{Payload: "delta", FrameBytes: 10})
							req.TransportTrace.WebSocketFrameWritten()
							if mode == "stream dispatch" || mode == "aggregate dispatch" {
								return nil, rejection
							}
							return streams.SliceStream([]*httpclient.StreamEvent{}), nil
						},
					},
				}

				result, err := p.processRequest(t.Context(), &llm.Request{Stream: lo.ToPtr(streaming && !aggregate)})

				require.Nil(t, result)
				require.ErrorIs(t, err, rejection)
				require.ErrorIs(t, err, shared.ErrUpstreamContinuationRejected)
				var wireErr *httpclient.Error
				require.ErrorAs(t, err, &wireErr)
				require.Equal(t, http.StatusBadRequest, wireErr.StatusCode)
				if unsafe {
					require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
				} else {
					require.NotErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
				}
			})
		}
	}
}

func TestSentDeltaRecoversWithRetriesDisabled(t *testing.T) {
	for _, aggregate := range []bool{false, true} {
		t.Run(fmt.Sprintf("aggregate=%t", aggregate), func(t *testing.T) {
			calls, preparations, retries, switches := 0, 0, 0, 0
			rejected := &continuationRawStream{err: errors.Join(shared.ErrUpstreamContinuationRejected, shared.ResponsesRecoveryError())}
			outbound := &continuationRecoveryOutbound{
				mockOutbound: &mockOutbound{
					transformRequest: func(_ context.Context, req *llm.Request) (*httpclient.Request, error) {
						req.Stream = lo.ToPtr(true)
						return &httpclient.Request{ResponsesWebSocket: &httpclient.ResponsesWebSocketPolicy{}}, nil
					},
					transformStream: func(_ context.Context, _ *httpclient.Request, source streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
						return streams.Map(source, func(event *httpclient.StreamEvent) *llm.Response {
							return llmContentChunk(string(event.Data))
						}), nil
					},
					canRetry:        func(error) bool { return true },
					prepareForRetry: func(context.Context) error { retries++; return nil },
					hasMoreChannels: func() bool { return true },
					nextChannel:     func(context.Context) error { switches++; return nil },
				},
				prepareContinuationRecovery: func(context.Context) (bool, error) {
					preparations++
					require.True(t, rejected.closed)
					return true, nil
				},
			}
			p := &pipeline{
				Inbound: &mockInbound{transformRequest: func(context.Context, *httpclient.Request) (*llm.Request, error) {
					return &llm.Request{Stream: lo.ToPtr(!aggregate)}, nil
				}},
				Outbound: outbound, retriesDisabled: true,
				Executor: &mockExecutor{doStream: func(_ context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
					calls++
					req.OnReplayUnsafe()
					if calls == 1 {
						req.TransportTrace.RecordWebSocket(httpclient.WebSocketTimings{Payload: "delta", FrameBytes: 10})
						req.TransportTrace.WebSocketFrameWritten()
						return rejected, nil
					}
					return streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte("recovered")}}), nil
				}},
			}

			result, err := p.Process(t.Context(), &httpclient.Request{})

			require.NoError(t, err)
			if aggregate {
				require.NotNil(t, result.Response)
			} else {
				defer result.EventStream.Close()
				require.True(t, result.EventStream.Next())
				require.False(t, result.EventStream.Next())
				require.NoError(t, result.EventStream.Err())
			}
			require.Equal(t, 2, calls)
			require.Equal(t, 1, preparations)
			require.Zero(t, retries)
			require.Zero(t, switches)
		})
	}
}

type continuationRawStream struct {
	events       []*httpclient.StreamEvent
	index        int
	reads        int
	currentCalls int
	err          error
	closed       bool
}

func (s *continuationRawStream) Next() bool {
	s.reads++
	if s.index >= len(s.events) {
		return false
	}
	s.index++
	return true
}

func (s *continuationRawStream) Current() *httpclient.StreamEvent {
	s.currentCalls++
	return s.events[s.index-1]
}

func (s *continuationRawStream) Err() error {
	if s.index >= len(s.events) {
		return s.err
	}
	return nil
}

func (s *continuationRawStream) Close() error {
	s.closed = true
	return nil
}

func TestSentDeltaPreReadPreservesExplicitPolicies(t *testing.T) {
	for _, tt := range []struct {
		name            string
		policy          bool
		sentDelta       bool
		unsent          bool
		httpFallback    bool
		skipPrefixMatch bool
		detectEmpty     bool
		retry           bool
		commitOutput    bool
		firstTimeout    time.Duration
		wantReads       int
	}{
		{name: "no policy"},
		{name: "policy without delta", policy: true},
		{name: "skip prefix without delta", policy: true, skipPrefixMatch: true},
		{name: "sent delta", policy: true, sentDelta: true, wantReads: 1},
		{name: "sent delta without policy", sentDelta: true, wantReads: 1},
		{name: "prepared delta not sent", policy: true, sentDelta: true, unsent: true},
		{name: "HTTP fallback", policy: true, httpFallback: true},
		{name: "sent delta and skip prefix", policy: true, sentDelta: true, skipPrefixMatch: true, wantReads: 1},
		{name: "explicit empty detection", policy: true, sentDelta: true, detectEmpty: true, wantReads: 2},
		{name: "explicit retries", policy: true, sentDelta: true, retry: true, wantReads: 2},
		{name: "explicit output commitment", policy: true, sentDelta: true, commitOutput: true, wantReads: 2},
		{name: "explicit timeout", policy: true, sentDelta: true, firstTimeout: time.Second, wantReads: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			source := &continuationRawStream{events: []*httpclient.StreamEvent{
				{Data: []byte("created")},
				{Data: []byte("output")},
			}}
			request := &httpclient.Request{}
			if tt.policy {
				request.ResponsesWebSocket = &httpclient.ResponsesWebSocketPolicy{SkipPrefixMatch: tt.skipPrefixMatch}
			}
			p := &pipeline{
				Inbound: &mockInbound{transformStream: func(_ context.Context, input streams.Stream[*llm.Response]) (streams.Stream[*httpclient.StreamEvent], error) {
					return streams.Map(input, func(resp *llm.Response) *httpclient.StreamEvent {
						return &httpclient.StreamEvent{Data: []byte(resp.ID)}
					}), nil
				}},
				Outbound: &mockOutbound{transformStream: func(_ context.Context, _ *httpclient.Request, input streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
					return streams.Map(input, func(event *httpclient.StreamEvent) *llm.Response {
						response := llmEmptyChunk()
						if string(event.Data) == "output" {
							response = llmContentChunk("answer")
						}
						response.ID = string(event.Data)
						return response
					}), nil
				}},
				emptyResponseDetection: tt.detectEmpty, streamOutputCommit: tt.commitOutput,
			}
			if tt.retry {
				p.maxSameChannelRetries = 1
			}
			executor := &mockExecutor{doStream: func(context.Context, *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
				if tt.sentDelta {
					request.TransportTrace.RecordWebSocket(httpclient.WebSocketTimings{Payload: "delta", FrameBytes: 10})
					if !tt.unsent {
						request.TransportTrace.WebSocketFrameWritten()
					}
				} else if tt.httpFallback {
					request.ReportHTTPProgress(httpclient.TransportUploaded, time.Now())
				}
				return source, nil
			}}

			result, err := p.stream(t.Context(), executor, request, tt.firstTimeout)

			require.NoError(t, err)
			defer result.Close()
			require.Equal(t, tt.wantReads, source.reads, "delta-only pre-read must not wait for the next event")
			require.True(t, result.Next())
			require.Equal(t, "created", string(result.Current().Data))
			require.True(t, result.Next())
			require.Equal(t, "output", string(result.Current().Data))
			require.False(t, result.Next())
			require.NoError(t, result.Err())
		})
	}
}
