package orchestrator

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/tidwall/gjson"
	"go.uber.org/zap"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/pkg/replyrule"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

type ReplyRuleError struct {
	Name           string
	Action         replyrule.Action
	Original       error
	UpstreamStatus int
	evidence       string
}

func (e *ReplyRuleError) Error() string   { return e.Action.Message }
func (e *ReplyRuleError) StopRetry() bool { return !e.Action.Retry }

func replyRuleError(name string, action replyrule.Action, status int, original error) *llm.ResponseError {
	return (&ReplyRuleError{Name: name, Action: action, Original: original, UpstreamStatus: status}).responseError()
}

func (e *ReplyRuleError) responseError() *llm.ResponseError {
	return &llm.ResponseError{
		StatusCode: e.Action.Status,
		Detail:     llm.ErrorDetail{Message: e.Action.Message, Code: e.Action.Code, Type: "upstream_error"},
		Cause:      e,
	}
}

type replyRuleMiddleware struct {
	pipeline.DummyMiddleware

	outbound     *PersistentOutboundTransformer
	service      *biz.SystemService
	config       replyrule.Config
	rawError     *httpclient.Error
	streamStatus int
	logged       map[[2]string]bool
	matched      []string
}

func (m *replyRuleMiddleware) Name() string { return "reply-rules" }

func (m *replyRuleMiddleware) prepareAttempt(ctx context.Context, req *httpclient.Request) (*httpclient.Request, error) {
	m.config = replyrule.Config{}
	m.rawError = nil
	m.streamStatus = 0
	m.logged = nil
	m.matched = nil
	ch := m.outbound.GetCurrentChannel()
	if ch == nil || m.service == nil {
		return req, nil
	}
	global, err := m.service.ReplyRules(ctx, 0)
	if err != nil {
		return nil, err
	}
	channel, err := m.service.ReplyRules(ctx, ch.ID)
	if err != nil {
		return nil, err
	}
	m.config = replyrule.Effective(global, channel)
	return req, nil
}

func (m *replyRuleMiddleware) sample(stage replyrule.Stage) replyrule.Sample {
	state := m.outbound.state
	s := replyrule.Sample{Stage: stage, Attempt: state.OutboundAttempt, Status: m.streamStatus, MatchedRules: m.matched}
	if s.Status == 0 {
		s.Status = http.StatusOK
	}
	if state.LlmRequest != nil {
		s.Model = state.LlmRequest.Model
	}
	return s
}

func (m *replyRuleMiddleware) match(ctx context.Context, s replyrule.Sample) replyrule.Result {
	s.MatchedRules = m.matched
	result := m.config.Evaluate(s)
	m.record(ctx, s, result)
	return result
}

