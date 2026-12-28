package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	openairesponses "github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type deltaRawSource struct {
	events       []*httpclient.StreamEvent
	index        int
	nextCalls    int
	currentCalls int
	err          error
	closed       bool
}

func (s *deltaRawSource) Next() bool {
	s.nextCalls++
	if s.index >= len(s.events) {
		return false
	}
	s.index++
	return true
}

func (s *deltaRawSource) Current() *httpclient.StreamEvent {
	s.currentCalls++
	return s.events[s.index-1]
}

func (s *deltaRawSource) Err() error { return s.err }
func (s *deltaRawSource) Close() error {
	s.closed = true
	return nil
}

type deltaRecordingStream struct {
	streams.Stream[*httpclient.StreamEvent]
	owner *deltaRawOutbound
}

func (s *deltaRecordingStream) Current() *httpclient.StreamEvent {
	event := s.Stream.Current()
	s.owner.observed = append(s.owner.observed, event.Type)
	return event
}

func (s *deltaRecordingStream) Close() error {
	s.owner.closed = true
	s.owner.errAtClose = s.Stream.Err()
	return s.Stream.Close()
}

type deltaRawOutbound struct {
	transformer.Outbound
	aggregate     bool
	observed      []string
	closed        bool
	errAtClose    error
	recoveries    int
	retries       int
	switches      int
	stopDecisions []string
}

func (o *deltaRawOutbound) TransformRequest(_ context.Context, req *llm.Request) (*httpclient.Request, error) {
	if o.aggregate {
		req.Stream = lo.ToPtr(true)
	}
	return &httpclient.Request{}, nil
}

func (o *deltaRawOutbound) TransformStream(ctx context.Context, req *httpclient.Request, source streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
	return o.Outbound.TransformStream(ctx, req, &deltaRecordingStream{Stream: source, owner: o})
}

func (o *deltaRawOutbound) PrepareContinuationRecovery(context.Context) (bool, error) {
	o.recoveries++
	return false, nil
}

func (o *deltaRawOutbound) CanRetry(error) bool { return true }
func (o *deltaRawOutbound) PrepareForRetry(context.Context) error {
	o.retries++
	return nil
}
func (o *deltaRawOutbound) HasMoreChannels() bool { return true }
func (o *deltaRawOutbound) NextChannel(context.Context) error {
	o.switches++
	return nil
}
func (o *deltaRawOutbound) OnRetryStopped(_ context.Context, reason string) {
	o.stopDecisions = append(o.stopDecisions, reason)
}

type deltaRawExecutor struct {
	source *deltaRawSource
	calls  int
}

func (*deltaRawExecutor) Do(context.Context, *httpclient.Request) (*httpclient.Response, error) {
	return nil, errors.New("unexpected non-stream request")
}

func (e *deltaRawExecutor) DoStream(_ context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	e.calls++
	req.OnReplayUnsafe()
	req.TransportTrace.RecordWebSocket(httpclient.WebSocketTimings{Payload: "delta", FrameBytes: 10})
	req.TransportTrace.WebSocketFrameWritten()
	return e.source, nil
}

type deltaRawMiddleware struct {
	pipeline.DummyMiddleware
	rawAttached bool
	llmAttached bool
	errors      []error
}

func (m *deltaRawMiddleware) OnOutboundRawStream(_ context.Context, source streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
	m.rawAttached = true
	return source, nil
}
func (m *deltaRawMiddleware) OnOutboundLlmStream(_ context.Context, source streams.Stream[*llm.Response]) (streams.Stream[*llm.Response], error) {
	m.llmAttached = true
	return source, nil
}
func (m *deltaRawMiddleware) OnOutboundRawError(_ context.Context, err error) {
	m.errors = append(m.errors, err)
}

