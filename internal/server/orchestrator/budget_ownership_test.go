package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type lostBudgetOwnerExecutor struct {
	mockExecutor

	db               *ent.Client
	service          *biz.BudgetService
	calls            int
	immediateFailure bool
}

func (e *lostBudgetOwnerExecutor) revoke(ctx context.Context) error {
	charge, err := e.db.BudgetCharge.Query().Order(ent.Desc(budgetcharge.FieldID)).First(ctx)
	if err != nil {
		return err
	}
	if err := e.db.BudgetCharge.UpdateOneID(charge.ID).SetOwnerExpiresAt(time.Now().Add(-time.Minute)).Exec(ctx); err != nil {
		return err
	}
	return e.service.RecoverAttempt(ctx, charge.ExecutionID)
}

func (e *lostBudgetOwnerExecutor) Do(ctx context.Context, _ *httpclient.Request) (*httpclient.Response, error) {
	e.calls++
	if err := e.revoke(ctx); err != nil {
		return nil, err
	}
	if e.immediateFailure {
		return nil, &httpclient.Error{StatusCode: 500, Body: []byte(`{"error":{"message":"after owner revoked"}}`)}
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(35 * time.Second):
		return nil, fmt.Errorf("budget owner did not cancel transport")
	}
}

func (e *lostBudgetOwnerExecutor) DoStream(ctx context.Context, _ *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	e.calls++
	if e.immediateFailure {
		if err := e.revoke(ctx); err != nil {
			return nil, err
		}
		return nil, &httpclient.Error{StatusCode: 500, Body: []byte(`{"error":{"message":"after owner revoked"}}`)}
	}
	return &lostBudgetOwnerStream{ctx: ctx}, nil
}

func TestBudgetRevokedOwnerDoesNotReplayImmediateFailure(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			ctx, db, ch, requests, system, usage, _ := setupBudgetRequest(t)
			executor := &lostBudgetOwnerExecutor{db: db, service: usage.BudgetService, immediateFailure: true}
			processor := &ChatCompletionOrchestrator{
				channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{ch, ch}, "gpt-4")},
				Inbound:         openai.NewInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService, PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage,
				PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager(),
			}
			policy := system.RetryPolicyOrDefault(ctx)
			policy.Enabled = true
			policy.MaxChannelRetries = 1
			policy.MaxSingleChannelRetries = 1
			policy.RetryDelayMs = 0
			require.NoError(t, system.SetRetryPolicy(ctx, policy))
			_, err := processor.Process(ctx, buildTestRequest("gpt-4", "hello", stream))
			require.Error(t, err)
			require.Equal(t, 1, executor.calls, "revocation must stop replay before the renewal timer observes it")
			require.Equal(t, 1, db.RequestExecution.Query().CountX(ctx))
		})
	}
}

type lostBudgetOwnerStream struct {
	ctx   context.Context
	index int
}

func (s *lostBudgetOwnerStream) Next() bool {
	if s.index < 3 {
		s.index++
		return true
	}
	select {
	case <-s.ctx.Done():
	case <-time.After(35 * time.Second):
	}
	return false
}

func (s *lostBudgetOwnerStream) Current() *httpclient.StreamEvent {
	return &httpclient.StreamEvent{Data: []byte(`{"id":"live-budget","choices":[{"index":0,"delta":{"content":"partial"}}]}`)}
}
func (s *lostBudgetOwnerStream) Err() error   { return s.ctx.Err() }
func (s *lostBudgetOwnerStream) Close() error { return nil }

