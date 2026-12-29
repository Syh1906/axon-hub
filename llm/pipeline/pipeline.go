package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// Retryable interface for transformers that support channel switching.
type Retryable interface {
	// HasMoreChannels returns true if there are more channels to switch to.
	// It will only be called if the attempt count is less than maxRetries.
	HasMoreChannels() bool

	// NextChannel switches to the next channel.
	// It will be called if HasMoreChannels returns true.
	NextChannel(ctx context.Context) error
}

// RetryStopObserver receives the pipeline's actual terminal retry decision.
// Observers must not change routing or propagate diagnostic persistence failures.
type RetryStopObserver interface{ OnRetryStopped(context.Context, string) }

// Called after an attempt has returned its response or its classified timeout,
// before the retry loop moves to the next candidate.
type dispatchAttemptObserver interface{ FinishDispatchAttempt(error) }

func (p *pipeline) notifyRetryStopped(ctx context.Context, reason string) {
	if observer, ok := p.Outbound.(RetryStopObserver); ok {
		observer.OnRetryStopped(ctx, reason)
	}
}

// ChannelRetryable interface for transformers that support same-channel retry.
type ChannelRetryable interface {
	// CanRetry returns true if the transformer can retry for current channel given the error that occurred.
	// It will only be called if the attempt count is less than maxSameChannelRetries.
	CanRetry(err error) bool

	// PrepareForRetry prepares the transformer for retry.
	// It will be called if CanRetry returns true.
	PrepareForRetry(ctx context.Context) error
}

// ContinuationRecovery prepares one replay of an explicitly rejected Responses
// continuation without changing the selected channel or consuming retry policy.
type ContinuationRecovery interface {
	PrepareContinuationRecovery(context.Context) (bool, error)
}

// ChannelTimeoutRetryable permits a timeout retry only when the transformer can
// choose another address. Other transformers still skip same-channel timeouts.
type ChannelTimeoutRetryable interface {
	CanRetryAfterTimeout(err error) bool
}

// ChannelSameChannelRetryLimit is an optional interface a ChannelRetryable may
// also implement to override the global max same-channel retries for the current
// channel. It is checked on every same-channel retry decision.
type ChannelSameChannelRetryLimit interface {
	// SameChannelRetryLimit returns the max same-channel retries for the current
	// channel. ok is false when the channel sets no override, in which case the
	// global retry policy value is used.
	SameChannelRetryLimit() (limit int, ok bool)
}

// ChannelCustomizedExecutor interface for channel need custom the process of request.
// The customized executor will be used to execute the request.
// e.g. the aws bedrock process need a custom executor to handle the request.
type ChannelCustomizedExecutor interface {
	CustomizeExecutor(Executor) Executor
}

// ResponseTimeoutProvider lets an outbound transformer override the pipeline
// response timeouts for the current attempt. It is how per-channel timeout
// settings are applied: the outbound transformer knows which channel is
// currently selected, including after a retry switches channels.
//
// A nil return value means "keep the pipeline default" for that timeout, so a
// channel can override only one of the two timeouts. A non-nil zero duration
// disables the corresponding timeout.
type ResponseTimeoutProvider interface {
	ResponseTimeouts(ctx context.Context) (streamFirstEventTimeout, nonStreamTimeout *time.Duration)
}

// Option defines a pipeline configuration option.
type Option func(*pipeline)

// WithNextRound 在本轮用量已结算后决定是否继续。下一轮重新执行出站准入，
// 不重复注册客户端请求，也不把中间工具调用作为最终答复。
func WithNextRound(next func(context.Context, *httpclient.Response, *llm.Response) (bool, error)) Option {
	return func(p *pipeline) { p.nextRound = next }
}

// WithRetry configures both cross-channel and same-channel retry behavior for the pipeline.
// maxChannelRetries: the maximum number of times to switch to the next channel.
// maxSameChannelRetries: the maximum number of times to retry the same channel.
// retryDelay: the delay between retries.
func WithRetry(maxChannelRetries, maxSameChannelRetries int, retryDelay time.Duration) Option {
	return func(p *pipeline) {
		p.maxChannelRetries = maxChannelRetries
		p.maxSameChannelRetries = maxSameChannelRetries
		p.retryDelay = retryDelay
	}
}