func TestResponsesDeltaPreReadConsumesOnlyFirstRawEvent(t *testing.T) {
	for _, first := range []*httpclient.StreamEvent{
		{Type: "response.in_progress", Data: []byte(`{"type":"response.in_progress","response":{"id":"resp_test","model":"gpt-5","status":"in_progress","output":[]}}`)},
		{Type: "response.created", Data: []byte(`{"type":"response.created","response":{"id":"resp_test","model":"gpt-5","status":"in_progress","output":[]}}`)},
		{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","item_id":"msg_test","output_index":0,"content_index":0,"delta":"first"}`)},
	} {
		t.Run(first.Type, func(t *testing.T) {
			real, err := openairesponses.NewOutboundTransformer("https://api.openai.com", "test-key")
			require.NoError(t, err)
			source := &deltaRawSource{events: []*httpclient.StreamEvent{
				first,
				{Type: "response.output_text.delta", Data: []byte(`{"type":"response.output_text.delta","item_id":"msg_test","output_index":0,"content_index":0,"delta":"answer"}`)},
				{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"resp_test","model":"gpt-5","status":"completed","output":[]}}`)},
			}}
			outbound := &deltaRawOutbound{Outbound: real}
			executor := &deltaRawExecutor{source: source}
			p := pipeline.NewFactory(executor).Pipeline(&retryTestInbound{}, outbound, pipeline.WithRetriesDisabled())

			result, err := p.Process(t.Context(), &httpclient.Request{})

			require.NoError(t, err)
			require.Equal(t, 1, source.nextCalls, "discarded in_progress must not cause another raw read during delta-only pre-read")
			require.Equal(t, 1, source.currentCalls)
			for result.EventStream.Next() {
				result.EventStream.Current()
			}
			require.NoError(t, result.EventStream.Err())
			require.NoError(t, result.EventStream.Close())
			require.Equal(t, []string{first.Type, "response.output_text.delta", "response.completed"}, outbound.observed)
			require.Equal(t, len(source.events), source.currentCalls, "the pre-read event must not be consumed from the raw source twice")
			require.True(t, source.closed)
			require.Zero(t, outbound.recoveries)
		})
	}
}

func TestResponsesDeltaPreReadFailureClosesTransformAndRunsMiddleware(t *testing.T) {
	for _, unsafe := range []bool{false, true} {
		t.Run(fmt.Sprintf("unsafe=%t", unsafe), func(t *testing.T) {
			real, err := openairesponses.NewOutboundTransformer("https://api.openai.com", "test-key")
			require.NoError(t, err)
			rejection := errors.Join(shared.ErrUpstreamContinuationRejected, shared.ResponsesRecoveryError())
			if unsafe {
				rejection = errors.Join(rejection, httpclient.ErrRequestMayHaveExecuted)
			}
			source := &deltaRawSource{err: rejection}
			outbound := &deltaRawOutbound{Outbound: real}
			middleware := &deltaRawMiddleware{}
			p := pipeline.NewFactory(&deltaRawExecutor{source: source}).Pipeline(&retryTestInbound{}, outbound,
				pipeline.WithRetriesDisabled(), pipeline.WithMiddlewares(middleware))

			result, err := p.Process(t.Context(), &httpclient.Request{})

			require.Nil(t, result)
			require.ErrorIs(t, err, rejection)
			require.True(t, source.closed)
			require.True(t, outbound.closed, "the outbound finalizer must observe raw first-read failure")
			require.ErrorIs(t, outbound.errAtClose, rejection)
			require.True(t, middleware.rawAttached)
			require.True(t, middleware.llmAttached)
			require.Len(t, middleware.errors, 1)
			require.ErrorIs(t, middleware.errors[0], rejection)
			require.Equal(t, 1, source.nextCalls)
			require.Zero(t, source.currentCalls)
			if unsafe {
				require.Zero(t, outbound.recoveries)
				require.Equal(t, []string{"upstream_outcome_unknown"}, outbound.stopDecisions)
			} else {
				require.Equal(t, 1, outbound.recoveries)
				require.Equal(t, []string{"continuation_unavailable"}, outbound.stopDecisions)
			}
		})
	}
}

func TestResponsesDeltaNonReplayableRawEventsNeverRecover(t *testing.T) {
	for _, eventOrder := range []string{"failed first", "created then error", "created then failed"} {
		for _, aggregate := range []bool{false, true} {
			for _, explicitPreRead := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/aggregate=%t/explicitPreRead=%t", eventOrder, aggregate, explicitPreRead), func(t *testing.T) {
					real, err := openairesponses.NewOutboundTransformer("https://api.openai.com", "test-key")
					require.NoError(t, err)
					source := &deltaRawSource{}
					if eventOrder == "failed first" {
						source.events = []*httpclient.StreamEvent{{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"id":"resp_failed","model":"gpt-5","status":"failed","output":[],"error":{"type":"invalid_request_error","code":"previous_response_not_found","message":"history missing"}}}`)}}
					} else {
						source.events = []*httpclient.StreamEvent{
							{Type: "response.created", Data: []byte(`{"type":"response.created","response":{"id":"resp_failed","model":"gpt-5","status":"in_progress","output":[]}}`)},
							{Type: "error", Data: []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"previous_response_not_found","message":"history missing"}}`)},
						}
					}
					if eventOrder == "created then failed" {
						source.events[1] = &httpclient.StreamEvent{Type: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"previous_response_not_found","message":"history missing"}}}`)}
					}
					outbound := &deltaRawOutbound{Outbound: real, aggregate: aggregate}
					executor := &deltaRawExecutor{source: source}
					inbound := &retryTestInbound{}
					var input transformer.Inbound = inbound
					if aggregate {
						input = &deltaAggregateInbound{retryTestInbound: inbound}
					}
					audit := &deltaRawMiddleware{}
					options := []pipeline.Option{pipeline.WithRetriesDisabled(), pipeline.WithMiddlewares(audit)}
					if explicitPreRead {
						options = append(options, pipeline.WithEmptyResponseDetection())
					}
					p := pipeline.NewFactory(executor).Pipeline(input, outbound, options...)

					result, err := p.Process(t.Context(), &httpclient.Request{})
					if result != nil {
						for result.EventStream.Next() {
							result.EventStream.Current()
						}
						err = result.EventStream.Err()
						require.NoError(t, result.EventStream.Close())
					} else {
						require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
						require.Len(t, audit.errors, 1)
						require.ErrorIs(t, audit.errors[0], httpclient.ErrRequestMayHaveExecuted)
					}

					require.Error(t, err)
					require.NotErrorIs(t, err, shared.ErrUpstreamContinuationRejected)
					require.Equal(t, 1, executor.calls)
					require.Zero(t, outbound.recoveries)
					require.Zero(t, outbound.retries)
					require.Zero(t, outbound.switches)
					require.True(t, source.closed)
				})
			}
		}
	}
}

type deltaAggregateInbound struct{ *retryTestInbound }

func (*deltaAggregateInbound) TransformRequest(context.Context, *httpclient.Request) (*llm.Request, error) {
	return &llm.Request{Stream: lo.ToPtr(false)}, nil
}
