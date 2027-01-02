package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/usageanalytics"
	"github.com/looplj/axonhub/internal/pkg/xcontext"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/modelname"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// Precompiled regex patterns for sanitizeResponseBody to avoid recompiling on each call.
var (
	tokenRegex  = regexp.MustCompile(`(?i)(bearer[\s:=]+)[a-zA-Z0-9_\-\.]+`)
	apiKeyRegex = regexp.MustCompile(`(api[keyK]ey|API[keyK]ey)["']?\s*[:=]\s*["']?([a-zA-Z0-9_\-\.]{8,})["']?`)
	emailRegex  = regexp.MustCompile(`[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}`)
)

// sanitizeResponseBody redacts obvious secrets and truncates the body for safe logging.
func sanitizeResponseBody(body []byte, maxLen int) []byte {
	if len(body) == 0 {
		return body
	}

	str := string(body)

	// Redact bearer tokens (case-insensitive), preserving the bearer prefix
	str = tokenRegex.ReplaceAllString(str, "${1}[REDACTED]")

	// Redact API keys (common patterns)
	str = apiKeyRegex.ReplaceAllString(str, "$1=[REDACTED]")

	// Redact email addresses
	str = emailRegex.ReplaceAllString(str, "[EMAIL REDACTED]")

	// Truncate if too long
	if len(str) > maxLen {
		str = str[:maxLen] + "..."
	}

	return []byte(str)
}

// persistRequestExecutionMiddleware ensures a request execution exists and handles error updates.
type persistRequestExecutionMiddleware struct {
	pipeline.DummyMiddleware

	outbound *PersistentOutboundTransformer

	rawResponse    *httpclient.Response
	headerObserver *executionHeaderObserver
	cacheSample    *usageanalytics.CacheSample
	sampled        bool
}

// executionHeaderObserver keeps the upstream response headers of one execution in
// memory. The execution's terminal update writes them, so reading the response body
// does not wait for a database write when the headers arrive.
type executionHeaderObserver struct {
	executionID int
	observed    atomic.Bool
	headers     atomic.Pointer[http.Header]
}

func (o *executionHeaderObserver) observe(_ context.Context, headers http.Header) {
	o.observed.Store(true)
	cloned := headers.Clone()
	o.headers.Store(&cloned)
}

func (o *executionHeaderObserver) load() http.Header {
	if headers := o.headers.Load(); headers != nil {
		return *headers
	}
	return nil
}

func (o *executionHeaderObserver) peerAcknowledged() bool {
	if o == nil {
		return false
	}
	headers := o.headers.Load()
	return headers != nil && headers.Get(httpclient.BillingTierAckHeader) == "1"
}

// executionResponseHeaders returns the upstream response headers observed for executionID.
func (s *PersistenceState) executionResponseHeaders(executionID int) http.Header {
	if s == nil || s.ExecutionHeaders == nil || s.ExecutionHeaders.executionID != executionID {
		return nil
	}
	return s.ExecutionHeaders.load()
}

func persistRequestExecution(outbound *PersistentOutboundTransformer) pipeline.Middleware {
	return &persistRequestExecutionMiddleware{
		outbound: outbound,
	}
}

func (m *persistRequestExecutionMiddleware) Name() string {
	return "persist-request-execution"
}

