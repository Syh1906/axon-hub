package biz

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/stretchr/testify/require"
)

type budgetFixture struct {
	ctx     context.Context
	db      *ent.Client
	admin   *APIKeyService
	service *BudgetService
	key     *ent.APIKey
	group   *ent.APIKeyGroup
}

func newBudgetFixture(t *testing.T) budgetFixture {
	t.Helper()
	s, db := setupTestAPIKeyService(t, xcache.Config{Mode: xcache.ModeMemory})
	t.Cleanup(func() { s.Stop(); require.NoError(t, db.Close()) })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	user := db.User.Create().SetEmail("budget@example.test").SetPassword("fixture").SetIsOwner(true).SaveX(ctx)
	project := db.Project.Create().SetName("budget-project").SaveX(ctx)
	ctx = contexts.WithProjectID(contexts.WithUser(ctx, user), project.ID)
	group := db.APIKeyGroup.Create().SetProjectID(project.ID).SetName("shared").SaveX(ctx)
	key := db.APIKey.Create().SetProjectID(project.ID).SetUserID(user.ID).SetName("budget-key").SetKey("fixture").SetGroupRef(group.ID).SaveX(ctx)
	return budgetFixture{ctx, db, s, NewBudgetService(db), key, group}
}

func (f budgetFixture) configure(t *testing.T, kind string, id int, limit string) *BudgetView {
	t.Helper()
	view, err := f.admin.Budget(f.ctx, kind, id)
	require.NoError(t, err)
	rules := make([]*BudgetRuleInput, 0, 5)
	for _, r := range initialBudgetRules() {
		rules = append(rules, &BudgetRuleInput{Period: r.Period, Mode: r.Mode, Limit: limit})
	}
	view, err = f.admin.SaveBudget(f.ctx, kind, id, BudgetSettingsInput{Rules: rules, Timezone: "Asia/Shanghai", Revision: view.Revision, OperationID: uuid.NewString()})
	require.NoError(t, err)
	for _, window := range view.Windows {
		require.Equal(t, "Asia/Shanghai", window.Timezone)
	}
	return view
}

func budgetAmount(t *testing.T, value string) budget.Amount {
	t.Helper()
	a, err := budget.ParseAmount(value)
	require.NoError(t, err)
	return a
}