func (m *replyRuleMiddleware) record(ctx context.Context, s replyrule.Sample, result replyrule.Result) {
	for _, name := range result.Matched {
		if !slices.Contains(m.matched, name) {
			m.matched = append(m.matched, name)
		}
	}
	st := m.outbound.state
	if execution := st.RequestExec; execution != nil && execution.Selection != nil && len(result.Matched) > 0 {
		selection := *execution.Selection
		names := slices.Clone(selection.ReplyRules)
		for _, name := range result.Matched {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		if len(names) != len(selection.ReplyRules) {
			selection.ReplyRules = names
			execution.Selection = &selection
			if err := st.RequestService.SetExecutionSelection(ctx, execution.ID, &selection); err != nil {
				log.Warn(ctx, "Could not record matched reply rules", log.Cause(err))
			}
		}
	}
	for _, name := range result.Logs {
		key := [2]string{string(s.Stage), name}
		if m.logged[key] {
			continue
		}
		if m.logged == nil {
			m.logged = make(map[[2]string]bool)
		}
		m.logged[key] = true
		st := m.outbound.state
		fields := []zap.Field{log.String("rule", name), log.String("stage", string(s.Stage)), log.Int("attempt", s.Attempt)}
		if st.Request != nil {
			fields = append(fields, log.Int("request_id", st.Request.ID))
		}
		if st.RequestExec != nil {
			fields = append(fields, log.Int("execution_id", st.RequestExec.ID))
		}
		log.Info(ctx, "Reply rule matched", fields...)
	}
}

func (m *replyRuleMiddleware) applyError(ctx context.Context, stage replyrule.Stage, err error, raw *httpclient.Error) error {
	if err != nil && m.config.Has(stage) {
		if ruled := m.errorOverride(ctx, m.sample(stage), err, raw); ruled != nil {
			return ruled
		}
	}
	return err
}

func (m *replyRuleMiddleware) errorOverride(ctx context.Context, s replyrule.Sample, err error, raw *httpclient.Error) *llm.ResponseError {
	if httpclient.IsLocalWebSocketRejection(err) {
		return nil
	}
	s.Status = ExtractStatusCodeFromError(err)
	s.Error = ExtractErrorMessage(err)
	if raw == nil {
		if r, ok := errors.AsType[*llm.ResponseError](err); ok {
			raw = r.RawUpstream
		}
		if raw == nil {
			raw, _ = errors.AsType[*httpclient.Error](err)
		}
	}
	if raw != nil {
		s.Body = raw.Body
		s.Headers = raw.Headers
		s.Status = raw.StatusCode
		if msg := gjson.GetBytes(raw.Body, "error.message"); msg.Type == gjson.String {
			s.Error = msg.Str
		}
	} else if m.rawError != nil {
		s.Body = m.rawError.Body
		s.Headers = m.rawError.Headers
	} else if st := m.outbound.state; st.RequestExec != nil {
		s.Headers = st.executionResponseHeaders(st.RequestExec.ID)
	}
	if s.Stage == replyrule.Retry {
		if previous, ok := errors.AsType[*ReplyRuleError](err); ok && previous.UpstreamStatus > 0 {
			s.Status = previous.UpstreamStatus
		}
	}
	match := m.match(ctx, s)
	if a := match.Terminal; a != nil {
		// The cooldown's 429 is synthetic. Keep the gateway cause for diagnostics.
		if isChannelCooldownError(err) {
			return replyRuleError(match.Rule, *a, 0, err)
		}
		if raw != nil {
			err = raw
		}
		return replyRuleError(match.Rule, *a, s.Status, err)
	}
	return nil
}

func rejectedReply(result replyrule.Result, s replyrule.Sample) error {
	failure := &ReplyRuleError{Name: result.Rule, Action: *result.Terminal, UpstreamStatus: s.Status, evidence: s.Text}
	if failure.evidence == "" {
		failure.evidence = s.Error
	}
	return failure.responseError()
}

func (m *replyRuleMiddleware) OnOutboundRawResponse(ctx context.Context, resp *httpclient.Response) (*httpclient.Response, error) {
	if resp == nil || (!m.config.Has(replyrule.First) && !m.config.Has(replyrule.Received)) {
		return resp, nil
	}
	sample := m.sample(replyrule.Received)
	sample.Status = resp.StatusCode
	sample.Headers = resp.Headers
	sample.Body = resp.Body
	sample.Error = gjson.GetBytes(resp.Body, "error.message").Str
	texts := replyrule.TextByChoice(replyrule.TextParts(resp.Body))
	for _, stage := range []replyrule.Stage{replyrule.Received, replyrule.First} {
		if !m.config.Has(stage) {
			continue
		}
		sample.Stage = stage
		if len(texts) == 0 {
			texts[0] = ""
		}
		for _, id := range sortedChoices(texts) {
			sample.Text = texts[id]
			if match := m.match(ctx, sample); match.Terminal != nil {
				return nil, pipeline.WrapUpstreamError(rejectedReply(match, sample))
			}
		}
	}
	return resp, nil
}

func sortedChoices(texts map[int]string) []int {
	ids := make([]int, 0, len(texts))
	for id := range texts {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (m *replyRuleMiddleware) OnOutboundRawStream(ctx context.Context, src streams.Stream[*httpclient.StreamEvent]) (streams.Stream[*httpclient.StreamEvent], error) {
	if !m.config.Has(replyrule.First) && !m.config.Has(replyrule.Event) && !m.config.Has(replyrule.Received) {
		return src, nil
	}
	forwardHeaders := httpclient.GetResponseHeaders(src)
	headers := forwardHeaders
	state := m.outbound.state
	if state.RequestExec != nil {
		if observed := state.executionResponseHeaders(state.RequestExec.ID); observed != nil {
			headers = observed
		}
	}
	if req := state.RawProviderRequest; req != nil && req.TransportTrace != nil {
		if start := req.TransportTrace.Snapshot().StreamStart; start != nil {
			m.streamStatus = start.Status
		}
	}
	if m.config.Has(replyrule.Received) {
		s := m.sample(replyrule.Received)
		s.Headers = headers
		if r := m.match(ctx, s); r.Terminal != nil {
			return nil, pipeline.WrapUpstreamError(replyRuleError(r.Rule, *r.Terminal, s.Status, nil))
		}
	}
	stream := src
	if m.config.Has(replyrule.First) {
		var err error
		stream, err = m.inspectFirst(ctx, src, headers)
		if err != nil {
			if _, matched := errors.AsType[*ReplyRuleError](err); matched {
				return nil, pipeline.WrapUpstreamError(err)
			}
			return nil, err
		}
	}
	if m.config.Has(replyrule.Event) {
		stream = m.inspectEvents(ctx, stream, headers)
	}
	if !m.config.Has(replyrule.First) && !m.config.Has(replyrule.Event) {
		return src, nil
	}
	return httpclient.WithResponseHeaders(preserveDeliveryCapabilities(src, stream), forwardHeaders), nil
}

func (p *PersistentOutboundTransformer) BeforeUpstreamRetry(ctx context.Context, err error) error {
	if p.replyRules != nil {
		return p.replyRules.applyError(ctx, replyrule.Retry, err, nil)
	}
	return err
}