func (m *persistRequestExecutionMiddleware) OnOutboundRawRequest(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
	// This middleware is reused across attempts. Response metadata belongs only
	// to the execution created for this outbound request.
	m.rawResponse = nil

	state := m.outbound.state
	if state == nil {
		return request, nil
	}
	if state.RequestExec != nil {
		if m.headerObserver != nil {
			m.headerObserver.observed.Store(false)
			request.OnResponseHeaders = m.headerObserver.observe
		}
		return request, nil
	}

	channel := m.outbound.GetCurrentChannel()
	if channel == nil {
		return request, nil
	}

	// Prefer the API format of the actual outbound request: transformers may emit
	// multiple formats (e.g. OpenAI outbound also builds audio speech/transcription
	// requests) while APIFormat() only reports the primary one.
	format := m.outbound.APIFormat()
	if request.APIFormat != "" {
		format = llm.APIFormat(request.APIFormat)
	}
	// Keep the channel model used for routing and pricing. Provider transforms
	// and body overrides may change the model in the final HTTP request.
	candidate := state.ChannelModelsCandidates[state.CurrentCandidateIndex]
	entry := candidate.Models[state.CurrentModelIndex]

	if !m.sampled && state.RawRequest != nil && state.Request != nil {
		sampleStart := time.Now()
		m.cacheSample = usageanalytics.CacheSampleFromRequest(state.RawRequest.Body, state.Request.Format, state.Request.ProjectID, state.Request.APIKeyID, state.Request.ModelID)
		state.PhaseTiming.addCacheSample(time.Since(sampleStart))
		m.sampled = true
	}
	selection := executionSelection(ctx, state)
	selection.UseActualModelPrice = entry.UseActualModelPrice
	selection.Dispatch = objects.RequestExecutionDispatchPending
	if c := state.ResponsesContinuation; c != nil && shared.IsResponsesAPI(ctx) {
		selection.ClientTransport = "http"
		if shared.IsResponsesWebSocket(ctx) {
			selection.ClientTransport = "websocket"
		}
		selection.Transfer = c.transfer()
		if responses.IsResponsesFormat(format) && state.LlmRequest != nil {
			selection.Cache = inboundCacheEvidence(ctx, state.LlmRequest.PromptCacheKey)
		}
	}
	if isResponsesFormat(format) {
		selection.UpstreamRef = biz.ResponsesUpstreamRef(request.URL, request.Headers)
		if candidate.continuationStrict && candidate.continuationUpstreamRef != "" && candidate.continuationUpstreamRef != selection.UpstreamRef {
			return nil, continuationRouteError("continuation_upstream_changed", "原历史使用的上游地址或账号已改变，请恢复原上游身份后继续会话。")
		}
	}
	recorded := *request
	if state.video != nil {
		recorded.JSONBody = fmt.Appendf(nil, `{"type":"video_read","bytes":%d,"redacted":true}`, len(request.Body))
	}
	persistExecStart := time.Now()
	requestExec, err := state.RequestService.CreateRequestExecution(
		ctx,
		channel,
		entry.ActualModel,
		state.Request,
		recorded,
		format,
		state.PassThroughApplied,
		m.cacheSample,
		selection,
		candidate.ModelCard,
		requestServiceTier(state, request, format),
	)
	state.PhaseTiming.addPersistExecution(time.Since(persistExecStart))
	if err != nil {
		return nil, err
	}

	// Update request with channel ID after channel selection
	if state.publishesRequest() && state.Request != nil && state.Request.ChannelID != channel.ID {
		var err error
		if state.RoutingPolicy.LoadBalancerStrategy == biz.LoadBalancerStrategyHealthGated {
			err = state.RequestService.UpdateRequestChannelIDWithoutSticky(ctx, state.Request.ID, channel.ID)
		} else {
			err = state.RequestService.UpdateRequestChannelID(ctx, state.Request.ID, channel.ID)
		}
		if err != nil {
			return nil, err
		}
		// Update the in-memory state to prevent duplicate updates and ensure consistency
		state.Request.ChannelID = channel.ID
	}

	state.RequestExec = requestExec
	if c := state.ResponsesContinuation; isResponsesFormat(format) && c != nil && c.lane != nil && c.previous == "" &&
		requestExec.Selection.Transfer != nil && requestExec.Selection.Transfer.History == "" {
		c.capture.observeHistory = requestExec.Selection.ObserveResponsesHistory()
	}
	// Attach execution transport before configureWebSocket so WS image optimization
	// callbacks bind directly to this execution's transport record.
	attachExecutionTransport(state, request)
	if err := m.outbound.configureWebSocket(ctx, request, requestExec); err != nil {
		return nil, err
	}
	if probe := currentWSProbe(ctx); probe != nil {
		if request.ResponsesWebSocket == nil {
			return nil, errNoWSEndpoint
		}
		release, err := state.ChannelService.AcquireWebSocketProbe(ctx, request.URL)
		if err != nil {
			return nil, err
		}
		probe.release = release
	}
	clock := contexts.GetRequestClock(ctx)
	state.attemptClock = clock.AddAttempt(requestExec.ID, requestExec.ChannelID, request.TransportTrace)
	if owner := streamLifecycleFromContext(ctx); owner != nil && state.Perf != nil && state.Perf.Stream {
		owner.trackProgress(state.attemptClock, state.Perf.StartTime)
		if state.attemptClock != nil && isResponsesFormat(format) {
			first, _ := channelResponseTimeouts(&state.settings().RetryPolicy, channel)
			owner.observeFirstOutput(request, state.attemptClock, first)
		}
	}
	state.observeProtocolWork(clock, request)
	state.observeFirstContentChoice(ctx, requestExec)
	state.FailureStage = "execution"
	request.OnTransportSelected = func(protocol, reason string) {
		if requestExec.Selection == nil {
			return
		}
		selection := *requestExec.Selection
		if selection.ClientTransport == "" {
			selection.ClientTransport = "http"
			if shared.IsResponsesWebSocket(ctx) {
				selection.ClientTransport = "websocket"
			}
		}
		selection.UpstreamTransport = protocol
		selection.TransportFallbackReason = reason
		if policy := request.ResponsesWebSocket; protocol == "http" && policy != nil && policy.HTTPURL != "" {
			selection.UpstreamRef = biz.ResponsesUpstreamRef(policy.HTTPURL, request.Headers)
			if attempt := shared.GetResponsesAttempt(ctx); attempt != nil {
				origin := attempt.Origin()
				origin.Endpoint, origin.Format, origin.Generation = policy.HTTPURL, string(llm.APIFormatOpenAIResponse), 0
				attempt.SetOrigin(origin)
			}
		}
		requestExec.Selection = &selection
		// Responses persists the final protocol with dispatch, or with the
		// terminal failure if negotiation never reaches a business write.
		if selection.Transfer != nil {
			return
		}
		if err := state.RequestService.SetExecutionSelection(ctx, requestExec.ID, &selection); err != nil {
			log.Warn(ctx, "Failed to persist selected transport", log.Cause(err))
		}
	}
	m.headerObserver = &executionHeaderObserver{executionID: requestExec.ID}
	state.ExecutionHeaders = m.headerObserver
	request.OnResponseHeaders = m.headerObserver.observe

	return request, nil
}

