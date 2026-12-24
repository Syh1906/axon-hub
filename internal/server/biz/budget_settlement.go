package biz

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetchange"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/pkg/budget"
)

// Settle commits a single actual cost, both constraint postings, counters and
// the usage log together. A nil cost remains unknown until evidence arrives;
// EndAttempt releases the independent temporary hold.
// handled=false means this attempt predates budget activation.
func (s *BudgetService) Settle(ctx context.Context, executionID int, cost *budget.Amount, saveLog func(context.Context, *ent.Client, *ent.UsageLog) (*ent.UsageLog, error)) (result *ent.UsageLog, handled bool, err error) {
	committed := false
	err = s.withCharge(ctx, executionID, func(ctx context.Context, db *ent.Client, charge *ent.BudgetCharge, accounts []*ent.BudgetAccount) error {
		committed = false
		handled = true
		if charge.UsageLogID != nil {
			var err error
			result, err = db.UsageLog.Get(ctx, *charge.UsageLogID)
			if err != nil && !ent.IsNotFound(err) {
				return err
			}
		}
		if charge.Status == budgetcharge.StatusSettled || charge.Status == budgetcharge.StatusReleased {
			return nil
		}
		if saveLog != nil {
			var err error
			result, err = saveLog(ctx, db, result)
			if err != nil {
				return err
			}
		}
		update := db.BudgetCharge.UpdateOneID(charge.ID)
		if result != nil {
			update.SetUsageLogID(result.ID)
		}
		if cost == nil {
			return update.SetStatus(budgetcharge.StatusUnknown).SetCheckAfter(time.Now().UTC().Add(time.Minute)).Exec(ctx)
		}
		if *cost < 0 {
			return fmt.Errorf("negative budget settlement")
		}
		now := time.Now().UTC()
		for _, account := range accounts {
			versions := charge.KeyVersions
			if account.ID != charge.KeyAccountID {
				versions = charge.GroupVersions
			}
			if versions[budget.Total] < 0 {
				continue
			}
			if charge.ReservationReleasedAt == nil {
				if err := releaseBudgetHold(account, charge, *cost); err != nil {
					return err
				}
			}
			// Rebuild before inserting the new posting, so every counter adds the
			// settlement exactly once even when several counters are absent.
			usage, err := budgetUsage(ctx, db, account, now)
			if err != nil {
				return err
			}
			state := &account.State
			if versions[budget.Total] >= 0 && !state.Policy.StartedAt.IsZero() {
				var fixed budget.Amount
				if balance := state.Policy.FixedBalance; charge.FixedEligible && balance != nil {
					cycle, err := settlementCycleBalance(ctx, db, account, charge, now, usage)
					if err != nil {
						return err
					}
					// 其他请求的预占限制新请求，实际扣费按结算时的余额计算。
					fixed = min(*balance, max(0, *cost-cycle))
					*balance -= fixed
				}
				if err := db.BudgetPosting.Create().SetProjectID(account.ProjectID).SetAccountID(account.ID).SetChargeID(charge.ID).
					SetAmount(int64(*cost)).SetFixedAmount(int64(fixed)).SetSettledAt(now).SetFiveHourVersion(versions[budget.FiveHour]).SetDailyVersion(versions[budget.Daily]).
					SetWeeklyVersion(versions[budget.Weekly]).SetMonthlyVersion(versions[budget.Monthly]).SetTotalVersion(versions[budget.Total]).Exec(ctx); err != nil {
					return err
				}
				for _, rule := range state.Policy.Rules {
					loc, err := budgetRuleLocation(rule, *state)
					if err != nil {
						return err
					}
					clock := state.Policy.Clocks[rule.Period]
					if versions[rule.Period] != clock.ResetVersion {
						continue
					}
					amount := *cost
					if rule.Period != budget.Total {
						amount -= fixed
					}
					clock = rule.StartFixedFiveHour(now, clock, amount)
					state.Policy.Clocks[rule.Period] = clock
					if rule.IsSliding(clock) {
						continue
					}
					window, err := rule.Bounds(now, clock, loc)
					if err != nil {
						return err
					}
					counter := state.Counters[rule.Period]
					if !sameBudgetTime(counter.Start, window.Start) || counter.ResetVersion != clock.ResetVersion {
						counter = budget.Counter{Start: window.Start, ResetVersion: clock.ResetVersion}
					}
					if int64(counter.Amount) > math.MaxInt64-int64(amount) {
						return fmt.Errorf("budget settlement overflow")
					}
					counter.Amount += amount
					state.Counters[rule.Period] = counter
				}
			}
			if err := db.BudgetAccount.UpdateOneID(account.ID).SetState(*state).SetReserved(account.Reserved).Exec(ctx); err != nil {
				return err
			}
		}
		if charge.ReservationReleasedAt == nil {
			update.SetReservationReleasedAt(now)
		}
		committed = true
		return update.SetActual(int64(*cost)).SetStatus(budgetcharge.StatusSettled).SetSettledAt(now).ClearOwnerExpiresAt().Exec(ctx)
	})
	if committed && err == nil {
		contexts.GetRequestClock(ctx).Settled(executionID)
	}
	return
}