// WithRetryDelayBeforeSwitch lets NextChannel check live availability after
// the retry delay. Same-channel retries keep their usual timing.
func WithRetryDelayBeforeSwitch() Option {
	return func(p *pipeline) { p.delayBeforeSwitch = true }
}

// WithRetriesDisabled marks the pipeline as running with the global retry policy
// switched off. A channel-level override only adjusts the retry count while the
// policy is enabled; it must not switch retries back on.
func WithRetriesDisabled() Option {
	return func(p *pipeline) {
		p.retriesDisabled = true
	}
}

// WithMiddlewares configures decorators for the pipeline.
func WithMiddlewares(decorators ...Middleware) Option {
	return func(p *pipeline) {
		p.middlewares = append(p.middlewares, decorators...)
	}
}

// WithEmptyResponseDetection enables detection of empty streaming responses.
// When enabled, the pipeline pre-reads up to 3 events from the LLM stream to check
// if the response contains any meaningful content. If the stream ends without content,
// an ErrEmptyResponse error is returned so the existing retry flow can handle it as a failed attempt.
func WithEmptyResponseDetection() Option {
	return func(p *pipeline) {
		p.emptyResponseDetection = true
	}
}

func WithResponseTimeouts(streamFirstEventTimeout, nonStreamTimeout time.Duration) Option {
	return func(p *pipeline) {
		p.streamFirstEventTimeout = streamFirstEventTimeout
		p.nonStreamTimeout = nonStreamTimeout
	}
}

// WithRequestUploadTimeout bounds native HTTP connection/upload before the
// response timer starts. Zero leaves that phase to the overall caller deadline.
func WithRequestUploadTimeout(timeout time.Duration) Option {
	return func(p *pipeline) { p.requestUploadTimeout = timeout }
}

// WithStreamOutputCommit keeps reasoning-only and startup events private until
// user-visible output. It is used by callers racing short structured responses.
func WithStreamOutputCommit() Option {
	return func(p *pipeline) { p.streamOutputCommit = true }
}

// WithDispatchGuard prevents future attempts after a concurrent attempt has
// reported an outcome that forbids replay. It never cancels an in-flight call.
func WithDispatchGuard(guard func() error) Option {
	return func(p *pipeline) { p.dispatchGuard = guard }
}

// ErrBackupStartBudget stops before sending a backup that cannot start in time.
var ErrBackupStartBudget = errors.New("remaining time is insufficient to start the backup address")

// DispatchStoppedError carries the last actual provider outcome for health reporting.
type DispatchStoppedError struct {
	Cause            error
	LastAttemptError error
}

func (e *DispatchStoppedError) Error() string { return e.Cause.Error() }
func (e *DispatchStoppedError) Unwrap() error { return e.Cause }

// Factory creates pipeline instances.
type Factory struct {
	Executor Executor
}

// NewFactory creates a new pipeline factory.
func NewFactory(executor Executor) *Factory {
	return &Factory{
		Executor: executor,
	}
}

// Pipeline creates a new pipeline with options.
func (f *Factory) Pipeline(
	inbound transformer.Inbound,
	outbound transformer.Outbound,
	opts ...Option,
) *pipeline {
	p := &pipeline{
		Executor:             f.Executor,
		Inbound:              inbound,
		Outbound:             outbound,
		requestUploadTimeout: -1, // Inherit the selected attempt's response budget.
	}

	// Apply options
	for _, opt := range opts {
		opt(p)
	}

	return p
}

// pipeline implements the main pipeline logic with retry capabilities.
type pipeline struct {
	media                   bool
	nextRound               func(context.Context, *httpclient.Response, *llm.Response) (bool, error)
	continuing              bool
	replayUnsafe            bool
	cleanupOnce             sync.Once
	Executor                Executor
	Inbound                 transformer.Inbound
	Outbound                transformer.Outbound
	middlewares             []Middleware
	maxChannelRetries       int
	maxSameChannelRetries   int
	retriesDisabled         bool
	retryDelay              time.Duration
	delayBeforeSwitch       bool
	emptyResponseDetection  bool
	inboundFormat           llm.APIFormat
	streamFirstEventTimeout time.Duration
	nonStreamTimeout        time.Duration
	requestUploadTimeout    time.Duration
	streamOutputCommit      bool
	dispatchGuard           func() error
}