// This wrapper runs inside budget admission, after MarkSent, for both standard
// and channel-specific executors.
type dispatchRecordingExecutor struct {
	pipeline.Executor
	service       *biz.RequestService
	execution     *ent.RequestExecution
	clock         *contexts.AttemptClock
	preventReplay bool
}

// 接受请求后，解码失败、超时或流中断都不能证明上游没有执行。
// WS 会话和带计费关联号的请求只有在明确拒收或尚未建立连接时才能再次调度。
func canRetryBillingDispatch(req *httpclient.Request, err error) bool {
	if err == nil || errors.Is(err, httpclient.ErrRequestMayHaveExecuted) {
		return false
	}
	if errors.Is(err, shared.ErrUpstreamContinuationRejected) {
		return true
	}
	if rejection, ok := errors.AsType[*httpclient.Error](err); ok {
		return biz.BillingRequestRejected(rejection.StatusCode)
	}
	return req.TransportTrace.ConfirmedHTTPPreConnectFailure()
}

func (e dispatchRecordingExecutor) record(ctx context.Context, req *httpclient.Request, err error) error {
	// Responses can reject a continuation inside its executor before delegating
	// to HTTP. These typed errors never represent a provider response.
	if transportConfirmedUnsent(err) {
		if s := e.execution.Selection; s.Transfer != nil {
			observeWebSocketCache(s, req.TransportTrace, false)
			if errors.Is(err, errResponsesHistoryRejected) {
				s.Transfer.History = "rejected"
			} else if errors.Is(err, shared.ErrResponsesContinuationUnavailable) || errors.Is(err, httpclient.ErrContinuationUnavailable) {
				s.Transfer.History = responsesHistoryReason(ctx)
			}
		}
		return err
	}
	if e.preventReplay && !canRetryBillingDispatch(req, err) {
		req.OnReplayUnsafe()
		// The raw failure snapshot precedes the retry guard, including when a
		// partial write leaves no upload-complete or response-header timestamp.
		if err != nil && !errors.Is(err, httpclient.ErrRequestMayHaveExecuted) {
			err = errors.Join(err, httpclient.ErrRequestMayHaveExecuted)
		}
	}
	if err != nil {
		uploaded, headers := req.TransportTrace.ResponseTimes()
		if trace := req.TransportTrace.Snapshot(); trace.HTTPObserved && uploaded == nil && headers == nil {
			if trace.ConnectMs != nil && e.execution.Selection.Transfer != nil {
				e.execution.Selection.UpstreamTransport = "http"
			}
			return err
		}
	}
	selection := *e.execution.Selection
	selection.Dispatch = objects.RequestExecutionDispatchStarted
	snapshot := e.execution.CostSnapshot
	trackTier := snapshot != nil && snapshot.ServiceTier != nil && snapshot.ServiceTier.Outbound != ""
	if selection.Transfer != nil || trackTier {
		observeResponsesUpload(ctx, &selection, req, trackTier)
	}
	if err != nil && selection.Transfer != nil && upstreamHistoryRejected(err) {
		selection.Transfer.History = "upstream_missing"
	}
	e.execution.Selection = &selection
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := e.service.SetExecutionSelection(persistCtx, e.execution.ID, &selection); err != nil {
		selection.MarkSelectionDirty()
		log.Warn(ctx, "Failed to persist request dispatch", log.Cause(err))
	}
	return err
}

