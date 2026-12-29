package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/apikeygroup"
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/ent/budgetchange"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/scopes"
)

// budgetOwnerWithUser checks project scoping and credential visibility rules
// before any accounting query obtains an internal system context.
func (s *APIKeyService) budgetOwnerWithUser(ctx context.Context, kind string, ownerID int, write bool) (int, context.Context, error) {
	ctx, actor, err := s.resolveAuthoritativeUser(ctx)
	if err != nil {
		return 0, ctx, err
	}
	if write {
		if err := authz.RequireScope(ctx, scopes.ScopeWriteAPIKeys); err != nil {
			return 0, ctx, xerrors.NewCodedErrorWithExtensions(
				xerrors.ErrCodeForbidden,
				err.Error(),
				map[string]any{"resource": "project_scope"},
			).WithCause(err)
		}
	}
	projectID, ctx, err := s.groupProjectWithUser(ctx, write)
	if err != nil {
		return 0, ctx, err
	}
	db := s.entFromContext(ctx)
	switch kind {
	case "key":
		key, qErr := db.APIKey.Query().
			Where(apikey.IDEQ(ownerID), apikey.ProjectIDEQ(projectID)).
			Select(apikey.FieldType, apikey.FieldUserID).
			Only(ctx)
		if qErr != nil {
			if ent.IsNotFound(qErr) {
				return 0, ctx, xerrors.NewCodedError(xerrors.ErrCodeNotFound, "API key not found or not accessible")
			}
			return 0, ctx, qErr
		}
		if write {
			if authErr := checkWritableAPIKey(actor, key, "modified"); authErr != nil {
				return 0, ctx, authErr
			}
		}
	case "group":
		if _, qErr := db.APIKeyGroup.Query().Where(apikeygroup.IDEQ(ownerID), apikeygroup.ProjectIDEQ(projectID)).Only(ctx); qErr != nil {
			if ent.IsNotFound(qErr) {
				return 0, ctx, xerrors.NewCodedError(xerrors.ErrCodeNotFound, "API key group not found or not accessible")
			}
			return 0, ctx, qErr
		}
	default:
		return 0, ctx, xerrors.InvalidInputError("invalid budget owner kind")
	}
	return projectID, ctx, nil
}

// verifyKeyLiveUnderBudgetLock closes the concurrent-delete window between
// initial budgetOwnerWithUser authorization and acquiring LockBudgetAccount.
func verifyKeyLiveUnderBudgetLock(ctx context.Context, db *ent.Client, projectID, keyID int, actor *ent.User) error {
	key, err := authz.RunAsHost(ctx, db, "budget-key-live-check", func(hostCtx context.Context) (*ent.APIKey, error) {
		return db.APIKey.Query().
			Where(apikey.IDEQ(keyID), apikey.ProjectIDEQ(projectID), apikey.DeletedAtEQ(0)).
			Select(apikey.FieldType, apikey.FieldUserID).
			Only(hostCtx)
	})
	if err != nil {
		if ent.IsNotFound(err) {
			return xerrors.NewCodedError(xerrors.ErrCodeNotFound, "API key no longer exists; reload before saving")
		}
		return err
	}
	return checkWritableAPIKey(actor, key, "modified")
}

func (s *APIKeyService) Budget(ctx context.Context, kind string, ownerID int) (*BudgetView, error) {
	projectID, ctx, err := s.budgetOwnerWithUser(ctx, kind, ownerID, false)
	if err != nil {
		return nil, err
	}
	return NewBudgetService(s.entFromContext(ctx)).View(ctx, projectID, kind, ownerID, s.SystemService.TimeLocation(ctx).String())
}