// 手动重置后的迟到费用沿用原版本的规则和账本。预占可能已释放，也可能低于实耗。
// 只有跨版本结算需要读取重置记录，未重置的周期仍按最新用量计算。
func settlementCycleBalance(ctx context.Context, db *ent.Client, account *ent.BudgetAccount, charge *ent.BudgetCharge, now time.Time, usage map[budget.Period]budget.Usage) (budget.Amount, error) {
	p := account.State.Policy
	versions := charge.GroupVersions
	var terms []budgetUsageTerm
	var liveCycle bool
	if budget.CycleVersions(versions) != budget.CycleVersions(budgetVersions(account.State)) {
		changes, err := db.BudgetChange.Query().Where(
			budgetchange.ProjectIDEQ(account.ProjectID), budgetchange.AccountIDEQ(account.ID),
			budgetchange.OperationEQ(budgetchange.OperationReset), budgetchange.CreatedAtGTE(charge.CreatedAt),
		).Select(budgetchange.FieldBefore, budgetchange.FieldAfter, budgetchange.FieldCreatedAt).All(ctx)
		if err != nil {
			return 0, err
		}
		p.Rules = slices.Clone(p.Rules)
		for i, rule := range p.Rules {
			if rule.Period == budget.Total {
				continue
			}
			if versions[rule.Period] == p.Clocks[rule.Period].ResetVersion {
				liveCycle = liveCycle || rule.Limit > 0
				continue
			}
			p.Rules[i].Limit = 0
			term, err := priorBudgetTerm(changes, rule.Period, versions[rule.Period])
			if err != nil {
				return 0, err
			}
			if term.rule.Limit > 0 {
				terms = append(terms, term)
			}
		}
	}
	c, err := p.Capacity(now, usage)
	if err != nil {
		return 0, err
	}
	if len(terms) == 0 {
		return c.Cycle, nil
	}
	values, err := budgetPostingTotals(ctx, db, account, terms)
	if err != nil {
		return 0, err
	}
	// 重置后新受理的预占不能挤占已结束的周期。
	cycle := c.Cycle
	if !liveCycle {
		cycle = math.MaxInt64
	}
	ineligible := budget.Amount(account.Reserved) - account.State.FixedEligibleReserved
	for i, term := range terms {
		remaining := max(0, term.rule.Limit-budget.Amount(values[i]))
		cycle = min(cycle, max(0, remaining-ineligible))
	}
	return cycle, nil
}

func priorBudgetTerm(changes []*ent.BudgetChange, period budget.Period, version int64) (budgetUsageTerm, error) {
	for _, change := range changes {
		before := change.Before
		clock := before.Policy.Clocks[period]
		if clock.ResetVersion != version || change.After.Policy.Clocks[period].ResetVersion == version {
			continue
		}
		for _, rule := range before.Policy.Rules {
			if rule.Period != period {
				continue
			}
			loc, err := budgetRuleLocation(rule, before)
			if err != nil {
				return budgetUsageTerm{}, err
			}
			window, err := rule.Bounds(change.CreatedAt, clock, loc)
			if err != nil {
				return budgetUsageTerm{}, err
			}
			rule.Limit, err = rule.Limit.Add(before.Policy.ActiveGrant(rule, change.CreatedAt).Amount)
			if err != nil {
				return budgetUsageTerm{}, err
			}
			// 版本号已排除新周期。原版本的迟到入账也要计入，避免重复使用余额。
			if window.Empty {
				// 固定 5 小时尚未开始，不能计入上一个已结束周期的流水。
				window.Start = &change.CreatedAt
			}
			window.End = nil
			return budgetUsageTerm{rule, budgetPostingWindow(window, before.Policy.StartedAt), version}, nil
		}
	}
	return budgetUsageTerm{}, fmt.Errorf("missing budget reset for %s version %d", period, version)
}
