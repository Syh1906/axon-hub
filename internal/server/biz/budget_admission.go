package biz

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/apikeygroup"
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/samber/lo"
)

// BudgetDenied distinguishes a global restriction from a candidate quote that
// is too large. Only the latter may try another already authorized candidate.
type BudgetDenied struct {
	Scope         string
	Period        budget.Period
	Reason        string
	CandidateOnly bool
	estimate      budget.Amount
	minimum       budget.Amount
	available     budget.Amount
	reserved      budget.Amount
}

func (e *BudgetDenied) Error() string {
	message := fmt.Sprintf("%s budget: %s (%s)", e.Scope, e.Reason, e.Period)
	if e.Reason == "budget_in_use" {
		return fmt.Sprintf("%s, waiting for other requests to settle (%s reserved)", message, e.reserved)
	}
	if e.Reason == "insufficient_budget" {
		if e.CandidateOnly {
			if e.minimum > 0 && e.minimum < e.estimate {
				return fmt.Sprintf("%s, estimated cost %s exceeds available budget %s (%s reserved, minimum required %s)", message, e.estimate, e.available, e.reserved, e.minimum)
			}
			return fmt.Sprintf("%s, estimated cost %s exceeds available budget %s (%s reserved)", message, e.estimate, e.available, e.reserved)
		}
		if e.reserved > 0 {
			return fmt.Sprintf("%s, no budget currently available (%s reserved)", message, e.reserved)
		}
	}
	return message
}
func (e *BudgetDenied) Unwrap() error {
	status := http.StatusTooManyRequests
	if e.Reason == "expired" {
		status = http.StatusForbidden
		if e.Scope == "key" {
			status = http.StatusUnauthorized
		}
	}
	if e.Reason == "accounting_unavailable" || e.Reason == "pricing_unavailable" {
		status = http.StatusServiceUnavailable
	}
	return &httpclient.Error{StatusCode: status, Status: http.StatusText(status), Body: fmt.Appendf(nil, `{"error":{"type":"budget_error","code":%q,"message":%q}}`, e.Reason, e.Error())}
}
func IsBudgetDenied(err error) bool { var e *BudgetDenied; return errors.As(err, &e) }

func (s *BudgetService) Reserve(ctx context.Context, projectID, keyID, requestID, executionID int, estimate budget.Amount, quoteErr error) error {
	_, err := s.ReserveAttempt(ctx, projectID, keyID, requestID, executionID, estimate, quoteErr)
	return err
}

var ErrBillingGroupChanged = errors.New("key group changed during pricing")

// ReserveAttempt reports whether the committed admission owns a real charge.
func (s *BudgetService) ReserveAttempt(ctx context.Context, projectID, keyID, requestID, executionID int, estimate budget.Amount, quoteErr error, prices ...*objects.RequestCostSnapshot) (bool, error) {
	return s.ReserveQuotedAttempt(ctx, projectID, keyID, requestID, executionID, BudgetQuote{estimate: estimate, minimum: estimate}, quoteErr, prices...)
}

// ReserveQuotedAttempt 在同一笔事务内确定两个账户共用的预占金额并登记请求。
func (s *BudgetService) ReserveQuotedAttempt(ctx context.Context, projectID, keyID, requestID, executionID int, quote BudgetQuote, quoteErr error, prices ...*objects.RequestCostSnapshot) (bool, error) {
	// 只等待其他请求的暂占，事务外退避，每次重新锁定并读取密钥和分组。
	until := time.Now().Add(2 * time.Second)
	for delay := 50 * time.Millisecond; ; delay = min(2*delay, 400*time.Millisecond) {
		held, err := s.reserveQuotedAttempt(ctx, projectID, keyID, requestID, executionID, quote, quoteErr, prices...)
		var denied *BudgetDenied
		if !errors.As(err, &denied) || denied.Reason != "budget_in_use" || ent.TxFromContext(ctx) != nil || !time.Now().Before(until) {
			return held, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(min(delay, time.Until(until))):
		}
	}
}

