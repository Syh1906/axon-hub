package biz

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/pkg/budget"
)

var fixedCreditAmount = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,8})?$`)

func parseFixedCreditAmount(value string) (budget.Amount, error) {
	if !fixedCreditAmount.MatchString(value) {
		return 0, fmt.Errorf("invalid fixed credit change")
	}
	return budget.ParseAmount(value)
}

func preserveResetHolds(state *budget.State, usage map[budget.Period]budget.Usage, now time.Time) error {
	c, err := state.Policy.Capacity(now, usage)
	if err != nil {
		return err
	}
	if c.CurrentReserved > 0 {
		state.Policy.ResetHolds = append(state.Policy.ResetHolds, budget.ResetHold{
			Versions: budget.CycleVersions(budgetVersions(*state)),
			Reserved: c.CurrentReserved,
			Cycle:    min(c.CurrentReserved, c.Cycle),
		})
	}
	return nil
}

// 取消时费用为零，同一版本的其他请求仍可使用尚未消费的周期份额。
func releaseBudgetHold(account *ent.BudgetAccount, charge *ent.BudgetCharge, cost budget.Amount) error {
	estimate := budget.Amount(charge.Estimate)
	if err := adjustBudgetHold(account, -estimate, charge.FixedEligible); err != nil {
		return err
	}
	if !charge.FixedEligible || account.OwnerKind != budgetaccount.OwnerKindGroup {
		return nil
	}
	p := &account.State.Policy
	versions := budget.CycleVersions(charge.GroupVersions)
	for i := range p.ResetHolds {
		h := &p.ResetHolds[i]
		if h.Versions != versions {
			continue
		}
		if estimate > h.Reserved {
			return fmt.Errorf("inconsistent budget reset reservation")
		}
		h.Reserved -= estimate
		h.Cycle = min(h.Reserved, max(0, h.Cycle-cost))
		if h.Reserved == 0 {
			p.ResetHolds = slices.Delete(p.ResetHolds, i, i+1)
		}
		break
	}
	return nil
}

// 预览和提交使用同一算法。结算不会递增配置版本，提交时还需在锁内核对可用余额。
func (in *FixedCreditInput) resolve(view *BudgetView) (*budget.Amount, error) {
	var available, held budget.Amount
	var err error
	if view.FixedAvailable != nil {
		available, err = budget.ParseAmount(*view.FixedAvailable)
		if err != nil {
			return nil, err
		}
		held, err = budget.ParseAmount(*view.FixedReserved)
		if err != nil {
			return nil, err
		}
	}
	expected, err := parseFixedCreditAmount(in.ExpectedAvailable)
	if err != nil {
		return nil, err
	}
	if expected != available {
		return nil, fmt.Errorf("fixed balance changed; reload before saving")
	}
	if in.Disable {
		if view.FixedAvailable == nil || in.Delta != nil || in.Balance != nil || available != 0 || held != 0 {
			return nil, fmt.Errorf("fixed balance must be empty to disable")
		}
		return nil, nil
	}
	if (in.Delta == nil) == (in.Balance == nil) {
		return nil, fmt.Errorf("specify either a fixed balance or a change")
	}
	if in.Balance != nil {
		available, err = parseFixedCreditAmount(*in.Balance)
	} else {
		magnitude, subtract := strings.CutPrefix(*in.Delta, "-")
		if !subtract {
			magnitude = strings.TrimPrefix(magnitude, "+")
		}
		value, parseErr := parseFixedCreditAmount(magnitude)
		if parseErr != nil {
			return nil, parseErr
		}
		if value == 0 {
			return nil, fmt.Errorf("invalid fixed credit change")
		}
		if subtract {
			if value > available {
				return nil, fmt.Errorf("fixed balance cannot be negative")
			}
			available -= value
		} else {
			available, err = available.Add(value)
		}
	}
	if err != nil {
		return nil, err
	}
	balance, err := available.Add(held)
	if err != nil {
		return nil, err
	}
	return &balance, nil
}
