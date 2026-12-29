// 基于 xxy985 在 Syh1906/axon-hub-plugins 贡献的 Tidegate（Apache-2.0，af065e9）。
// 宿主按已授权的插件配置加载规则，每次请求使用同一份策略。

package orchestrator

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

// Split only models present in the host's selector result. A clone preserves
// its channel, API format, health-gate decision and the original model mapping.
func (w *tgOutbound) alternatives(ctx context.Context, req *llm.Request, r *tgRoute) ([]*ChannelModelsCandidate, error) {
	var primary, fallback []*ChannelModelsCandidate
	seen := make(map[string]bool)
	for _, c := range w.state.ChannelModelsCandidates {
		for i, m := range c.Models {
			if seen[m.ActualModel] {
				continue
			}
			seen[m.ActualModel] = true
			single := cloneHealthGateCandidate(ctx, req, c, []int{i}, c.healthGate)
			if r.gates[m.ActualModel] != nil {
				primary = append(primary, single)
			} else {
				fallback = append(fallback, single)
			}
		}
	}
	shuffle := func(items []*ChannelModelsCandidate) {
		rand.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
	}
	shuffle(primary)
	shuffle(fallback)
	// 同档位才按主备排序，避免把可按原档位发送的请求提前降档。
	ordered := append(primary, fallback...)
	slices.SortStableFunc(ordered, func(a, b *ChannelModelsCandidate) int {
		return cmp.Compare(a.tierPreference, b.tierPreference)
	})

	// 首选之外的主模型在切换时才申请试探，避免同一请求占用多个试探机会。
	var result []*ChannelModelsCandidate
	var earliest time.Time
	for _, c := range ordered {
		model := c.Models[0].ActualModel
		g := r.gates[model]
		if g == nil {
			result = append(result, c)
			continue
		}
		if r.NativeRetries {
			// Use the ticket already acquired for this primary.
			if w.active {
				result = append(result, c)
			} else {
				earliest = w.ticket.until
			}
			continue
		}
		if len(result) > 0 {
			if g.mayEnter() {
				result = append(result, c)
			}
			continue
		}
		ticket := w.enterPrimary(ctx, model, g)
		if ticket.phase == tgBypass {
			if earliest.IsZero() || ticket.until.Before(earliest) {
				earliest = ticket.until
			}
			continue
		}
		result = append(result, c)
	}
	if len(result) == 0 {
		if !earliest.After(time.Now()) {
			earliest = time.Now().Add(time.Second)
		}
		return nil, newChannelCooldownError(earliest)
	}
	return result, nil
}

// Wrap the concrete outbound so all the host's optional interfaces,
// including executor selection and timeout policy, remain available.
type tgOutbound struct {
	*PersistentOutboundTransformer

	gate              *tgCircuit
	ticket            tgTicket
	active, onPrimary bool
	lastPrimaryErr    error
	lastPrimaryFault  webSocketRouteFault
	initialTracker    ChannelSelectionTracker
	attempts          map[int]tgChannelAttempt
	gateModel         string
	route             *tgRoute
}

type tgPipe struct {
	preparedRequestPipeline

	out *tgOutbound
}

type tgCandidateSelector struct {
	pipeline.Middleware

	out *tgOutbound
}

func tgWrapSelector(outbound *PersistentOutboundTransformer, selector pipeline.Middleware) (*tgOutbound, pipeline.Middleware) {
	if outbound.state.hedge != nil || !outbound.state.PluginHooks.ModelCircuits.enabled(outbound.state) {
		return nil, selector
	}
	w := &tgOutbound{PersistentOutboundTransformer: outbound}
	return w, &tgCandidateSelector{Middleware: selector, out: w}
}