type Result struct {
	// Stream indicates whether the response is a stream
	Stream bool

	// Response is the final HTTP response, if Stream is false
	Response *httpclient.Response

	// EventStream is the stream of events, if Stream is true
	EventStream streams.Stream[*httpclient.StreamEvent]
}

func (p *pipeline) logError(err error) slog.Attr {
	if p.media {
		return slog.String("error_type", fmt.Sprintf("%T", err))
	}
	return slog.Any("error", err)
}

func (p *pipeline) applyBeforeRequestMiddlewares(ctx context.Context, request *llm.Request) (*llm.Request, error) {
	var err error

	for _, dec := range p.middlewares {
		request, err = dec.OnInboundLlmRequest(ctx, request)
		if err != nil {
			return nil, err
		}
	}

	return request, nil
}

func (p *pipeline) applyInboundRawResponseMiddlewares(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	var err error

	for _, dec := range p.middlewares {
		response, err = dec.OnInboundRawResponse(ctx, response)
		if err != nil {
			return nil, err
		}
	}

	return response, nil
}

func (p *pipeline) applyInboundRawStreamMiddlewares(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
	var err error

	for _, dec := range p.middlewares {
		stream, err = dec.OnInboundRawStream(ctx, stream)
		if err != nil {
			return nil, err
		}
	}

	return stream, nil
}

func (p *pipeline) applyRawRequestMiddlewares(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
	var err error

	for _, dec := range p.middlewares {
		request, err = dec.OnOutboundRawRequest(ctx, request)
		if err != nil {
			return nil, err
		}
	}

	return request, nil
}

func (p *pipeline) applyRawResponseMiddlewares(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	var err error

	// Response middlewares should be applied in reverse order (last to first)
	for i := len(p.middlewares) - 1; i >= 0; i-- {
		response, err = p.middlewares[i].OnOutboundRawResponse(ctx, response)
		if err != nil {
			return nil, err
		}
	}

	return response, nil
}

func (p *pipeline) applyRawStreamMiddlewares(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
	var err error

	// Stream middlewares should be applied in reverse order (last to first)
	for i := len(p.middlewares) - 1; i >= 0; i-- {
		stream, err = p.middlewares[i].OnOutboundRawStream(ctx, stream)
		if err != nil {
			return nil, err
		}
	}

	return stream, nil
}

func (p *pipeline) applyRawErrorResponseMiddlewares(ctx context.Context, err error) {
	err = requestTimeoutCause(ctx, err)
	// A dispatch can time out after HTTP headers but before the first
	// decoder read. A clean Close then has no error to attest the send.
	if p.replayUnsafe && (isResponseTimeoutError(err) || errors.Is(err, context.DeadlineExceeded)) {
		err = afterUnsafeDispatch(err)
	}
	// Error response middlewares should be applied in reverse order (last to first)
	for i := len(p.middlewares) - 1; i >= 0; i-- {
		p.middlewares[i].OnOutboundRawError(ctx, err)
	}
}

func (p *pipeline) applyLlmResponseMiddlewares(ctx context.Context, response *llm.Response) (*llm.Response, error) {
	var err error

	// LLM response middlewares should be applied in reverse order (last to first)
	for i := len(p.middlewares) - 1; i >= 0; i-- {
		response, err = p.middlewares[i].OnOutboundLlmResponse(ctx, response)
		if err != nil {
			return nil, err
		}
	}

	return response, nil
}

func (p *pipeline) applyLlmStreamMiddlewares(ctx context.Context, stream streams.Stream[*llm.Response]) (streams.Stream[*llm.Response], error) {
	var err error

	// LLM stream middlewares should be applied in reverse order (last to first)
	for i := len(p.middlewares) - 1; i >= 0; i-- {
		stream, err = p.middlewares[i].OnOutboundLlmStream(ctx, stream)
		if err != nil {
			return nil, err
		}
	}

	return stream, nil
}

func (p *pipeline) finishProcess() {
	p.cleanupOnce.Do(func() {
		for _, middleware := range p.middlewares {
			defer middleware.OnProcessEnd()
		}
	})
}

// DiscardPrepared 在调用方取消已准备好的请求时释放中间件资源。
func (p *pipeline) DiscardPrepared() { p.finishProcess() }