// View is used only after explicit management or self-usage authorization.
// It computes a display snapshot without creating accounts or changing versions.
func (s *BudgetService) View(ctx context.Context, projectID int, kind string, ownerID int, defaultTimezone string) (*BudgetView, error) {
	return readBudgetSnapshot(ctx, s.db, func(ctx context.Context, db *ent.Client) (*BudgetView, error) {
		return authz.RunAsHost(ctx, db, "budget-view", func(ctx context.Context) (*BudgetView, error) {
			account, err := db.BudgetAccount.Query().Where(budgetaccount.ProjectIDEQ(projectID), budgetaccount.OwnerKindEQ(budgetaccount.OwnerKind(kind)), budgetaccount.OwnerIDEQ(ownerID)).Only(ctx)
			if ent.IsNotFound(err) {
				state := budget.NewState()
				state.Policy.Rules = initialBudgetRules()
				account = &ent.BudgetAccount{ProjectID: projectID, OwnerKind: budgetaccount.OwnerKind(kind), OwnerID: ownerID, State: state}
			} else if err != nil {
				return nil, err
			}
			if account.Revision == 0 {
				account.State.Policy.Timezone = defaultTimezone
			}
			return buildBudgetView(ctx, db, account, time.Now().UTC())
		})
	})
}

func cloneBudgetState(state budget.State) (budget.State, error) {
	data, err := json.Marshal(state)
	if err != nil {
		return budget.State{}, err
	}
	var result budget.State
	err = json.Unmarshal(data, &result)
	return result, err
}

func validateBudgetRules(input BudgetSettingsInput) ([]budget.Rule, error) {
	rules := make([]budget.Rule, 0, len(input.Rules))
	for _, r := range input.Rules {
		if r == nil {
			return nil, xerrors.InvalidInputError("missing budget rule")
		}
		amount, err := budget.ParseAmount(r.Limit)
		if err != nil {
			return nil, xerrors.InvalidInputError(err.Error()).WithCause(err)
		}
		rules = append(rules, budget.Rule{Period: r.Period, Mode: r.Mode, Limit: amount, Minute: r.Minute, Timezone: input.Timezone})
	}
	if len(rules) != len(budget.Periods) {
		return nil, xerrors.InvalidInputError("all five budget rules are required")
	}
	if err := (budget.Policy{Rules: rules, Timezone: input.Timezone}).Validate(); err != nil {
		return nil, xerrors.InvalidInputError(err.Error()).WithCause(err)
	}
	if input.OperationID == "" || len(input.OperationID) > 64 {
		return nil, xerrors.InvalidInputError("invalid budget operation identifier")
	}
	return rules, nil
}

func existingBudgetChange(ctx context.Context, db *ent.Client, account *ent.BudgetAccount, id string, operation budgetchange.Operation) (bool, error) {
	change, err := db.BudgetChange.Query().Where(budgetchange.ProjectIDEQ(account.ProjectID), budgetchange.OperationIDEQ(id)).Only(ctx)
	if ent.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if change.AccountID != account.ID || change.Operation != operation {
		return false, xerrors.ConflictError("budget operation identifier was already used")
	}
	return true, nil
}