func (p *tgCandidateSelector) OnInboundLlmRequest(ctx context.Context, req *llm.Request) (*llm.Request, error) {
	w := p.out
	s := w.state
	if s.PluginHooks.ModelCircuits[s.OriginalModel] == nil || currentWSProbe(ctx) != nil {
		return p.Middleware.OnInboundLlmRequest(ctx, req)
	}

	// 宿主选路时就会计数。只在本次请求的副本上暂存首选，等熔断和续聊选路确定首发渠道。
	original := s.LoadBalancers
	s.LoadBalancers = make(map[string]*LoadBalancer, len(original))
	defer func() { s.LoadBalancers = original }()
	var selected int
	remember := func(tracker ChannelSelectionTracker, id int) {
		selected, w.initialTracker = id, tracker
	}
	for name, lb := range original {
		if lb == nil || lb.selectionTracker == nil {
			s.LoadBalancers[name] = lb
			continue
		}
		local := *lb
		local.onSelect = remember
		s.LoadBalancers[name] = &local
	}

	prepared, err := p.Middleware.OnInboundLlmRequest(ctx, req)
	if err == nil {
		// 仅按完整候选匹配一次，标题并发拆出的分支不能单独命中路由。
		w.route = s.PluginHooks.ModelCircuits.match(s)
	}
	if w.route != nil {
		s.titleTask = false
	} else if w.initialTracker != nil {
		w.initialTracker.IncrementChannelSelection(selected)
		w.initialTracker = nil
	}
	return prepared, err
}

func (p *tgCandidateSelector) OnOutboundRawError(ctx context.Context, err error) {
	p.Middleware.OnOutboundRawError(ctx, err)
	w := p.out
	if w.route == nil {
		return
	}
	// 发往上游前的记账失败也会被转换成 HTTP 503。转换前识别本地拒绝，保留此前的主模型结果。
	if denied, ok := errors.AsType[*biz.BudgetDenied](err); ok {
		w.onPrimary = false
		if !denied.CandidateOnly && w.state.BudgetStop == nil {
			w.state.BudgetStop = err
		}
	}
}

func (p *tgPipe) ProcessPrepared(ctx context.Context, req *llm.Request, opts ...pipeline.Option) (*pipeline.Result, error) {
	w := p.out
	s := w.state
	r := w.route
	if r == nil {
		return p.preparedRequestPipeline.ProcessPrepared(ctx, req, opts...)
	}

	// A canceled preparation, panic or skipped dispatch must release the probe.
	transferred := false
	defer func() {
		if !transferred {
			w.finish(ctx, tgNeutral, nil)
		}
	}()
	if r.NativeRetries {
		// Observe the entire primary stage as one verdict. Preserve host
		// ordering and retries until a trip or a half-open probe.
		w.gateModel = r.Primary[0]
		w.gate = r.gates[w.gateModel]
		w.ticket = w.gate.enter(ctx)
		w.active = w.ticket.phase != tgBypass
	}
	if w.splitModels() {
		opts = append(opts, pipeline.WithRetryDelayBeforeSwitch())
		var routeErr error
		s.ChannelModelsCandidates, routeErr = w.alternatives(ctx, req, r)
		if routeErr != nil {
			opts = append(opts, pipeline.WithDispatchGuard(func() error { return routeErr }))
		}
	}
	result, err := p.preparedRequestPipeline.ProcessPrepared(ctx, req, opts...)
	if !w.active {
		return result, err
	}
	if !w.onPrimary || (err != nil && tgSkippedDispatch(err)) {
		w.finishPreviousPrimary(ctx)
	} else if err != nil {
		w.finish(ctx, tgClassify(ctx, err), err)
	} else if result.Stream && result.EventStream != nil {
		src := result.EventStream
		target := &tgStream{Stream: src, ctx: ctx, w: w}
		result.EventStream = httpclient.WithResponseHeaders(preserveDeliveryCapabilities(src, target), httpclient.GetResponseHeaders(src))
		transferred = true
	} else {
		w.finish(ctx, tgClassify(ctx, s.ResponseTerminalError), s.ResponseTerminalError)
	}
	return result, err
}