func (s *BudgetService) reserveQuotedAttempt(ctx context.Context, projectID, keyID, requestID, executionID int, quote BudgetQuote, quoteErr error, prices ...*objects.RequestCostSnapshot) (bool, error) {
	var held bool
	err := s.transaction(ctx, func(ctx context.Context, db *ent.Client) error {
		held = false
		keyAccount, err := LockBudgetAccount(ctx, db, projectID, budgetaccount.OwnerKindKey, keyID)
		if err != nil {
			return err
		}
		key, err := db.APIKey.Query().Where(apikey.IDEQ(keyID), apikey.ProjectIDEQ(projectID), apikey.StatusEQ(apikey.StatusEnabled)).Only(ctx)
		if err != nil {
			return err
		}
		existing, err := db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(executionID)).Only(ctx)
		if err == nil {
			if existing.KeyID != keyID || existing.ProjectID != projectID || existing.RequestID != requestID {
				return fmt.Errorf("budget execution identity mismatch")
			}
			if existing.Status != budgetcharge.StatusPrepared {
				return fmt.Errorf("budget execution already dispatched")
			}
			held = true
			return s.checkAttemptOwner(ctx, db, existing)
		}
		if !ent.IsNotFound(err) {
			return err
		}
		groupID := key.GroupRef
		// Retries retain the first dispatched attempt's historical group.
		first, err := db.BudgetCharge.Query().Where(budgetcharge.ProjectIDEQ(projectID), budgetcharge.RequestIDEQ(requestID), budgetcharge.StatusIn(budgetcharge.StatusSent, budgetcharge.StatusUnknown, budgetcharge.StatusSettled)).Order(ent.Asc(budgetcharge.FieldID)).First(ctx)
		if err == nil {
			groupID = first.GroupID
		} else if !ent.IsNotFound(err) {
			return err
		}
		historicalGroup := first != nil
		var billing *objects.ExecutionBilling
		if len(prices) > 0 && prices[0] != nil {
			billing = prices[0].Billing
		}
		if billing != nil {
			saved, err := db.Request.Query().Where(request.IDEQ(requestID), request.ProjectIDEQ(projectID)).Select(request.FieldBillingGroupRef).Only(ctx)
			if err != nil {
				return err
			}
			if saved.BillingGroupRef != nil {
				groupID = lo.EmptyableToPtr(*saved.BillingGroupRef)
				historicalGroup = true
			}
			if lo.FromPtr(billing.GroupID) != lo.FromPtr(groupID) {
				return ErrBillingGroupChanged
			}
		}
		var groupAccount *ent.BudgetAccount
		if groupID != nil {
			groupAccount, err = LockBudgetAccount(ctx, db, projectID, budgetaccount.OwnerKindGroup, *groupID)
			if err != nil {
				return err
			}
			if !historicalGroup {
				if _, err = db.APIKeyGroup.Query().Where(apikeygroup.IDEQ(*groupID), apikeygroup.ProjectIDEQ(projectID)).Only(ctx); err != nil {
					return err
				}
			}
		}
		now := time.Now().UTC()
		accounts := []*ent.BudgetAccount{keyAccount}
		if groupAccount != nil {
			accounts = append(accounts, groupAccount)
		}

		if keyAccount.State.Unlimited {
			// 不限额只豁免金额。请求日志和计费归属仍由派发流程保存。
			for _, account := range accounts {
				if account.State.Policy.Expired(now) {
					return &BudgetDenied{Scope: string(account.OwnerKind), Reason: "expired"}
				}
			}
			return nil
		}
		active, estimate, err := checkBudgetAccounts(ctx, db, accounts, quote, quoteErr, now)
		if err != nil {
			return err
		}
		if !active {
			return nil
		}
		if estimate < 0 {
			return fmt.Errorf("negative budget reservation")
		}
		for _, account := range accounts {
			if account.State.Policy.StartedAt.IsZero() {
				continue
			}
			if err := adjustBudgetHold(account, estimate, account.State.Policy.FixedBalance != nil); err != nil {
				return err
			}
			if err := db.BudgetAccount.UpdateOneID(account.ID).SetState(account.State).SetReserved(account.Reserved).Exec(ctx); err != nil {
				return err
			}
		}
		groupVersions := map[budget.Period]int64{}
		leaseNow, err := budgetDatabaseTime(ctx, db)
		if err != nil {
			return err
		}
		create := db.BudgetCharge.Create().SetProjectID(projectID).SetExecutionID(executionID).SetRequestID(requestID).SetKeyID(keyID).
			SetKeyAccountID(keyAccount.ID).SetEstimate(int64(estimate)).SetKeyVersions(chargeVersions(keyAccount.State)).SetCheckAfter(now.Add(time.Minute)).
			SetOwnerToken(s.ownerToken).SetOwnerExpiresAt(leaseNow.Add(budgetOwnerTTL))
		if groupAccount != nil {
			create.SetGroupID(groupAccount.OwnerID).SetGroupAccountID(groupAccount.ID).
				SetFixedEligible(groupAccount.State.Policy.FixedBalance != nil)
			groupVersions = chargeVersions(groupAccount.State)
		}
		held = true
		return create.SetGroupVersions(groupVersions).Exec(ctx)
	})
	return held && err == nil, err
}

