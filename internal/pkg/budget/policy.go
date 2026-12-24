package budget

import (
	"fmt"
	"math"
	"time"
)

// Policy is persisted independently of routing profiles. The service assigns
// StartedAt once and does not change it when limits are disabled or re-enabled.
type Policy struct {
	// 仅分组使用。nil 表示未启用，零余额表示已用完。
	FixedBalance *Amount                `json:"fixedBalance,omitempty"`
	ResetHolds   []ResetHold            `json:"resetHolds,omitempty"`
	Rules        []Rule                 `json:"rules"`
	Timezone     string                 `json:"timezone"`
	ExpiresAt    *time.Time             `json:"expiresAt,omitempty"`
	StartedAt    time.Time              `json:"startedAt"`
	Clocks       map[Period]Clock       `json:"clocks"`
	Temporary    map[Period]WindowGrant `json:"temporary,omitempty"`
}

// WindowGrant increases only this window's spending capacity. Its deadline is
// fixed at grant time, including for a rolling window's first release.
type WindowGrant struct {
	Amount Amount    `json:"amount"`
	Until  time.Time `json:"until"`
}

func (p Policy) ActiveGrant(rule Rule, now time.Time) WindowGrant {
	g := p.Temporary[rule.Period]
	if rule.Limit > 0 && now.Before(g.Until) {
		return g
	}
	return WindowGrant{}
}

func (p Policy) Validate() error {
	if p.FixedBalance != nil && *p.FixedBalance < 0 {
		return fmt.Errorf("negative fixed balance")
	}
	if _, err := time.LoadLocation(p.Timezone); err != nil || p.Timezone == "" {
		return fmt.Errorf("invalid budget timezone")
	}
	seen := make(map[Period]bool, len(p.Rules))
	for _, rule := range p.Rules {
		if err := rule.Validate(); err != nil {
			return err
		}
		if seen[rule.Period] {
			return fmt.Errorf("duplicate budget period: %s", rule.Period)
		}
		seen[rule.Period] = true
	}
	return nil
}

func (p Policy) Expired(now time.Time) bool {
	return p.ExpiresAt != nil && !now.Before(*p.ExpiresAt)
}

type Usage struct {
	Settled               Amount
	Reserved              Amount
	FixedEligibleReserved Amount
}

// Available 返回有限额度扣除结算与暂占后的余额。无限额窗口没有可展示的余额。
func (u Usage) Available(limit Amount) Amount {
	if u.Settled >= limit || u.Reserved >= limit-u.Settled {
		return 0
	}
	return limit - u.Settled - u.Reserved
}

type Blocked struct {
	Scope     string
	Period    Period
	Reason    string
	Available Amount
}

// Cycle 是本版本可用于结算的最小周期余额。只有本版本可使用固定额度的
// 请求能按结算顺序分配这部分余额，其他请求的周期份额已扣除。
type Capacity struct {
	Cycle           Amount
	CurrentReserved Amount
	FixedReserved   Amount
	FixedAvailable  Amount
	Available       Amount
	Period          Period
}

func (p Policy) Capacity(now time.Time, usage map[Period]Usage) (Capacity, error) {
	var c Capacity
	var total, reserved, eligible Amount
	var capped bool
	for _, r := range p.Rules {
		u := usage[r.Period]
		if u.Settled < 0 || u.Reserved < 0 || u.FixedEligibleReserved < 0 || u.FixedEligibleReserved > u.Reserved {
			return c, fmt.Errorf("invalid budget accounting")
		}
		// 账户只预占一次，每个窗口都带有这同一笔预占。
		reserved = max(reserved, u.Reserved)
		eligible = max(eligible, u.FixedEligibleReserved)
		if r.Limit == 0 {
			continue
		}
		limit, err := r.Limit.Add(p.ActiveGrant(r, now).Amount)
		if err != nil {
			return c, err
		}
		if p.FixedBalance == nil {
			if available := u.Available(limit); c.Period == "" || available < c.Available {
				c.Period, c.Available = r.Period, available
			}
			continue
		}
		left := max(0, limit-u.Settled)
		if r.Period == Total {
			total, capped = u.Available(limit), true
		} else if c.Period == "" || left < c.Cycle {
			c.Period, c.Cycle = r.Period, left
		}
	}
	if p.FixedBalance == nil {
		return c, nil
	}
	var priorFixed Amount
	for _, hold := range p.ResetHolds {
		if hold.Reserved <= 0 || hold.Reserved > eligible || hold.Cycle < 0 || hold.Cycle > hold.Reserved {
			return c, fmt.Errorf("invalid budget reset reservation")
		}
		eligible -= hold.Reserved
		priorFixed += hold.Reserved - hold.Cycle
	}
	// 启用固定额度前受理的请求只能使用周期额度。手动重置前的请求沿用原分配。
	c.Cycle = max(0, c.Cycle-(reserved-eligible-priorFixed))
	c.CurrentReserved = eligible
	// 调低周期上限或临时加额到期后，已有预占可能超过两种余额之和。
	c.FixedReserved = min(*p.FixedBalance, priorFixed+max(0, eligible-c.Cycle))
	c.FixedAvailable = *p.FixedBalance - c.FixedReserved
	c.Available = max(0, c.Cycle-eligible)
	c.Available += min(c.FixedAvailable, math.MaxInt64-c.Available)
	if c.Period == "" || c.Cycle <= eligible {
		c.Period = "fixed_credit"
	}
	if capped && total < c.Available {
		c.Period, c.Available = Total, total
	}
	return c, nil
}

// Check evaluates a consistent snapshot supplied by a database transaction.
// It never allocates or releases reservations. Both checks and reservation
// writes must share that transaction; calling Check alone is not admission.
// A missing usage entry means the authoritative read confirmed zero usage,
// never that the query was skipped or failed. Read failures belong to the caller.
func Check(now time.Time, scope string, policy Policy, usage map[Period]Usage, estimate Amount) (*Blocked, error) {
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	if estimate < 0 {
		return nil, fmt.Errorf("negative estimate")
	}
	if policy.Expired(now) {
		return &Blocked{Scope: scope, Reason: "expired"}, nil
	}
	c, err := policy.Capacity(now, usage)
	if err != nil {
		return nil, err
	}
	if c.Period != "" && (c.Available == 0 || estimate > c.Available) {
		return &Blocked{Scope: scope, Period: c.Period, Reason: "insufficient_budget", Available: c.Available}, nil
	}
	return nil, nil
}

// Contains follows the bounds returned by Bounds. Reset versions must be
// matched separately, so simultaneous settlement/reset is ordered by the DB.
func (w Window) Contains(at time.Time) bool {
	if w.Empty {
		return false
	}
	if w.Start != nil {
		if at.Before(*w.Start) || (w.StartExclusive && at.Equal(*w.Start)) {
			return false
		}
	}
	if w.End != nil {
		if w.StartExclusive {
			return !at.After(*w.End)
		}
		return at.Before(*w.End)
	}
	return true
}