func TestGroupWindowGrant(t *testing.T) {
	for _, mode := range []budget.Mode{budget.Fixed, budget.Rolling} {
		t.Run(string(mode), func(t *testing.T) {
			f := newBudgetFixture(t)
			rules := []*BudgetRuleInput{}
			for _, r := range initialBudgetRules() {
				input := &BudgetRuleInput{Period: r.Period, Mode: r.Mode, Limit: "0"}
				if r.Period == budget.Weekly {
					input.Mode, input.Limit = mode, "150"
				}
				rules = append(rules, input)
			}
			view, err := f.admin.SaveBudget(f.ctx, "group", f.group.ID, BudgetSettingsInput{Rules: rules, Timezone: "Asia/Singapore", OperationID: uuid.NewString()})
			require.NoError(t, err)
			weekly := func(v *BudgetView) *BudgetWindowView {
				for _, w := range v.Windows {
					if w.Period == budget.Weekly {
						return w
					}
				}
				t.Fatal("missing weekly window")
				return nil
			}
			load := func() *BudgetView {
				v, err := f.admin.Budget(f.ctx, "group", f.group.ID)
				require.NoError(t, err)
				return v
			}
			post := func(id int, value string) {
				cost := budgetAmount(t, value)
				require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, id, id, cost, nil))
				require.NoError(t, f.service.MarkSent(f.ctx, id))
				_, handled, err := f.service.Settle(f.ctx, id, &cost, nil)
				require.NoError(t, err)
				require.True(t, handled)
			}
			if mode == budget.Rolling {
				require.Nil(t, weekly(view).NextReleaseAt)
				// Only the older charge should leave at the first release.
				account := f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindGroup)).OnlyX(f.ctx)
				account.State.Policy.StartedAt = time.Now().UTC().Add(-8 * 24 * time.Hour)
				f.db.BudgetAccount.UpdateOneID(account.ID).SetState(account.State).ExecX(f.ctx)
				f.db.BudgetPosting.Create().SetAccountID(account.ID).SetProjectID(f.key.ProjectID).SetChargeID(99).
					SetAmount(int64(budgetAmount(t, "20"))).SetSettledAt(time.Now().UTC().Add(-7*24*time.Hour + time.Hour)).
					SetFiveHourVersion(0).SetDailyVersion(0).SetWeeklyVersion(0).SetMonthlyVersion(0).SetTotalVersion(0).SaveX(f.ctx)
				post(2, "130")
			} else {
				post(1, "100")
				post(2, "50")
			}
			until := weekly(load()).WindowEnd
			if mode == budget.Rolling {
				until = weekly(load()).NextReleaseAt
			}
			require.NotNil(t, until)
			require.Equal(t, "0.00000000", weekly(load()).Available)
			beforeGrant, err := f.admin.groupBudgetViews(f.ctx, f.key.ProjectID, []int{f.group.ID}, time.Now().UTC())
			require.NoError(t, err)
			require.Equal(t, "0.00000000", weekly(beforeGrant[f.group.ID]).Available)
			require.Error(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 3, 3, budgetAmount(t, "1"), nil))
			grant := &GroupWindowGrantInput{Period: budget.Weekly, Amount: "100", Until: *until, Revision: view.Revision}
			row := &KeyManagementRow{RowID: "week", Action: "grantGroupWindow", TargetID: &f.group.ID, Revision: &f.group.Revision, Grant: grant}
			id := uuid.NewString()
			apply := func(op string) *KeyManagementResult {
				rows, err := f.admin.ApplyKeyManagement(f.ctx, nil, op, []*KeyManagementRow{row})
				require.NoError(t, err)
				return rows[0]
			}
			result := apply(id)
			require.True(t, result.Success, result.Error)
			require.True(t, apply(id).Success)
			w := weekly(load())
			require.Equal(t, "150.00000000", w.Limit)
			require.Equal(t, "100.00000000", w.Available)
			require.Equal(t, "100.00000000", w.TemporaryAmount)
			empty, err := f.admin.ManagedKeyGroups(f.ctx, "", "exhausted", 0, 20, false)
			require.NoError(t, err)
			require.Empty(t, empty.Items)
			require.NotNil(t, empty.NextGrantExpiry, "an excluded group can become exhausted at expiry")
			require.True(t, until.Equal(*empty.NextGrantExpiry))
			post(3, "40")
			require.Equal(t, "60.00000000", weekly(load()).Available)
			err = f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 4, 4, budgetAmount(t, "61"), nil)
			require.ErrorContains(t, err, "estimated cost 61.00000000 exceeds available budget 60.00000000")
			summary, err := f.admin.groupBudgetViews(f.ctx, f.key.ProjectID, []int{f.group.ID}, time.Now().UTC())
			require.NoError(t, err)
			require.Equal(t, w.Limit, weekly(summary[f.group.ID]).Limit)
			require.Equal(t, "60.00000000", weekly(summary[f.group.ID]).Available)
			account := f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindGroup)).OnlyX(f.ctx)
			v, err := buildBudgetView(f.ctx, f.db, account, *until)
			require.NoError(t, err)
			require.Nil(t, weekly(v).TemporaryUntil)
			want := "150.00000000"
			if mode == budget.Rolling {
				want = "0.00000000" // Only 20 releases; 130 + 40 remain against the base limit of 150.
			}
			require.Equal(t, want, weekly(v).Available)
			usage, err := budgetUsage(f.ctx, f.db, account, *until)
			require.NoError(t, err)
			blocked, err := budget.Check(*until, "group", account.State.Policy, usage, budgetAmount(t, want)+1)
			require.NoError(t, err)
			require.NotNil(t, blocked, "new requests may not use expired capacity")
			require.Equal(t, budget.Weekly, blocked.Period)
			grant.Revision = load().Revision
			grant.Until = until.Add(time.Second)
			require.False(t, apply(uuid.NewString()).Success)
			require.Equal(t, "60.00000000", weekly(load()).Available)
		})
	}
}

func TestGrantBeforeScheduledRuleChange(t *testing.T) {
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	switchAt, release := now.Add(24*time.Hour), now.Add(48*time.Hour)
	w := &BudgetWindowView{Period: budget.Weekly, Mode: budget.Rolling, Limit: "150", TemporaryAmount: "0",
		NextReleaseAt: &release, PendingAt: &switchAt}
	view := &BudgetView{ServerTime: now, Windows: []*BudgetWindowView{w}}
	input := GroupWindowGrantInput{Period: budget.Weekly, Amount: "100", Until: release}
	_, err := input.resolve(view)
	require.EqualError(t, err, "budget schedule changes before the grant deadline")
	w.PendingAt = &release // A switch at the same instant does not shorten a grant.
	grant, err := input.resolve(view)
	require.NoError(t, err)
	require.Equal(t, release, grant.Until)
}

