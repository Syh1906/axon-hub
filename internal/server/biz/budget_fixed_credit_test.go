package biz

import (
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/pkg/budget"
)

func (f budgetFixture) creditView(t *testing.T) *BudgetView {
	t.Helper()
	v, err := f.admin.Budget(f.ctx, "group", f.group.ID)
	require.NoError(t, err)
	return v
}

func (f budgetFixture) creditRow(t *testing.T, change *FixedCreditInput, rules ...*BudgetRuleInput) *KeyManagementRow {
	t.Helper()
	g := f.db.APIKeyGroup.GetX(f.ctx, f.group.ID)
	view := f.creditView(t)
	return &KeyManagementRow{
		RowID: "credit", Action: "updateGroup", TargetID: &g.ID, Revision: &g.Revision,
		Budget: &KeyBudgetPatch{Revision: &view.Revision, FixedCredit: change, Rules: rules},
	}
}

func (f budgetFixture) applyCreditRow(t *testing.T, row *KeyManagementRow) {
	t.Helper()
	op := uuid.NewString()
	for range 2 {
		r, err := f.admin.ApplyKeyManagement(f.ctx, nil, op, []*KeyManagementRow{row})
		require.NoError(t, err)
		require.True(t, r[0].Success, r[0].Error)
	}
}

func TestGroupFixedCreditSharedSplitAndReset(t *testing.T) {
	f := newBudgetFixture(t)
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("30"), ExpectedAvailable: "0"},
		&BudgetRuleInput{Period: budget.Daily, Mode: budget.Fixed, Limit: "10"},
		&BudgetRuleInput{Period: budget.Weekly, Mode: budget.Rolling, Limit: "20"},
		&BudgetRuleInput{Period: budget.Total, Mode: budget.Fixed, Limit: "50"}))
	second := f.db.APIKey.Create().SetUserID(f.key.UserID).SetProjectID(f.key.ProjectID).SetGroupRef(f.group.ID).SetName("second").SetKey("second-fixture").SetType(apikey.TypeUser).SaveX(f.ctx)
	reserve := func(key, id int, amount string) error {
		return f.service.Reserve(f.ctx, f.key.ProjectID, key, id, id, budgetAmount(t, amount), nil)
	}
	settle := func(id int, amount string) {
		cost := budgetAmount(t, amount)
		for range 2 {
			_, ok, err := f.service.Settle(f.ctx, id, &cost, nil)
			require.NoError(t, err)
			require.True(t, ok)
		}
	}
	require.NoError(t, reserve(f.key.ID, 1, "14"))
	v := f.creditView(t)
	require.Equal(t, "10.00000000", v.Windows[1].Reserved)
	require.Equal(t, "4.00000000", *v.FixedReserved)
	require.Equal(t, "26.00000000", *v.FixedAvailable)
	require.Equal(t, "14.00000000", v.Windows[4].Reserved)
	require.ErrorContains(t, reserve(second.ID, 2, "27"), "exceeds available budget 26.")
	require.NoError(t, reserve(second.ID, 3, "26"))
	require.Error(t, reserve(f.key.ID, 4, "0.01"))
	require.NoError(t, f.service.EndAttempt(f.ctx, 3))
	settle(1, "8")
	require.Equal(t, "30.00000000", *f.creditView(t).FixedAvailable)
	stale := f.creditRow(t, &FixedCreditInput{Balance: new("60"), ExpectedAvailable: "30"})
	require.NoError(t, reserve(second.ID, 5, "5"))
	settle(5, "5")
	v = f.creditView(t)
	require.Equal(t, "27.00000000", *v.FixedAvailable)
	require.Equal(t, "10.00000000", v.Windows[1].Settled)
	require.Equal(t, "10.00000000", v.Windows[2].Settled)
	require.Equal(t, "13.00000000", v.Windows[4].Settled)
	require.NoError(t, reserve(f.key.ID, 6, "7"))
	settle(6, "7")
	for _, row := range []*KeyManagementRow{stale, f.creditRow(t, &FixedCreditInput{Delta: new("-21"), ExpectedAvailable: "20"})} {
		results, err := f.admin.ApplyKeyManagement(f.ctx, nil, uuid.NewString(), []*KeyManagementRow{row})
		require.NoError(t, err)
		require.False(t, results[0].Success)
	}
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Delta: new("-5"), ExpectedAvailable: "20"}))
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Delta: new("+10"), ExpectedAvailable: "15"}))
	v = f.creditView(t)
	require.Equal(t, "25.00000000", *v.FixedAvailable)
	summary, err := f.admin.groupBudgetViews(f.ctx, f.key.ProjectID, []int{f.group.ID}, time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, "10.00000000", summary[f.group.ID].Windows[2].Settled)
	require.Equal(t, *v.FixedAvailable, *summary[f.group.ID].FixedAvailable)
	groups, err := f.admin.ManagedKeyGroups(f.ctx, "", "exhausted", 0, 20, false)
	require.NoError(t, err)
	require.Empty(t, groups.Items)
	tomorrow, err := f.admin.groupBudgetViews(f.ctx, f.key.ProjectID, []int{f.group.ID}, v.Windows[1].WindowEnd.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, "10.00000000", tomorrow[f.group.ID].Windows[1].Available)
	require.Equal(t, "25.00000000", *tomorrow[f.group.ID].FixedAvailable)
	reset, err := f.admin.ResetBudget(f.ctx, "group", f.group.ID, BudgetResetInput{OperationID: uuid.NewString(), Revision: v.Revision, Periods: []budget.Period{budget.Daily}})
	require.NoError(t, err)
	require.Equal(t, "25.00000000", *reset.FixedAvailable)
	require.Equal(t, "30.00000000", *reset.Spendable)
	require.ErrorContains(t, reserve(f.key.ID, 7, "31"), "(total)")
}