// Check every global restriction before any quote-specific denial.
func checkBudgetAccounts(ctx context.Context, db *ent.Client, accounts []*ent.BudgetAccount, quote BudgetQuote, quoteErr error, now time.Time) (bool, budget.Amount, error) {
	active := false
	var busy *BudgetDenied
	estimate := quote.estimate
	usages := make(map[int]map[budget.Period]budget.Usage, len(accounts))
	// Check all global constraints before classifying a quote-specific rejection.
	for _, account := range accounts {
		usage, err := budgetUsage(ctx, db, account, now)
		if err != nil {
			return false, 0, err
		}
		usages[account.ID] = usage
		active = active || !account.State.Policy.StartedAt.IsZero()
		blocked, err := budget.Check(now, string(account.OwnerKind), account.State.Policy, usage, 0)
		if err != nil {
			return false, 0, err
		}
		if blocked != nil {
			if quote.inflight && account.Reserved > 0 && blocked.Reason == "insufficient_budget" {
				busy = &BudgetDenied{Scope: blocked.Scope, Period: blocked.Period, Reason: "budget_in_use", reserved: budget.Amount(account.Reserved)}
				continue
			}
			return false, 0, &BudgetDenied{Scope: blocked.Scope, Period: blocked.Period, Reason: blocked.Reason, reserved: budget.Amount(account.Reserved)}
		}
	}
	for _, account := range accounts {
		if quoteErr != nil && account.State.HasLimits() {
			return false, 0, &BudgetDenied{Scope: string(account.OwnerKind), Reason: "pricing_unavailable", CandidateOnly: true}
		}
		blocked, err := budget.Check(now, string(account.OwnerKind), account.State.Policy, usages[account.ID], estimate)
		if err != nil {
			return false, 0, err
		}
		if blocked == nil {
			continue
		}
		if quote.inflight {
			// 无其他在途占用时，上面的正余额校验通过即可承担用量浮动。
			// 仍登记完整预估，不允许另一个请求重复使用同一份余额。
			if account.Reserved > 0 {
				busy = &BudgetDenied{Scope: blocked.Scope, Period: blocked.Period, Reason: "budget_in_use", reserved: budget.Amount(account.Reserved)}
				continue
			}
			if blocked.Available >= quote.minimum {
				continue
			}
		}
		return false, 0, &BudgetDenied{
			Scope: blocked.Scope, Period: blocked.Period, Reason: blocked.Reason, CandidateOnly: true,
			estimate: quote.estimate, minimum: quote.minimum, available: blocked.Available, reserved: budget.Amount(account.Reserved),
		}
	}
	if busy != nil {
		return false, 0, busy
	}
	return active, estimate, nil
}

// 账户已加锁。两项预占必须随同一笔请求一起增减，结算和取消都只释放一次。
func adjustBudgetHold(account *ent.BudgetAccount, delta budget.Amount, fixedEligible bool) error {
	if delta > 0 && account.Reserved > math.MaxInt64-int64(delta) {
		return fmt.Errorf("budget reservation overflow")
	}
	reserved := account.Reserved + int64(delta)
	eligible := account.State.FixedEligibleReserved
	if fixedEligible && account.OwnerKind == budgetaccount.OwnerKindGroup {
		eligible += delta
	}
	if eligible < 0 || int64(eligible) > reserved {
		return fmt.Errorf("inconsistent budget reservation")
	}
	account.Reserved = reserved
	account.State.FixedEligibleReserved = eligible
	return nil
}

func chargeVersions(state budget.State) map[budget.Period]int64 {
	versions := budgetVersions(state)
	if state.Policy.StartedAt.IsZero() {
		for period := range versions {
			versions[period] = -1
		}
	}
	return versions
}