func (s *APIKeyService) SaveBudget(ctx context.Context, kind string, ownerID int, input BudgetSettingsInput) (view *BudgetView, err error) {
	projectID, ctx, err := s.budgetOwnerWithUser(ctx, kind, ownerID, true)
	if err != nil {
		return nil, err
	}
	actor, _ := contexts.GetUser(ctx)
	rules, err := validateBudgetRules(input)
	if err != nil {
		return nil, err
	}
	service := NewBudgetService(s.db)
	err = service.transaction(ctx, func(ctx context.Context, db *ent.Client) error {
		account, err := LockBudgetAccount(ctx, db, projectID, budgetaccount.OwnerKind(kind), ownerID)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		replayed, err := existingBudgetChange(ctx, db, account, input.OperationID, budgetchange.OperationConfigure)
		if err != nil {
			return err
		}
		if replayed {
			view, err = buildBudgetView(ctx, db, account, now)
			return err
		}
		if kind == "key" {
			if err := verifyKeyLiveUnderBudgetLock(ctx, db, projectID, ownerID, actor); err != nil {
				return err
			}
		}
		if account.Revision != int64(input.Revision) {
			return xerrors.ConflictError("budget settings changed; reload before saving")
		}
		if err = advanceBudget(account, now); err != nil {
			return err
		}
		before, err := cloneBudgetState(account.State)
		if err != nil {
			return err
		}
		state := &account.State
		if len(state.Policy.Rules) == 0 {
			state.Policy.Rules = initialBudgetRules()
		}
		wasStarted := !state.Policy.StartedAt.IsZero()
		if input.unlimited != nil {
			if kind != "key" {
				return fmt.Errorf("unlimited mode requires a key update")
			}
			state.Unlimited = *input.unlimited
		}
		if input.fixedCredit != nil {
			if kind != "group" {
				return fmt.Errorf("fixed credit requires a group update")
			}
			current, err := buildBudgetView(ctx, db, account, now)
			if err != nil {
				return err
			}
			state.Policy.FixedBalance, err = input.fixedCredit.resolve(current)
			if err != nil {
				return err
			}
		}
		restore := map[budget.Period]bool{}
		for _, rule := range input.Rules {
			restore[rule.Period] = rule.RestoreCalendar
		}
		for _, desired := range rules {
			for i, current := range state.Policy.Rules {
				if current.Period != desired.Period {
					continue
				}
				if desired.Limit == 0 {
					delete(state.Policy.Temporary, desired.Period)
				} else if _, err := desired.Limit.Add(state.Policy.ActiveGrant(current, now).Amount); err != nil {
					return err
				}
				oldZone := current.Timezone
				if oldZone == "" {
					oldZone = state.Policy.Timezone
					current.Timezone = oldZone
				}
				clock := state.Policy.Clocks[current.Period]
				previous, queued := state.Pending[current.Period]
				restoreSliding := desired.Mode == budget.Rolling && clock.RecurringStart != nil && (restore[desired.Period] || previous.RestoreSliding)
				keepPending := queued && previous.Rule.Mode == desired.Mode && previous.Rule.Minute == desired.Minute && previous.Rule.Timezone == desired.Timezone
				restoreSchedule := restore[desired.Period] && (clock.Anchor != nil || clock.RecurringStart != nil)
				scheduleChanged := current.Mode != desired.Mode || current.Minute != desired.Minute || oldZone != desired.Timezone || restoreSchedule
				if keepPending {
					previous.Rule = desired
					previous.RestoreSliding = restoreSliding
					state.Pending[current.Period] = previous
					current.Limit = desired.Limit
					state.Policy.Rules[i] = current
					continue
				}
				if scheduleChanged && wasStarted && desired.Period != budget.Total {
					loc, err := budgetRuleLocation(current, *state)
					if err != nil {
						return err
					}
					window, err := current.Bounds(now, clock, loc)
					if err != nil {
						return err
					}
					at := now
					if current.IsSliding(clock) {
						at = now.Add(current.Duration())
					} else if window.End != nil {
						at = *window.End
					}
					if at.After(now) {
						state.Pending[current.Period] = budget.PendingRule{Rule: desired, At: at, RestoreSliding: restoreSliding}
						current.Limit = desired.Limit
						state.Policy.Rules[i] = current
						continue
					}
				}
				state.Policy.Rules[i] = desired
				delete(state.Pending, desired.Period)
			}
		}
		state.Policy.Timezone = input.Timezone
		state.Policy.ExpiresAt = input.ExpiresAt
		if !wasStarted && state.HasLimits() {
			state.Policy.StartedAt = now
		}
		account.Revision++
		if err = db.BudgetAccount.UpdateOneID(account.ID).SetState(*state).SetRevision(account.Revision).Exec(ctx); err != nil {
			return err
		}
		if err = db.BudgetChange.Create().SetProjectID(projectID).SetAccountID(account.ID).SetActorID(actor.ID).SetOperationID(input.OperationID).SetOperation(budgetchange.OperationConfigure).SetBefore(before).SetAfter(*state).Exec(ctx); err != nil {
			return err
		}
		view, err = buildBudgetView(ctx, db, account, now)
		return err
	})
	return
}

type BudgetResetOption struct {
	Period         budget.Period      `json:"period"`
	Action         budget.ResetAction `json:"action"`
	KeepTemporary  bool               `json:"keepTemporary"`
	Mode           budget.Mode        `json:"mode"`
	ExpectedEnd    *time.Time         `json:"expectedEnd,omitempty"`
	TemporaryUntil *time.Time         `json:"temporaryUntil,omitempty"`
}

type BudgetResetInput struct {
	Options     []*BudgetResetOption `json:"options,omitempty"`
	Periods     []budget.Period      `json:"periods"`
	ResetCycle  bool                 `json:"resetCycle"`
	Revision    int                  `json:"revision"`
	OperationID string               `json:"operationId"`
}

