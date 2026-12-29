package biz

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/llm"
)

func reserveOwnedBudget(t *testing.T, f budgetFixture, format llm.APIFormat) (*ent.Request, *ent.RequestExecution, *ent.BudgetCharge) {
	t.Helper()
	req := f.db.Request.Create().SetProjectID(f.key.ProjectID).SetAPIKeyID(f.key.ID).SetModelID("fixture").
		SetRequestBody([]byte(`{}`)).SetStatus(request.StatusProcessing).SaveX(f.ctx)
	execution := f.db.RequestExecution.Create().SetProjectID(req.ProjectID).SetRequestID(req.ID).SetModelID("fixture").
		SetFormat(format.String()).SetRequestBody([]byte(`{}`)).SetStatus(requestexecution.StatusProcessing).SaveX(f.ctx)
	require.NoError(t, f.service.Reserve(f.ctx, req.ProjectID, f.key.ID, req.ID, execution.ID, budgetAmount(t, "7"), nil))
	return req, execution, f.db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(execution.ID)).OnlyX(f.ctx)
}

func TestBudgetOwnerRecoveryClosesRecentOrphanAndSettlesLateCost(t *testing.T) {
	for _, sent := range []bool{false, true} {
		t.Run(fmt.Sprintf("sent=%v", sent), func(t *testing.T) {
			f := newBudgetFixture(t)
			f.configure(t, "key", f.key.ID, "35")
			f.configure(t, "group", f.group.ID, "35")
			req, execution, charge := reserveOwnedBudget(t, f, llm.APIFormatOpenAIResponse)
			if sent {
				require.NoError(t, f.service.MarkSent(f.ctx, execution.ID))
			}
			// Model a process dying seconds after send: request age is irrelevant.
			f.db.BudgetCharge.UpdateOneID(charge.ID).SetOwnerExpiresAt(time.Now().Add(-time.Minute)).SetCheckAfter(time.Now().Add(-time.Minute)).ExecX(f.ctx)
			usage := NewUsageLogService(f.db, f.admin.SystemService, NewChannelServiceForTest(f.db))
			require.NoError(t, usage.RecoverBudgets(f.ctx, nil))
			require.NoError(t, usage.BudgetService.RecoverAttempt(f.ctx, execution.ID))
			charge = f.db.BudgetCharge.GetX(f.ctx, charge.ID)
			require.NotNil(t, charge.ReservationReleasedAt)
			require.Equal(t, "", *charge.OwnerToken)
			require.Nil(t, charge.Actual)
			for _, account := range f.db.BudgetAccount.Query().AllX(f.ctx) {
				require.Zero(t, account.Reserved)
			}
			recoveredReq := f.db.Request.GetX(f.ctx, req.ID)
			require.Equal(t, request.StatusFailed, recoveredReq.Status)
			if sent {
				require.True(t, recoveredReq.BillingDispatched == nil || *recoveredReq.BillingDispatched)
			} else {
				require.NotNil(t, recoveredReq.BillingDispatched)
				require.False(t, *recoveredReq.BillingDispatched)
			}
			failure := f.db.RequestExecution.GetX(f.ctx, execution.ID).Failure
			require.Equal(t, "execution_owner_lost", failure.Code)
			require.Equal(t, sent, failure.MayHaveExecuted)
			require.Equal(t, !sent, failure.ConfirmedUnsent)
			require.Error(t, f.service.MarkSent(f.ctx, execution.ID))
			active, err := f.service.renewAttemptOwner(f.ctx, execution.ID)
			require.Error(t, err)
			require.False(t, active)
			if sent {
				require.Equal(t, budgetcharge.StatusUnknown, charge.Status)
				cost := budgetAmount(t, "0.25")
				require.NoError(t, f.service.RecordUsage(f.ctx, execution.ID, nil, nil, &cost))
				for range 2 {
					_, _, err := f.service.Settle(f.ctx, execution.ID, &cost, nil)
					require.NoError(t, err)
				}
				require.Equal(t, 2, f.db.BudgetPosting.Query().CountX(f.ctx))
			} else {
				require.Equal(t, budgetcharge.StatusReleased, charge.Status)
				require.Zero(t, f.db.BudgetPosting.Query().CountX(f.ctx))
			}
		})
	}
}