// ResizeUnwrittenAttempt admits the final body of an unsent WS continuation
// against the same accounts and charge. Settlement/release uses the new hold.
func (s *BudgetService) ResizeUnwrittenAttempt(ctx context.Context, executionID int, estimate budget.Amount, quoteErr error) error {
	return s.ResizeQuotedAttempt(ctx, executionID, BudgetQuote{estimate: estimate, minimum: estimate}, quoteErr)
}

// ResizeQuotedAttempt 用恢复后的完整请求重新计算同一笔尚未发送的预占。
func (s *BudgetService) ResizeQuotedAttempt(ctx context.Context, executionID int, quote BudgetQuote, quoteErr error) error {
	return s.withCharge(ctx, executionID, func(ctx context.Context, db *ent.Client, charge *ent.BudgetCharge, accounts []*ent.BudgetAccount) error {
		if charge.Status != budgetcharge.StatusSent || charge.ReservationReleasedAt != nil || quote.estimate < 0 {
			return fmt.Errorf("budget attempt cannot be resized")
		}
		if err := s.checkAttemptOwner(ctx, db, charge); err != nil {
			return err
		}
		// Remove only this charge's existing hold from the in-memory snapshot.
		// The database keeps it until all accounts have admitted the new quote.
		var held []*ent.BudgetAccount
		for _, account := range accounts {
			versions := charge.KeyVersions
			if account.ID != charge.KeyAccountID {
				versions = charge.GroupVersions
				if charge.FixedEligible != (account.State.Policy.FixedBalance != nil) {
					return &BudgetDenied{Scope: string(account.OwnerKind), Reason: "accounting_unavailable"}
				}
			}
			if !maps.Equal(versions, chargeVersions(account.State)) {
				// Settlement is bound to these versions. A concurrent reset
				// must not apply a fresh admission to an obsolete period.
				return &BudgetDenied{Scope: string(account.OwnerKind), Reason: "accounting_unavailable"}
			}
			if versions[budget.Total] < 0 {
				continue
			}
			if err := adjustBudgetHold(account, -budget.Amount(charge.Estimate), charge.FixedEligible); err != nil {
				return err
			}
			held = append(held, account)
		}
		_, estimate, err := checkBudgetAccounts(ctx, db, accounts, quote, quoteErr, time.Now().UTC())
		if err != nil {
			return err
		}
		for _, account := range held {
			if err := adjustBudgetHold(account, estimate, charge.FixedEligible); err != nil {
				return err
			}
			if err := db.BudgetAccount.UpdateOneID(account.ID).SetState(account.State).SetReserved(account.Reserved).Exec(ctx); err != nil {
				return err
			}
		}
		// Estimate stays immutable to ordinary callers. This locked, owned
		// charge can be corrected only while the transport proves no frame was sent.
		return db.BudgetCharge.UpdateOneID(charge.ID).Where(budgetcharge.StatusEQ(budgetcharge.StatusSent)).Modify(func(u *sql.UpdateBuilder) {
			u.Set(budgetcharge.FieldEstimate, int64(estimate))
		}).Exec(ctx)
	})
}

// ReleaseUnwrittenAttempt uses a transport-confirmed pre-write failure to
// release a marked-sent hold. It cannot release a settled or revoked charge.
func (s *BudgetService) ReleaseUnwrittenAttempt(ctx context.Context, executionID int) error {
	return s.withCharge(ctx, executionID, func(ctx context.Context, db *ent.Client, charge *ent.BudgetCharge, accounts []*ent.BudgetAccount) error {
		if charge.Status != budgetcharge.StatusSent || charge.ReservationReleasedAt != nil {
			return fmt.Errorf("budget attempt is no longer pending transport")
		}
		if err := s.checkAttemptOwner(ctx, db, charge); err != nil {
			return err
		}
		return finishBudgetAttempt(ctx, db, charge, accounts, true)
	})
}

// MarkBudgetSent runs immediately before invoking the transport, not at queue
// admission. A failure here prevents sending; an uncertain commit retains funds.
func (s *BudgetService) MarkSent(ctx context.Context, executionID int) error {
	return s.withCharge(ctx, executionID, func(ctx context.Context, db *ent.Client, charge *ent.BudgetCharge, _ []*ent.BudgetAccount) error {
		if charge.Status != budgetcharge.StatusPrepared {
			return fmt.Errorf("budget attempt is no longer prepared")
		}
		if err := s.checkAttemptOwner(ctx, db, charge); err != nil {
			return err
		}
		return db.BudgetCharge.UpdateOneID(charge.ID).SetStatus(budgetcharge.StatusSent).Exec(ctx)
	})
}

