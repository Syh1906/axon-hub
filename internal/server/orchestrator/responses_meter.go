package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/gemini"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

// 交付流程和后台读取可以同时结束，各自使用独立的服务等级证据。
type httpAttemptMeter struct {
	mu                          sync.Mutex
	settled                     atomic.Bool
	detached                    atomic.Bool
	final                       atomic.Pointer[llm.Usage]
	stopAfterSettlement         atomic.Pointer[context.CancelFunc]
	requestID, projectID, keyID int
	executionID, channelID      int
	model, format               string
	upstreamFormat              llm.APIFormat
	geminiUsage                 gemini.StreamUsageTracker
	streamAttached              bool
	source                      request.Source
	price                       objects.RequestCostSnapshot
	service                     *biz.UsageLogService
	unreserved                  bool
	correlated                  bool
	headers                     *executionHeaderObserver
}

func (m *httpAttemptMeter) ownsDetachedBudget(executionID int) bool {
	return m != nil && m.executionID == executionID && !m.unreserved && m.detached.Load()
}

func (m *httpAttemptMeter) finishDetachedBudget(ctx context.Context) {
	if m.unreserved {
		return
	}
	end, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if lost, err := m.service.BudgetService.EndOwnedAttempt(end, m.executionID); lost || err != nil {
		log.Warn(end, "结束中断请求的预算预留失败", log.Int("execution_id", m.executionID), log.Bool("owner_lost", lost), log.Cause(err))
	}
}

type httpMeterMiddleware struct {
	pipeline.DummyMiddleware

	state *PersistenceState
}

func (*httpMeterMiddleware) Name() string { return "http-stream-meter" }

func (m *httpMeterMiddleware) OnOutboundRawRequest(_ context.Context, req *httpclient.Request) (*httpclient.Request, error) {
	s := m.state
	s.httpMeter = nil
	req.RunResponsesHTTPStream = nil
	if s.canMeterStream() && responsesTierFormat(llm.APIFormat(s.RequestExec.Format)) {
		req.RunResponsesHTTPStream = s.openMeteredHTTP
	}
	return req, nil
}

func (s *PersistenceState) canMeterStream() bool {
	return s.RequestExec != nil && s.RequestExec.CostSnapshot != nil && s.Request != nil && s.Request.Stream &&
		s.hedge == nil && s.UsageLogService != nil
}

// Gemini 直接使用 HTTP。Responses 需要等传输层选定 HTTP 后才能接管连接。
type geminiMeterExecutor struct {
	pipeline.Executor
	state *PersistenceState
}

func (e geminiMeterExecutor) DoStream(ctx context.Context, req *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	return e.state.openMeteredHTTP(ctx, req, e.Executor.DoStream)
}

func (m *httpMeterMiddleware) OnOutboundRawError(ctx context.Context, failure error) {
	// Codex and WebSocket executors may consume a stream on behalf of a
	// non-streaming client. Settle a final receipt before releasing its budget.
	if receipt, ok := errors.AsType[*responses.AggregationError](failure); ok && receipt.FinalUsage != nil {
		s := m.state
		if ex := s.RequestExec; ex != nil && ex.CostSnapshot != nil && ex.CostSnapshot.ServiceTier != nil {
			tier := ex.CostSnapshot.ServiceTier
			tier.ObserveValue(receipt.ServiceTier)
			if tier.Settings.Enabled && tier.Settings.Basis == objects.ServiceTierBasisUpstream && s.ExecutionHeaders.peerAcknowledged() {
				if peer, valid := objects.NormalizeServiceTier(receipt.PeerBillingTier); valid {
					tier.PeerBillingTier = peer
				}
			}
		}
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, err := s.UsageLogService.CreateUsageLogForAttempt(persist, s.Request, s.RequestExec, receipt.FinalUsage, s.budgetUnreserved); err != nil {
			log.Warn(persist, "保存响应重建失败前收到的最终用量失败", log.Int("execution_id", s.RequestExec.ID), log.Cause(err))
		}
		return
	}
	meter := m.state.httpMeter
	if meter == nil {
		return
	}
	// 首帧前断开可能同时触发上游错误。重试判断前让执行上下文看到客户端已经离开。
	if owner := streamLifecycleFromContext(ctx); owner != nil && owner.downstream.Err() != nil {
		owner.downstreamEnded(owner.downstream.Err())
	}
	// 首段回复检查可能在持久化流创建前失败，此时仍要保存已经确认的用量。
	ex := m.state.RequestExec
	if meter.upstreamFormat != llm.APIFormatGeminiContents || meter.streamAttached || meter.detached.Load() ||
		ex == nil || ex.ID != meter.executionID {
		return
	}
	if err := meter.saveFinal(ctx); err != nil {
		log.Warn(ctx, "保存回复检查期间收到的最终用量失败", log.Int("execution_id", meter.executionID), log.Cause(err))
	}
}