func TestGroupFixedCreditOnlyAndExplicitUnlimited(t *testing.T) {
	f := newBudgetFixture(t)
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("2"), ExpectedAvailable: "0"}))
	toggle := func(unlimited bool) {
		k := f.db.APIKey.GetX(f.ctx, f.key.ID)
		v, err := f.admin.Budget(f.ctx, "key", k.ID)
		require.NoError(t, err)
		f.applyCreditRow(t, &KeyManagementRow{RowID: "mode", Action: "updateKey", TargetID: &k.ID, UpdatedAt: &k.UpdatedAt, Budget: &KeyBudgetPatch{Revision: &v.Revision, Unlimited: &unlimited}})
	}
	attempt := func(id int) (bool, error) {
		return f.service.ReserveAttempt(f.ctx, f.key.ProjectID, f.key.ID, id, id, budgetAmount(t, "2"), nil)
	}
	held, err := attempt(1)
	require.NoError(t, err)
	require.True(t, held)
	toggle(true)
	held, err = attempt(2)
	require.NoError(t, err)
	require.False(t, held)
	require.Equal(t, "2.00000000", *f.creditView(t).FixedReserved)
	cost := budgetAmount(t, "2")
	_, _, err = f.service.Settle(f.ctx, 1, &cost, nil)
	require.NoError(t, err)
	require.Equal(t, "0.00000000", *f.creditView(t).FixedAvailable)
	held, err = attempt(3)
	require.NoError(t, err)
	require.False(t, held)
	toggle(false)
	_, err = attempt(4)
	require.ErrorContains(t, err, "fixed_credit")
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("8"), ExpectedAvailable: "0"}))
	f.configure(t, "key", f.key.ID, "1")
	_, err = attempt(5)
	require.ErrorContains(t, err, "key budget")
	toggle(true)
	future := time.Now().Add(-time.Minute)
	row := f.creditRow(t, nil)
	row.Budget.SetExpiry = true
	row.Budget.ExpiresAt = &future
	f.applyCreditRow(t, row)
	_, err = attempt(6)
	require.ErrorContains(t, err, "expired")
	require.Equal(t, "8.00000000", *f.creditView(t).FixedAvailable)
}