func (e dispatchRecordingExecutor) Do(ctx context.Context, request *httpclient.Request) (*httpclient.Response, error) {
	active := ctx.Err() == nil
	if active {
		e.clock.Dispatch()
	}
	response, err := e.Executor.Do(ctx, request)
	if active {
		err = e.record(ctx, request, err)
	}
	return response, err
}

func (e dispatchRecordingExecutor) DoStream(ctx context.Context, request *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	active := ctx.Err() == nil
	if active {
		e.clock.Dispatch()
	}
	stream, err := e.Executor.DoStream(ctx, request)
	if active {
		err = e.record(ctx, request, err)
	}
	return stream, err
}

func (m *persistRequestExecutionMiddleware) OnOutboundRawResponse(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	m.rawResponse = response
	if response != nil {
		captureImageCostEvidence(ctx, m.outbound.state, response.Body)
		if m.outbound.state != nil {
			if response.Headers.Get(httpclient.BillingTierAckHeader) == "1" || m.headerObserver.peerAcknowledged() {
				observePeerBillingTier(m.outbound.state.RequestExec, response.Body, false)
			}
			observeServiceTier(m.outbound.state.RequestExec, response.Body, false)
			observeResponseEffort(m.outbound.state.RequestExec, "", response.Body, false)
		}
		state := m.outbound.state
		if state != nil && state.RequestExec != nil {
			state.ResponseTerminalError = nonStreamingResponseError(llm.APIFormat(state.RequestExec.Format), response.Body)
			if state.ResponseTerminalError != nil && upstreamHistoryRejected(state.ResponseTerminalError) {
				recordRejectedHistory(state.RequestExec)
			}
			// A WS aggregate uses an internal 200 to carry its response object.
			// It did not receive an HTTP response to the business frame.
			var wsMode string
			if response.Request != nil {
				_, _, wsMode, _ = response.Request.TransportTrace.UploadedPayload()
			}
			if wsMode != "" {
				if state.ResponseTerminalError != nil {
					state.ResponseTerminalError = errors.Join(state.ResponseTerminalError, responses.ErrWebSocketErrorFrame, httpclient.ErrRequestMayHaveExecuted)
				}
			} else if err := state.RequestService.SetExecutionUpstreamStatus(ctx, state.RequestExec.ID, response.StatusCode); err != nil {
				log.Warn(ctx, "Failed to persist upstream response status", log.Cause(err))
			}
		}
	}
	if response != nil && m.headerObserver != nil && !m.headerObserver.observed.Load() {
		m.headerObserver.observe(ctx, response.Headers)
	}
	// HTTP 200 can carry a provider failure. Later decoding/aggregation failures
	// can also promote a debug timing record to info through the error callback.
	state := m.outbound.state
	state.ExecutionTransport.record(ctx, response, state.ResponseTerminalError)
	return response, nil
}

