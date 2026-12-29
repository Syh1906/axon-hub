package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const (
	maxPreReadEvents           = 3
	maxPreCommitBufferedEvents = 1024
	maxPreCommitBufferedBytes  = 8 * 1024 * 1024
)

type cancelOnCloseStream struct {
	stream streams.Stream[*httpclient.StreamEvent]
	cancel context.CancelFunc
	once   sync.Once
}

func (s *cancelOnCloseStream) AcknowledgeDelivery() {
	if observer, ok := s.stream.(streams.DeliveryAcknowledger); ok {
		observer.AcknowledgeDelivery()
	}
}

func (s *cancelOnCloseStream) DeliveryAcknowledged() bool {
	observer, ok := s.stream.(streams.DeliveryAcknowledger)
	return ok && observer.DeliveryAcknowledged()
}

func (s *cancelOnCloseStream) ExpectedStreamChoices() int {
	if choices, ok := s.stream.(interface{ ExpectedStreamChoices() int }); ok {
		return choices.ExpectedStreamChoices()
	}
	return 0
}

func (s *cancelOnCloseStream) Deliver(ctx context.Context, write func() (bool, error)) error {
	boundary, ok := s.stream.(streams.DeliveryBoundary)
	if ok {
		return boundary.Deliver(ctx, write)
	}
	terminal, err := write()
	if err == nil && terminal {
		s.AcknowledgeDelivery()
	}
	return err
}

func (s *cancelOnCloseStream) WaitForFinalization() {
	if waiter, ok := s.stream.(streams.FinalizationWaiter); ok {
		waiter.WaitForFinalization()
	}
}

func (s *cancelOnCloseStream) Next() bool {
	return s.stream.Next()
}

func (s *cancelOnCloseStream) Current() *httpclient.StreamEvent {
	return s.stream.Current()
}

func (s *cancelOnCloseStream) Err() error {
	return s.stream.Err()
}

func (s *cancelOnCloseStream) Close() error {
	err := s.stream.Close()
	s.once.Do(s.cancel)

	return err
}

// hasFinishReason checks if an llm.Response event contains a finish reason.
func hasFinishReason(resp *llm.Response) bool {
	if resp == nil {
		return false
	}

	for _, choice := range resp.Choices {
		if choice.FinishReason != nil {
			return true
		}
	}

	return false
}

func isTerminalLlmStreamEvent(resp *llm.Response) bool {
	return resp == llm.DoneResponse || (resp != nil && resp.Object == "[DONE]") || hasFinishReason(resp)
}

func (p *pipeline) hasStreamRetryBudget() bool {
	return p.maxSameChannelRetriesFor() > 0 || p.maxChannelRetries > 0
}

func shouldWrapPreReadStreamError(err error) bool {
	return !errors.Is(err, ErrStreamFirstEventTimeout) &&
		!errors.Is(err, ErrEmptyResponse) &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, context.DeadlineExceeded)
}

// The first error snapshot precedes processRequest's deferred replay guard.
// An auto-aggregated stream can also fail after a successful first read.
func (p *pipeline) streamReadError(ctx context.Context, request *httpclient.Request, err error) error {
	if _, _, mode, sent := request.TransportTrace.UploadedPayload(); sent && mode != "" {
		err = afterUnsafeDispatch(err)
	}
	p.applyRawErrorResponseMiddlewares(ctx, err)
	// Some providers attach the empty-output cause to a structured failure.
	// Keep its origin for error masking, including failures after pre-read.
	if _, structured := errors.AsType[*llm.ResponseError](err); structured {
		return WrapUpstreamError(err)
	}
	return err
}

