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
	available     budget.Amount
	reserved      budget.Amount
}

func (e *BudgetDenied) Error() string {
	message := fmt.Sprintf("%s budget: %s (%s)", e.Scope, e.Reason, e.Period)
	if e.Reason == "insufficient_budget" {
		if e.CandidateOnly {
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

// ErrBudgetNeedsHistoryQuote asks for a full continuation quote only for an active account.
var ErrBillingGroupChanged = errors.New("key group changed during pricing")

var ErrBudgetNeedsHistoryQuote = errors.New("active budget requires complete continuation estimate")

// ReserveAttempt reports whether the committed admission owns a real charge.
func (s *BudgetService) ReserveAttempt(ctx context.Context, projectID, keyID, requestID, executionID int, estimate budget.Amount, quoteErr error, prices ...*objects.RequestCostSnapshot) (bool, error) {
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

		active, err := checkBudgetAccounts(ctx, db, accounts, estimate, quoteErr, now)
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
			if account.Reserved > math.MaxInt64-int64(estimate) {
				return fmt.Errorf("budget reservation overflow")
			}
			if err := db.BudgetAccount.UpdateOneID(account.ID).SetState(account.State).AddReserved(int64(estimate)).Exec(ctx); err != nil {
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
			create.SetGroupID(groupAccount.OwnerID).SetGroupAccountID(groupAccount.ID)
			groupVersions = chargeVersions(groupAccount.State)
		}
		held = true
		return create.SetGroupVersions(groupVersions).Exec(ctx)
	})
	return held && err == nil, err
}

// Check every global restriction before any quote-specific denial.
func checkBudgetAccounts(ctx context.Context, db *ent.Client, accounts []*ent.BudgetAccount, estimate budget.Amount, quoteErr error, now time.Time) (bool, error) {
	active := false
	usages := make(map[int]map[budget.Period]budget.Usage, len(accounts))
	// Check all global constraints before classifying a quote-specific rejection.
	for _, account := range accounts {
		usage, err := budgetUsage(ctx, db, account, now)
		if err != nil {
			return false, err
		}
		usages[account.ID] = usage
		active = active || !account.State.Policy.StartedAt.IsZero()
		blocked, err := budget.Check(now, string(account.OwnerKind), account.State.Policy, usage, 0)
		if err != nil {
			return false, err
		}
		if blocked != nil {
			return false, &BudgetDenied{Scope: blocked.Scope, Period: blocked.Period, Reason: blocked.Reason, reserved: usage[blocked.Period].Reserved}
		}
	}
	for _, account := range accounts {
		if errors.Is(quoteErr, ErrBudgetNeedsHistoryQuote) && !account.State.Policy.StartedAt.IsZero() {
			return false, ErrBudgetNeedsHistoryQuote
		}
		if quoteErr != nil && account.State.HasLimits() {
			return false, &BudgetDenied{Scope: string(account.OwnerKind), Reason: "pricing_unavailable", CandidateOnly: true}
		}
		blocked, err := budget.Check(now, string(account.OwnerKind), account.State.Policy, usages[account.ID], estimate)
		if err != nil {
			return false, err
		}
		if blocked != nil {
			return false, &BudgetDenied{
				Scope: blocked.Scope, Period: blocked.Period, Reason: blocked.Reason, CandidateOnly: true,
				estimate: estimate, available: blocked.Available, reserved: usages[account.ID][blocked.Period].Reserved,
			}
		}
	}
	return active, nil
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
	return s.withCharge(ctx, executionID, func(ctx context.Context, db *ent.Client, charge *ent.BudgetCharge, accounts []*ent.BudgetAccount) error {
		if charge.Status != budgetcharge.StatusSent || charge.ReservationReleasedAt != nil || estimate < 0 {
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
			}
			if !maps.Equal(versions, chargeVersions(account.State)) {
				// Settlement is bound to these versions. A concurrent reset
				// must not apply a fresh admission to an obsolete period.
				return &BudgetDenied{Scope: string(account.OwnerKind), Reason: "accounting_unavailable"}
			}
			if versions[budget.Total] < 0 {
				continue
			}
			if account.Reserved < charge.Estimate {
				return fmt.Errorf("inconsistent budget reservation")
			}
			account.Reserved -= charge.Estimate
			held = append(held, account)
		}
		if _, err := checkBudgetAccounts(ctx, db, accounts, estimate, quoteErr, time.Now().UTC()); err != nil {
			return err
		}
		for _, account := range held {
			if account.Reserved > math.MaxInt64-int64(estimate) {
				return fmt.Errorf("budget reservation overflow")
			}
			if err := db.BudgetAccount.UpdateOneID(account.ID).SetState(account.State).SetReserved(account.Reserved + int64(estimate)).Exec(ctx); err != nil {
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
		if account.Reserved < charge.Estimate {
			return fmt.Errorf("inconsistent budget reservation")
		}
		if err := db.BudgetAccount.UpdateOneID(account.ID).AddReserved(-charge.Estimate).Exec(ctx); err != nil {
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