func TestBudgetOwnerRecoveryPreservesActiveAndLegacyAttempts(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		for _, sent := range []bool{false, true} {
			t.Run(fmt.Sprintf("legacy=%v/sent=%v", legacy, sent), func(t *testing.T) {
				f := newBudgetFixture(t)
				f.configure(t, "key", f.key.ID, "35")
				req, execution, charge := reserveOwnedBudget(t, f, llm.APIFormatOpenAIResponse)
				if sent {
					require.NoError(t, f.service.MarkSent(f.ctx, execution.ID))
				}
				update := f.db.BudgetCharge.UpdateOneID(charge.ID).SetCheckAfter(time.Now().Add(-time.Minute))
				if legacy {
					update.ClearOwnerToken().ClearOwnerExpiresAt()
				}
				update.ExecX(f.ctx)
				usage := NewUsageLogService(f.db, f.admin.SystemService, NewChannelServiceForTest(f.db))
				require.NoError(t, usage.RecoverBudgets(f.ctx, nil))
				require.Nil(t, f.db.BudgetCharge.GetX(f.ctx, charge.ID).ReservationReleasedAt)
				require.Equal(t, request.StatusProcessing, f.db.Request.GetX(f.ctx, req.ID).Status)
				require.EqualValues(t, budgetAmount(t, "7"), f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindKey)).OnlyX(f.ctx).Reserved)
				if !legacy {
					if sent {
						require.NoError(t, f.service.RecordUsage(f.ctx, execution.ID, nil, nil, nil))
					}
					active, err := f.service.renewAttemptOwner(f.ctx, execution.ID)
					require.NoError(t, err)
					require.True(t, active)
					require.Error(t, usage.BudgetService.MarkSent(f.ctx, execution.ID), "another instance cannot dispatch this execution")
				}
			})
		}
	}
}

func TestBudgetOwnerRecoveryPreservesUncertainVideoAndNewRetry(t *testing.T) {
	for _, format := range []llm.APIFormat{llm.APIFormatOpenAIVideo, llm.APIFormatSeedanceVideo, llm.APIFormatOpenAIResponse} {
		t.Run(format.String(), func(t *testing.T) {
			f := newBudgetFixture(t)
			f.configure(t, "key", f.key.ID, "35")
			req, execution, charge := reserveOwnedBudget(t, f, format)
			require.NoError(t, f.service.MarkSent(f.ctx, execution.ID))
			if format == llm.APIFormatOpenAIResponse {
				newExec := f.db.RequestExecution.Create().SetProjectID(req.ProjectID).SetRequestID(req.ID).SetModelID("retry").
					SetRequestBody([]byte(`{}`)).SetStatus(requestexecution.StatusProcessing).SaveX(f.ctx)
				require.NoError(t, f.service.Reserve(f.ctx, req.ProjectID, f.key.ID, req.ID, newExec.ID, budgetAmount(t, "3"), nil))
			}
			f.db.BudgetCharge.UpdateOneID(charge.ID).SetOwnerExpiresAt(time.Now().Add(-time.Minute)).ExecX(f.ctx)
			require.NoError(t, NewBudgetService(f.db).RecoverAttempt(f.ctx, execution.ID))
			charge = f.db.BudgetCharge.GetX(f.ctx, charge.ID)
			if format == llm.APIFormatOpenAIResponse {
				require.NotNil(t, charge.ReservationReleasedAt)
			} else {
				require.Nil(t, charge.ReservationReleasedAt, "missing provider task ID is not proof that submission failed")
			}
			require.Equal(t, request.StatusProcessing, f.db.Request.GetX(f.ctx, req.ID).Status)
		})
	}
}