func TestGroupFixedCreditAdjustDuringReservation(t *testing.T) {
	f := newBudgetFixture(t)
	daily := func(limit string) *BudgetRuleInput {
		return &BudgetRuleInput{Period: budget.Daily, Mode: budget.Fixed, Limit: limit}
	}
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("2"), ExpectedAvailable: "0"}, daily("10")))
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, budgetAmount(t, "10"), nil))
	f.applyCreditRow(t, f.creditRow(t, nil, daily("1")))
	view := f.creditView(t)
	require.Equal(t, "2.00000000", *view.FixedReserved)
	require.Equal(t, "0.00000000", *view.Spendable)
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Delta: new("3"), ExpectedAvailable: "0"}))
	require.NoError(t, f.service.EndAttempt(f.ctx, 1))
	require.Equal(t, "5.00000000", *f.creditView(t).FixedAvailable)

	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 2, 2, budgetAmount(t, "3"), nil))
	require.NoError(t, f.service.MarkSent(f.ctx, 2))
	require.NoError(t, f.service.ResizeUnwrittenAttempt(f.ctx, 2, budgetAmount(t, "4"), nil))
	require.Equal(t, "3.00000000", *f.creditView(t).FixedReserved)
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("1"), ExpectedAvailable: "2"}))
	require.NoError(t, f.service.ReleaseUnwrittenAttempt(f.ctx, 2))
	require.Equal(t, "4.00000000", *f.creditView(t).FixedAvailable)
}

func TestGroupFixedCreditActivationPreservesEarlierCycleHold(t *testing.T) {
	f := newBudgetFixture(t)
	f.applyCreditRow(t, f.creditRow(t, nil, &BudgetRuleInput{Period: budget.Daily, Mode: budget.Fixed, Limit: "10"}))
	earlier := budgetAmount(t, "8")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, earlier, nil))
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("10"), ExpectedAvailable: "0"}))
	later := budgetAmount(t, "12")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 2, 2, later, nil))
	require.Equal(t, "10.00000000", *f.creditView(t).FixedReserved)
	_, _, err := f.service.Settle(f.ctx, 2, &later, nil)
	require.NoError(t, err)
	v := f.creditView(t)
	require.Equal(t, "0.00000000", *v.Spendable)
	require.Equal(t, "8.00000000", v.Windows[1].Reserved)
	require.Equal(t, "2.00000000", v.Windows[1].Settled)
	_, _, err = f.service.Settle(f.ctx, 1, &earlier, nil)
	require.NoError(t, err)
	v = f.creditView(t)
	require.Equal(t, "10.00000000", v.Windows[1].Settled)
	require.Equal(t, "0.00000000", *v.FixedAvailable)
	require.Equal(t, "20.00000000", v.Windows[4].Settled)
	require.ErrorContains(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 3, 3, 1, nil), "insufficient_budget")
}

func TestGroupFixedCreditHoldsSurviveManualReset(t *testing.T) {
	f := newBudgetFixture(t)
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("10"), ExpectedAvailable: "0"},
		&BudgetRuleInput{Period: budget.Daily, Mode: budget.Fixed, Limit: "10"}))
	reserve := func(id int, amount string) {
		require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, id, id, budgetAmount(t, amount), nil))
	}
	settle := func(id int, amount string) {
		cost := budgetAmount(t, amount)
		_, _, err := f.service.Settle(f.ctx, id, &cost, nil)
		require.NoError(t, err)
	}
	reset := func() *BudgetView {
		input := BudgetResetInput{Periods: []budget.Period{budget.Daily}, Revision: f.creditView(t).Revision, OperationID: uuid.NewString()}
		preview, err := f.admin.PreviewBudgetReset(f.ctx, "group", f.group.ID, input)
		require.NoError(t, err)
		v, err := f.admin.ResetBudget(f.ctx, "group", f.group.ID, input)
		require.NoError(t, err)
		require.Equal(t, *preview.FixedReserved, *v.FixedReserved)
		require.Equal(t, preview.Windows[1].Reserved, v.Windows[1].Reserved)
		return v
	}
	reserve(1, "10")
	settle(1, "10")
	reserve(2, "4")
	v := reset()
	require.Equal(t, "4.00000000", *v.FixedReserved)
	require.Equal(t, "10.00000000", v.Windows[1].Available)

	reserve(3, "8")
	reserve(4, "5")
	v = reset()
	require.Equal(t, "7.00000000", *v.FixedReserved)
	require.Equal(t, "10.00000000", v.Windows[1].Reserved)
	require.NoError(t, f.service.EndAttempt(f.ctx, 4))
	require.Equal(t, "4.00000000", *f.creditView(t).FixedReserved)
	settle(3, "8")
	settle(2, "4")
	v = f.creditView(t)
	require.Equal(t, "6.00000000", *v.FixedAvailable)
	require.Equal(t, "0.00000000", *v.FixedReserved)
	require.Equal(t, "10.00000000", v.Windows[1].Available)
	require.Equal(t, "22.00000000", v.Windows[4].Settled)
}