func (w *tgOutbound) splitModels() bool {
	return w.route != nil && (!w.route.NativeRetries || w.ticket.phase != tgNormal)
}

func (w *tgOutbound) SameChannelRetryLimit() (int, bool) {
	if w.splitModels() {
		return 0, true
	}
	return w.PersistentOutboundTransformer.SameChannelRetryLimit()
}

func (w *tgOutbound) HasMoreChannels() bool {
	// 分层重试在切换前等待。全局预算已拒绝请求时，直接返回原错误。
	if w.splitModels() && w.state.BudgetStop != nil {
		return false
	}
	return w.PersistentOutboundTransformer.HasMoreChannels()
}

// 分层和试探模式下，同一渠道的多个模型可能隔着其他渠道被选中。
// 每次重用渠道前，按该渠道上次尝试的状态执行宿主的重试检查。
type tgChannelAttempt struct {
	channel *biz.Channel
	perf    *biz.PerformanceRecord
}

func (w *tgOutbound) enterPrimary(ctx context.Context, model string, gate *tgCircuit) tgTicket {
	ticket := gate.enter(ctx)
	if ticket.phase != tgBypass {
		w.gate, w.ticket, w.gateModel = gate, ticket, model
		w.active, w.onPrimary, w.lastPrimaryErr = true, false, nil
		w.lastPrimaryFault = webSocketRouteFault{}
	}
	return ticket
}

// 首次选路后，其他请求可能触发冷却或占用试探。宿主一旦切换就会计数并消耗重试次数。
func (w *tgOutbound) skipUnavailablePrimaries(ctx context.Context, next int) {
	s := w.state
	i := next
	for i < len(s.ChannelModelsCandidates) {
		model := s.ChannelModelsCandidates[i].Models[0].ActualModel
		gate := w.route.gates[model]
		if gate == nil || w.enterPrimary(ctx, model, gate).phase != tgBypass {
			break
		}
		i++
	}
	s.ChannelModelsCandidates = slices.Delete(s.ChannelModelsCandidates, next, i)
}

func (w *tgOutbound) NextChannel(ctx context.Context) error {
	s := w.state
	current := w.GetCurrentChannel()
	if !w.splitModels() || current == nil {
		return w.PersistentOutboundTransformer.NextChannel(ctx)
	}
	if w.attempts == nil {
		w.attempts = make(map[int]tgChannelAttempt)
	}
	attempt := tgChannelAttempt{channel: current}
	if s.Perf != nil && s.Perf.ChannelID == current.ID {
		attempt.perf = s.Perf
	}
	w.attempts[current.ID] = attempt

	w.finishPreviousPrimary(ctx)
	next := s.CurrentCandidateIndex + 1
	for next < len(s.ChannelModelsCandidates) {
		w.skipUnavailablePrimaries(ctx, next)
		if next == len(s.ChannelModelsCandidates) {
			return errSkipCandidateByCircuitBreaker
		}
		candidate := s.ChannelModelsCandidates[next]
		id := candidate.Channel.ID
		previous, retried := w.attempts[id]
		if !retried {
			break
		}

		// 切回旧渠道时，当前上下文中的凭据属于刚离开的渠道。
		retryCtx := ctx
		if id != current.ID {
			retryCtx = contexts.ForkRequest(ctx)
		}
		candidate.Channel = previous.channel
		check := PersistentOutboundTransformer{state: &PersistenceState{
			CurrentCandidate: candidate, ChannelService: s.ChannelService, Perf: previous.perf,
		}}
		err := check.refreshChannelBeforeRetry(retryCtx)
		if err == nil {
			break
		}
		w.finish(ctx, tgNeutral, nil)
		if !errors.Is(err, errChannelUnavailableForRetry) {
			return err
		}
		// 移除同渠道的剩余候选，不占用切换预算，也不把它们记为尝试。
		remaining := slices.DeleteFunc(s.ChannelModelsCandidates[next:], func(c *ChannelModelsCandidate) bool {
			return c.Channel.ID == id
		})
		s.ChannelModelsCandidates = s.ChannelModelsCandidates[:next+len(remaining)]
		if len(remaining) == 0 {
			return err
		}
	}
	return w.PersistentOutboundTransformer.NextChannel(ctx)
}