func TestBudgetOwnerGuardCancelsLostOwnershipButNotNormalCompletion(t *testing.T) {
	for _, outcome := range []string{"recovered", "renewal_failure", "completed", "async"} {
		t.Run(outcome, func(t *testing.T) {
			f := newBudgetFixture(t)
			f.configure(t, "key", f.key.ID, "35")
			_, execution, charge := reserveOwnedBudget(t, f, llm.APIFormatOpenAIResponse)
			require.NoError(t, f.service.MarkSent(f.ctx, execution.ID))
			switch outcome {
			case "recovered":
				f.db.BudgetCharge.UpdateOneID(charge.ID).SetOwnerExpiresAt(time.Now().Add(-time.Minute)).ExecX(f.ctx)
				require.NoError(t, NewBudgetService(f.db).RecoverAttempt(f.ctx, execution.ID))
			case "renewal_failure":
				f.db.BudgetCharge.Use(func(next ent.Mutator) ent.Mutator {
					return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
						if m, ok := mutation.(*ent.BudgetChargeMutation); ok {
							if _, set := m.OwnerExpiresAt(); set {
								return nil, fmt.Errorf("injected renewal failure")
							}
						}
						return next.Mutate(ctx, mutation)
					})
				})
			case "completed":
				require.NoError(t, f.service.EndAttempt(f.ctx, execution.ID))
			case "async":
				require.NoError(t, f.service.RecordAsyncTask(f.ctx, execution, "accepted"))
			}
			attempt := f.service.keepAttemptAlive(f.ctx, execution.ID, time.Millisecond)
			defer attempt.Stop()
			transport, cancel := attempt.Bind(f.ctx)
			defer cancel()
			select {
			case <-attempt.done:
			case <-time.After(3 * time.Second):
				t.Fatal("owner guard did not finish")
			}
			if outcome == "recovered" || outcome == "renewal_failure" {
				require.True(t, IsBudgetDenied(attempt.Err()))
				select {
				case <-transport.Done():
				case <-time.After(time.Second):
					t.Fatal("transport not canceled")
				}
			} else {
				require.NoError(t, attempt.Err())
				require.NoError(t, transport.Err())
			}
		})
	}
}

func TestBudgetOwnerRenewalAndRecoverySerialize(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%v", expired), func(t *testing.T) {
			f := newBudgetFixture(t)
			f.configure(t, "key", f.key.ID, "35")
			_, execution, charge := reserveOwnedBudget(t, f, llm.APIFormatOpenAIResponse)
			require.NoError(t, f.service.MarkSent(f.ctx, execution.ID))
			if expired {
				f.db.BudgetCharge.UpdateOneID(charge.ID).SetOwnerExpiresAt(time.Now().Add(-time.Minute)).ExecX(f.ctx)
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			var active bool
			var renewErr, recoverErr error
			go func() {
				defer wg.Done()
				defer func() {
					if value := recover(); value != nil {
						renewErr = fmt.Errorf("renew panic: %v", value)
					}
				}()
				<-start
				active, renewErr = f.service.renewAttemptOwner(f.ctx, execution.ID)
			}()
			go func() {
				defer wg.Done()
				defer func() {
					if value := recover(); value != nil {
						recoverErr = fmt.Errorf("recovery panic: %v", value)
					}
				}()
				<-start
				recoverErr = NewBudgetService(f.db).RecoverAttempt(f.ctx, execution.ID)
			}()
			close(start)
			wg.Wait()
			require.NoError(t, recoverErr)
			charge = f.db.BudgetCharge.GetX(f.ctx, charge.ID)
			if expired {
				require.Error(t, renewErr)
				require.False(t, active)
				require.NotNil(t, charge.ReservationReleasedAt)
			} else {
				require.NoError(t, renewErr)
				require.True(t, active)
				require.Nil(t, charge.ReservationReleasedAt)
			}
		})
	}
}