func (s *PersistenceState) openMeteredHTTP(ctx context.Context, req *httpclient.Request, send httpclient.StreamFunc) (streams.Stream[*httpclient.StreamEvent], error) {
	owner := streamLifecycleFromContext(ctx)
	ex := s.RequestExec
	if owner == nil || !biz.HasTokenOnlyPrice(ex.CostSnapshot) {
		return send(ctx, req)
	}
	format := llm.APIFormat(ex.Format)
	provider := objects.UpstreamProviderSub2API
	if format == llm.APIFormatGeminiContents {
		provider = objects.UpstreamProviderNewAPI
	}
	if s.ChannelService.RequestUpstreamProvider(ctx, s.CurrentCandidate.Channel.Channel, ex.CostSnapshot) != provider {
		return send(ctx, req)
	}
	price := *ex.CostSnapshot
	if price.ServiceTier != nil {
		tier := *price.ServiceTier
		price.ServiceTier = &tier
	}
	r := s.Request
	meter := &httpAttemptMeter{
		requestID: r.ID, projectID: r.ProjectID, keyID: r.APIKeyID, source: r.Source, format: r.Format,
		executionID: ex.ID, channelID: ex.ChannelID, model: ex.ModelID, price: price, upstreamFormat: format,
		service: s.UsageLogService, unreserved: s.APIKey == nil || s.budgetUnreserved, headers: s.ExecutionHeaders,
		correlated: s.hasBillingTransaction(),
	}
	if format == llm.APIFormatGeminiContents {
		meter.geminiUsage.ExpectedCandidates = gjson.GetBytes(req.Body, "generationConfig.candidateCount").Int()
	}
	s.httpMeter = meter
	return meter.startHTTP(ctx, owner, req, send, httpMeterTimeout, httpMeterSlots)
}