func TestBudgetOwnerLossStopsTransportWithoutReplay(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			ctx, db, ch, requests, system, usage, _ := setupBudgetRequest(t)
			executor := &lostBudgetOwnerExecutor{db: db, service: usage.BudgetService}
			processor := &ChatCompletionOrchestrator{
				channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{ch, ch}, "gpt-4")},
				Inbound:         openai.NewInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService,
				PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage,
				PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager(),
			}
			policy := system.RetryPolicyOrDefault(ctx)
			policy.Enabled = true
			policy.MaxChannelRetries = 1
			policy.MaxSingleChannelRetries = 1
			require.NoError(t, system.SetRetryPolicy(ctx, policy))
			result, err := processor.Process(ctx, buildTestRequest("gpt-4", "hello", stream))
			if stream {
				require.NoError(t, err)
				require.NotNil(t, result.ChatCompletionStream)
				require.NoError(t, executor.revoke(ctx), "revoke only after Process hands the live stream to its caller")
			}
			if result.ChatCompletionStream != nil {
				for result.ChatCompletionStream.Next() {
					result.ChatCompletionStream.Current()
				}
				if err == nil {
					err = result.ChatCompletionStream.Err()
				}
				_ = result.ChatCompletionStream.Close()
			}
			require.Error(t, err)
			require.True(t, biz.IsBudgetDenied(err) || errors.Is(err, httpclient.ErrRequestMayHaveExecuted), "owner loss must survive error conversion: %v", err)
			require.Equal(t, 1, executor.calls)
			require.Equal(t, 1, db.RequestExecution.Query().CountX(ctx))
			charge := db.BudgetCharge.Query().OnlyX(ctx)
			require.Equal(t, budgetcharge.StatusUnknown, charge.Status)
			require.Nil(t, charge.Actual)
			require.NotNil(t, charge.ReservationReleasedAt)
			require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
		})
	}
}

type continuationBudgetExecutor struct {
	mockExecutor
	before func(context.Context) error
	cause  error
	source streams.Stream[*httpclient.StreamEvent]
}

func (e *continuationBudgetExecutor) Do(ctx context.Context, _ *httpclient.Request) (*httpclient.Response, error) {
	if e.before != nil {
		if err := e.before(ctx); err != nil {
			return nil, err
		}
	}
	return nil, e.cause
}

func (e *continuationBudgetExecutor) DoStream(ctx context.Context, _ *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	if e.before != nil {
		if err := e.before(ctx); err != nil {
			return nil, err
		}
	}
	if e.source != nil {
		return e.source, nil
	}
	return &continuationBudgetStream{cause: e.cause}, nil
}

type continuationBudgetStream struct {
	cause error
}

func (*continuationBudgetStream) Next() bool                       { return false }
func (*continuationBudgetStream) Current() *httpclient.StreamEvent { return nil }
func (s *continuationBudgetStream) Err() error                     { return s.cause }
func (*continuationBudgetStream) Close() error                     { return nil }

func setupContinuationBudgetAttempt(t *testing.T) (context.Context, *ent.Client, *PersistentOutboundTransformer) {
	t.Helper()
	ctx, db, ch, requests, _, usage, key := setupBudgetRequest(t)
	req := db.Request.Create().SetProjectID(key.ProjectID).SetAPIKeyID(key.ID).SetModelID("gpt-4").
		SetStatus("processing").SetRequestBody([]byte(`{}`)).SaveX(ctx)
	ex := db.RequestExecution.Create().SetProjectID(key.ProjectID).SetRequestID(req.ID).SetModelID("gpt-4").
		SetChannelID(ch.ID).SetStatus("processing").SetRequestBody([]byte(`{}`)).
		SetSelection(&objects.RequestExecutionSelection{UpstreamTransport: responses.TransportWebSocket, Dispatch: objects.RequestExecutionDispatchStarted}).SaveX(ctx)
	held, err := usage.BudgetService.ReserveAttempt(ctx, key.ProjectID, key.ID, req.ID, ex.ID, 1, nil, nil)
	require.NoError(t, err)
	require.True(t, held)
	attempt := usage.BudgetService.KeepAttemptAlive(ctx, ex.ID)
	t.Cleanup(attempt.Stop)
	return ctx, db, &PersistentOutboundTransformer{state: &PersistenceState{
		APIKey: key, Request: req, RequestExec: ex, RequestService: requests, UsageLogService: usage,
		BudgetAttempt: attempt, ResponsesContinuation: &responsesContinuation{complete: true},
	}}
}