func TestBudgetAtomicAdmissionAndIdempotentSettlement(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "key", f.key.ID, "10")
	f.configure(t, "group", f.group.ID, "5")
	estimate := budgetAmount(t, "3")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, estimate, nil))
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, estimate, nil))
	err := f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 2, 2, estimate, nil)
	var denied *BudgetDenied
	require.ErrorAs(t, err, &denied)
	require.Equal(t, "group", denied.Scope)
	require.True(t, denied.CandidateOnly)
	require.ErrorContains(t, err, "estimated cost 3.00000000 exceeds available budget 2.00000000")
	require.ErrorContains(t, err, "3.00000000 reserved")
	require.Equal(t, 1, f.db.BudgetCharge.Query().CountX(f.ctx))
	for _, a := range f.db.BudgetAccount.Query().AllX(f.ctx) {
		require.Equal(t, int64(estimate), a.Reserved)
	}
	require.NoError(t, f.service.MarkSent(f.ctx, 1))
	require.NoError(t, f.service.EndAttempt(f.ctx, 1))
	require.Equal(t, budgetcharge.StatusUnknown, f.db.BudgetCharge.Query().OnlyX(f.ctx).Status)
	cost := budgetAmount(t, "2.12345678")
	_, handled, err := f.service.Settle(f.ctx, 1, &cost, nil)
	require.NoError(t, err)
	require.True(t, handled)
	_, _, err = f.service.Settle(f.ctx, 1, &cost, nil)
	require.NoError(t, err)
	require.NoError(t, f.service.EndAttempt(f.ctx, 1))
	require.Equal(t, 2, f.db.BudgetPosting.Query().CountX(f.ctx))
	for _, kind := range []string{"key", "group"} {
		id := f.key.ID
		if kind == "group" {
			id = f.group.ID
		}
		view, err := f.admin.Budget(f.ctx, kind, id)
		require.NoError(t, err)
		require.Len(t, view.Windows, 5)
		for _, w := range view.Windows {
			require.Equal(t, "2.12345678", w.Settled)
			require.Equal(t, "0.00000000", w.Reserved)
		}
	}
}

func TestBudgetResetDoesNotReleaseInflightOrChargeNewVersion(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "key", f.key.ID, "10")
	estimate := budgetAmount(t, "3")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, estimate, nil))
	require.NoError(t, f.service.MarkSent(f.ctx, 1))
	view, err := f.admin.Budget(f.ctx, "key", f.key.ID)
	require.NoError(t, err)
	input := BudgetResetInput{Periods: []budget.Period{budget.Daily, budget.Total}, Revision: view.Revision, OperationID: uuid.NewString()}
	view, err = f.admin.ResetBudget(f.ctx, "key", f.key.ID, input)
	require.NoError(t, err)
	replayed, err := f.admin.ResetBudget(f.ctx, "key", f.key.ID, input)
	require.NoError(t, err)
	require.Equal(t, view.Revision, replayed.Revision)
	for _, w := range view.Windows {
		require.Equal(t, "3.00000000", w.Reserved)
	}
	cost := budgetAmount(t, "2")
	_, _, err = f.service.Settle(f.ctx, 1, &cost, nil)
	require.NoError(t, err)
	view, err = f.admin.Budget(f.ctx, "key", f.key.ID)
	require.NoError(t, err)
	for _, w := range view.Windows {
		expected := "2.00000000"
		if w.Period == budget.Daily || w.Period == budget.Total {
			expected = "0.00000000"
		}
		require.Equal(t, expected, w.Settled)
		require.Equal(t, "0.00000000", w.Reserved)
	}
}

