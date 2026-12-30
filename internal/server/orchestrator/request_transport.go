package orchestrator

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/requestpayload"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// requestPhaseTiming records per-request preparation and admission durations
// so each request reports an exact read-to-written total alongside its sub-phases.
type timingPhase uint8

const (
	phasePersistRequest timingPhase = iota
	phasePrepareEnvelope
	phaseInboundTransform
	phaseOutboundTransform
	phasePassThroughAdapt
	phaseImageOptimize
	phaseCacheSample
	phasePersistExecution
	phaseQueueWait
	phaseBudgetWait
	phaseRateLimitCheck
	phaseCount
)

type requestPhaseTiming struct {
	mu         sync.Mutex
	bodyReadAt time.Time
	durations  [phaseCount]time.Duration
	recorded   [phaseCount]bool
}

type requestPhaseTimingSnapshot struct {
	ReadToWrittenMs     *int64 `json:"read_to_written_ms,omitempty"`
	PersistRequestMs    *int64 `json:"persist_request_ms,omitempty"`
	PrepareEnvelopeMs   *int64 `json:"prepare_envelope_ms,omitempty"`
	InboundTransformMs  *int64 `json:"inbound_transform_ms,omitempty"`
	OutboundTransformMs *int64 `json:"outbound_transform_ms,omitempty"`
	PassThroughAdaptMs  *int64 `json:"pass_through_adapt_ms,omitempty"`
	ImageOptimizeMs     *int64 `json:"image_optimize_ms,omitempty"`
	CacheSampleMs       *int64 `json:"cache_sample_ms,omitempty"`
	PersistExecutionMs  *int64 `json:"persist_execution_ms,omitempty"`
	QueueWaitMs         *int64 `json:"queue_wait_ms,omitempty"`
	BudgetWaitMs        *int64 `json:"budget_wait_ms,omitempty"`
	RateLimitCheckMs    *int64 `json:"rate_limit_check_ms,omitempty"`
}

func newRequestPhaseTiming(bodyReadAt time.Time) *requestPhaseTiming {
	return &requestPhaseTiming{bodyReadAt: bodyReadAt}
}

func (p *requestPhaseTiming) clone() *requestPhaseTiming {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return &requestPhaseTiming{
		bodyReadAt: p.bodyReadAt,
		durations:  p.durations,
		recorded:   p.recorded,
	}
}

func (p *requestPhaseTiming) add(phase timingPhase, d time.Duration) {
	if p == nil || phase >= phaseCount {
		return
	}
	if d < 0 {
		d = 0
	}
	p.mu.Lock()
	p.durations[phase] += d
	p.recorded[phase] = true
	p.mu.Unlock()
}

func (p *requestPhaseTiming) addPersistRequest(d time.Duration)   { p.add(phasePersistRequest, d) }
func (p *requestPhaseTiming) addPrepareEnvelope(d time.Duration)  { p.add(phasePrepareEnvelope, d) }
func (p *requestPhaseTiming) addInboundTransform(d time.Duration) { p.add(phaseInboundTransform, d) }
func (p *requestPhaseTiming) addOutboundTransform(d time.Duration) {
	p.add(phaseOutboundTransform, d)
}
func (p *requestPhaseTiming) addPassThroughAdapt(d time.Duration) { p.add(phasePassThroughAdapt, d) }
func (p *requestPhaseTiming) addImageOptimize(d time.Duration)    { p.add(phaseImageOptimize, d) }
func (p *requestPhaseTiming) addCacheSample(d time.Duration)      { p.add(phaseCacheSample, d) }
func (p *requestPhaseTiming) addPersistExecution(d time.Duration) { p.add(phasePersistExecution, d) }
func (p *requestPhaseTiming) addQueueWait(d time.Duration)        { p.add(phaseQueueWait, d) }
func (p *requestPhaseTiming) addBudgetWait(d time.Duration)       { p.add(phaseBudgetWait, d) }
func (p *requestPhaseTiming) addRateLimitCheck(d time.Duration)   { p.add(phaseRateLimitCheck, d) }