func (m *persistRequestExecutionMiddleware) OnOutboundLlmResponse(ctx context.Context, llmResp *llm.Response) (*llm.Response, error) {
	state := m.outbound.state
	if state == nil || state.RequestExec == nil {
		return llmResp, nil
	}

	// Use context without cancellation to ensure persistence even if client canceled
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
	defer cancel()

	metrics := state.Perf.LatencyMetrics()

	// Audio responses (binary TTS / non-JSON STT) must be converted to JSON-safe payloads
	// before persisting into the JSON response_body column.
	respBody := audioSafeResponseBody(llmResp.RequestType, m.rawResponse.Headers.Get("Content-Type"), m.rawResponse.Body)
	if state.ResponseTerminalError != nil {
		if err := persistRequestExecutionFailure(persistCtx, state.RequestService, state.RequestExec, state.ResponseTerminalError, metrics, m.rawResponse, modelname.FromResponse(m.rawResponse, llm.APIFormat(state.RequestExec.Format)), state.executionResponseHeaders(state.RequestExec.ID)); err != nil {
			log.Warn(persistCtx, "Failed to persist provider response outcome", log.Cause(err))
		}
		return llmResp, nil
	}

	err := state.RequestService.UpdateRequestExecutionFinalized(
		persistCtx,
		state.RequestExec,
		requestexecution.StatusCompleted,
		"",
		llmResp.ID,
		respBody,
		metrics,
		modelname.FromResponse(m.rawResponse, llm.APIFormat(state.RequestExec.Format)),
		state.executionResponseHeaders(state.RequestExec.ID),
	)
	if err != nil {
		log.Warn(persistCtx, "Failed to update request execution status to completed", log.Cause(err))
		if state.video != nil {
			state.ResponseTerminalError = fmt.Errorf("finalize video inference: %w", err)
		}
	}

	return llmResp, nil
}