func (s *APIKeyService) ResetBudget(ctx context.Context, kind string, ownerID int, input BudgetResetInput) (view *BudgetView, err error) {
	projectID, ctx, err := s.budgetOwnerWithUser(ctx, kind, ownerID, true)
	if err != nil {
		return nil, err
	}
	actor, _ := contexts.GetUser(ctx)
	if len(input.Periods) == 0 || input.OperationID == "" || len(input.OperationID) > 64 {
		return nil, xerrors.InvalidInputError("select budget periods and an operation identifier")
	}
	defaultTimezone := s.SystemService.TimeLocation(ctx).String()
	service := NewBudgetService(s.db)
	err = service.transaction(ctx, func(ctx context.Context, db *ent.Client) error {
		account, err := LockBudgetAccount(ctx, db, projectID, budgetaccount.OwnerKind(kind), ownerID)
		if err != nil {
			return err
		}
		if account.Revision == 0 {
			account.State.Policy.Timezone = defaultTimezone
		}
		now := time.Now().UTC()
		replayed, err := existingBudgetChange(ctx, db, account, input.OperationID, budgetchange.OperationReset)
		if err != nil {
			return err
		}
		if replayed {
			view, err = buildBudgetView(ctx, db, account, now)
			return err
		}
		if kind == "key" {
			if err := verifyKeyLiveUnderBudgetLock(ctx, db, projectID, ownerID, actor); err != nil {
				return err
			}
		}
		if account.Revision != int64(input.Revision) {
			return xerrors.ConflictError("budget settings changed; reload the reset preview")
		}
		if err = advanceBudget(account, now); err != nil {
			return err
		}
		before, err := cloneBudgetState(account.State)
		if err != nil {
			return err
		}
		state := &account.State
		if err := resetBudgetWithHolds(ctx, db, account, input, now, nil); err != nil {
			return err
		}
		account.Revision++
		if err = db.BudgetAccount.UpdateOneID(account.ID).SetState(*state).SetRevision(account.Revision).Exec(ctx); err != nil {
			return err
		}
		if err = db.BudgetChange.Create().SetProjectID(projectID).SetAccountID(account.ID).SetActorID(actor.ID).SetOperationID(input.OperationID).SetOperation(budgetchange.OperationReset).SetCreatedAt(now).SetBefore(before).SetAfter(*state).Exec(ctx); err != nil {
			return err
		}
		view, err = buildBudgetView(ctx, db, account, now)
		return err
	})
	return
}

func (o *BudgetResetOption) validate(rule budget.Rule, clock budget.Clock, grant budget.WindowGrant, now time.Time, loc *time.Location) error {
	if o == nil || o.Period != rule.Period {
		return xerrors.InvalidInputError("budget reset option does not match selected period")
	}
	var end, until *time.Time
	if !rule.IsSliding(clock) {
		current, err := rule.Bounds(now, clock, loc)
		if err != nil {
			return err
		}
		end = current.End
	}
	if grant.Amount > 0 {
		until = &grant.Until
	}
	if rule.Mode != o.Mode || !sameBudgetTime(end, o.ExpectedEnd) || !sameBudgetTime(until, o.TemporaryUntil) || (o.KeepTemporary && until == nil) {
		return xerrors.ConflictError("budget window changed; reload the reset preview")
	}
	return nil
}

func resetBudgetWithHolds(ctx context.Context, db *ent.Client, account *ent.BudgetAccount, input BudgetResetInput, now time.Time, usage map[budget.Period]budget.Usage) error {
	state := &account.State
	if state.Policy.FixedBalance != nil && state.FixedEligibleReserved > 0 && (len(input.Periods) != 1 || input.Periods[0] != budget.Total) {
		if usage == nil {
			var err error
			usage, err = budgetUsage(ctx, db, account, now)
			if err != nil {
				return err
			}
		}
		if err := preserveResetHolds(state, usage, now); err != nil {
			return err
		}
	}
	return applyBudgetReset(account, input, now)
}