func (p *requestPhaseTiming) snapshot(uploadedAt *time.Time) *requestPhaseTimingSnapshot {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	msPtr := func(phase timingPhase) *int64 {
		if !p.recorded[phase] {
			return nil
		}
		v := p.durations[phase].Milliseconds()
		return &v
	}
	snap := &requestPhaseTimingSnapshot{
		PersistRequestMs:    msPtr(phasePersistRequest),
		PrepareEnvelopeMs:   msPtr(phasePrepareEnvelope),
		InboundTransformMs:  msPtr(phaseInboundTransform),
		OutboundTransformMs: msPtr(phaseOutboundTransform),
		PassThroughAdaptMs:  msPtr(phasePassThroughAdapt),
		ImageOptimizeMs:     msPtr(phaseImageOptimize),
		CacheSampleMs:       msPtr(phaseCacheSample),
		PersistExecutionMs:  msPtr(phasePersistExecution),
		QueueWaitMs:         msPtr(phaseQueueWait),
		BudgetWaitMs:        msPtr(phaseBudgetWait),
		RateLimitCheckMs:    msPtr(phaseRateLimitCheck),
	}
	if uploadedAt != nil && !p.bodyReadAt.IsZero() && !uploadedAt.Before(p.bodyReadAt) {
		ms := uploadedAt.Sub(p.bodyReadAt).Milliseconds()
		snap.ReadToWrittenMs = &ms
	}
	return snap
}

// shouldDeferWSImageOptimization is the single source of truth shared by
// optimizeRequestTransport and configureWebSocket. Image deferral is gated on
// HTTP-to-WS Responses requests enrolled in enforce mode so off/shadow modes
// preserve exact baseline behavior and non-Responses inbound formats keep normal
// HTTP image optimization.
func shouldDeferWSImageOptimization(ctx context.Context, state *PersistenceState, mediaFeature, apiFormat string, outboundHeaders http.Header) bool {
	return mediaFeature == "" &&
		shared.IsResponsesAPI(ctx) &&
		!shared.IsResponsesWebSocket(ctx) &&
		apiFormat == string(llm.APIFormatOpenAIResponseWebSocket) &&
		resolveResponsesWSLargeHistoryMode(ctx, state, outboundHeaders) == httpclient.ResponsesWSLargeHistoryEnforce
}

func applyHTTPImageOptimization(
	ctx context.Context,
	reqService *biz.RequestService,
	projectID, channelID int,
	allowUploadEstimate bool,
	httpClient *httpclient.HttpClient,
	req *httpclient.Request,
	recordFn func(requestpayload.Optimization, time.Duration),
) (*httpclient.Request, requestpayload.Optimization) {
	if req == nil || reqService == nil {
		return req, requestpayload.Optimization{}
	}
	optStart := time.Now()
	out, stats := reqService.OptimizeRequestImages(ctx, projectID, channelID, req.Body, func() httpclient.UploadEstimate {
		if !allowUploadEstimate || httpClient == nil {
			return httpclient.UploadEstimate{}
		}
		req.MeasurePlainUpload = true
		// Clear ResponsesWebSocket on the probe copy so EstimateUpload does not
		// bail out during HTTP-to-WS direct HTTP or fallback dispatch.
		estReq := *req
		estReq.ResponsesWebSocket = nil
		return httpClient.EstimateUpload(&estReq)
	})
	if recordFn != nil {
		recordFn(stats, time.Since(optStart))
	}
	if stats.OutputBytes < stats.InputBytes {
		updated := *req
		if stats.ColdEncodes > 0 {
			// A cold PNG pass already paid to shrink this request. Use the new
			// plain-body measurement; a later cache hit can use learned zstd.
			updated.LearnZstd = false
		}
		if bytes.Equal(updated.JSONBody, updated.Body) {
			updated.JSONBody = out
		}
		updated.Body = out
		if updated.Headers != nil {
			updated.Headers = updated.Headers.Clone()
			updated.Headers.Del("Content-Length")
		}
		return &updated, stats
	}
	return req, stats
}