func (w *tgOutbound) skipOpenPrimary(ticket tgTicket) error {
	if w.state.CurrentCandidateIndex+1 < len(w.state.ChannelModelsCandidates) {
		return errSkipCandidateByCircuitBreaker
	}
	until := ticket.until
	if until.IsZero() {
		until = time.Now().Add(time.Second)
	}
	return newChannelCooldownError(until)
}

func (w *tgOutbound) TransformRequest(ctx context.Context, req *llm.Request) (*httpclient.Request, error) {
	// Responses may select the previous turn's owner inside TransformRequest.
	// Observe the final model, still before middleware and HTTP dispatch.
	raw, err := w.PersistentOutboundTransformer.TransformRequest(ctx, req)
	if w.route == nil {
		return raw, err
	}
	if w.initialTracker != nil {
		if w.state.CurrentCandidate != nil {
			w.initialTracker.IncrementChannelSelection(w.state.CurrentCandidate.Channel.ID)
		}
		w.initialTracker = nil
	}
	selected := w.GetCurrentModelID()
	// 原生重试可能在备用模型之后再次选中主模型，等重试结束再统计最后一次主模型结果。
	if w.route.NativeRetries && w.ticket.phase == tgNormal {
		w.onPrimary = err == nil && selected == w.gateModel
		return raw, err
	}
	if w.active && (err != nil || w.gateModel != selected) {
		w.finishPreviousPrimary(ctx)
	}
	if err != nil {
		return nil, err
	}
	if gate := w.route.gates[selected]; gate != nil && !w.active {
		ticket := w.enterPrimary(ctx, selected, gate)
		if ticket.phase == tgBypass {
			return nil, w.skipOpenPrimary(ticket)
		}
	}
	w.onPrimary = w.active
	return raw, nil
}

func (w *tgOutbound) finishPreviousPrimary(ctx context.Context) {
	if w.lastPrimaryErr == nil {
		w.finish(ctx, tgNeutral, nil)
		return
	}
	w.finishFault(ctx, tgClassify(ctx, w.lastPrimaryErr), w.lastPrimaryErr, w.lastPrimaryFault)
}

// Some upstreams return quota errors inside an HTTP 200 SSE stream.
// Recognize structured error fields only, never model output or message text.
func tgReadEvent(event *httpclient.StreamEvent, responsesFormat bool) (*httpclient.StreamEvent, error) {
	if event == nil || !bytes.Contains(event.Data, []byte(`"error"`)) {
		return event, nil
	}
	kind := gjson.GetBytes(event.Data, "type").String()
	var detail gjson.Result
	switch kind {
	case "response.failed":
		detail = gjson.GetBytes(event.Data, "response.error")
	case "", "error":
		detail = gjson.GetBytes(event.Data, "error")
		if kind == "error" && !detail.Exists() {
			detail = gjson.ParseBytes(event.Data)
		}
		if !detail.Exists() && event.Type == "response.failed" {
			detail = gjson.GetBytes(event.Data, "response.error")
		}
	default:
		return event, nil
	}
	if !detail.IsObject() || !gjson.ValidBytes(event.Data) {
		return event, nil
	}
	code, typ := detail.Get("code").String(), detail.Get("type").String()
	if kind == "error" && code == "" {
		code = gjson.GetBytes(event.Data, "code").String()
	}
	switch code {
	case "6004", "6000", "429", "rate_limit_error", "rate_limit_exceeded", "insufficient_quota", "pool_busy", "upstream_busy":
	default:
		if detail.Get("statusCode").String() != "429" && typ != "rate_limit_error" && typ != "rate_limit_exceeded" && typ != "insufficient_quota" {
			return event, nil
		}
	}
	if responsesFormat && (kind == "response.failed" || kind == "" && event.Type == "response.failed") {
		// 宿主从终态帧结算用量，并根据是否已输出内容决定能否重试。
		// 只调整交给 Responses 解码器的副本，避免改动透传给客户端的原始事件。
		frame := *event
		data, err := sjson.SetBytes(event.Data, "status", http.StatusTooManyRequests)
		if err != nil {
			return nil, err
		}
		if kind == "" {
			data, err = sjson.SetBytes(data, "type", "response.failed")
			if err != nil {
				return nil, err
			}
		}
		if code == "" {
			code = "rate_limit_error"
		}
		frame.Data, err = sjson.SetBytes(data, "response.error.code", code)
		if err != nil {
			return nil, err
		}
		return &frame, nil
	}
	return nil, &llm.ResponseError{StatusCode: http.StatusTooManyRequests, Detail: llm.ErrorDetail{
		Code: code, Type: typ, Message: detail.Get("message").String(),
	}}
}