func TestBudgetResetOptionsAndBoundaries(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "key", f.key.ID, "100")
	var rules []*BudgetRuleInput
	for _, r := range initialBudgetRules() {
		if r.Period == budget.Weekly {
			r.Mode = budget.Rolling
		}
		rules = append(rules, &BudgetRuleInput{Period: r.Period, Mode: r.Mode, Limit: "40"})
	}
	view, err := f.admin.SaveBudget(f.ctx, "group", f.group.ID, BudgetSettingsInput{
		Rules: rules, Timezone: "Asia/Singapore", OperationID: uuid.NewString(),
	})
	require.NoError(t, err)
	until := view.Windows[1].WindowEnd
	require.NoError(t, f.admin.grantGroupWindow(f.ctx, f.key.ProjectID, f.group.ID, f.key.UserID, uuid.NewString(),
		&GroupWindowGrantInput{Period: budget.Daily, Revision: view.Revision, Until: *until, Amount: "40"}))
	post := func(id int, amount string) {
		cost := budgetAmount(t, amount)
		require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, id, id, cost, nil))
		require.NoError(t, f.service.MarkSent(f.ctx, id))
		_, _, err := f.service.Settle(f.ctx, id, &cost, nil)
		require.NoError(t, err)
	}
	post(1, "7")
	before, err := f.admin.Budget(f.ctx, "group", f.group.ID)
	require.NoError(t, err)
	require.NotNil(t, before.Windows[2].NextReleaseAt)
	input := BudgetResetInput{
		Periods: []budget.Period{budget.Daily, budget.Weekly}, Revision: before.Revision, OperationID: uuid.NewString(),
		Options: []*BudgetResetOption{
			{Period: budget.Daily, Mode: budget.Fixed, Action: budget.SkipRefresh, ExpectedEnd: until, KeepTemporary: true, TemporaryUntil: until},
			{Period: budget.Weekly, Mode: budget.Rolling, Action: budget.RestartCycle},
		},
	}
	preview, err := f.admin.PreviewBudgetReset(f.ctx, "group", f.group.ID, input)
	require.NoError(t, err)
	require.Equal(t, "80.00000000", preview.Windows[1].Available)
	require.True(t, preview.Windows[1].WindowEnd.Equal(*before.Windows[1].FollowingEnd))
	require.True(t, preview.Windows[2].Recurring)
	input.Options[1].Action = budget.SkipRefresh
	_, err = f.admin.ResetBudget(f.ctx, "group", f.group.ID, input)
	require.ErrorContains(t, err, "only calendar")
	unchanged, err := f.admin.Budget(f.ctx, "group", f.group.ID)
	require.NoError(t, err)
	require.Equal(t, "7.00000000", unchanged.Windows[1].Settled)
	require.Equal(t, before.Revision, unchanged.Revision)
	input.Options[1].Action = budget.RestartCycle
	reset, err := f.admin.ResetBudget(f.ctx, "group", f.group.ID, input)
	require.NoError(t, err)
	week := reset.Windows[2]
	require.True(t, week.WindowEnd.Equal(reset.ServerTime.Add(7*24*time.Hour)))
	require.True(t, week.FollowingEnd.Equal(reset.ServerTime.Add(14*24*time.Hour)))
	require.Equal(t, "7.00000000", reset.Windows[4].Settled)
	require.True(t, reset.Windows[1].TemporaryUntil.Equal(*until))
	post(2, "4")
	replay, err := f.admin.ResetBudget(f.ctx, "group", f.group.ID, input)
	require.NoError(t, err)
	require.Equal(t, "4.00000000", replay.Windows[2].Settled)
	require.Nil(t, replay.Windows[2].NextReleaseAt)
	require.True(t, week.WindowEnd.Equal(*replay.Windows[2].WindowEnd))
	key, err := f.admin.Budget(f.ctx, "key", f.key.ID)
	require.NoError(t, err)
	require.Equal(t, "11.00000000", key.Windows[2].Settled)
	account := f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindGroup)).OnlyX(f.ctx)
	delete(account.State.Counters, budget.Weekly)
	f.db.BudgetAccount.UpdateOneID(account.ID).SetState(account.State).ExecX(f.ctx)
	check := func(at time.Time) *BudgetView {
		summary, err := f.admin.groupBudgetViews(f.ctx, f.key.ProjectID, []int{f.group.ID}, at)
		require.NoError(t, err)
		detail, err := buildBudgetView(f.ctx, f.db, account, at)
		require.NoError(t, err)
		require.Equal(t, detail.Windows[2].Settled, summary[f.group.ID].Windows[2].Settled)
		return detail
	}
	afterMidnight := check(*until)
	require.Equal(t, "36.00000000", afterMidnight.Windows[1].Available)
	require.Equal(t, "4.00000000", afterMidnight.Windows[2].Settled)
	require.Equal(t, "0.00000000", check(*week.WindowEnd).Windows[2].Settled)
	input.Revision = reset.Revision
	input.OperationID = uuid.NewString()
	_, err = f.admin.ResetBudget(f.ctx, "group", f.group.ID, input)
	require.ErrorContains(t, err, "budget window changed")
}

