package biz

import (
	"context"
	"fmt"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/samber/lo"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
)

// UpdateDispatch records the first provider handoff, or retracts this execution's
// handoff when the transport positively identifies a pre-write failure.
func (s *BudgetService) UpdateDispatch(ctx context.Context, req *ent.Request, exec *ent.RequestExecution, held, sent bool) error {
	billing := exec.CostSnapshot
	hasBilling := billing != nil && billing.Billing != nil
	record := func(ctx context.Context, db *ent.Client) error {
		if !hasBilling {
			return syncUnbilledDispatch(ctx, db, req, exec, sent)
		}
		if sent {
			saved, err := db.Request.Query().Where(request.IDEQ(req.ID), request.ProjectIDEQ(req.ProjectID), request.APIKeyIDEQ(req.APIKeyID)).Select(request.FieldBillingGroupRef).Only(ctx)
			if err != nil {
				return err
			}
			group := saved.BillingGroupRef
			if group == nil {
				key, err := db.APIKey.Query().Where(apikey.IDEQ(req.APIKeyID), apikey.ProjectIDEQ(req.ProjectID)).Select(apikey.FieldGroupRef).Only(ctx)
				if err != nil {
					return err
				}
				group = key.GroupRef
			}
			if lo.FromPtr(group) != lo.FromPtr(billing.Billing.GroupID) {
				return ErrBillingGroupChanged
			}
			upd := db.Request.UpdateOneID(req.ID).SetBillingDispatched(true)
			if saved.BillingGroupRef == nil {
				upd = upd.SetBillingGroupRef(lo.FromPtr(group))
			}
			if err := upd.Exec(ctx); err != nil {
				return err
			}
		}
		err := db.RequestExecution.UpdateOneID(exec.ID).Where(requestexecution.RequestIDEQ(req.ID), requestexecution.ProjectIDEQ(req.ProjectID), requestexecution.BillingDispatchedEQ(!sent)).SetBillingDispatched(sent).Exec(ctx)
		if err != nil || sent {
			return err
		}
		return retractRequestDispatch(ctx, db, req.ID, req.ProjectID, true)
	}
	if !held {
		return s.transaction(ctx, func(ctx context.Context, db *ent.Client) error {
			if hasBilling {
				if _, err := LockBudgetAccount(ctx, db, req.ProjectID, budgetaccount.OwnerKindKey, req.APIKeyID); err != nil {
					return err
				}
			} else if db.Driver().Dialect() != dialect.SQLite {
				// 无计费快照路径不持有预算账户锁，PG/MySQL 在 READ COMMITTED 下先锁请求行，
				// 避免竞速执行的并发撤销覆盖另一路已提交的派发证据。
				if _, err := db.Request.Query().Where(request.IDEQ(req.ID), request.ProjectIDEQ(req.ProjectID)).
					Select(request.FieldID).Modify(func(q *entsql.Selector) { q.ForUpdate() }).Only(ctx); err != nil {
					return err
				}
			}
			return record(ctx, db)
		})
	}
	// Commit the dispatch/group decision and charge transition under the same account lock.
	observed := false
	err := s.withCharge(ctx, exec.ID, func(ctx context.Context, db *ent.Client, c *ent.BudgetCharge, accounts []*ent.BudgetAccount) error {
		observed = true
		if c.KeyID != req.APIKeyID || c.RequestID != req.ID || c.ProjectID != req.ProjectID {
			return fmt.Errorf("budget dispatch identity mismatch")
		}
		if err := s.checkAttemptOwner(ctx, db, c); err != nil {
			return err
		}
		if sent {
			if c.Status != budgetcharge.StatusPrepared {
				return fmt.Errorf("budget attempt is no longer prepared")
			}
			if err := db.BudgetCharge.UpdateOneID(c.ID).SetStatus(budgetcharge.StatusSent).Exec(ctx); err != nil {
				return err
			}
		} else {
			if c.Status != budgetcharge.StatusSent || c.ReservationReleasedAt != nil {
				return fmt.Errorf("budget attempt is no longer pending transport")
			}
			if err := finishBudgetAttempt(ctx, db, c, accounts, true); err != nil {
				return err
			}
		}
		return record(ctx, db)
	})
	if err == nil && !observed {
		return fmt.Errorf("missing reserved budget charge")
	}
	return err
}

func syncUnbilledDispatch(ctx context.Context, db *ent.Client, req *ent.Request, exec *ent.RequestExecution, sent bool) error {
	// 首条写语句在 SQLite 上立即获取写锁，与 PG/MySQL 的请求行锁保持同等串行化保证。
	if err := db.RequestExecution.Update().
		Where(requestexecution.IDEQ(exec.ID), requestexecution.RequestIDEQ(req.ID), requestexecution.ProjectIDEQ(req.ProjectID)).
		SetBillingDispatched(sent).Exec(ctx); err != nil {
		return err
	}
	if sent {
		return db.Request.Update().Where(request.IDEQ(req.ID), request.ProjectIDEQ(req.ProjectID)).SetBillingDispatched(true).Exec(ctx)
	}
	return retractRequestDispatch(ctx, db, req.ID, req.ProjectID, false)
}

func retractRequestDispatch(ctx context.Context, db *ent.Client, reqID, projectID int, clearGroup bool) error {
	other, err := db.RequestExecution.Query().Where(requestexecution.RequestIDEQ(reqID), requestexecution.BillingDispatchedEQ(true)).Exist(ctx)
	if err != nil || other {
		return err
	}
	upd := db.Request.Update().
		Where(
			request.IDEQ(reqID),
			request.ProjectIDEQ(projectID),
			request.Not(request.HasExecutionsWith(requestexecution.BillingDispatchedEQ(true))),
		).
		SetBillingDispatched(false)
	if clearGroup {
		upd = upd.ClearBillingGroupRef()
	}
	return upd.Exec(ctx)
}