func applyBudgetReset(account *ent.BudgetAccount, input BudgetResetInput, now time.Time) error {
	if len(input.Periods) == 0 {
		return xerrors.InvalidInputError("select budget periods")
	}
	if input.Options != nil && (input.ResetCycle || len(input.Options) != len(input.Periods)) {
		return xerrors.InvalidInputError("expected one reset option per period without resetCycle")
	}
	state := &account.State
	rules := make(map[budget.Period]budget.Rule, len(state.Policy.Rules))
	for _, rule := range state.Policy.Rules {
		rules[rule.Period] = rule
	}
	for i, period := range input.Periods {
		rule, ok := rules[period]
		if !ok {
			return xerrors.InvalidInputError("unknown or duplicate reset period")
		}
		delete(rules, period)
		loc, err := budgetRuleLocation(rule, *state)
		if err != nil {
			return err
		}
		clock := state.Policy.Clocks[period]
		reschedule := input.ResetCycle && rule.CanRestartCycle()
		keepGrant := false
		if input.Options == nil {
			// 已发布的客户端只传一个开关，仍只重启选中的固定周期。
			clock, err = rule.Reset(now, clock, loc, reschedule)
		} else {
			option := input.Options[i]
			if err := option.validate(rule, clock, state.Policy.ActiveGrant(rule, now), now, loc); err != nil {
				return err
			}
			keepGrant = option.KeepTemporary
			reschedule = option.Action != budget.ClearUsage
			clock, err = rule.ResetWithAction(now, clock, loc, option.Action)
			if err != nil {
				return xerrors.InvalidInputError(err.Error())
			}
		}
		if err != nil {
			return err
		}
		window, err := rule.Bounds(now, clock, loc)
		if err != nil {
			return err
		}
		state.Policy.Clocks[period] = clock
		state.Counters[period] = budget.Counter{Start: window.Start, ResetVersion: clock.ResetVersion}
		if !keepGrant {
			delete(state.Policy.Temporary, period)
		}
		if pending, ok := state.Pending[period]; ok && reschedule && window.End != nil {
			pending.At = *window.End
			state.Pending[period] = pending
		}
	}
	return nil
}

func (s *APIKeyService) PreviewBudgetReset(ctx context.Context, kind string, ownerID int, input BudgetResetInput) (*BudgetView, error) {
	projectID, ctx, err := s.budgetOwnerWithUser(ctx, kind, ownerID, true)
	if err != nil {
		return nil, err
	}
	defaultTimezone := s.SystemService.TimeLocation(ctx).String()
	return readBudgetSnapshot(ctx, s.entFromContext(ctx), func(ctx context.Context, db *ent.Client) (*BudgetView, error) {
		return authz.RunAsHost(ctx, db, "budget-reset-preview", func(ctx context.Context) (*BudgetView, error) {
			account, err := db.BudgetAccount.Query().Where(budgetaccount.ProjectIDEQ(projectID), budgetaccount.OwnerKindEQ(budgetaccount.OwnerKind(kind)), budgetaccount.OwnerIDEQ(ownerID)).Only(ctx)
			if err != nil {
				return nil, err
			}
			if account.Revision != int64(input.Revision) {
				return nil, xerrors.ConflictError("budget settings changed; reload the reset preview")
			}
			if account.Revision == 0 {
				account.State.Policy.Timezone = defaultTimezone
			}
			return previewBudgetReset(ctx, db, account, input, time.Now().UTC())
		})
	})
}

func previewBudgetReset(ctx context.Context, db *ent.Client, account *ent.BudgetAccount, input BudgetResetInput, now time.Time) (*BudgetView, error) {
	// 同一笔请求可能在弹层打开后暂占或结算。前后金额共用一次账本读取，只清零选中周期的已用金额。
	usage, err := budgetUsage(ctx, db, account, now)
	if err != nil {
		return nil, err
	}
	before, err := buildBudgetViewWithUsage(ctx, db, account, now, usage, false)
	if err != nil {
		return nil, err
	}
	if err := resetBudgetWithHolds(ctx, db, account, input, now, usage); err != nil {
		return nil, err
	}
	for _, period := range input.Periods {
		u := usage[period]
		u.Settled = 0
		usage[period] = u
	}
	after, err := buildBudgetViewWithUsage(ctx, db, account, now, usage, true)
	if err != nil {
		return nil, err
	}
	after.BeforeReset = before.Windows
	return after, nil
}