func TestBudgetResetKeepsGrantDeadlineAndPendingRule(t *testing.T) {
	start := time.Date(2026, 12, 17, 20, 0, 0, 0, time.UTC)
	end := start.Add(4 * time.Hour)
	state := budget.NewState()
	state.Policy.Rules = []budget.Rule{{Period: budget.Daily, Mode: budget.Fixed, Limit: 100}}
	state.Policy.Temporary = map[budget.Period]budget.WindowGrant{budget.Daily: {Amount: 40, Until: end}}
	state.Pending[budget.Daily] = budget.PendingRule{At: end, Rule: budget.Rule{Period: budget.Daily, Mode: budget.Rolling, Limit: 100}}
	account := &ent.BudgetAccount{State: state}
	option := &BudgetResetOption{Period: budget.Daily, Mode: budget.Fixed, ExpectedEnd: &end, KeepTemporary: true, TemporaryUntil: &end, Action: budget.SkipRefresh}
	input := BudgetResetInput{Periods: []budget.Period{budget.Daily}, Options: []*BudgetResetOption{option}}
	require.NoError(t, applyBudgetReset(account, input, start))
	skippedEnd := end.Add(24 * time.Hour)
	require.True(t, account.State.Pending[budget.Daily].At.Equal(skippedEnd))
	require.True(t, account.State.Policy.Temporary[budget.Daily].Until.Equal(end))
	option.Action = budget.ClearUsage
	option.ExpectedEnd = &skippedEnd
	option.KeepTemporary = false
	require.NoError(t, applyBudgetReset(account, input, start.Add(time.Hour)))
	require.Empty(t, account.State.Policy.Temporary)
	require.True(t, account.State.Pending[budget.Daily].At.Equal(skippedEnd))
	require.NoError(t, advanceBudget(account, skippedEnd))
	require.Empty(t, account.State.Pending)
	require.Nil(t, account.State.Policy.Clocks[budget.Daily].Extended)
	require.Equal(t, budget.Rolling, account.State.Policy.Rules[0].Mode)
}

func TestBudgetResetRecurringSurvivesTimezoneChange(t *testing.T) {
	for _, when := range []string{"before", "after"} {
		t.Run(when, func(t *testing.T) {
			f := newBudgetFixture(t)
			var rules []*BudgetRuleInput
			for _, r := range initialBudgetRules() {
				if r.Period == budget.Weekly {
					r.Mode = budget.Rolling
				}
				rules = append(rules, &BudgetRuleInput{Period: r.Period, Mode: r.Mode, Limit: "100"})
			}
			_, err := f.admin.SaveBudget(f.ctx, "key", f.key.ID, BudgetSettingsInput{
				Rules: rules, Timezone: "Asia/Singapore", OperationID: uuid.NewString(),
			})
			require.NoError(t, err)
			zone := "America/New_York"
			changeZone := func() {
				require.NoError(t, f.admin.applyBudgetPatch(f.ctx, "key", f.key.ID, &KeyBudgetPatch{Timezone: &zone}, uuid.NewString()))
			}
			if when == "before" {
				changeZone()
			}
			view, err := f.admin.Budget(f.ctx, "key", f.key.ID)
			require.NoError(t, err)
			reset, err := f.admin.ResetBudget(f.ctx, "key", f.key.ID, BudgetResetInput{
				Periods: []budget.Period{budget.Weekly}, Revision: view.Revision, OperationID: uuid.NewString(),
				Options: []*BudgetResetOption{{Period: budget.Weekly, Mode: budget.Rolling, Action: budget.RestartCycle}},
			})
			require.NoError(t, err)
			if when == "after" {
				changeZone()
			}
			account := f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindKey)).OnlyX(f.ctx)
			after, err := buildBudgetView(f.ctx, f.db, account, reset.ServerTime.Add(7*24*time.Hour))
			require.NoError(t, err)
			week := after.Windows[2]
			require.Equal(t, zone, week.Timezone)
			require.True(t, week.Recurring)
			require.True(t, week.WindowEnd.Equal(reset.ServerTime.Add(14*24*time.Hour)))
			require.True(t, week.FollowingEnd.Equal(reset.ServerTime.Add(21*24*time.Hour)))
		})
	}
}