func (p *pipeline) Process(ctx context.Context, request *httpclient.Request) (*Result, error) {
	defer p.finishProcess()
	llmRequest, err := p.Prepare(ctx, request)
	if err != nil {
		return nil, err
	}
	return p.ProcessPrepared(ctx, llmRequest)
}

// Prepare validates and selects candidates once before dispatch. Callers that
// schedule independent attempts must give each attempt its own pipeline/state.
func (p *pipeline) Prepare(ctx context.Context, request *httpclient.Request) (*llm.Request, error) {
	prepared := false
	defer func() {
		if !prepared {
			p.finishProcess()
		}
	}()
	// Step 1: Transform httpclient.Request to llm.Request using inbound transformer
	llmRequest, err := p.Inbound.TransformRequest(ctx, request)
	if err != nil {
		return nil, err
	}

	// Make the original raw request available before request middlewares run.
	llmRequest.RawRequest = request

	// Step 2: Apply before request middlewares
	llmRequest, err = p.applyBeforeRequestMiddlewares(ctx, llmRequest)
	if err != nil {
		return nil, err
	}

	prepared = true
	return llmRequest, nil
}

// A provider transformer sees only the HTTP response. Preserve the transport's
// delivery verdict even when the transformer constructs an unrelated error.
func (p *pipeline) transformDispatchError(ctx context.Context, response *httpclient.Error, cause error) error {
	converted := p.Outbound.TransformError(ctx, response)
	switch {
	case errors.Is(cause, httpclient.ErrWebSocketPeerClosed1011):
		// Only the reader attests a relayed close. The response timer can
		// still expire while the raw failure is being persisted or converted.
		return WrapUpstreamError(errors.Join(httpclient.ErrRequestMayHaveExecuted, httpclient.ErrWebSocketPeerClosed1011, converted))
	case errors.Is(cause, httpclient.ErrRequestMayHaveExecuted):
		return WrapUpstreamError(afterUnsafeDispatch(converted))
	case errors.Is(cause, httpclient.ErrRequestNotSent):
		return WrapUpstreamError(fmt.Errorf("%w: %w", httpclient.ErrRequestNotSent, converted))
	}
	return WrapUpstreamError(converted)
}

func afterUnsafeDispatch(err error) error {
	if errors.Is(err, httpclient.ErrRequestMayHaveExecuted) || errors.Is(err, shared.ErrUpstreamContinuationRejected) {
		return err
	}
	return fmt.Errorf("%w: %w", httpclient.ErrRequestMayHaveExecuted, err)
}

func continuationStopReason(ctx context.Context, err error, fallback string) string {
	switch {
	case errors.Is(err, httpclient.ErrRequestMayHaveExecuted):
		return "upstream_outcome_unknown"
	case errors.Is(err, ErrPreCommitBufferExceeded), errors.Is(err, httpclient.ErrStreamEventTooLarge):
		return "response_size_limit"
	case ctx.Err() != nil:
		return "context_done"
	case shared.IsResponsesRecoveryError(err), errors.Is(err, httpclient.ErrContinuationUnavailable), errors.Is(err, httpclient.ErrContinuationRestoreFailed):
		return "continuation_unavailable"
	default:
		return fallback
	}
}