// preReadLlmStream reads the initial LLM stream events so the pipeline can
// enforce first-event timeout, detect empty responses, and keep retryable stream
// failures inside the pipeline until the first meaningful response content.
// If the stream contains content, it returns a new stream with the pre-read events prepended.
// If the stream is empty (finish reason reached without content), it returns ErrEmptyResponse.
func (p *pipeline) preReadLlmStream(
	ctx context.Context,
	llmStream streams.Stream[*llm.Response],
	firstEventGuard *responsePhaseGuard,
) (streams.Stream[*llm.Response], error) {
	preReadUntilContent := p.hasStreamRetryBudget() || p.streamOutputCommit
	probeLimit := maxPreReadEvents

	var buffered []*llm.Response
	bufferedBytes := 0

	for i := 0; ; i++ {
		hasNext, err := nextLlmStreamEvent(ctx, llmStream, i == 0, firstEventGuard)
		if err != nil {
			llmStream.Close()

			return nil, err
		}
		if !hasNext {
			break
		}

		event := llmStream.Current()
		if event != nil && event.Error != nil {
			llmStream.Close()
			return nil, event.Error
		}
		content := hasResponseContent(event)
		if p.streamOutputCommit {
			content = hasResponseOutput(event)
		} else if !content && p.inboundFormat == llm.APIFormatAnthropicMessage {
			// Messages 客户端需要在下一轮原样回传加密块，即使本轮没有正文。
			content = hasRedactedReasoning(event)
		}
		if content {
			// Meaningful output commits the attempt immediately. Do not apply the
			// private metadata budget to legitimate large media/audio payloads.
			buffered = append(buffered, event)

			return streams.PrependStream(llmStream, buffered...), nil
		}
		if preReadUntilContent {
			eventBytes, err := json.Marshal(event)
			if err != nil || len(eventBytes) > maxPreCommitBufferedBytes-bufferedBytes {
				llmStream.Close()

				return nil, ErrPreCommitBufferExceeded
			}
			bufferedBytes += len(eventBytes)
		}
		buffered = append(buffered, event)
		if preReadUntilContent && len(buffered) > maxPreCommitBufferedEvents {
			llmStream.Close()

			return nil, ErrPreCommitBufferExceeded
		}

		if !preReadUntilContent && !p.emptyResponseDetection {
			return streams.PrependStream(llmStream, buffered...), nil
		}

		// Recognize both the shared sentinel pointer (llm.DoneResponse) and a
		// freshly-constructed "[DONE]" terminator: outbound transformers that emit
		// terminal events as new *llm.Response (e.g. OpenAI TTS binary streams) must
		// still trigger empty-response handling when no audio chunks were produced.
		if isTerminalLlmStreamEvent(event) {
			if err := llmStream.Err(); err != nil {
				llmStream.Close()
				return nil, err
			}
			if !p.emptyResponseDetection && !p.streamOutputCommit {
				return streams.PrependStream(llmStream, buffered...), nil
			}

			// Reached end without content — empty response
			slog.WarnContext(ctx, "empty response detected",
				slog.Int("events_read", len(buffered)),
			)

			llmStream.Close()

			return nil, ErrEmptyResponse
		}

		// Once retry is enabled, metadata must remain private to this attempt
		// until meaningful content commits it, a terminal event completes it, or
		// the stream fails. Flushing merely because an event-count probe limit was
		// reached leaks a failed attempt and makes a still-safe retry impossible.
		if !preReadUntilContent && len(buffered) >= probeLimit {
			break
		}
	}

	if err := llmStream.Err(); err != nil {
		llmStream.Close()

		return nil, err
	}

	if preReadUntilContent {
		llmStream.Close()

		return nil, llm.ErrStreamIncomplete
	}

	// Didn't find content or finish in the bounded empty-response probe - treat
	// as non-empty and let the handler consume the stream.
	if len(buffered) > 0 {
		return streams.PrependStream(llmStream, buffered...), nil
	}

	return llmStream, nil
}

func nextLlmStreamEvent(
	ctx context.Context,
	llmStream streams.Stream[*llm.Response],
	firstEvent bool,
	firstEventGuard *responsePhaseGuard,
) (bool, error) {
	if !firstEvent || firstEventGuard == nil {
		return llmStream.Next(), nil
	}

	hasNext := llmStream.Next()
	if hasNext {
		if !firstEventGuard.acceptFirstEvent() {
			llmStream.Close()

			return false, responseTimeoutError(firstEventGuard.timeoutError(), llmStream.Err())
		}

		return true, nil
	}

	firstEventGuard.completeFirstEventPhase()
	if firstEventGuard.timedOut() {
		llmStream.Close()

		return false, responseTimeoutError(firstEventGuard.timeoutError(), llmStream.Err())
	}

	if ctx.Err() != nil {
		firstEventGuard.cancelStream()
		llmStream.Close()

		// Auto-aggregation has an outer response timer and no inner first-event
		// timer. Its cancellation must not erase an already published failure.
		if err := llmStream.Err(); httpclient.IsWebSocketTransportVerdict(err) {
			return false, afterUnsafeDispatch(err)
		}
		return false, ctx.Err()
	}

	return hasNext, nil
}