func TestGroupFixedCreditResetAfterFiveHourExpiry(t *testing.T) {
	f := newBudgetFixture(t)
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("10"), ExpectedAvailable: "0"},
		&BudgetRuleInput{Period: budget.FiveHour, Mode: budget.Fixed, Limit: "10"}))
	account := f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindGroup)).OnlyX(f.ctx)
	anchor := time.Now().UTC().Add(-6 * time.Hour)
	account.State.Policy.StartedAt = anchor
	account.State.Policy.Clocks[budget.FiveHour] = budget.Clock{Anchor: &anchor}
	account.Update().SetState(account.State).ExecX(f.ctx)
	f.db.BudgetPosting.Create().SetAccountID(account.ID).SetProjectID(f.key.ProjectID).SetChargeID(99).
		SetAmount(int64(budgetAmount(t, "10"))).SetSettledAt(anchor).
		SetFiveHourVersion(0).SetDailyVersion(0).SetWeeklyVersion(0).SetMonthlyVersion(0).SetTotalVersion(0).SaveX(f.ctx)
	cost := budgetAmount(t, "4")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, cost, nil))
	require.Equal(t, "0.00000000", *f.creditView(t).FixedReserved)
	_, err := f.admin.ResetBudget(f.ctx, "group", f.group.ID, BudgetResetInput{
		Periods: []budget.Period{budget.FiveHour}, Revision: f.creditView(t).Revision, OperationID: uuid.NewString(),
	})
	require.NoError(t, err)
	_, _, err = f.service.Settle(f.ctx, 1, &cost, nil)
	require.NoError(t, err)
	require.Equal(t, "10.00000000", *f.creditView(t).FixedAvailable)
}

func TestGroupFixedCreditOverrunBeforeOtherHoldReleased(t *testing.T) {
	f := newBudgetFixture(t)
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("10"), ExpectedAvailable: "0"},
		&BudgetRuleInput{Period: budget.Daily, Mode: budget.Fixed, Limit: "10"}))
	full := budgetAmount(t, "10")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, full, nil))
	_, _, err := f.service.Settle(f.ctx, 1, &full, nil)
	require.NoError(t, err)
	for _, id := range []int{2, 3} {
		require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, id, id, budgetAmount(t, "5"), nil))
	}
	_, err = f.admin.ResetBudget(f.ctx, "group", f.group.ID, BudgetResetInput{
		Periods: []budget.Period{budget.Daily}, Revision: f.creditView(t).Revision, OperationID: uuid.NewString(),
	})
	require.NoError(t, err)
	actual := budgetAmount(t, "8")
	_, _, err = f.service.Settle(f.ctx, 2, &actual, nil)
	require.NoError(t, err)
	require.Equal(t, "2.00000000", *f.creditView(t).FixedReserved)
	require.NoError(t, f.service.EndAttempt(f.ctx, 3))
	require.Equal(t, "2.00000000", *f.creditView(t).FixedAvailable)
}