// ProcessPrepared runs the ordinary retry policy for an already prepared request.
func (p *pipeline) ProcessPrepared(ctx context.Context, llmRequest *llm.Request, options ...Option) (*Result, error) {
	defer p.finishProcess()
	for _, option := range options {
		option(p)
	}
	p.inboundFormat = llmRequest.APIFormat
	p.media = llmRequest.ResponsesMedia.Feature() != ""
	originalStream := llmRequest.Stream

	var lastErr error

	channelSwitches := 0
	sameChannelRetries := 0
	continuationRecoveries := 0

	// Step 3: Process the request
	for {
		if p.dispatchGuard != nil {
			if err := p.dispatchGuard(); err != nil {
				p.notifyRetryStopped(ctx, "concurrent_attempt_stopped")
				return nil, &DispatchStoppedError{Cause: err, LastAttemptError: lastErr}
			}
		}
		llmRequest.Stream = originalStream

		result, err := p.processRequest(ctx, llmRequest)
		if observer, ok := p.Outbound.(dispatchAttemptObserver); ok {
			observer.FinishDispatchAttempt(err)
		}
		if err == nil {
			if p.continuing {
				p.continuing = false
				continue
			}
			return result, nil
		}
		if _, stopped := errors.AsType[*DispatchStoppedError](err); stopped {
			return nil, err
		}
		if errors.Is(err, httpclient.ErrRequestMayHaveExecuted) {
			p.notifyRetryStopped(ctx, "upstream_outcome_unknown")
			if llmRequest.RequestType == llm.RequestTypeVideo {
				return nil, &llm.ResponseError{StatusCode: 502, Cause: err, Detail: llm.ErrorDetail{
					Code: llm.ErrCodeVideoCreateOutcomeUnknown, Type: "upstream_error",
					Message: "The provider may have accepted the video task. Do not resubmit automatically.",
				}}
			}
			return nil, err
		}
		// A recovery execution must report its own outcome; neither another
		// recovery nor an ordinary retry may replay it after a second failure.
		if continuationRecoveries > 0 {
			p.notifyRetryStopped(ctx, continuationStopReason(ctx, err, "retry_limit"))
			return nil, err
		}
		if errors.Is(err, shared.ErrUpstreamContinuationRejected) {
			if recovery, ok := p.Outbound.(ContinuationRecovery); ok && ctx.Err() == nil {
				prepared, preparationErr := recovery.PrepareContinuationRecovery(ctx)
				if preparationErr != nil {
					err = preparationErr
				} else if prepared {
					continuationRecoveries++
					lastErr = err
					continue
				}
			}
			p.notifyRetryStopped(ctx, continuationStopReason(ctx, err, "continuation_unavailable"))
			return nil, err
		}
		if p.nextRound != nil {
			return nil, err
		}

		if errors.Is(err, ErrBackupStartBudget) && lastErr != nil {
			p.notifyRetryStopped(ctx, "insufficient_backup_time")
			return nil, lastErr
		}
		lastErr = err
		if errors.Is(lastErr, httpclient.ErrContinuationUnavailable) || errors.Is(lastErr, httpclient.ErrContinuationRestoreFailed) {
			p.notifyRetryStopped(ctx, "continuation_unavailable")
			return nil, lastErr
		}
		if llmRequest.RequestType == llm.RequestTypeVideo && IsUpstreamError(lastErr) && !errors.Is(lastErr, httpclient.ErrRequestNotSent) {
			return nil, lastErr
		}
		var stop interface{ StopRetry() bool }
		if shared.IsResponsesRecoveryError(lastErr) {
			// A received-stage reply rule can synthesize the same public 400.
			// Preserve its origin so a relay cannot treat it as a local miss.
			if errors.As(lastErr, &stop) {
				return nil, lastErr
			}
			// Normalize the public message, not the origin. An HTTP provider's
			// 400 is not a local pre-dispatch rejection at a WS relay.
			missing := shared.ResponsesRecoveryError()
			if shared.IsResponsesWebSocket(ctx) && !errors.Is(lastErr, shared.ErrResponsesContinuationUnavailable) {
				return nil, WrapUpstreamError(missing)
			}
			return nil, missing
		}
		if errors.Is(lastErr, transformer.ErrUnsupportedConversion) {
			return nil, lastErr
		}
		if errors.Is(lastErr, ErrPreCommitBufferExceeded) || errors.Is(lastErr, httpclient.ErrStreamEventTooLarge) {
			p.notifyRetryStopped(ctx, "response_size_limit")
			return nil, lastErr
		}

		// Stop retrying if the context is canceled or the deadline is exceeded.
		if ctx.Err() != nil {
			p.notifyRetryStopped(ctx, "context_done")
			return nil, lastErr
		}

		// Determine retry strategy
		if IsUpstreamError(lastErr) {
			if observer, ok := p.Outbound.(interface {
				BeforeUpstreamRetry(context.Context, error) error
			}); ok {
				lastErr = WrapUpstreamError(observer.BeforeUpstreamRetry(ctx, lastErr))
			}
		}
		if errors.As(lastErr, &stop) && stop.StopRetry() {
			p.notifyRetryStopped(ctx, "reply_rule")
			return nil, lastErr
		}
		canRetry := false
		timeoutRetry := isResponseTimeoutError(lastErr)

		// 1. Try same-channel retry first if supported
		if channelRetryable, ok := p.Outbound.(ChannelRetryable); ok && sameChannelRetries < p.maxSameChannelRetriesFor() {
			allowSameChannel := false
			if timeoutRetry {
				if timeoutRetryable, ok := p.Outbound.(ChannelTimeoutRetryable); ok {
					allowSameChannel = timeoutRetryable.CanRetryAfterTimeout(lastErr)
				}
			} else {
				allowSameChannel = channelRetryable.CanRetry(lastErr)
			}
			if allowSameChannel {
				if err := channelRetryable.PrepareForRetry(ctx); err == nil {
					sameChannelRetries++
					canRetry = true

					slog.DebugContext(ctx, "retrying same channel",
						slog.Int("same_channel_attempt", sameChannelRetries),
						slog.Int("max_same_channel_retries", p.maxSameChannelRetriesFor()),
					)
				} else {
					slog.WarnContext(ctx, "failed to prepare same channel retry, will try channel switch", p.logError(err))
				}
			}
		}

		// 2. If same-channel retry not possible/exhausted, try channel switching
		waitBeforeSwitch := !canRetry && p.delayBeforeSwitch
		if !canRetry && channelSwitches < p.maxChannelRetries {
			if retryable, ok := p.Outbound.(Retryable); ok && retryable.HasMoreChannels() {
				if waitBeforeSwitch && !p.waitForRetry(ctx) {
					return nil, lastErr
				}
				if err := retryable.NextChannel(ctx); err == nil {
					channelSwitches++
					sameChannelRetries = 0 // Reset same-channel attempts for new channel
					canRetry = true

					slog.DebugContext(ctx, "switched to next channel",
						slog.Int("channel_switch_attempt", channelSwitches),
						slog.Int("max_channel_retries", p.maxChannelRetries),
					)
				} else {
					slog.WarnContext(ctx, "failed to switch to next channel", p.logError(err))
				}
			}
		}

		// If no retry strategy worked, break and return last error
		if !canRetry {
			reason := "no_retry_available"
			if p.maxChannelRetries == 0 && p.getMaxSameChannelRetries() == 0 {
				reason = "retry_disabled"
			} else if channelSwitches >= p.maxChannelRetries && sameChannelRetries >= p.getMaxSameChannelRetries() {
				reason = "retry_limit"
			} else if retryable, ok := p.Outbound.(Retryable); ok && !retryable.HasMoreChannels() {
				reason = "candidates_exhausted"
			}
			p.notifyRetryStopped(ctx, reason)
			break
		}

		if !waitBeforeSwitch && !p.waitForRetry(ctx) {
			return nil, lastErr
		}

		slog.WarnContext(ctx, "request process failed, retrying...",
			p.logError(lastErr),
			slog.Int("channel_switches", channelSwitches),
			slog.Int("same_channel_retries", sameChannelRetries),
		)
	}

	return nil, lastErr
}