func (m *persistRequestExecutionMiddleware) OnOutboundRawError(ctx context.Context, err error) {
	// Unlike queue/RPM rejection, plugin overload precedes this middleware's
	// request callback, so this attempt has no execution to update.
	if isPluginOverloaded(err) {
		return
	}
	// Update request execution with the real error message when request fails
	state := m.outbound.state
	if state == nil || state.RequestExec == nil {
		publishRequestAttemptFailed(ctx, state, err)
		return
	}
	if record := state.ExecutionTransport; record != nil && record.executionID == state.RequestExec.ID {
		record.record(ctx, nil, err)
	}

	// Log error with channel information for better debugging
	channel := m.outbound.GetCurrentChannel()
	if channel != nil {
		logFields := []log.Field{
			log.String("error", ExtractErrorMessage(err)),
			log.Int("channel_id", channel.ID),
			log.String("channel_name", channel.Name),
		}
		if modelID := m.outbound.GetCurrentModelID(); modelID != "" {
			logFields = append(logFields, log.String("model_id", modelID))
		}
		// Add response body for HTTP errors to help debug 400 errors (sanitized for PII)
		if httpErr, ok := xerrors.As[*httpclient.Error](err); ok && m.outbound.media.Feature() == "" && len(httpErr.Body) > 0 {
			sanitizedBody := sanitizeResponseBody(httpErr.Body, 1024)
			logFields = append(logFields, log.ByteString("response_body", sanitizedBody))
		}

		log.Warn(ctx, "request process failed", logFields...)
	}

	// Use context without cancellation to ensure persistence even if client canceled
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
	defer cancel()

	metrics := state.Perf.LatencyMetrics()
	// Classify with the original request context before detaching persistence.
	// The first failure snapshot is retained by RequestService during finalization.
	updateErr := persistRequestExecutionFailure(persistCtx, state.RequestService, state.RequestExec, classifyRequestFailure(ctx, err), metrics, m.rawResponse, modelname.FromResponse(m.rawResponse, llm.APIFormat(state.RequestExec.Format)), state.executionResponseHeaders(state.RequestExec.ID))
	if updateErr != nil {
		log.Warn(persistCtx, "Failed to update request execution status to failed", log.Cause(updateErr))
	}

	publishRequestAttemptFailed(ctx, state, err)
}

// ExtractErrorInfo extracts HTTP status code and sanitized response body from error.
func ExtractErrorInfo(err error) *biz.ExecutionErrorInfo { return extractExecutionErrorInfo(err, "") }