// Process executes the streaming LLM pipeline
// Steps: outbound transform -> HTTP stream -> outbound stream transform -> inbound stream transform.
func (p *pipeline) stream(
	ctx context.Context,
	executor Executor,
	request *httpclient.Request,
	firstEventTimeout time.Duration,
) (streams.Stream[*httpclient.StreamEvent], error) {
	streamCtx, firstEventGuard := newResponsePhaseGuard(ctx, request, firstEventTimeout, p.requestUploadTimeout, ErrStreamFirstEventTimeout)

	outboundStream, err := executor.DoStream(streamCtx, request)
	if firstEventGuard.timedOut() {
		if outboundStream != nil {
			closeErr := outboundStream.Close()
			err = errors.Join(err, outboundStream.Err(), closeErr)
		}

		timeoutErr := firstEventGuard.finishBeforeFirstEvent(err)
		p.applyRawErrorResponseMiddlewares(ctx, timeoutErr)

		return nil, timeoutErr
	}
	if err != nil {
		err = firstEventGuard.finishBeforeFirstEvent(err)

		// Apply error response middlewares
		p.applyRawErrorResponseMiddlewares(ctx, err)

		if httpclient.IsLocalWebSocketRejection(err) {
			return nil, err
		}
		if errors.Is(err, ErrStreamFirstEventTimeout) {
			return nil, err
		}

		if errors.Is(err, shared.ErrUpstreamContinuationRejected) {
			return nil, WrapUpstreamError(err)
		}
		if errors.Is(err, shared.ErrResponsesContinuationUnavailable) && errors.Is(err, httpclient.ErrRequestNotSent) {
			return nil, err
		}

		if httpErr, ok := errors.AsType[*httpclient.Error](err); ok {
			return nil, p.transformDispatchError(ctx, httpErr, err)
		}

		return nil, WrapUpstreamError(err)
	}
	upstreamHeaders := httpclient.GetResponseHeaders(outboundStream)
	responseHeaders := httpclient.MergeForwardResponseHeaders(nil, upstreamHeaders)
	outboundStream = httpclient.WithResponseHeaders(preserveStreamCapabilities(outboundStream,
		&responseTimeoutStream{Stream: outboundStream, ctx: streamCtx}), upstreamHeaders)

	// Apply raw stream middlewares
	rawStream := outboundStream

	outboundStream, err = p.applyRawStreamMiddlewares(ctx, outboundStream)
	if err != nil {
		rawStream.Close()
		err = firstEventGuard.finishBeforeFirstEvent(err)
		p.applyRawErrorResponseMiddlewares(ctx, err)

		if errors.Is(err, ErrStreamFirstEventTimeout) {
			return nil, err
		}

		return nil, fmt.Errorf("failed to apply raw stream middlewares: %w", err)
	}

	if !p.media && slog.Default().Enabled(ctx, slog.LevelDebug) {
		outboundStream = preserveStreamCapabilities(outboundStream, streams.Map(outboundStream,
			func(event *httpclient.StreamEvent) *httpclient.StreamEvent {
				slog.DebugContext(ctx, "Outbound stream event", slog.Any("event", event))
				return event
			},
		))
	}

	preReadLlm := p.emptyResponseDetection || firstEventTimeout > 0 || p.hasStreamRetryBudget() || p.streamOutputCommit
	var preReadErr error
	if !preReadLlm {
		_, _, payloadMode, uploaded := request.TransportTrace.UploadedPayload()
		if uploaded && payloadMode == "delta" {
			// A Responses converter may discard metadata and read another event.
			// Delta recovery only inspects one raw event, then replays it through
			// conversion and persistence exactly once. Even on failure, attach those
			// wrappers below before closing so their attempt finalizers still run.
			if outboundStream.Next() {
				outboundStream = preserveStreamCapabilities(outboundStream, streams.PrependStream(outboundStream, outboundStream.Current()))
			} else {
				preReadErr = outboundStream.Err()
				if preReadErr == nil {
					preReadErr = llm.ErrStreamIncomplete
				}
			}
		}
	}

	llmStream, err := p.Outbound.TransformStream(ctx, request, outboundStream)
	if err != nil {
		outboundStream.Close()
		err = firstEventGuard.finishBeforeFirstEvent(err)
		p.applyRawErrorResponseMiddlewares(ctx, err)

		slog.ErrorContext(ctx, "Failed to transform streaming request", p.logError(err))

		if errors.Is(err, ErrStreamFirstEventTimeout) {
			return nil, err
		}

		return nil, WrapUpstreamError(err)
	}

	rawLlmStream := llmStream

	// Apply LLM stream middlewares
	llmStream, err = p.applyLlmStreamMiddlewares(ctx, llmStream)
	if err != nil {
		rawLlmStream.Close()
		err = firstEventGuard.finishBeforeFirstEvent(err)
		p.applyRawErrorResponseMiddlewares(ctx, err)

		if errors.Is(err, ErrStreamFirstEventTimeout) {
			return nil, err
		}

		return nil, fmt.Errorf("failed to apply llm stream middlewares: %w", err)
	}

	if !p.media && slog.Default().Enabled(ctx, slog.LevelDebug) {
		llmStream = preserveStreamCapabilities(llmStream, streams.Map(llmStream, func(event *llm.Response) *llm.Response {
			slog.DebugContext(ctx, "LLM stream event", slog.Any("event", event))
			return event
		}))
	}

	// Check stream start before the handler commits the response. This enforces
	// first-event timeout, empty-response detection, and pre-content retry.
	if preReadLlm {
		source := llmStream
		llmStream, preReadErr = p.preReadLlmStream(ctx, source, firstEventGuard)
		if preReadErr != nil {
			source.Close()
		}
	} else if preReadErr != nil {
		llmStream.Close()
	} else {
		firstEventGuard.stop()
	}
	if preReadErr != nil {
		err = p.streamReadError(ctx, request, firstEventGuard.finishBeforeFirstEvent(preReadErr))
		if !shouldWrapPreReadStreamError(err) {
			return nil, err
		}
		return nil, WrapUpstreamError(err)
	}

	firstEventRecorded := preReadLlm
	llmStream = preserveStreamCapabilities(llmStream, streams.MapErr(llmStream, func(resp *llm.Response) (*llm.Response, error) {
		if !firstEventRecorded {
			request.ReportHTTPProgress(httpclient.TransportFirstEvent, time.Now())
			firstEventRecorded = true
		}
		return withTransformerMetadata(request.TransformerMetadata, resp), nil
	}))
	inboundStream, err := p.Inbound.TransformStream(ctx, llmStream)
	if err != nil {
		llmStream.Close()
		firstEventGuard.cancelStream()
		p.applyRawErrorResponseMiddlewares(ctx, err)

		slog.ErrorContext(ctx, "Failed to transform streaming request", p.logError(err))

		return nil, err
	}

	rawInboundStream := inboundStream

	inboundStream, err = p.applyInboundRawStreamMiddlewares(ctx, inboundStream)
	if err != nil {
		rawInboundStream.Close()
		firstEventGuard.cancelStream()
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, fmt.Errorf("failed to apply inbound raw stream middlewares: %w", err)
	}

	if !p.media && slog.Default().Enabled(ctx, slog.LevelDebug) {
		inboundStream = preserveStreamCapabilities(inboundStream, streams.Map(
			inboundStream,
			func(event *httpclient.StreamEvent) *httpclient.StreamEvent {
				slog.DebugContext(ctx, "Inbound stream event", slog.Any("event", event))
				return event
			},
		))
	}

	if firstEventGuard != nil {
		inboundStream = &cancelOnCloseStream{
			stream: inboundStream,
			cancel: firstEventGuard.cancelStream,
		}
	}

	return httpclient.WithResponseHeaders(inboundStream, responseHeaders), nil
}