func TestBudgetResetPreviewTracksCurrentReservation(t *testing.T) {
	f := newBudgetFixture(t)
	view := f.configure(t, "key", f.key.ID, "100")
	cost := budgetAmount(t, "10")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, cost, nil))
	require.NoError(t, f.service.MarkSent(f.ctx, 1))
	_, _, err := f.service.Settle(f.ctx, 1, &cost, nil)
	require.NoError(t, err)
	input := BudgetResetInput{
		Periods: []budget.Period{budget.FiveHour}, Revision: view.Revision, OperationID: uuid.NewString(),
		Options: []*BudgetResetOption{{Period: budget.FiveHour, Mode: budget.Rolling, Action: budget.ClearUsage}},
	}
	preview, err := f.admin.PreviewBudgetReset(f.ctx, "key", f.key.ID, input)
	require.NoError(t, err)
	require.Len(t, preview.BeforeReset, len(view.Windows))
	require.Equal(t, "90.00000000", preview.BeforeReset[0].Available)
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 2, 2, budgetAmount(t, "30"), nil))
	input.Options[0].Action = budget.RestartCycle
	preview, err = f.admin.PreviewBudgetReset(f.ctx, "key", f.key.ID, input)
	require.NoError(t, err)
	require.Equal(t, "60.00000000", preview.BeforeReset[0].Available)
	require.Equal(t, "30.00000000", preview.BeforeReset[0].Reserved)
	require.Equal(t, "70.00000000", preview.Windows[0].Available)
	require.Equal(t, "10.00000000", preview.Windows[4].Settled)
	saved, err := f.admin.ResetBudget(f.ctx, "key", f.key.ID, input)
	require.NoError(t, err)
	require.Nil(t, saved.BeforeReset)
	require.Equal(t, preview.Windows[0].Available, saved.Windows[0].Available)
}

func TestBudgetResetRecurringRestoresSlidingAtBoundary(t *testing.T) {
	f := newBudgetFixture(t)
	view := f.configure(t, "key", f.key.ID, "100")
	input := BudgetResetInput{
		Periods: []budget.Period{budget.FiveHour}, Revision: view.Revision, OperationID: uuid.NewString(),
		Options: []*BudgetResetOption{{Period: budget.FiveHour, Mode: budget.Rolling, Action: budget.RestartCycle}},
	}
	reset, err := f.admin.ResetBudget(f.ctx, "key", f.key.ID, input)
	require.NoError(t, err)
	w := reset.Windows[0]
	require.True(t, w.Recurring)
	require.True(t, w.WindowEnd.Equal(reset.ServerTime.Add(5*time.Hour)))
	patch := &KeyBudgetPatch{Rules: []*BudgetRuleInput{{Period: budget.FiveHour, Mode: budget.Rolling, Limit: "100", RestoreCalendar: true}}}
	require.NoError(t, f.admin.applyBudgetPatch(f.ctx, "key", f.key.ID, patch, uuid.NewString()))
	patch.Rules[0].RestoreCalendar = false
	patch.Rules[0].Limit = "150"
	require.NoError(t, f.admin.applyBudgetPatch(f.ctx, "key", f.key.ID, patch, uuid.NewString()))
	queued, err := f.admin.Budget(f.ctx, "key", f.key.ID)
	require.NoError(t, err)
	require.True(t, queued.Windows[0].PendingAt.Equal(*w.WindowEnd))
	account := f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindKey)).OnlyX(f.ctx)
	after, err := buildBudgetView(f.ctx, f.db, account, *w.WindowEnd)
	require.NoError(t, err)
	require.False(t, after.Windows[0].Recurring)
	require.Nil(t, after.Windows[0].PendingAt)
	require.Equal(t, "150.00000000", after.Windows[0].Limit)
}

func TestBudgetUnsentReleaseAndExpiryWithoutLimits(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "key", f.key.ID, "10")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, budgetAmount(t, "3"), nil))
	require.NoError(t, f.service.EndAttempt(f.ctx, 1))
	require.NoError(t, f.service.EndAttempt(f.ctx, 1))
	for _, a := range f.db.BudgetAccount.Query().AllX(f.ctx) {
		require.Zero(t, a.Reserved)
	}
	f.configure(t, "key", f.key.ID, "0")
	a := f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindKey)).OnlyX(f.ctx)
	state := a.State
	at := time.Now().Add(-time.Second)
	state.Policy.ExpiresAt = &at
	a.Update().SetState(state).SaveX(f.ctx)
	err := f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 2, 2, 0, nil)
	var denied *BudgetDenied
	require.ErrorAs(t, err, &denied)
	require.Equal(t, "expired", denied.Reason)
}