func (w *tgOutbound) TransformStream(ctx context.Context, req *httpclient.Request, source streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*llm.Response], error) {
	if w.active && w.onPrimary {
		responsesFormat := isResponsesFormat(w.APIFormat())
		adapted := streams.MapErr(source, func(event *httpclient.StreamEvent) (*httpclient.StreamEvent, error) {
			return tgReadEvent(event, responsesFormat)
		})
		source = httpclient.WithResponseHeaders(preserveDeliveryCapabilities(source, adapted), httpclient.GetResponseHeaders(source))
	}
	return w.PersistentOutboundTransformer.TransformStream(ctx, req, source)
}

func (w *tgOutbound) FinishDispatchAttempt(err error) {
	w.PersistentOutboundTransformer.FinishDispatchAttempt(err)
	// 本地冷却等准入拒绝没有到达上游，不能覆盖上一次主模型的实际结果。
	if w.active && w.onPrimary && (err == nil || !tgSkippedDispatch(err)) {
		w.lastPrimaryErr = err
		w.lastPrimaryFault = dispatchRouteFault(w.state, err)
	}
}

func (w *tgOutbound) finish(ctx context.Context, v tgVerdict, err error) {
	w.finishFault(ctx, v, err, routeFault(ctx, w.state, err))
}

func (w *tgOutbound) finishFault(ctx context.Context, v tgVerdict, err error, fault webSocketRouteFault) {
	if !w.active {
		return
	}
	w.active = false
	if fault.generation != 0 && !healthGateClientCanceled(ctx) {
		v = tgFailure
		if fault.outcome(w.state.ChannelService, biz.WebSocketHealthTidegate) != biz.HealthGateOutcomeFailure {
			v = tgNeutral
		}
	}
	status, _ := tgUpstreamResult(err)
	w.gate.settle(ctx, w.ticket, v, status)
}

// A returned SSE stream is not yet a success. Preserve headers and
// delivery acknowledgement and wait for the host's terminal decision.
type tgStream struct {
	streams.Stream[*httpclient.StreamEvent]

	ctx  context.Context
	w    *tgOutbound
	once sync.Once
	err  error
}

func (s *tgStream) Close() error {
	s.once.Do(func() {
		defer s.w.finish(s.ctx, tgNeutral, nil)
		s.err = s.Stream.Close()
		st := s.w.state
		switch {
		case st.StreamTerminalError != nil:
			s.w.finish(s.ctx, tgClassify(s.ctx, st.StreamTerminalError), st.StreamTerminalError)
		case st.StreamCompleted:
			s.w.finish(s.ctx, tgSuccess, nil)
		case s.Stream.Err() != nil:
			s.w.finish(s.ctx, tgClassify(s.ctx, s.Stream.Err()), s.Stream.Err())
		case s.err != nil:
			s.w.finish(s.ctx, tgClassify(s.ctx, s.err), s.err)
		}
	})
	return s.err
}