// 结束事件可能恰好在断开时交给前台。没有预算预留的执行也只能写一次账。
func (m *httpAttemptMeter) settle(save func() error) error {
	if m == nil {
		return save()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.settled.Load() {
		return nil
	}
	if err := save(); err != nil {
		return err
	}
	m.settled.Store(true)
	if stop := m.stopAfterSettlement.Load(); stop != nil {
		(*stop)()
	}
	return nil
}

// 只有终态用量可作为断开后的结算依据。
func sub2APIFinalUsage(event *httpclient.StreamEvent) (*llm.Usage, bool) {
	if event == nil {
		return nil, false
	}
	if string(event.Data) == "[DONE]" {
		return nil, true
	}
	kind := event.Type
	if kind != "" && kind != "message" && !isResponsesTerminalEvent(kind) {
		return nil, false
	}
	if declared := gjson.GetBytes(event.Data, "type").String(); declared != "" {
		if kind != "" && kind != "message" && kind != declared {
			return nil, false
		}
		kind = declared
	}
	if !isResponsesTerminalEvent(kind) {
		return nil, false
	}
	if !gjson.ValidBytes(event.Data) {
		return nil, false
	}
	// Sub2API 可透传两种 OpenAI 计数格式，结束事件也可能只在 SSE event 行命名。
	for _, path := range []string{"usage", "response.usage", "data.usage", "data.response.usage"} {
		raw := gjson.GetBytes(event.Data, path)
		if !raw.IsObject() {
			continue
		}
		if raw.Get("input_tokens").Type == gjson.Number && raw.Get("output_tokens").Type == gjson.Number {
			var u responses.Usage
			if json.Unmarshal([]byte(raw.Raw), &u) == nil && u.InputTokens >= 0 && u.OutputTokens >= 0 {
				return sub2APICachedUsage(raw, u.ToUsage()), true
			}
		}
		if raw.Get("prompt_tokens").Type == gjson.Number && raw.Get("completion_tokens").Type == gjson.Number {
			var u openai.Usage
			if json.Unmarshal([]byte(raw.Raw), &u) == nil && u.PromptTokens >= 0 && u.CompletionTokens >= 0 {
				return sub2APICachedUsage(raw, u.ToLLMUsage()), true
			}
		}
	}
	return nil, true
}

// Sub2API 优先采用嵌套的缓存计数（包括明确的零），旧格式使用顶层字段。
func sub2APICachedUsage(raw gjson.Result, u *llm.Usage) *llm.Usage {
	reasoning := raw.Get("completion_tokens_details.reasoning_tokens").Int()
	if reasoning <= 0 {
		reasoning = raw.Get("output_tokens_details.reasoning_tokens").Int()
	}
	if reasoning > 0 {
		if u.CompletionTokensDetails == nil {
			u.CompletionTokensDetails = &llm.CompletionTokensDetails{}
		}
		u.CompletionTokensDetails.ReasoningTokens = reasoning
		// 部分上游单列推理量，只有总数确认存在差额时才计入输出。
		if u.TotalTokens > u.PromptTokens && u.TotalTokens-u.PromptTokens > u.CompletionTokens {
			u.CompletionTokens += min(reasoning, u.TotalTokens-u.PromptTokens-u.CompletionTokens)
		}
	}
	if u.PromptTokens == 0 && u.CompletionTokens == 0 {
		// 上游会以先前报告的非零用量覆盖全零终帧。仅凭此帧无法确认免费。
		return nil
	}
	if !raw.Get("total_tokens").Exists() {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	cacheCount := func(nested, flat []string) (int64, bool) {
		for _, key := range nested {
			v := raw.Get(key)
			if v.Exists() {
				_, ok := parseCacheTokenCount(v)
				return max(v.Int(), 0), ok
			}
		}
		reported := false
		for _, key := range flat {
			v := raw.Get(key)
			_, ok := parseCacheTokenCount(v)
			if ok {
				reported = true
			}
			if n := v.Int(); n > 0 {
				return n, ok
			}
		}
		return 0, reported
	}
	read, readReported := cacheCount([]string{"input_tokens_details.cached_tokens", "prompt_tokens_details.cached_tokens"}, []string{"cache_read_input_tokens", "cache_read_tokens", "cached_tokens", "prompt_cache_hit_tokens"})
	write, _ := cacheCount([]string{"input_tokens_details.cache_write_tokens", "prompt_tokens_details.cache_write_tokens", "input_tokens_details.cache_creation_tokens", "prompt_tokens_details.cache_creation_tokens"}, []string{"cache_write_tokens", "cache_creation_input_tokens", "cache_write_input_tokens", "cache_creation_tokens"})
	if u.PromptTokensDetails == nil {
		u.PromptTokensDetails = &llm.PromptTokensDetails{}
	}
	u.PromptTokensDetails.CachedTokens = read
	u.PromptTokensDetails.WriteCachedTokens = write
	u.CachedTokensReported = readReported
	return u
}

// HTTP 读取者在交付终帧前保存计费字段，后续事件不会覆盖它。
func (m *httpAttemptMeter) observe(event *httpclient.StreamEvent) bool {
	if m.upstreamFormat == llm.APIFormatGeminiContents {
		usage, end := m.geminiUsage.Observe(event)
		if usage != nil {
			m.final.CompareAndSwap(nil, usage)
		}
		return end
	}
	usage, end := sub2APIFinalUsage(event)
	if usage == nil || m.final.Load() != nil {
		return end
	}
	ex := &ent.RequestExecution{Format: string(llm.APIFormatOpenAIResponse), CostSnapshot: &m.price}
	if m.headers.peerAcknowledged() {
		observePeerBillingTier(ex, event.Data, true)
	}
	if tier := m.price.ServiceTier; tier != nil {
		for _, path := range []string{"response.service_tier", "service_tier", "data.response.service_tier", "data.service_tier"} {
			if v := gjson.GetBytes(event.Data, path); v.Type == gjson.String {
				tier.ObserveValue(v.String())
				break
			}
		}
	}
	m.final.Store(usage)
	return true
}

func (m *httpAttemptMeter) saveFinal(ctx context.Context) error {
	usage := m.final.Load()
	if usage == nil {
		return nil
	}
	return m.settle(func() error {
		r := &ent.Request{ID: m.requestID, ProjectID: m.projectID, APIKeyID: m.keyID, Source: m.source, Format: m.format}
		ex := &ent.RequestExecution{ID: m.executionID, ChannelID: m.channelID, ModelID: m.model, Format: string(m.upstreamFormat), CostSnapshot: &m.price}
		// 已收到最终用量，网络读取的时限到期也要允许这一笔事务提交。
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, err := m.service.CreateUsageLogForAttempt(persist, r, ex, usage, m.unreserved)
		return err
	})
}