func TestBudgetFirstActivationDoesNotInheritOldReservation(t *testing.T) {
	for _, firstKind := range []string{"key", "group"} {
		t.Run(firstKind, func(t *testing.T) {
			f := newBudgetFixture(t)
			firstID, nextID := f.key.ID, f.group.ID
			nextKind := "group"
			if firstKind == "group" {
				firstID, nextID = f.group.ID, f.key.ID
				nextKind = "key"
			}
			f.configure(t, firstKind, firstID, "100")
			require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, budgetAmount(t, "90"), nil))
			require.NoError(t, f.service.MarkSent(f.ctx, 1))
			view := f.configure(t, nextKind, nextID, "10")
			for _, w := range view.Windows {
				require.Equal(t, "0.00000000", w.Reserved)
			}
			require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 2, 2, budgetAmount(t, "1"), nil))
			cost := budgetAmount(t, "80")
			_, _, err := f.service.Settle(f.ctx, 1, &cost, nil)
			require.NoError(t, err)
			view, err = f.admin.Budget(f.ctx, nextKind, nextID)
			require.NoError(t, err)
			for _, w := range view.Windows {
				require.Equal(t, "1.00000000", w.Reserved)
				require.Equal(t, "0.00000000", w.Settled)
			}
			require.NoError(t, f.service.EndAttempt(f.ctx, 2))
		})
	}
}
func TestBudgetRequiresWriteScope(t *testing.T) {
	f := newBudgetFixture(t)
	member := f.db.User.Create().SetEmail("read-budget@example.test").SetPassword("fixture").SetScopes([]string{"write_users", "write_roles", "read_api_keys"}).SaveX(f.ctx)
	ctx := contexts.WithProjectID(contexts.WithUser(ent.NewContext(context.Background(), f.db), member), f.key.ProjectID)
	ctx, err := authz.WithPrincipal(ctx, authz.Principal{Type: authz.PrincipalTypeUser, UserID: &member.ID})
	require.NoError(t, err)
	_, err = f.admin.SaveBudget(ctx, "key", f.key.ID, BudgetSettingsInput{})
	require.ErrorContains(t, err, "write_api_keys")
	_, err = f.admin.ResetBudget(ctx, "key", f.key.ID, BudgetResetInput{})
	require.ErrorContains(t, err, "write_api_keys")
}
func TestBudgetConcurrentSharedAdmission(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "group", f.group.ID, "10")
	accepted := make(chan int, 100)
	failures := make(chan error, 100)
	var workers sync.WaitGroup
	for id := 1; id <= 100; id++ {
		workers.Add(1)
		go func(id int) {
			defer workers.Done()
			defer func() {
				if value := recover(); value != nil {
					failures <- fmt.Errorf("worker panic: %v", value)
				}
			}()
			err := f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, id, id, budget.Amount(100000000), nil)
			if err == nil {
				accepted <- id
			} else if !IsBudgetDenied(err) {
				failures <- err
			}
		}(id)
	}
	workers.Wait()
	close(accepted)
	close(failures)
	require.Len(t, accepted, 10)
	for err := range failures {
		require.NoError(t, err)
	}
	err := f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 101, 101, budgetAmount(t, "1"), nil)
	require.ErrorContains(t, err, "no budget currently available (10.00000000 reserved)")
	view, err := f.admin.Budget(f.ctx, "group", f.group.ID)
	require.NoError(t, err)
	for _, w := range view.Windows {
		require.Equal(t, "10.00000000", w.Reserved)
	}
}
func TestBudgetRestoreCalendarPreservesUsageUntilBoundary(t *testing.T) {
	f := newBudgetFixture(t)
	view := f.configure(t, "key", f.key.ID, "10")
	view, err := f.admin.ResetBudget(f.ctx, "key", f.key.ID, BudgetResetInput{Periods: []budget.Period{budget.Daily, budget.Weekly, budget.Monthly}, ResetCycle: true, Revision: view.Revision, OperationID: uuid.NewString()})
	require.NoError(t, err)
	rules := make([]*BudgetRuleInput, 0, 5)
	for _, w := range view.Windows {
		rules = append(rules, &BudgetRuleInput{Period: w.Period, Mode: w.Mode, Minute: w.Minute, Limit: w.Limit, RestoreCalendar: true})
	}
	view, err = f.admin.SaveBudget(f.ctx, "key", f.key.ID, BudgetSettingsInput{Rules: rules, Timezone: view.Timezone, Revision: view.Revision, OperationID: uuid.NewString()})
	require.NoError(t, err)
	for _, w := range view.Windows {
		if w.Period == budget.Daily || w.Period == budget.Weekly || w.Period == budget.Monthly {
			require.NotNil(t, w.PendingAt)
			require.NotEmpty(t, w.EffectiveSchedule)
		}
	}
}