const optimizationMetadataKey = "axon_payload_optimization_v1"

func optimizeRequestTransport(outbound *PersistentOutboundTransformer) pipeline.Middleware {
	return pipeline.OnRawRequest("optimize-request-transport", func(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
		state, channel := outbound.state, outbound.GetCurrentChannel()
		if channel == nil || state.Request == nil {
			return request, nil
		}
		request.EncodingScope, request.EncodingGeneration = channel.ID, channel.UpdatedAt.UnixNano()
		request.LearnHTTP1 = true
		transport := state.settings().UpstreamTransport
		request.ProtocolPreference = transport.Protocol
		overrides := channel.GetHeaderOverrideOperations()
		request.ProtocolVaryHeaders = nil
		for _, op := range overrides {
			switch op.Op {
			case objects.OverrideOpCopy, objects.OverrideOpRename:
				request.ProtocolVaryHeaders = append(request.ProtocolVaryHeaders, op.From, op.To)
			default:
				request.ProtocolVaryHeaders = append(request.ProtocolVaryHeaders, op.Path)
			}
		}
		payload := state.RequestService.PayloadService
		request.PeerDictionary = payload.PeerRequest(ctx)
		request.NoZstdEndpoints = payload.DisabledZstdEndpoints()
		switch llm.APIFormat(request.APIFormat) {
		case llm.APIFormatOpenAIChatCompletion, llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponseWebSocket, llm.APIFormatOpenAIResponseCompact, llm.APIFormatAnthropicMessage, llm.APIFormatGeminiContents:
		default:
			return request, nil
		}
		outbound.applyAddressDeadline(ctx, request)
		request.LearnZstd = transport.AutomaticCompression && payload.LearnRequestZstd() && len(overrides) == 0
		if request.APIFormat == string(llm.APIFormatOpenAIResponse) || request.APIFormat == string(llm.APIFormatOpenAIResponseWebSocket) {
			request.ZstdEndpoints = payload.ResponsesZstdEndpoints()
			// The HTTP transport applies this only if the executor actually sends an HTTPS POST.
			request.HTTP1Endpoints = payload.ResponsesHTTP1Endpoints()
		}
		var stats requestpayload.Optimization
		deferWSImages := shouldDeferWSImageOptimization(ctx, state, outbound.media.Feature(), request.APIFormat, request.Headers)
		if outbound.media.Feature() == "" && !deferWSImages {
			origReq := request
			allowUploadEstimate := state.Proxy == nil && request.APIFormat != string(llm.APIFormatOpenAIResponseWebSocket)
			var updated *httpclient.Request
			updated, stats = applyHTTPImageOptimization(
				ctx, state.RequestService, state.Request.ProjectID, channel.ID,
				allowUploadEstimate, channel.HTTPClient, request,
				func(_ requestpayload.Optimization, elapsed time.Duration) {
					state.PhaseTiming.addImageOptimize(elapsed)
				},
			)
			if updated != origReq {
				request = updated
				if state.RawProviderRequest == origReq {
					state.RawProviderRequest = request
				}
				// 图片优化后的正文可能已包含渠道专用的 Page 文本，不能覆盖原始通知。
				if continuation := state.ResponsesContinuation; continuation != nil && !continuation.pageAdapted {
					continuation.captureAttemptBody(request.Body)
				}
			}
		}
		// Use the actual outgoing size after image optimization, and the backup's
		// own observed upload cost. An unmeasured route remains eligible.
		if limit := request.StartDeadline; !limit.IsZero() && outbound.addressRetryFrom == channel.ID && outbound.addressIndex > 0 &&
			state.Proxy == nil && request.APIFormat != string(llm.APIFormatOpenAIResponseWebSocket) {
			estimate := channel.HTTPClient.EstimateUpload(request)
			remaining := time.Until(limit)
			var expected time.Duration
			addresses := outbound.upstreamAddresses()
			if d := state.routeDecision; d != nil && outbound.addressIndex < len(addresses) && len(d.keys) > 0 &&
				d.keys[0].channel == channel.ID && d.keys[0].work.model == outbound.GetCurrentModelID() &&
				d.keys[0].config == channel.UpdatedAt.UnixNano() && d.keys[0].work.size == routeSizeBucket(len(request.Body)) {
				expected = state.routeHistory.expectedAddressStart(d, addresses[outbound.addressIndex].URL)
			}
			if (expected > 0 && expected >= remaining) || addressUploadExceedsDeadline(estimate, remaining) {
				return nil, pipeline.ErrBackupStartBudget
			}
		}
		if !deferWSImages {
			if request.Metadata == nil {
				request.Metadata = make(map[string]string)
			}
			metadata, _ := json.Marshal(stats)
			request.Metadata[optimizationMetadataKey] = string(metadata)
		}
		return request, nil
	})
}