func TestContinuationBudgetReleaseFailureStopsRecovery(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, revoked := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/revoked=%t", stream, revoked), func(t *testing.T) {
				ctx, db, outbound := setupContinuationBudgetAttempt(t)
				cause := errors.Join(shared.ErrUpstreamContinuationRejected, shared.ResponsesRecoveryError())
				executor := &continuationBudgetExecutor{cause: cause}
				if revoked {
					executor.before = (&lostBudgetOwnerExecutor{db: db, service: outbound.state.UsageLogService.BudgetService}).revoke
				} else {
					db.BudgetCharge.Use(func(next ent.Mutator) ent.Mutator {
						return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
							change, ok := m.(*ent.BudgetChargeMutation)
							if ok {
								if status, set := change.Status(); set && status == budgetcharge.StatusReleased {
									return nil, errors.New("rejected attempt release failed")
								}
							}
							return next.Mutate(ctx, m)
						})
					})
				}
				wrapped := outbound.budgetExecutor(executor)
				var err error
				if stream {
					source, openErr := wrapped.DoStream(ctx, &httpclient.Request{})
					require.NoError(t, openErr)
					require.False(t, source.Next())
					err = source.Err()
					_ = source.Close()
				} else {
					_, err = wrapped.Do(ctx, &httpclient.Request{})
				}
				require.ErrorIs(t, err, shared.ErrUpstreamContinuationRejected)
				require.True(t, biz.IsBudgetDenied(err), "release failure must survive the transport error")
				withBudgetAdmission(outbound).OnOutboundRawError(ctx, err)
				require.NotNil(t, outbound.state.BudgetStop)
				if revoked {
					require.ErrorIs(t, outbound.state.BudgetStop, httpclient.ErrRequestMayHaveExecuted)
					require.Equal(t, 1, strings.Count(outbound.state.BudgetStop.Error(), "accounting_unavailable"))
				}
				recovered, recoveryErr := outbound.PrepareContinuationRecovery(ctx)
				require.False(t, recovered)
				require.Error(t, recoveryErr)
				require.Equal(t, 1, db.RequestExecution.Query().CountX(ctx))
				require.Zero(t, outbound.state.budgetReleasedExecutionID)
				charge := db.BudgetCharge.Query().OnlyX(ctx)
				require.Equal(t, budgetcharge.StatusUnknown, charge.Status)
				require.Nil(t, charge.Actual)
				require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
			})
		}
	}
}

func TestContinuationBudgetEndFailureStopsRecovery(t *testing.T) {
	ctx, db, outbound := setupContinuationBudgetAttempt(t)
	require.NoError(t, outbound.state.UsageLogService.BudgetService.MarkSent(ctx, outbound.state.RequestExec.ID))
	failure := errors.New("closing rejected attempt failed")
	db.BudgetCharge.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			change, ok := m.(*ent.BudgetChargeMutation)
			if ok {
				if status, set := change.Status(); set && status == budgetcharge.StatusUnknown {
					return nil, failure
				}
			}
			return next.Mutate(ctx, m)
		})
	})
	withBudgetAdmission(outbound).OnOutboundRawError(ctx, errors.Join(shared.ErrUpstreamContinuationRejected, shared.ResponsesRecoveryError()))
	require.ErrorIs(t, outbound.state.BudgetStop, failure)
	recovered, err := outbound.PrepareContinuationRecovery(ctx)
	require.False(t, recovered)
	require.ErrorIs(t, err, failure)
	require.Equal(t, 1, db.RequestExecution.Query().CountX(ctx))
	require.Equal(t, budgetcharge.StatusSent, db.BudgetCharge.Query().OnlyX(ctx).Status)
	require.Positive(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
}

func TestContinuationBudgetConfirmedReleaseSurvivesAccountingReadFailure(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			ctx, db, outbound := setupContinuationBudgetAttempt(t)
			executor := outbound.budgetExecutor(&continuationBudgetExecutor{cause: errors.Join(shared.ErrUpstreamContinuationRejected, shared.ResponsesRecoveryError())})
			var source streams.Stream[*httpclient.StreamEvent]
			var err error
			if stream {
				source, err = executor.DoStream(ctx, &httpclient.Request{})
				require.NoError(t, err)
				require.False(t, source.Next())
				err = source.Err()
			} else {
				_, err = executor.Do(ctx, &httpclient.Request{})
			}
			require.ErrorIs(t, err, shared.ErrUpstreamContinuationRejected)
			require.Equal(t, budgetcharge.StatusReleased, db.BudgetCharge.Query().OnlyX(ctx).Status)
			require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
			db.BudgetCharge.Intercept(ent.InterceptFunc(func(ent.Querier) ent.Querier {
				return ent.QuerierFunc(func(context.Context, ent.Query) (ent.Value, error) {
					return nil, errors.New("accounting read unavailable after confirmed release")
				})
			}))
			if source != nil {
				require.NoError(t, source.Close())
			}
			withBudgetAdmission(outbound).OnOutboundRawError(ctx, err)
			require.Nil(t, outbound.state.BudgetStop)
			require.NoError(t, outbound.endBudgetAttempt(ctx))
			require.False(t, outbound.state.budgetUnreserved, "released is not an unreserved dispatch")
		})
	}
}