func TestBudgetOwnerStartupCleanupPreservesLongRunningRequests(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) {
			f := newBudgetFixture(t)
			f.configure(t, "key", f.key.ID, "35")
			req, execution, charge := reserveOwnedBudget(t, f, llm.APIFormatOpenAIResponse)
			require.NoError(t, f.service.MarkSent(f.ctx, execution.ID))
			if legacy {
				f.db.BudgetCharge.UpdateOneID(charge.ID).ClearOwnerToken().ClearOwnerExpiresAt().ExecX(f.ctx)
			}
			// CreatedAt is immutable in the API; use the fixture driver to model an
			// execution that started hours ago and is still renewing on another instance.
			var result sql.Result
			old := time.Now().Add(-2 * time.Hour)
			require.NoError(t, f.db.Driver().Exec(f.ctx, "UPDATE requests SET created_at = ? WHERE id = ?", []any{old, req.ID}, &result))
			require.NoError(t, f.db.Driver().Exec(f.ctx, "UPDATE request_executions SET created_at = ? WHERE id = ?", []any{old, execution.ID}, &result))
			service := &RequestService{AbstractService: &AbstractService{db: f.db}}
			require.NoError(t, service.ClearStaleProcessingOnStartup(f.ctx))
			require.Equal(t, request.StatusProcessing, f.db.Request.GetX(f.ctx, req.ID).Status)
			require.Equal(t, requestexecution.StatusProcessing, f.db.RequestExecution.GetX(f.ctx, execution.ID).Status)
			require.NoError(t, NewBudgetService(f.db).RecoverAttempt(f.ctx, execution.ID))
			require.Nil(t, f.db.BudgetCharge.GetX(f.ctx, charge.ID).ReservationReleasedAt)
		})
	}
}

func TestBudgetOwnerFinalizationChecksPrimaryAuthority(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "key", f.key.ID, "35")
	_, execution, charge := reserveOwnedBudget(t, f, llm.APIFormatOpenAIResponse)
	require.NoError(t, f.service.MarkSent(f.ctx, execution.ID))
	lost, err := NewBudgetService(f.db).EndOwnedAttempt(f.ctx, execution.ID)
	require.NoError(t, err)
	require.True(t, lost)
	require.Nil(t, f.db.BudgetCharge.GetX(f.ctx, charge.ID).ReservationReleasedAt, "a different instance cannot end a live attempt")
	f.db.BudgetCharge.UpdateOneID(charge.ID).SetOwnerExpiresAt(time.Now().Add(-time.Minute)).ExecX(f.ctx)
	for range 2 {
		lost, err = f.service.EndOwnedAttempt(f.ctx, execution.ID)
		require.NoError(t, err)
		require.True(t, lost, "finalization must catch expiration without waiting for a renewal tick")
	}
	charge = f.db.BudgetCharge.GetX(f.ctx, charge.ID)
	require.Equal(t, "", *charge.OwnerToken)
	require.NotNil(t, charge.ReservationReleasedAt)
	for _, account := range f.db.BudgetAccount.Query().AllX(f.ctx) {
		require.Zero(t, account.Reserved)
	}
}

