package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/pkg/xcontext"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type budgetAdmission struct {
	pipeline.DummyMiddleware
	outbound *PersistentOutboundTransformer
}

func withBudgetAdmission(outbound *PersistentOutboundTransformer) pipeline.Middleware {
	return &budgetAdmission{outbound: outbound}
}
func (*budgetAdmission) Name() string { return "budget-admission" }
func (m *budgetAdmission) OnOutboundRawRequest(ctx context.Context, raw *httpclient.Request) (*httpclient.Request, error) {
	s := m.outbound.state
	s.budgetUnreserved = false
	if s.APIKey == nil {
		return raw, nil
	}
	if s.Request == nil || s.RequestExec == nil {
		return nil, &biz.BudgetDenied{Reason: "accounting_unavailable"}
	}
	budgetStart := time.Now()
	service := s.UsageLogService.BudgetService
	held, err := s.reservePricedAttempt(ctx, raw)
	if errors.Is(err, biz.ErrBillingGroupChanged) {
		// Membership edits share the budget key lock. Reprice once and recheck under
		// that lock. Repeated concurrent edits must never charge the wrong group.
		if err = s.RequestService.RefreshBillingGroup(ctx, s.Request, s.RequestExec); err == nil {
			held, err = s.reservePricedAttempt(ctx, raw)
		}
	}
	s.PhaseTiming.addBudgetWait(time.Since(budgetStart))

	if err == nil {
		s.budgetUnreserved = !held
		if held {
			s.BudgetAttempt = service.KeepAttemptAlive(ctx, s.RequestExec.ID)
		}
		return raw, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var denied *biz.BudgetDenied
	if !errors.As(err, &denied) {
		log.Error(ctx, "budget admission failed", log.Cause(err))
		denied = &biz.BudgetDenied{Reason: "accounting_unavailable"}
	}
	if !denied.CandidateOnly {
		s.BudgetStop = denied
	}
	return nil, denied
}

func (s *PersistenceState) reservePricedAttempt(ctx context.Context, raw *httpclient.Request) (bool, error) {
	service := s.UsageLogService.BudgetService
	if s.video != nil {
		// 视频抽帧可能触发多轮内部推理，每一轮仍需覆盖完整预估。
		amount, err := service.Estimate(ctx, s.RequestExec, s.LlmRequest, raw, estimatePromptTokens(s.LlmRequest))
		return service.ReserveAttempt(ctx, s.APIKey.ProjectID, s.APIKey.ID, s.Request.ID, s.RequestExec.ID, amount, err, s.RequestExec.CostSnapshot)
	}
	var quote biz.BudgetQuote
	var quoteErr error
	if s.LlmRequest == nil || s.LlmRequest.RequestType != llm.RequestTypeTokenCount {
		input := raw
		// 只用本地可恢复的上下文。快照被淘汰时按增量估算，不阻断健康连接。
		if c := s.ResponsesContinuation; c != nil && !c.complete && c.owner != nil && c.owner.Snapshot != nil {
			if full, err := expandResponsesSnapshot(raw.Body, c.owner.Snapshot); err == nil {
				expanded := *raw
				expanded.Body, expanded.JSONBody = full, full
				input = &expanded
			}
		}
		quote, quoteErr = service.Quote(ctx, s.RequestExec, s.LlmRequest, input, estimatePromptTokens(s.LlmRequest))
	}
	return service.ReserveQuotedAttempt(ctx, s.APIKey.ProjectID, s.APIKey.ID, s.Request.ID, s.RequestExec.ID, quote, quoteErr, s.RequestExec.CostSnapshot)
}

func (m *budgetAdmission) OnOutboundRawError(ctx context.Context, cause error) {
	if errors.Is(cause, shared.ErrUpstreamContinuationRejected) {
		if denied, ok := errors.AsType[*biz.BudgetDenied](cause); ok && m.outbound.state.BudgetStop == nil {
			m.outbound.state.BudgetStop = denied
		}
	}
	if err := m.outbound.endBudgetAttempt(ctx); err != nil {
		if errors.Is(cause, shared.ErrUpstreamContinuationRejected) && m.outbound.state.BudgetStop == nil {
			m.outbound.state.BudgetStop = errors.Join(err, &biz.BudgetDenied{Reason: "accounting_unavailable"})
		}
		log.Error(ctx, "close budget attempt", log.Cause(err))
	}
}

func (p *PersistentOutboundTransformer) endBudgetAttempt(ctx context.Context) error {
	if source := p.state.budgetStream; source != nil && p.state.RequestExec != nil && source.executionID == p.state.RequestExec.ID {
		source.refusalMu.Lock()
		defer source.refusalMu.Unlock()
	}
	if p.state.BudgetAttempt != nil {
		p.state.BudgetAttempt.Stop()
		p.state.BudgetAttempt = nil
	}
	if p.state.budgetUnreserved || p.state.APIKey == nil || p.state.RequestExec == nil ||
		p.state.budgetReleasedExecutionID == p.state.RequestExec.ID || p.state.httpMeter.ownsDetachedBudget(p.state.RequestExec.ID) {
		return nil
	}
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
	defer cancel()
	lost, err := p.state.UsageLogService.BudgetService.EndOwnedAttempt(persistCtx, p.state.RequestExec.ID)
	if lost {
		p.state.BudgetStop = fmt.Errorf("%w: %w", httpclient.ErrRequestMayHaveExecuted, &biz.BudgetDenied{Reason: "accounting_unavailable"})
		return p.state.BudgetStop
	}
	if err == nil {
		err = p.state.settleTokenCountBudget(persistCtx)
	}

	return err
}

func (s *PersistenceState) settleTokenCountBudget(ctx context.Context) error {
	if s.budgetUnreserved || s.APIKey == nil || s.RequestExec == nil || s.LlmRequest == nil || s.LlmRequest.RequestType != llm.RequestTypeTokenCount {
		return nil
	}
	zero := budget.Amount(0)
	_, _, err := s.UsageLogService.BudgetService.Settle(ctx, s.RequestExec.ID, &zero, nil)
	return err
}

type budgetExecutor struct {
	pipeline.Executor
	state     *PersistenceState
	service   *biz.BudgetService
	request   *ent.Request
	execution *ent.RequestExecution
	held      bool
	attempt   *biz.BudgetAttempt
}

func (p *PersistentOutboundTransformer) budgetExecutor(executor pipeline.Executor) pipeline.Executor {
	if p.state.Request == nil || p.state.Request.ID == 0 || p.state.RequestExec == nil || p.state.RequestExec.ID == 0 ||
		p.state.UsageLogService == nil || p.state.UsageLogService.BudgetService == nil {
		return executor
	}
	return &budgetExecutor{
		Executor: executor, service: p.state.UsageLogService.BudgetService, state: p.state,
		request: p.state.Request, execution: p.state.RequestExec,
		held: p.state.APIKey != nil && !p.state.budgetUnreserved, attempt: p.state.BudgetAttempt,
	}
}

func (e *budgetExecutor) beginDispatch(ctx context.Context) error {
	err := e.service.UpdateDispatch(ctx, e.request, e.execution, e.held, true)
	if err == nil {
		return nil
	}
	if errors.Is(err, biz.ErrBillingGroupChanged) {
		return &biz.BudgetDenied{Reason: "pricing_unavailable", CandidateOnly: true}
	}
	return &biz.BudgetDenied{Reason: "accounting_unavailable"}
}

func (e *budgetExecutor) Do(ctx context.Context, request *httpclient.Request) (*httpclient.Response, error) {
	if e.attempt != nil {
		var cancel context.CancelFunc
		ctx, cancel = e.attempt.Bind(ctx)
		defer cancel()
	}
	if err := e.beginDispatch(ctx); err != nil {
		return nil, err
	}
	response, err := e.Executor.Do(ctx, request)
	if ownerErr := budgetOwnerError(e.attempt); ownerErr != nil {
		if request.OnReplayUnsafe != nil {
			request.OnReplayUnsafe()
		}
		return nil, ownerErr
	}
	return response, e.releaseUnsent(ctx, request, err)
}

func (e *budgetExecutor) DoStream(ctx context.Context, request *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	cancel := func() {}
	if e.attempt != nil {
		ctx, cancel = e.attempt.Bind(ctx)
	}
	if err := e.beginDispatch(ctx); err != nil {
		cancel()
		return nil, err
	}
	stream, err := e.Executor.DoStream(ctx, request)
	if ownerErr := budgetOwnerError(e.attempt); ownerErr != nil {
		if stream != nil {
			_ = stream.Close()
		}
		cancel()
		if request.OnReplayUnsafe != nil {
			request.OnReplayUnsafe()
		}
		return nil, ownerErr
	}
	if err != nil {
		err = e.releaseUnsent(ctx, request, err)
		cancel()
		return nil, err
	}
	if !e.held {
		cancel()
		return stream, nil
	}
	checkRefusal := e.execution.Selection != nil && e.execution.Selection.UpstreamTransport == responses.TransportWebSocket
	source := &budgetStream{
		Stream: stream, ctx: ctx, service: e.service, executionID: e.execution.ID, attempt: e.attempt, cancel: cancel,
		meter: e.state.httpMeter, checkRefusal: checkRefusal, releasedExecutionID: &e.state.budgetReleasedExecutionID,
	}
	if checkRefusal {
		e.state.budgetStream = source
	}
	return source, nil
}

// MarkSent fences the transport before checkout. Only the transport can attest
// that a local failure or first-attempt HTTP pre-connect error occurred before
// any provider connection or write.
func (e *budgetExecutor) releaseUnsent(ctx context.Context, request *httpclient.Request, cause error) error {
	if !dispatchConfirmedUnsent(request, cause) {
		// 上游明确拒收时释放费用，保留真实的派发记录。
		if e.held && !request.IsVideoCreate() && canRetryBillingDispatch(request, cause) {
			persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
			defer cancel()
			if err := e.service.ReleaseUnwrittenAttempt(persistCtx, e.execution.ID); err != nil {
				return errors.Join(cause, &biz.BudgetDenied{Reason: "accounting_unavailable"})
			}
			if errors.Is(cause, shared.ErrUpstreamContinuationRejected) {
				e.state.budgetReleasedExecutionID = e.execution.ID
			}
		}
		return cause
	}
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := e.service.UpdateDispatch(persistCtx, e.request, e.execution, e.held, false); err != nil {
		return errors.Join(cause, &biz.BudgetDenied{Reason: "accounting_unavailable"})
	}
	return cause
}

func dispatchConfirmedUnsent(req *httpclient.Request, err error) bool {
	if transportConfirmedUnsent(err) {
		return true
	}
	// 视频创建沿用显式 ErrRequestNotSent 边界，不通过普通 HTTP 建连前失败撤销，避免与 video_create_outcome_unknown 矛盾。
	if err == nil || req == nil || req.IsVideoCreate() || errors.Is(err, httpclient.ErrRequestMayHaveExecuted) || errors.Is(err, shared.ErrUpstreamContinuationRejected) {
		return false
	}
	if _, ok := errors.AsType[*httpclient.Error](err); ok {
		return false
	}
	return req.TransportTrace.ConfirmedHTTPPreConnectFailure()
}

func transportConfirmedUnsent(err error) bool {
	return !errors.Is(err, httpclient.ErrRequestMayHaveExecuted) &&
		(errors.Is(err, httpclient.ErrRequestNotSent) || errors.Is(err, httpclient.ErrContinuationUnavailable) || errors.Is(err, httpclient.ErrContinuationRestoreFailed))
}

type budgetStream struct {
	streams.Stream[*httpclient.StreamEvent]
	checkRefusal        bool
	refusalMu           sync.Mutex
	closed              bool
	releaseErr          error
	current             *httpclient.StreamEvent
	meter               *httpAttemptMeter
	ctx                 context.Context
	service             *biz.BudgetService
	executionID         int
	attempt             *biz.BudgetAttempt
	cancel              context.CancelFunc
	releasedExecutionID *int
}

// WS 在建立流之后才收到拒收帧。只有第一帧能证明上游没有开始执行。
func (s *budgetStream) Next() bool {
	checkRefusal := s.checkRefusal
	if checkRefusal {
		s.checkRefusal = false
		// Cancellation can close the source while its first read or release is
		// still in flight. Later frames cannot release a hold and need no lock.
		s.refusalMu.Lock()
		defer s.refusalMu.Unlock()
		if s.closed {
			return false
		}
	}
	s.current = nil
	next := s.Stream.Next()
	if next {
		s.current = s.Stream.Current()
	}
	if !checkRefusal {
		return next
	}
	if next {
		cause := responses.TopLevelWebSocketError([]*httpclient.StreamEvent{s.current})
		rejection, ok := errors.AsType[*httpclient.Error](cause)
		if !ok || errors.Is(cause, httpclient.ErrRequestMayHaveExecuted) || !biz.BillingRequestRejected(rejection.StatusCode) {
			return true
		}
	} else {
		// The WS reader consumes a rejected continuation rather than yielding it.
		cause := s.Err()
		if !errors.Is(cause, shared.ErrUpstreamContinuationRejected) || errors.Is(cause, httpclient.ErrRequestMayHaveExecuted) {
			return false
		}
	}
	ctx, cancel := xcontext.DetachWithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if err := s.service.ReleaseUnwrittenAttempt(ctx, s.executionID); err != nil {
		log.Error(ctx, "release rejected WebSocket attempt", log.Cause(err))
		if !next {
			s.releaseErr = errors.Join(s.Stream.Err(), &biz.BudgetDenied{Reason: "accounting_unavailable"})
		}
	} else if !next {
		*s.releasedExecutionID = s.executionID
	}
	return next
}

func (s *budgetStream) Current() *httpclient.StreamEvent { return s.current }

func (s *budgetStream) Close() error {
	if s.cancel != nil {
		defer s.cancel()
	}
	// Closing transport must unblock Next before waiting on its refusal work.
	err := s.Stream.Close()
	if s.attempt != nil {
		s.attempt.Stop()
	}
	s.refusalMu.Lock()
	defer s.refusalMu.Unlock()
	s.closed = true
	if *s.releasedExecutionID == s.executionID || s.meter.ownsDetachedBudget(s.executionID) {
		return err
	}
	ctx, cancel := xcontext.DetachWithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	lost, endErr := s.service.EndOwnedAttempt(ctx, s.executionID)
	if lost {
		endErr = fmt.Errorf("%w: %w", httpclient.ErrRequestMayHaveExecuted, &biz.BudgetDenied{Reason: "accounting_unavailable"})
	}
	if endErr != nil {
		log.Error(ctx, "close streaming budget attempt", log.Cause(endErr))
		if err == nil {
			return endErr
		}
	}
	return err
}

func budgetOwnerError(attempt *biz.BudgetAttempt) error {
	if attempt != nil && attempt.Err() != nil {
		return fmt.Errorf("%w: %w", httpclient.ErrRequestMayHaveExecuted, attempt.Err())
	}
	return nil
}

func (s *budgetStream) Err() error {
	if err := budgetOwnerError(s.attempt); err != nil {
		return err
	}
	if s.releaseErr != nil {
		return s.releaseErr
	}
	return s.Stream.Err()
}