type closingContinuationBudgetStream struct {
	cause     error
	blockRead bool
	reading   chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

func (s *closingContinuationBudgetStream) Next() bool {
	close(s.reading)
	if s.blockRead {
		<-s.closed
	}
	return false
}
func (*closingContinuationBudgetStream) Current() *httpclient.StreamEvent { return nil }
func (s *closingContinuationBudgetStream) Err() error                     { return s.cause }
func (s *closingContinuationBudgetStream) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

func startBudgetStreamCall[T any](call func() T) <-chan T {
	result := make(chan T, 1)
	go func() { result <- call() }()
	return result
}

func awaitBudgetStreamCall[T any](t *testing.T, result <-chan T) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("budget stream call did not finish")
		var zero T
		return zero
	}
}

func TestContinuationBudgetCloseWaitsForRejectedRelease(t *testing.T) {
	ctx, db, outbound := setupContinuationBudgetAttempt(t)
	cause := errors.Join(shared.ErrUpstreamContinuationRejected, shared.ResponsesRecoveryError())
	raw := &closingContinuationBudgetStream{cause: cause, reading: make(chan struct{}), closed: make(chan struct{})}
	source, err := outbound.budgetExecutor(&continuationBudgetExecutor{source: raw}).DoStream(ctx, &httpclient.Request{})
	require.NoError(t, err)
	attemptCtx, stop := outbound.state.BudgetAttempt.Bind(ctx)
	defer stop()
	releasing := make(chan struct{})
	finishRelease := make(chan struct{})
	var finishOnce sync.Once
	t.Cleanup(func() { finishOnce.Do(func() { close(finishRelease) }) })
	var releases, unknowns, chargeReads atomic.Int32
	db.BudgetCharge.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			if change, ok := mutation.(*ent.BudgetChargeMutation); ok {
				if status, set := change.Status(); set {
					switch status {
					case budgetcharge.StatusReleased:
						if releases.Add(1) == 1 {
							close(releasing)
						}
						<-finishRelease
					case budgetcharge.StatusUnknown:
						unknowns.Add(1)
					}
				}
			}
			return next.Mutate(ctx, mutation)
		})
	})
	db.BudgetCharge.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			chargeReads.Add(1)
			return next.Query(ctx, query)
		})
	}))
	next := startBudgetStreamCall(source.Next)
	awaitBudgetStreamCall(t, releasing)
	readsBeforeClose := chargeReads.Load()
	closed := startBudgetStreamCall(source.Close)
	awaitBudgetStreamCall(t, raw.closed)
	awaitBudgetStreamCall(t, attemptCtx.Done())
	select {
	case err := <-closed:
		t.Fatalf("Close returned before the release committed: %v", err)
	default:
	}
	require.Equal(t, readsBeforeClose, chargeReads.Load(), "close must not enter EndOwnedAttempt during a release")
	finishOnce.Do(func() { close(finishRelease) })
	require.False(t, awaitBudgetStreamCall(t, next))
	require.NoError(t, awaitBudgetStreamCall(t, closed))
	require.ErrorIs(t, source.Err(), shared.ErrUpstreamContinuationRejected)
	withBudgetAdmission(outbound).OnOutboundRawError(ctx, source.Err())
	require.Nil(t, outbound.state.BudgetStop)
	require.Equal(t, readsBeforeClose, chargeReads.Load(), "confirmed release must not acquire another ownership transaction")
	require.EqualValues(t, 1, releases.Load())
	require.Zero(t, unknowns.Load())
	charge := db.BudgetCharge.Query().OnlyX(ctx)
	require.Equal(t, budgetcharge.StatusReleased, charge.Status)
	require.NotNil(t, charge.ReservationReleasedAt)
	require.Nil(t, charge.Actual)
	require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
}