func TestBudgetInitialTimezoneUsesSystemAndKeepsSavedCalendar(t *testing.T) {
	f := newBudgetFixture(t)
	system := f.admin.SystemService
	require.NoError(t, system.SetGeneralSettings(f.ctx, SystemGeneralSettings{Timezone: "Asia/Shanghai"}))
	// Admission may have already created empty accounts before any limit is set.
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, 0, nil))
	view, err := f.admin.Budget(f.ctx, "key", f.key.ID)
	require.NoError(t, err)
	require.Equal(t, "Asia/Shanghai", view.Timezone)
	for _, w := range view.Windows {
		require.Equal(t, "Asia/Shanghai", w.Timezone)
	}
	rules := make([]*BudgetRuleInput, 0, len(view.Windows))
	for _, w := range view.Windows {
		rules = append(rules, &BudgetRuleInput{Period: w.Period, Mode: w.Mode, Minute: w.Minute, Limit: "1"})
	}
	saved, err := f.admin.SaveBudget(f.ctx, "key", f.key.ID, BudgetSettingsInput{Rules: rules, Timezone: view.Timezone, Revision: view.Revision, OperationID: uuid.NewString()})
	require.NoError(t, err)
	for _, w := range saved.Windows {
		if w.Period == budget.Daily {
			require.Equal(t, 16, w.WindowEnd.UTC().Hour())
		}
	}
	require.NoError(t, system.SetGeneralSettings(f.ctx, SystemGeneralSettings{Timezone: "America/New_York"}))
	view, err = f.admin.Budget(f.ctx, "key", f.key.ID)
	require.NoError(t, err)
	require.Equal(t, "Asia/Shanghai", view.Timezone)
	shared, err := f.admin.Budget(f.ctx, "group", f.group.ID)
	require.NoError(t, err)
	require.Equal(t, "America/New_York", shared.Timezone)
	preview, err := f.admin.PreviewBudgetReset(f.ctx, "group", f.group.ID, BudgetResetInput{Periods: []budget.Period{budget.Daily}, Revision: shared.Revision, OperationID: uuid.NewString()})
	require.NoError(t, err)
	require.Equal(t, "America/New_York", preview.Timezone)
	reset, err := f.admin.ResetBudget(f.ctx, "group", f.group.ID, BudgetResetInput{Periods: []budget.Period{budget.Daily}, Revision: shared.Revision, OperationID: uuid.NewString()})
	require.NoError(t, err)
	require.Equal(t, "America/New_York", reset.Timezone)
}

func TestBudgetMixedKeyTypesUseTheSameGroupLimit(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "group", f.group.ID, "1")
	amount := budgetAmount(t, "0.4")
	for index, kind := range []apikey.Type{apikey.TypeUser, apikey.TypePersonal, apikey.TypeServiceAccount} {
		key, err := f.admin.CreateAPIKey(f.ctx, ent.CreateAPIKeyInput{Name: "mixed-" + string(kind), ProjectID: f.key.ProjectID, Type: &kind, GroupRef: &f.group.ID})
		require.NoError(t, err)
		require.Equal(t, f.group.ID, *key.GroupRef)
		err = f.service.Reserve(f.ctx, key.ProjectID, key.ID, 100+index, 100+index, amount, nil)
		if index < 2 {
			require.NoError(t, err)
			require.NoError(t, f.service.MarkSent(f.ctx, 100+index))
			_, _, err = f.service.Settle(f.ctx, 100+index, &amount, nil)
			require.NoError(t, err)
		} else {
			var denied *BudgetDenied
			require.ErrorAs(t, err, &denied)
			require.Equal(t, "group", denied.Scope)
		}
	}
	view, err := f.admin.Budget(f.ctx, "group", f.group.ID)
	require.NoError(t, err)
	require.Equal(t, "0.80000000", view.Windows[0].Settled)
}