// Every channel using the shared HTTP client can compare protocols on its own
// real traffic. The transport decides eligibility from the final HTTPS request.
func (s *PersistenceState) observeProtocolWork(clock *contexts.RequestClock, request *httpclient.Request) {
	exec := s.RequestExec
	if !request.LearnHTTP1 || clock == nil || !exec.Stream {
		return
	}
	work := httpclient.ProtocolWorkload{Model: exec.ModelID, Format: exec.Format, Ingress: s.Request.Format}
	// Pricing keeps the channel's mapped model. Conditional body overrides
	// can send a different model to the same URL and account.
	if body := bytes.TrimSpace(request.Body); len(body) > 0 && body[0] == '{' {
		if model := gjson.GetBytes(body, "model"); model.Type == gjson.String && model.Str != "" {
			work.Model = model.Str
		}
	}
	if exec.ReasoningEffort != nil {
		work.Effort = *exec.ReasoningEffort
	}
	if exec.CostSnapshot != nil && exec.CostSnapshot.ServiceTier != nil {
		work.Tier = exec.CostSnapshot.ServiceTier.Outbound
	}
	request.ProtocolWork = work
	trace, attempt := request.TransportTrace, s.attemptClock
	clock.OnFinish(func(t contexts.RequestTiming, failed bool) {
		var first time.Time
		if !failed && t.Delivered != nil && s.StreamCompleted && s.StreamTerminalError == nil && len(t.Attempts) == 1 {
			if t.Attempts[0].ExecutionID == attempt.ID {
				first = attempt.ProtocolFirstOutput()
			}
		}
		trace.FinishProtocolObservation(first)
	})
}

func addressUploadExceedsDeadline(estimate httpclient.UploadEstimate, remaining time.Duration) bool {
	return remaining <= 0 || estimate.DurationNS > 0 && estimate.DurationNS >= float64(remaining)
}

type executionTransport struct {
	mu                                sync.Mutex
	recorded, recordedInfo            bool
	trace                             *httpclient.TransportTrace
	phaseTiming                       *requestPhaseTiming
	requestID, executionID, channelID int
	bytes                             int
	optimization                      *requestpayload.Optimization
	history                           string
}

func (t *executionTransport) recordImageOptimization(stats requestpayload.Optimization, elapsed time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	copyStats := stats
	t.optimization = &copyStats
	timing := t.phaseTiming
	t.mu.Unlock()
	timing.addImageOptimize(elapsed)
}