func TestBudgetUpdateDispatchUnbilledPaths(t *testing.T) {
	f := newBudgetFixture(t)
	// 1. 无 APIKey / 无 Billing 快照的双执行并发与回撤：只要另一路已派发，撤销不得将请求级覆盖为 false。
	req := f.db.Request.Create().SetProjectID(f.key.ProjectID).SetModelID("gpt-4").
		SetStatus(request.StatusProcessing).SetRequestBody([]byte(`{}`)).SaveX(f.ctx)
	execA := f.db.RequestExecution.Create().SetProjectID(f.key.ProjectID).SetRequestID(req.ID).
		SetModelID("gpt-4").SetStatus(requestexecution.StatusProcessing).SetRequestBody([]byte(`{}`)).SaveX(f.ctx)
	execB := f.db.RequestExecution.Create().SetProjectID(f.key.ProjectID).SetRequestID(req.ID).
		SetModelID("gpt-4").SetStatus(requestexecution.StatusProcessing).SetRequestBody([]byte(`{}`)).SaveX(f.ctx)

	require.NoError(t, f.service.UpdateDispatch(f.ctx, req, execA, false, true))
	require.NoError(t, f.service.UpdateDispatch(f.ctx, req, execB, false, true))
	require.True(t, *f.db.Request.GetX(f.ctx, req.ID).BillingDispatched)

	require.NoError(t, f.service.UpdateDispatch(f.ctx, req, execA, false, false))
	require.False(t, f.db.RequestExecution.GetX(f.ctx, execA.ID).BillingDispatched)
	require.True(t, f.db.RequestExecution.GetX(f.ctx, execB.ID).BillingDispatched)
	require.True(t, *f.db.Request.GetX(f.ctx, req.ID).BillingDispatched, "另一路仍已派发时不得覆盖为 false")

	require.NoError(t, f.service.UpdateDispatch(f.ctx, req, execB, false, false))
	require.False(t, f.db.RequestExecution.GetX(f.ctx, execB.ID).BillingDispatched)
	require.False(t, *f.db.Request.GetX(f.ctx, req.ID).BillingDispatched)

	// 2. held=true 且无 Billing 快照时，BudgetCharge 状态与派发标记必须在单事务内同步迁移。
	f.configure(t, "key", f.key.ID, "35")
	heldReq, heldExec, charge := reserveOwnedBudget(t, f, llm.APIFormatOpenAIResponse)
	heldExec.CostSnapshot = nil
	require.NoError(t, f.service.UpdateDispatch(f.ctx, heldReq, heldExec, true, true))
	require.Equal(t, budgetcharge.StatusSent, f.db.BudgetCharge.GetX(f.ctx, charge.ID).Status)
	require.True(t, f.db.RequestExecution.GetX(f.ctx, heldExec.ID).BillingDispatched)
	require.True(t, *f.db.Request.GetX(f.ctx, heldReq.ID).BillingDispatched)

	require.NoError(t, f.service.UpdateDispatch(f.ctx, heldReq, heldExec, true, false))
	require.Equal(t, budgetcharge.StatusReleased, f.db.BudgetCharge.GetX(f.ctx, charge.ID).Status)
	require.False(t, f.db.RequestExecution.GetX(f.ctx, heldExec.ID).BillingDispatched)
	require.False(t, *f.db.Request.GetX(f.ctx, heldReq.ID).BillingDispatched)

	// 2b. 注入写请求失败，验证 held=true 且无 Billing 快照时 BudgetCharge 随同一事务回滚。
	rollbackReq, rollbackExec, rollbackCharge := reserveOwnedBudget(t, f, llm.APIFormatOpenAIResponse)
	rollbackExec.CostSnapshot = nil
	failNext := true
	f.db.Request.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if failNext && m.Op().Is(ent.OpUpdate) {
				failNext = false
				return nil, fmt.Errorf("injected request update failure")
			}
			return next.Mutate(ctx, m)
		})
	})
	require.ErrorContains(t, f.service.UpdateDispatch(f.ctx, rollbackReq, rollbackExec, true, true), "injected request update failure")
	require.Equal(t, budgetcharge.StatusPrepared, f.db.BudgetCharge.GetX(f.ctx, rollbackCharge.ID).Status)
	require.False(t, f.db.RequestExecution.GetX(f.ctx, rollbackExec.ID).BillingDispatched)
	require.Nil(t, f.db.Request.GetX(f.ctx, rollbackReq.ID).BillingDispatched)

	// 3. CR-14 反向保护：
	// 3a. 请求曾有前序尝试已派发，后续预占尝试在 StatusPrepared 失主恢复时不得覆盖为 false。
	retryReq := f.db.Request.Create().SetProjectID(f.key.ProjectID).SetAPIKeyID(f.key.ID).SetModelID("gpt-4").
		SetStatus(request.StatusProcessing).SetBillingDispatched(true).SetRequestBody([]byte(`{}`)).SaveX(f.ctx)
	f.db.RequestExecution.Create().SetProjectID(retryReq.ProjectID).SetRequestID(retryReq.ID).SetModelID("gpt-4").
		SetStatus(requestexecution.StatusFailed).SetBillingDispatched(true).SetRequestBody([]byte(`{}`)).SaveX(f.ctx)
	retryExec := f.db.RequestExecution.Create().SetProjectID(retryReq.ProjectID).SetRequestID(retryReq.ID).SetModelID("gpt-4").
		SetFormat(llm.APIFormatOpenAIResponse.String()).SetStatus(requestexecution.StatusProcessing).SetRequestBody([]byte(`{}`)).SaveX(f.ctx)
	require.NoError(t, f.service.Reserve(f.ctx, retryReq.ProjectID, f.key.ID, retryReq.ID, retryExec.ID, budgetAmount(t, "7"), nil))
	retryCharge := f.db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(retryExec.ID)).OnlyX(f.ctx)
	f.db.BudgetCharge.UpdateOneID(retryCharge.ID).SetOwnerExpiresAt(time.Now().Add(-time.Minute)).SetCheckAfter(time.Now().Add(-time.Minute)).ExecX(f.ctx)
	require.NoError(t, NewBudgetService(f.db).RecoverAttempt(f.ctx, retryExec.ID))
	recoveredRetry := f.db.Request.GetX(f.ctx, retryReq.ID)
	require.Equal(t, request.StatusFailed, recoveredRetry.Status)
	require.NotNil(t, recoveredRetry.BillingDispatched)
	require.True(t, *recoveredRetry.BillingDispatched, "前序已派发尝试存在时，恢复不得将请求改写为未派发")

	// 3b. 旧版升级场景：请求级为 NULL、前序执行为历史默认 false、末次预占失主恢复时，必须保守保留 NULL。
	legacyReq := f.db.Request.Create().SetProjectID(f.key.ProjectID).SetAPIKeyID(f.key.ID).SetModelID("gpt-4").
		SetStatus(request.StatusProcessing).SetRequestBody([]byte(`{}`)).SaveX(f.ctx)
	f.db.RequestExecution.Create().SetProjectID(legacyReq.ProjectID).SetRequestID(legacyReq.ID).SetModelID("gpt-4").
		SetStatus(requestexecution.StatusFailed).SetBillingDispatched(false).SetRequestBody([]byte(`{}`)).SaveX(f.ctx)
	legacyExec := f.db.RequestExecution.Create().SetProjectID(legacyReq.ProjectID).SetRequestID(legacyReq.ID).SetModelID("gpt-4").
		SetFormat(llm.APIFormatOpenAIResponse.String()).SetStatus(requestexecution.StatusProcessing).SetRequestBody([]byte(`{}`)).SaveX(f.ctx)
	require.NoError(t, f.service.Reserve(f.ctx, legacyReq.ProjectID, f.key.ID, legacyReq.ID, legacyExec.ID, budgetAmount(t, "7"), nil))
	legacyCharge := f.db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(legacyExec.ID)).OnlyX(f.ctx)
	f.db.BudgetCharge.UpdateOneID(legacyCharge.ID).SetOwnerExpiresAt(time.Now().Add(-time.Minute)).SetCheckAfter(time.Now().Add(-time.Minute)).ExecX(f.ctx)
	require.NoError(t, NewBudgetService(f.db).RecoverAttempt(f.ctx, legacyExec.ID))
	recoveredLegacy := f.db.Request.GetX(f.ctx, legacyReq.ID)
	require.Equal(t, request.StatusFailed, recoveredLegacy.Status)
	require.Nil(t, recoveredLegacy.BillingDispatched, "存在其他历史/未知前序执行时，恢复必须保守保留 NULL")
}