// EndAttempt closes a synchronous attempt's temporary hold. Sent attempts keep
// an unknown cost for reconciliation; releasing their hold does not declare them
// free or prevent a later settlement. Accepted async tasks keep their hold.
func (s *BudgetService) EndAttempt(ctx context.Context, executionID int) error {
	return s.withCharge(ctx, executionID, endBudgetAttempt)
}

func endBudgetAttempt(ctx context.Context, db *ent.Client, charge *ent.BudgetCharge, accounts []*ent.BudgetAccount) error {
	return finishBudgetAttempt(ctx, db, charge, accounts, charge.Status == budgetcharge.StatusPrepared)
}

func finishBudgetAttempt(ctx context.Context, db *ent.Client, charge *ent.BudgetCharge, accounts []*ent.BudgetAccount, unsent bool) error {
	if charge.Status == budgetcharge.StatusSettled || charge.Status == budgetcharge.StatusReleased {
		return nil
	}
	update := db.BudgetCharge.UpdateOneID(charge.ID).ClearOwnerExpiresAt()
	if unsent {
		update.SetStatus(budgetcharge.StatusReleased)
	} else {
		update.SetStatus(budgetcharge.StatusUnknown).SetCheckAfter(time.Now().UTC().Add(time.Minute))
		pending, err := budgetAsyncStillPending(ctx, db, charge)
		if err != nil {
			return err
		}
		if pending {
			return update.Exec(ctx)
		}
	}
	if charge.ReservationReleasedAt != nil {
		return update.Exec(ctx)
	}
	for _, account := range accounts {
		versions := charge.KeyVersions
		if account.ID != charge.KeyAccountID {
			versions = charge.GroupVersions
		}
		if versions[budget.Total] < 0 {
			continue
		}
		if err := releaseBudgetHold(account, charge, 0); err != nil {
			return err
		}
		release := db.BudgetAccount.UpdateOneID(account.ID).SetReserved(account.Reserved)
		if charge.FixedEligible && account.OwnerKind == budgetaccount.OwnerKindGroup {
			release.SetState(account.State)
		}
		if err := release.Exec(ctx); err != nil {
			return err
		}
	}
	return update.SetReservationReleasedAt(time.Now().UTC()).Exec(ctx)
}

func budgetAsyncStillPending(ctx context.Context, db *ent.Client, charge *ent.BudgetCharge) (bool, error) {
	if charge.AsyncTask != nil {
		return !charge.AsyncTask.Finished(), nil
	}
	execution, err := db.RequestExecution.Query().Where(requestexecution.IDEQ(charge.ExecutionID)).
		Select(requestexecution.FieldFormat, requestexecution.FieldResponseStatusCode).Only(ctx)
	if ent.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if execution.Format != llm.APIFormatOpenAIVideo.String() && execution.Format != llm.APIFormatSeedanceVideo.String() {
		return false, nil
	}
	// A successful video submission may precede a failed task-ID persistence.
	// Without a definite HTTP rejection, recovery must check the task first.
	return execution.ResponseStatusCode == nil || !llm.VideoCreateRejected(*execution.ResponseStatusCode), nil
}

func (s *BudgetService) withCharge(ctx context.Context, executionID int, fn func(context.Context, *ent.Client, *ent.BudgetCharge, []*ent.BudgetAccount) error) error {
	// Read only immutable attribution here. All authoritative mutable reads happen
	// again after locks in a new transaction; this lookup grants no spending.
	var identity *ent.BudgetCharge
	err := s.transaction(ctx, func(ctx context.Context, db *ent.Client) error {
		var err error
		identity, err = db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(executionID)).Only(ctx)
		return err
	})
	if ent.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(ctx context.Context, db *ent.Client) error {
		key, err := lockBudgetAccountID(ctx, db, identity.KeyAccountID)
		if err != nil {
			return err
		}
		accounts := []*ent.BudgetAccount{key}
		if identity.GroupAccountID != nil {
			group, err := lockBudgetAccountID(ctx, db, *identity.GroupAccountID)
			if err != nil {
				return err
			}
			accounts = append(accounts, group)
		}
		charge, err := db.BudgetCharge.Get(ctx, identity.ID)
		if err != nil {
			return err
		}
		return fn(ctx, db, charge, accounts)
	})
}