func TestGroupFixedCreditSeparateResetVersions(t *testing.T) {
	f := newBudgetFixture(t)
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("10"), ExpectedAvailable: "0"},
		&BudgetRuleInput{Period: budget.Daily, Mode: budget.Fixed, Limit: "10"}))
	for i, value := range []string{"8", "2", "8"} {
		amount := budgetAmount(t, value)
		require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, i+1, i+1, amount, nil))
		if i == 0 {
			_, _, err := f.service.Settle(f.ctx, i+1, &amount, nil)
			require.NoError(t, err)
			continue
		}
		_, err := f.admin.ResetBudget(f.ctx, "group", f.group.ID, BudgetResetInput{
			Periods: []budget.Period{budget.Daily}, Revision: f.creditView(t).Revision, OperationID: uuid.NewString(),
		})
		require.NoError(t, err)
	}
	for i, value := range []string{"2", "8"} {
		cost := budgetAmount(t, value)
		_, _, err := f.service.Settle(f.ctx, i+2, &cost, nil)
		require.NoError(t, err)
	}
	require.Equal(t, "10.00000000", *f.creditView(t).FixedAvailable)
}

func TestGroupFixedCreditActualCostAcrossReset(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		period                                    budget.Period
		used, estimate, actual, afterReset, fixed string
		late                                      bool
	}{
		{"above estimate", budget.Weekly, "0", "1", "2", "0", "10", false},
		{"other window still applies", budget.Weekly, "0", "1", "3", "9", "8", false},
		{"released before cost arrived", budget.Daily, "10", "4", "4", "0", "6", true},
		{"prior balance partly used", budget.Daily, "9", "4", "3", "0", "8", true},
		{"total only", budget.Total, "9", "4", "3", "0", "8", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBudgetFixture(t)
			f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("10"), ExpectedAvailable: "0"},
				&BudgetRuleInput{Period: budget.Daily, Mode: budget.Fixed, Limit: "10"},
				&BudgetRuleInput{Period: budget.Weekly, Mode: budget.Rolling, Limit: "20"}))
			reserve := func(id int, amount string) {
				require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, id, id, budgetAmount(t, amount), nil))
				require.NoError(t, f.service.MarkSent(f.ctx, id))
			}
			settle := func(id int, value string) {
				cost := budgetAmount(t, value)
				_, _, err := f.service.Settle(f.ctx, id, &cost, nil)
				require.NoError(t, err)
			}
			if tc.used != "0" {
				reserve(1, tc.used)
				settle(1, tc.used)
			}
			reserve(2, tc.estimate)
			_, err := f.admin.ResetBudget(f.ctx, "group", f.group.ID, BudgetResetInput{
				Periods: []budget.Period{tc.period}, Revision: f.creditView(t).Revision, OperationID: uuid.NewString(),
			})
			require.NoError(t, err)
			if tc.late {
				require.NoError(t, f.service.EndAttempt(f.ctx, 2))
				require.Equal(t, "0.00000000", *f.creditView(t).FixedReserved)
			}
			if tc.afterReset != "0" {
				reserve(3, tc.afterReset)
				settle(3, tc.afterReset)
			}
			settle(2, tc.actual)
			settle(2, tc.actual)
			v := f.creditView(t)
			require.Equal(t, tc.fixed+".00000000", *v.FixedAvailable)
			require.Equal(t, "0.00000000", *v.FixedReserved)
			if tc.period == budget.Daily {
				require.Equal(t, "0.00000000", v.Windows[1].Settled)
			}
		})
	}
}

func TestGroupFixedCreditActivationDuringTotalHold(t *testing.T) {
	f := newBudgetFixture(t)
	f.applyCreditRow(t, f.creditRow(t, nil, &BudgetRuleInput{Period: budget.Total, Mode: budget.Fixed, Limit: "10"}))
	amount := budgetAmount(t, "6")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, amount, nil))
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("5"), ExpectedAvailable: "0"}))
	v := f.creditView(t)
	require.Equal(t, "5.00000000", *v.FixedAvailable)
	require.Equal(t, "4.00000000", *v.Spendable)
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 2, 2, budgetAmount(t, "4"), nil))
	_, _, err := f.service.Settle(f.ctx, 1, &amount, nil)
	require.NoError(t, err)
	v = f.creditView(t)
	require.Equal(t, "1.00000000", *v.FixedAvailable)
	require.Equal(t, "4.00000000", *v.FixedReserved)
	require.NoError(t, f.service.EndAttempt(f.ctx, 2))
	require.Equal(t, "5.00000000", *f.creditView(t).FixedAvailable)
}