func (t *executionTransport) record(ctx context.Context, response *httpclient.Response, cause error) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	largeRequest := t.bytes >= 5<<20 || (t.optimization != nil && t.optimization.InputBytes >= 5<<20)
	// Detached persistence may outlive the request after a provider failure.
	// Only a deadline that won the attempt can explain the transport outcome.
	if errors.Is(cause, context.DeadlineExceeded) && ctx.Err() == context.DeadlineExceeded {
		deadline, _ := ctx.Deadline()
		t.trace.RecordResponseTimeout("request_deadline", deadline)
	}
	timings := t.trace.Snapshot()
	slowUpload := timings.UploadMs != nil && *timings.UploadMs >= 2000
	poolChanged := timings.PoolAction != "" && timings.PoolAction != "http1_preferred"
	ws := timings.WebSocket
	failed := cause != nil || response != nil && response.StatusCode >= 400
	info := failed || largeRequest || slowUpload || timings.PoolRecovery != "" || poolChanged
	if ws != nil && !info {
		info = ws.CheckoutMs >= 2000 || ws.Write != nil && ws.Write.DurationUs >= 2_000_000 ||
			ws.Dial != nil && ws.Dial.Outcome != "accepted"
		if !info {
			var sample [1]byte
			_, _ = rand.Read(sample[:])
			info = sample[0]%32 == 0
		}
	}
	// Transport completion can precede decoding or aggregate-response failure.
	// Permit a debug record to become visible at info once, without duplicates.
	if t.recorded && (t.recordedInfo || !info) {
		return
	}
	t.recorded, t.recordedInfo = true, info
	fields := []log.Field{log.Int("axon_request_id", t.requestID), log.Int("execution_id", t.executionID), log.Int("channel_id", t.channelID), log.Int("request_bytes", t.bytes), log.Any("transport", timings)}
	var uploadedAt *time.Time
	if t.trace.UploadedBody() || (ws != nil && ws.Write != nil && ws.Write.Flushed > 0) {
		uploadedAt, _ = t.trace.ResponseTimes()
	}
	if phase := t.phaseTiming.snapshot(uploadedAt); phase != nil {
		fields = append(fields, log.Any("phase_timing", phase))
	}
	if t.optimization != nil {
		fields = append(fields, log.Any("image_optimization", t.optimization))
	}
	if ws != nil {
		history := t.history
		switch {
		case ws.Restored:
			history = "restored_before_write"
		case ws.Payload == "delta":
			history = "native"
		}
		if history != "" {
			fields = append(fields, log.String("ws_history", history))
		}
		scope := "connection"
		if ws.Dial != nil && (ws.Dial.Outcome == "protected" || ws.Dial.Outcome == "upgrade_rejected") {
			scope = "upstream_identity"
		}
		fields = append(fields, log.String("ws_scope", scope))
	}
	if info {
		log.Info(ctx, "上游请求分段计时", fields...)
	} else {
		log.Debug(ctx, "上游请求分段计时", fields...)
	}
}

func attachExecutionTransport(state *PersistenceState, request *httpclient.Request) {
	request.TransportTrace = new(httpclient.TransportTrace)
	if d := state.compactionAttempt; d != nil {
		d.trace = request.TransportTrace
	}
	record := &executionTransport{trace: request.TransportTrace, phaseTiming: state.PhaseTiming, requestID: state.Request.ID, executionID: state.RequestExec.ID, channelID: state.RequestExec.ChannelID, bytes: len(request.Body)}
	if c := state.ResponsesContinuation; c != nil {
		c.capture.trace = request.TransportTrace
		switch {
		case c.recoveryOrigin != nil:
			record.history = "rejection_recovery"
		case c.adaptiveFull:
			record.history = "adaptive_full"
		}
	}
	if raw := request.Metadata[optimizationMetadataKey]; raw != "" {
		var stats requestpayload.Optimization
		if json.Unmarshal([]byte(raw), &stats) == nil {
			record.optimization = &stats
		}
	}
	state.ExecutionTransport = record
}