func extractExecutionErrorInfo(err error, secret string) *biz.ExecutionErrorInfo {
	if err == nil {
		return nil
	}
	failure := &objects.RequestExecutionFailure{
		Source: "gateway", MayHaveExecuted: errors.Is(err, httpclient.ErrRequestMayHaveExecuted), ConfirmedUnsent: transportConfirmedUnsent(err),
	}
	info := &biz.ExecutionErrorInfo{Failure: failure}
	if ruled, ok := errors.AsType[*ReplyRuleError](err); ok {
		if ruled.Original != nil {
			original := extractExecutionErrorInfo(ruled.Original, secret)
			original.Failure.MayHaveExecuted = original.Failure.MayHaveExecuted || failure.MayHaveExecuted
			original.Failure.ConfirmedUnsent = !original.Failure.MayHaveExecuted && (original.Failure.ConfirmedUnsent || failure.ConfirmedUnsent)
			return original
		}
		info.StatusCode = &ruled.UpstreamStatus
		failure.Source = "upstream_http"
		failure.Code, failure.Type = ruled.Action.Code, "reply_rule"
		if ruled.evidence != "" {
			failure.Body, failure.BodyTruncated = replyRuleExcerpt(ruled.evidence, secret)
		}
		return info
	}
	if errors.Is(err, biz.ErrRequestInterrupted) {
		failure.Code, failure.Type = "admin_interrupted", "canceled"
		return info
	}
	if isChannelCooldownError(err) {
		failure.Code = channelCooldownCode
		failure.Type = "rate_limit_error"
		return info
	}
	if denied, ok := xerrors.As[*biz.BudgetDenied](err); ok {
		failure.Code = denied.Reason
		failure.Type = "budget_error"
		return info
	}
	if errors.Is(err, shared.ErrResponsesContinuationUnavailable) || errors.Is(err, httpclient.ErrContinuationUnavailable) {
		failure.Code, failure.Type = "previous_response_not_found", "invalid_request_error"
		if errors.Is(err, shared.ErrUpstreamContinuationRejected) || failure.MayHaveExecuted {
			failure.Source = "upstream_stream"
		}
		if errors.Is(err, shared.ErrUpstreamContinuationRejected) && !failure.MayHaveExecuted {
			if wire, ok := errors.AsType[*httpclient.Error](err); ok {
				failure.WebSocketRejectionStatus = wire.StatusCode
			}
		}
		return info
	}
	if httpErr, ok := xerrors.As[*httpclient.Error](err); ok {
		if errors.Is(err, responses.ErrWebSocketErrorFrame) {
			failure.Source = "upstream_stream"
			if !failure.MayHaveExecuted && biz.BillingRequestRejected(httpErr.StatusCode) {
				failure.WebSocketRejectionStatus = httpErr.StatusCode
			}
		} else {
			info.StatusCode = &httpErr.StatusCode
			failure.Source = "upstream_http"
		}
		failure.Body, failure.BodyTruncated = sanitizedDiagnosticBody(httpErr.Body, secret)
		for _, path := range []string{"error.code", "errors.0.code", "code"} {
			if code := gjson.GetBytes(httpErr.Body, path); code.Exists() {
				failure.Code = sanitizeDiagnosticText(code.String(), secret)
				break
			}
		}
		failure.Type = sanitizeDiagnosticText(gjson.GetBytes(httpErr.Body, "error.type").String(), secret)
		if failure.Code == "" {
			failure.Code = requestFailureCode(err)
		}
		return info
	}
	if respErr, ok := xerrors.As[*llm.ResponseError](err); ok {
		if respErr.StatusCode != 0 {
			info.StatusCode = &respErr.StatusCode
		}
		failure.Source = "structured_error"
		if errors.Is(err, responses.ErrWebSocketErrorFrame) || failure.MayHaveExecuted && respErr.Detail.Code == "previous_response_not_found" {
			failure.Source = "upstream_stream"
		}
		failure.Code = sanitizeDiagnosticText(respErr.Detail.Code, secret)
		failure.Type = sanitizeDiagnosticText(respErr.Detail.Type, secret)
		if respErr.Detail.Code == ErrCodeUpstreamStreamInterrupted || respErr.Detail.Code == httpclient.ErrCodeUpstreamWebSocketClosed1011 || errors.Is(err, httpclient.ErrWebSocketHeartbeatTimeout) {
			failure.Source = "transport"
		}
	}
	if IsUpstreamTransportError(err) {
		failure.Source = "transport"
	}
	if errors.Is(err, context.Canceled) {
		failure.Source = "client_canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		failure.Source = "timeout"
	}
	if failure.Code == "" {
		failure.Code = requestFailureCode(err)
	}
	return info
}

// ExtractErrorMessage extracts HTTP error message from error.
func ExtractErrorMessage(err error) string {
	return redactDiagnosticMedia(extractErrorMessage(err))
}

func extractErrorMessage(err error) string {
	httpErr, ok := xerrors.As[*httpclient.Error](err)
	if !ok {
		// Prefer the structured message over ResponseError.Error(), which also
		// concatenates the status text, code and type.
		if respErr, ok := xerrors.As[*llm.ResponseError](err); ok && respErr.Detail.Message != "" {
			return respErr.Detail.Message
		}

		return err.Error()
	}

	// Anthropic && OpenAI error format.
	message := gjson.GetBytes(httpErr.Body, "error.message")
	if message.Exists() && message.Type == gjson.String {
		return message.String()
	}

	// Other compatible error format.
	// Try errors.0.message first, then fall back to errors.message
	message1 := gjson.GetBytes(httpErr.Body, "errors.0.message")
	message2 := gjson.GetBytes(httpErr.Body, "errors.message")

	if message1.Exists() && message1.Type == gjson.String && message1.String() != "" {
		return message1.String()
	}

	if message2.Exists() && message2.Type == gjson.String {
		return message2.String()
	}

	return httpErr.Error()
}