func TestContinuationBudgetCloseUnblocksFirstRead(t *testing.T) {
	ctx, db, outbound := setupContinuationBudgetAttempt(t)
	raw := &closingContinuationBudgetStream{
		cause: context.Canceled, blockRead: true, reading: make(chan struct{}), closed: make(chan struct{}),
	}
	source, err := outbound.budgetExecutor(&continuationBudgetExecutor{source: raw}).DoStream(ctx, &httpclient.Request{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	attemptCtx, stop := outbound.state.BudgetAttempt.Bind(ctx)
	defer stop()
	next := startBudgetStreamCall(source.Next)
	awaitBudgetStreamCall(t, raw.reading)
	closed := startBudgetStreamCall(source.Close)
	require.False(t, awaitBudgetStreamCall(t, next))
	require.NoError(t, awaitBudgetStreamCall(t, closed))
	awaitBudgetStreamCall(t, attemptCtx.Done())
	require.ErrorIs(t, source.Err(), context.Canceled)
	charge := db.BudgetCharge.Query().OnlyX(ctx)
	require.Equal(t, budgetcharge.StatusUnknown, charge.Status)
	require.NotNil(t, charge.ReservationReleasedAt)
	require.Nil(t, charge.Actual)
	require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
}

func TestContinuationBudgetReleaseDoesNotSkipNextExecution(t *testing.T) {
	ctx, db, outbound := setupContinuationBudgetAttempt(t)
	_, err := outbound.budgetExecutor(&continuationBudgetExecutor{
		cause: errors.Join(shared.ErrUpstreamContinuationRejected, shared.ResponsesRecoveryError()),
	}).Do(ctx, &httpclient.Request{})
	require.ErrorIs(t, err, shared.ErrUpstreamContinuationRejected)
	withBudgetAdmission(outbound).OnOutboundRawError(ctx, err)
	state := outbound.state
	firstID := state.RequestExec.ID
	ex := db.RequestExecution.Create().SetProjectID(state.APIKey.ProjectID).SetRequestID(state.Request.ID).
		SetModelID("gpt-4").SetChannelID(state.RequestExec.ChannelID).SetStatus("processing").SetRequestBody([]byte(`{}`)).SaveX(ctx)
	held, err := state.UsageLogService.BudgetService.ReserveAttempt(ctx, state.APIKey.ProjectID, state.APIKey.ID, state.Request.ID, ex.ID, 1, nil)
	require.NoError(t, err)
	require.True(t, held)
	state.RequestExec = ex
	state.BudgetAttempt = state.UsageLogService.BudgetService.KeepAttemptAlive(ctx, ex.ID)
	t.Cleanup(state.BudgetAttempt.Stop)
	require.NoError(t, state.UsageLogService.BudgetService.MarkSent(ctx, ex.ID))
	require.NoError(t, outbound.endBudgetAttempt(ctx))
	require.Equal(t, firstID, state.budgetReleasedExecutionID)
	charge := db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(ex.ID)).OnlyX(ctx)
	require.Equal(t, budgetcharge.StatusUnknown, charge.Status)
	require.NotNil(t, charge.ReservationReleasedAt)
	require.Nil(t, charge.Actual)
	require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
}

func TestBudgetOwnerLossDoesNotRecordProviderFailure(t *testing.T) {
	ctx, db, ch, _, _, usage, _ := setupBudgetRequest(t)
	ch.Channel = db.Channel.UpdateOneID(ch.ID).SetPolicies(objects.ChannelPolicies{
		APIKeyAutoDisableRules: []objects.APIKeyAutoDisableRule{{StatusCodes: []int{500, 503}, Times: 1, Action: objects.APIKeyAutoDisableActionPermanentDelete}},
	}).SaveX(ctx)
	usage.ChannelService.SetEnabledChannelsForTest([]*biz.Channel{ch})
	perf := &biz.PerformanceRecord{ChannelID: ch.ID, APIKey: ch.Credentials.APIKey, StartTime: time.Now()}
	outbound := &PersistentOutboundTransformer{state: &PersistenceState{Perf: perf, ChannelService: usage.ChannelService}}
	err := fmt.Errorf("%w: %w", httpclient.ErrRequestMayHaveExecuted, &biz.BudgetDenied{Reason: "accounting_unavailable"})
	withPerformanceRecording(outbound).OnOutboundRawError(ctx, err)
	require.False(t, perf.RequestCompleted, "local owner failure must not queue a provider failure record")
	require.Zero(t, perf.ResponseStatusCode)
	// This is the same consumer used by the asynchronous performance worker;
	// an uncompleted record must not activate the destructive 500/503 rule.
	usage.ChannelService.RecordPerformance(ctx, perf)
	updated := db.Channel.GetX(ctx, ch.ID)
	require.Equal(t, ch.Credentials, updated.Credentials)
	require.Empty(t, updated.DisabledAPIKeys)
	withPerformanceRecording(outbound).OnOutboundRawError(ctx, &httpclient.Error{StatusCode: 500})
	require.True(t, perf.RequestCompleted, "real provider failures still enter the existing performance path")
	require.Equal(t, 500, perf.ResponseStatusCode)
}