func (p *pipeline) waitForRetry(ctx context.Context) bool {
	if p.retryDelay <= 0 {
		return true
	}
	timer := time.NewTimer(p.retryDelay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (p *pipeline) processRequest(ctx context.Context, request *llm.Request) (_ *Result, resultErr error) {
	p.replayUnsafe = false
	originalWantStream := request.Stream != nil && *request.Stream
	metadata := maps.Clone(request.TransformerMetadata)

	httpReq, err := p.Outbound.TransformRequest(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("failed to transform request: %w", err)
	}

	httpReq.TransformerMetadata = mergeTransformerMetadata(metadata, httpReq.TransformerMetadata)
	httpReq = httpclient.MergeInboundRequest(httpReq, request.RawRequest)

	httpReq, err = httpclient.FinalizeAuthHeaders(httpReq)
	if err != nil {
		return nil, fmt.Errorf("invalid authentication config: %w", err)
	}

	// Apply raw request middlewares
	httpReq, err = p.applyRawRequestMiddlewares(ctx, httpReq)
	if err != nil {
		if errors.Is(err, ErrBackupStartBudget) {
			return nil, err // no new execution or provider outcome
		}
		p.applyRawErrorResponseMiddlewares(ctx, err)

		return nil, fmt.Errorf("failed to apply raw request middlewares: %w", err)
	}

	// Keep delivery state outside error transformations: timeouts, aggregation,
	// and provider error decoding must not make an ambiguous WS send replayable.
	httpReq.OnReplayUnsafe = func() { p.replayUnsafe = true }
	defer func() {
		if p.replayUnsafe && resultErr != nil {
			resultErr = afterUnsafeDispatch(resultErr)
		}
	}()

	executor := p.Executor
	if c, ok := p.Outbound.(ChannelCustomizedExecutor); ok {
		executor = c.CustomizeExecutor(executor)
	}

	effectiveWantStream := request.Stream != nil && *request.Stream
	// Resolve the timeouts after TransformRequest so the outbound transformer
	// has selected the channel for this attempt and can apply channel overrides.
	streamFirstEventTimeout, nonStreamTimeout := p.effectiveResponseTimeouts(ctx)

	var result *Result
	switch {
	case originalWantStream:
		result = &Result{
			Stream: true,
		}

		stream, err := p.stream(ctx, executor, httpReq, streamFirstEventTimeout)
		if err != nil {
			return nil, fmt.Errorf("failed to stream request: %w", err)
		}

		result.EventStream = stream
	case effectiveWantStream:
		result = &Result{
			Stream: false,
		}

		timeoutCtx, guard := newResponsePhaseGuard(ctx, httpReq, nonStreamTimeout, p.requestUploadTimeout, ErrNonStreamResponseTimeout)
		response, err := p.autoAggregateStream(timeoutCtx, executor, httpReq)
		if finalErr := guard.finishBeforeFirstEvent(err); finalErr != nil {
			if err == nil {
				p.applyRawErrorResponseMiddlewares(ctx, finalErr)
			}
			return nil, fmt.Errorf("failed to auto-aggregate streaming response: %w", finalErr)
		}

		result.Response = response
	default:
		result = &Result{
			Stream: false,
		}

		timeoutCtx, guard := newResponsePhaseGuard(ctx, httpReq, nonStreamTimeout, p.requestUploadTimeout, ErrNonStreamResponseTimeout)
		response, err := p.notStream(timeoutCtx, executor, httpReq)
		if finalErr := guard.finishBeforeFirstEvent(err); finalErr != nil {
			if err == nil {
				p.applyRawErrorResponseMiddlewares(ctx, finalErr)
			}
			return nil, finalErr
		}

		result.Response = response
	}

	return result, nil
}

// effectiveResponseTimeouts returns the timeouts to use for the current attempt,
// letting the outbound transformer override the pipeline-level defaults.
func (p *pipeline) effectiveResponseTimeouts(ctx context.Context) (time.Duration, time.Duration) {
	streamFirstEventTimeout := p.streamFirstEventTimeout
	nonStreamTimeout := p.nonStreamTimeout

	provider, ok := p.Outbound.(ResponseTimeoutProvider)
	if !ok {
		return streamFirstEventTimeout, nonStreamTimeout
	}

	streamOverride, nonStreamOverride := provider.ResponseTimeouts(ctx)
	if streamOverride != nil {
		streamFirstEventTimeout = *streamOverride
	}

	if nonStreamOverride != nil {
		nonStreamTimeout = *nonStreamOverride
	}

	return streamFirstEventTimeout, nonStreamTimeout
}

// getMaxSameChannelRetries returns the maximum number of same-channel retries.
func (p *pipeline) getMaxSameChannelRetries() int {
	return p.maxSameChannelRetries
}

// maxSameChannelRetriesFor returns the effective same-channel retry limit: a
// channel-level override when retries are enabled and the outbound transformer
// provides one, otherwise the global retry policy value. The override only
// adjusts the count; it cannot enable retries that the global policy disabled.
func (p *pipeline) maxSameChannelRetriesFor() int {
	if p.retriesDisabled {
		return 0
	}

	if override, ok := p.Outbound.(ChannelSameChannelRetryLimit); ok {
		if limit, ok := override.SameChannelRetryLimit(); ok {
			return limit
		}
	}

	return p.maxSameChannelRetries
}

func isResponseTimeoutError(err error) bool {
	return errors.Is(err, ErrStreamFirstEventTimeout) || errors.Is(err, ErrNonStreamResponseTimeout) || errors.Is(err, ErrRequestUploadTimeout)
}