func TestGroupFixedCreditConcurrentMembers(t *testing.T) {
	f := newBudgetFixture(t)
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("2"), ExpectedAvailable: "0"},
		&BudgetRuleInput{Period: budget.Daily, Mode: budget.Fixed, Limit: "1"}))
	second := f.db.APIKey.Create().SetUserID(f.key.UserID).SetProjectID(f.key.ProjectID).SetGroupRef(f.group.ID).SetName("second").SetKey("second-fixture").SaveX(f.ctx)
	keys := []int{f.key.ID, second.ID}
	unit := budgetAmount(t, "1")
	var workers sync.WaitGroup
	errs := make([]error, 12)
	for i := range errs {
		workers.Go(func() {
			errs[i] = f.service.Reserve(f.ctx, f.key.ProjectID, keys[i%2], i+1, i+1, unit, nil)
		})
	}
	workers.Wait()
	accepted := 0
	for i, err := range errs {
		if err != nil {
			require.True(t, IsBudgetDenied(err), err)
			continue
		}
		accepted++
		_, _, err = f.service.Settle(f.ctx, i+1, &unit, nil)
		require.NoError(t, err)
	}
	require.Equal(t, 3, accepted)
	v := f.creditView(t)
	require.Equal(t, "1.00000000", v.Windows[1].Settled)
	require.Equal(t, "0.00000000", *v.FixedAvailable)
	require.Equal(t, "0.00000000", *v.FixedReserved)
}

func TestGroupFixedCreditAmountAndDisable(t *testing.T) {
	f := newBudgetFixture(t)
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("0.00000002"), ExpectedAvailable: "0"}))
	view := f.creditView(t)
	for _, invalid := range []FixedCreditInput{
		{Disable: true},
		{Balance: new("-1")},
		{Balance: new("0"), Delta: new("1")},
		{Delta: new("0")},
		{Delta: new("-+0.00000001")},
		{Delta: new("0.000000001")},
		{Delta: new("-0.00000003")},
	} {
		invalid.ExpectedAvailable = *view.FixedAvailable
		_, err := invalid.resolve(view)
		require.Error(t, err)
	}
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Delta: new("-0.00000002"), ExpectedAvailable: "0.00000002"}))
	require.ErrorContains(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, 1, nil), "fixed_credit")
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Disable: true, ExpectedAvailable: "0"}))
	view = f.creditView(t)
	require.Nil(t, view.FixedAvailable)
	require.Nil(t, view.Spendable)
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 2, 2, 1, nil))
}

func TestGroupFixedCreditUpgrade(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "group", f.group.ID, "10")
	cost := budgetAmount(t, "3")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, cost, nil))
	_, _, err := f.service.Settle(f.ctx, 1, &cost, nil)
	require.NoError(t, err)
	for _, stmt := range []string{"ALTER TABLE budget_postings DROP COLUMN fixed_amount", "ALTER TABLE budget_charges DROP COLUMN fixed_eligible"} {
		var result sql.Result
		require.NoError(t, f.db.Driver().Exec(f.ctx, stmt, []any{}, &result))
	}
	for range 2 {
		require.NoError(t, f.db.Schema.Create(f.ctx))
	}
	require.Zero(t, f.db.BudgetPosting.Query().OnlyX(f.ctx).FixedAmount)
	require.False(t, f.db.BudgetCharge.Query().OnlyX(f.ctx).FixedEligible)
	require.Nil(t, f.creditView(t).FixedAvailable)
	group := f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindGroup)).OnlyX(f.ctx)
	require.Equal(t, cost, group.State.Counters[budget.Total].Amount)
}
