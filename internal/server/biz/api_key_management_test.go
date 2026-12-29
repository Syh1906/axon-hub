package biz

import (
	"context"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"errors"

	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/apikeygroup"
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/ent/budgetchange"
	"github.com/looplj/axonhub/internal/ent/hook"
	"github.com/looplj/axonhub/internal/ent/intercept"
	"github.com/looplj/axonhub/internal/ent/role"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/ent/userproject"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/internal/objects"
	"sync"

	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/pkg/watcher"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/pkg/xcache/live"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
)

type recordingAPIKeyNotifier struct {
	watcher.Notifier[live.CacheEvent[string]]
	mu   sync.Mutex
	keys []string
}

func (r *recordingAPIKeyNotifier) Notify(ctx context.Context, ev live.CacheEvent[string]) error {
	r.mu.Lock()
	r.keys = append(r.keys, ev.Keys...)
	r.mu.Unlock()
	return r.Notifier.Notify(ctx, ev)
}

func (r *recordingAPIKeyNotifier) countKey(cacheKey string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, k := range r.keys {
		if k == cacheKey {
			count++
		}
	}
	return count
}

func TestKeyManagementAtomicRowsAndReplay(t *testing.T) {
	s, db := setupTestAPIKeyService(t, xcache.Config{Mode: xcache.ModeMemory})
	t.Cleanup(s.Stop)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	owner := db.User.Create().SetEmail("management@example.test").SetPassword("fixture").SetIsOwner(true).SaveX(ctx)
	p := db.Project.Create().SetName("management").SaveX(ctx)
	ctx = contexts.WithProjectID(contexts.WithUser(ctx, owner), p.ID)
	name, badName := "Recipient A", "Rollback"
	badRevision := 99
	patch := &KeyBudgetPatch{Rules: []*BudgetRuleInput{{Period: budget.Daily, Mode: budget.Fixed, Limit: "10", Minute: 0}}}
	rows := []*KeyManagementRow{
		{RowID: "a", Action: "createGroup", Name: &name, ShowChannelInSelfUsage: lo.ToPtr(true), Budget: patch, Keys: []*ManagedKeyInput{{Name: "Codex", Budget: patch}, {Name: "Claude"}}},
		{RowID: "bad", Action: "createGroup", Name: &badName, Budget: patch, Keys: []*ManagedKeyInput{{Name: "first", Budget: patch}, {Name: "second", Budget: &KeyBudgetPatch{Revision: &badRevision}}}},
	}
	results, err := s.ApplyKeyManagement(ctx, nil, "batch-1", rows)
	require.NoError(t, err)
	require.True(t, results[0].Success, results[0].Error)
	require.False(t, results[1].Success)
	require.Len(t, results[0].KeyIDs, 2)
	require.False(t, db.APIKeyGroup.Query().Where(apikeygroup.NameEQ(badName)).ExistX(ctx))
	require.False(t, db.APIKey.Query().Where(apikey.NameEQ("first")).ExistX(ctx))
	require.Equal(t, 2, db.BudgetAccount.Query().CountX(ctx), "失败行已写入的分组和密钥预算也必须回滚")
	replayed, err := s.ApplyKeyManagement(ctx, nil, "batch-1", rows[:1])
	require.NoError(t, err)
	require.Equal(t, results[0], replayed[0])
	receipts, err := s.KeyManagementResults(ctx, "batch-1")
	require.NoError(t, err)
	require.Len(t, receipts, 1)
	view, err := s.Budget(ctx, "group", results[0].GroupID)
	require.NoError(t, err)
	require.Equal(t, "10.00000000", view.Windows[1].Limit)
	groups, err := s.ManagedKeyGroups(ctx, "Codex", "all", 0, 20, true)
	require.NoError(t, err)
	require.Len(t, groups.Items, 1)
	require.Equal(t, 2, groups.Items[0].KeyCount)
	require.True(t, groups.Items[0].ShowChannelInSelfUsage, "creation must round-trip the setting")
	for i, window := range view.Windows {
		actual := groups.Items[0].Budget.Windows[i]
		require.Equal(t, window.Period, actual.Period)
		require.Equal(t, window.Limit, actual.Limit)
		require.Equal(t, window.Settled, actual.Settled)
		require.Equal(t, window.Reserved, actual.Reserved)
		require.Equal(t, window.Available, actual.Available)
	}
	key, err := s.Budget(ctx, "key", results[0].KeyIDs[0])
	require.NoError(t, err)
	require.Equal(t, "10.00000000", key.Windows[1].Limit)
	// A reused id with altered input cannot be used to create a second group.
	name = "Changed"
	rejected, err := s.ApplyKeyManagement(ctx, nil, "batch-1", rows[:1])
	require.NoError(t, err)
	require.False(t, rejected[0].Success)
	group := db.APIKeyGroup.GetX(ctx, results[0].GroupID)
	disabled, enabled := false, true
	member := db.APIKey.GetX(ctx, results[0].KeyIDs[0])
	member.Update().SetStatus(apikey.StatusDisabled).SaveX(ctx)
	update := &KeyManagementRow{RowID: "disable", Action: "updateGroup", TargetID: &group.ID, Revision: &group.Revision, Enabled: &disabled}
	out, err := s.ApplyKeyManagement(ctx, nil, "status", []*KeyManagementRow{update})
	require.NoError(t, err)
	require.True(t, out[0].Success, out[0].Error)
	require.ErrorIs(t, s.CheckAPIKeyGroupEnabled(ctx, member.ID, p.ID), ErrInvalidAPIKey)
	group = db.APIKeyGroup.GetX(ctx, group.ID)
	require.True(t, group.ShowChannelInSelfUsage, "an omitted field must remain unchanged")
	update.RowID = "enable"
	update.Revision = &group.Revision
	update.Enabled = &enabled
	update.ShowChannelInSelfUsage = lo.ToPtr(false)
	out, err = s.ApplyKeyManagement(ctx, nil, "status", []*KeyManagementRow{update})
	require.NoError(t, err)
	require.True(t, out[0].Success, out[0].Error)
	require.NoError(t, s.CheckAPIKeyGroupEnabled(ctx, member.ID, p.ID))
	require.False(t, db.APIKeyGroup.GetX(ctx, group.ID).ShowChannelInSelfUsage, "explicit false must disable visibility")
	require.Equal(t, apikey.StatusDisabled, db.APIKey.GetX(ctx, member.ID).Status)
}

func TestManagedGroupBudgetSummaryMatchesLedger(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "group", f.group.ID, "5")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 21, 21, budgetAmount(t, "2"), nil))
	cost := budgetAmount(t, "2")
	_, _, settleErr := f.service.Settle(f.ctx, 21, &cost, nil)
	require.NoError(t, settleErr)
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 22, 22, budgetAmount(t, "1"), nil))
	view, err := f.admin.Budget(f.ctx, "group", f.group.ID)
	require.NoError(t, err)
	views, err := f.admin.groupBudgetViews(f.ctx, f.key.ProjectID, []int{f.group.ID}, time.Now().UTC())
	require.NoError(t, err)
	for i, w := range view.Windows {
		actual := views[f.group.ID].Windows[i]
		require.Equal(t, w.Settled, actual.Settled)
		require.Equal(t, w.Reserved, actual.Reserved)
		require.Equal(t, w.Available, actual.Available)
	}
	group := f.db.APIKeyGroup.GetX(f.ctx, f.group.ID)
	result, err := f.admin.ApplyKeyManagement(f.ctx, nil, "patch-daily", []*KeyManagementRow{{RowID: "g", Action: "updateGroup", TargetID: &group.ID, Revision: &group.Revision, Budget: &KeyBudgetPatch{Revision: &view.Revision, Rules: []*BudgetRuleInput{{Period: budget.Daily, Mode: budget.Fixed, Limit: "10"}}}}})
	require.NoError(t, err)
	require.True(t, result[0].Success, result[0].Error)
	after, err := f.admin.Budget(f.ctx, "group", group.ID)
	require.NoError(t, err)
	for i, w := range after.Windows {
		require.Equal(t, view.Windows[i].Settled, w.Settled)
		require.Equal(t, view.Windows[i].Reserved, w.Reserved)
		if w.Period != budget.Daily {
			require.Equal(t, view.Windows[i].Limit, w.Limit)
		}
	}
}

func TestKeyManagementTemplateAndAccess(t *testing.T) {
	f := newBudgetFixture(t)
	templates := NewAPIKeyProfileTemplateService(APIKeyProfileTemplateServiceParams{Ent: f.db})
	template, err := templates.CreateTemplate(f.ctx, ent.CreateAPIKeyProfileTemplateInput{Name: "recipient-template", ProjectID: f.key.ProjectID}, &objects.APIKeyProfile{Name: "recipient-template"})
	require.NoError(t, err)
	rows := []*KeyManagementRow{{RowID: "k", Action: "createKey", GroupRef: &f.group.ID, Keys: []*ManagedKeyInput{{Name: "templated", TemplateID: &template.ID, AllowedIPs: []string{"127.0.0.1/32"}}}}}
	result, err := f.admin.ApplyKeyManagement(f.ctx, templates, "template", rows)
	require.NoError(t, err)
	require.True(t, result[0].Success, result[0].Error)
	key := f.db.APIKey.GetX(f.ctx, result[0].KeyIDs[0])
	require.Equal(t, "recipient-template", key.Profiles.ActiveProfile)
	require.Equal(t, []string{"127.0.0.1/32"}, key.AllowedIps)
	member := f.db.User.Create().SetEmail("member@example.test").SetPassword("fixture").SaveX(f.ctx)
	_, err = f.admin.ApplyKeyManagement(contexts.WithUser(f.ctx, member), templates, "denied", rows)
	require.Error(t, err)
	otherOwner := f.db.User.Create().SetEmail("other-owner@example.test").SetPassword("fixture").SetIsOwner(true).SaveX(f.ctx)
	receipts, err := f.admin.KeyManagementResults(contexts.WithUser(f.ctx, otherOwner), "template")
	require.NoError(t, err)
	require.Empty(t, receipts)
	other := f.db.Project.Create().SetName("foreign").SaveX(f.ctx)
	result, err = f.admin.ApplyKeyManagement(contexts.WithProjectID(f.ctx, other.ID), templates, "foreign", rows)
	require.NoError(t, err)
	require.False(t, result[0].Success)
}

func TestAPIKeyGroupSuspensionWithCachedCredential(t *testing.T) {
	f := newBudgetFixture(t)
	auth := &AuthService{APIKeyService: f.admin}
	_, err := auth.AuthenticateAPIKey(f.ctx, f.key.Key)
	require.NoError(t, err)
	f.group.Update().SetEnabled(false).SaveX(f.ctx)
	_, err = auth.AuthenticateAPIKey(f.ctx, f.key.Key)
	require.ErrorIs(t, err, ErrInvalidAPIKey)
	// Fresh membership is authoritative even when the credential cache is warm.
	f.key.Update().ClearGroupRef().SaveX(f.ctx)
	_, err = auth.AuthenticateAPIKey(f.ctx, f.key.Key)
	require.NoError(t, err)
}

func TestKeyManagementDestinationConflictsAndVersion(t *testing.T) {
	f := newBudgetFixture(t)
	other := f.db.APIKeyGroup.Create().SetProjectID(f.key.ProjectID).SetName("other").SaveX(f.ctx)
	key := f.db.APIKey.Create().SetProjectID(f.key.ProjectID).SetName(f.key.Name).SetUserID(f.key.UserID).SetKey("other-fixture").SetGroupRef(other.ID).SaveX(f.ctx)
	deletes := []*KeyManagementRow{{RowID: "a", Action: "deleteGroup", TargetID: &f.group.ID, Revision: &f.group.Revision}, {RowID: "b", Action: "deleteGroup", TargetID: &other.ID, Revision: &other.Revision}}
	preview, err := f.admin.PreviewKeyManagement(f.ctx, deletes)
	require.NoError(t, err)
	require.True(t, preview[0].Success)
	require.False(t, preview[1].Success)
	result, err := f.admin.ApplyKeyManagement(f.ctx, nil, "delete-conflict", deletes)
	require.NoError(t, err)
	require.True(t, result[0].Success, result[0].Error)
	require.False(t, result[1].Success)
	require.Equal(t, other.ID, *f.db.APIKey.GetX(f.ctx, key.ID).GroupRef)
	newName := "changed"
	update := &KeyManagementRow{RowID: "key", Action: "updateKey", TargetID: &key.ID, UpdatedAt: &key.UpdatedAt, Name: &newName}
	result, err = f.admin.ApplyKeyManagement(f.ctx, nil, "rename-key", []*KeyManagementRow{update})
	require.NoError(t, err)
	require.True(t, result[0].Success, result[0].Error)
	result, err = f.admin.ApplyKeyManagement(f.ctx, nil, "stale-key", []*KeyManagementRow{update})
	require.NoError(t, err)
	require.False(t, result[0].Success)
}

func TestManagedGroupPaginationAndAvailability(t *testing.T) {
	f := newBudgetFixture(t)
	other := f.db.APIKeyGroup.Create().SetProjectID(f.key.ProjectID).SetName("second").SaveX(f.ctx)
	first, err := f.admin.ManagedKeyGroups(f.ctx, "", "all", 0, 1, false)
	require.NoError(t, err)
	second, err := f.admin.ManagedKeyGroups(f.ctx, "", "all", 1, 1, false)
	require.NoError(t, err)
	require.Equal(t, 2, first.Total)
	require.Len(t, first.Items, 1)
	require.Len(t, second.Items, 1)
	require.NotEqual(t, first.Items[0].ID, second.Items[0].ID)
	// 已暂占全部额度的分组不能出现在“可用”筛选中。
	f.configure(t, "group", f.group.ID, "5")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 31, 31, budgetAmount(t, "5"), nil))
	available, err := f.admin.ManagedKeyGroups(f.ctx, "", "enabled", 0, 20, false)
	require.NoError(t, err)
	require.Len(t, available.Items, 1)
	require.Equal(t, other.ID, available.Items[0].ID)
	exhausted, err := f.admin.ManagedKeyGroups(f.ctx, "", "exhausted", 0, 20, false)
	require.NoError(t, err)
	require.Len(t, exhausted.Items, 1)
	require.Equal(t, f.group.ID, exhausted.Items[0].ID)
	other.Update().SetEnabled(false).SaveX(f.ctx)
	available, err = f.admin.ManagedKeyGroups(f.ctx, "", "enabled", 0, 20, false)
	require.NoError(t, err)
	require.Empty(t, available.Items)
}

func TestKeyManagementBudgetOperationActorIsolation(t *testing.T) {
	f := newBudgetFixture(t)
	other := f.db.User.Create().SetEmail("budget-actor@example.test").SetPassword("fixture").SetIsOwner(true).SaveX(f.ctx)
	owner, _ := contexts.GetUser(f.ctx)
	for i, actor := range []*ent.User{owner, other} {
		ctx := contexts.WithProjectID(contexts.WithUser(authz.WithTestBypass(ent.NewContext(context.Background(), f.db)), actor), f.key.ProjectID)
		name := []string{"actor-a", "actor-b"}[i]
		result, err := f.admin.ApplyKeyManagement(ctx, nil, "same-operation", []*KeyManagementRow{{RowID: "same-row", Action: "createGroup", Name: &name,
			Budget: &KeyBudgetPatch{Rules: []*BudgetRuleInput{{Period: budget.Daily, Mode: budget.Fixed, Limit: "10"}}}}})
		require.NoError(t, err)
		require.True(t, result[0].Success, result[0].Error)
	}
}

func TestKeyManagementAuthorizationWithoutBypass(t *testing.T) {
	f := newBudgetFixture(t)
	member := f.db.User.Create().SetEmail("no-management-access@example.test").SetPassword("fixture").SaveX(f.ctx)
	ctx := contexts.WithProjectID(contexts.WithUser(ent.NewContext(context.Background(), f.db), member), f.key.ProjectID)
	name := "must-not-be-created"
	rows := []*KeyManagementRow{{RowID: "denied", Action: "createGroup", Name: &name}}
	_, err := f.admin.PreviewKeyManagement(ctx, rows)
	require.Error(t, err)
	_, err = f.admin.ApplyKeyManagement(ctx, nil, "denied", rows)
	require.Error(t, err)
	_, err = f.admin.KeyManagementResults(ctx, "denied")
	require.Error(t, err)
	_, err = f.admin.ManagedKeyGroups(ctx, "", "all", 0, 20, false)
	require.Error(t, err)
	_, err = f.admin.ManagedGroupKeys(ctx, f.group.ID, 0, 20)
	require.Error(t, err)
	require.False(t, f.db.APIKeyGroup.Query().Where(apikeygroup.NameEQ(name)).ExistX(f.ctx))
}

func TestBidirectionalStaleOwnerCacheAcrossEndpoints(t *testing.T) {
	f := newBudgetFixture(t)
	projectID := f.key.ProjectID

	creator := f.db.User.Create().SetEmail("creator-p1a@example.test").SetPassword("fixture").SaveX(f.ctx)
	other := f.db.User.Create().SetEmail("other-p1a@example.test").SetPassword("fixture").SaveX(f.ctx)
	for _, u := range []*ent.User{creator, other} {
		f.db.UserProject.Create().SetUserID(u.ID).SetProjectID(projectID).SetScopes([]string{"read_api_keys", "write_api_keys", "write_users", "write_roles"}).SaveX(f.ctx)
	}
	personalKey := f.db.APIKey.Create().
		SetUserID(creator.ID).
		SetProjectID(projectID).
		SetKey("ah-p1a-personal").
		SetName("p1a-personal").
		SetType(apikey.TypePersonal).
		SetStatus(apikey.StatusEnabled).
		SaveX(f.ctx)
	noauthKey := f.db.APIKey.Create().
		SetUserID(creator.ID).
		SetProjectID(projectID).
		SetKey("ah-p1a-noauth").
		SetName("p1a-noauth").
		SetType(apikey.TypeNoauth).
		SetStatus(apikey.StatusEnabled).
		SaveX(f.ctx)

	// Direction 1: Stale cached user claims IsOwner=true, while DB has IsOwner=false.
	staleOwner := *other
	staleOwner.IsOwner = true
	staleOwnerCtx := contexts.WithProjectID(contexts.WithUser(authz.WithTestBypass(ent.NewContext(context.Background(), f.db)), &staleOwner), projectID)

	requireCoded := func(err error, code xerrors.ErrorCode) {
		t.Helper()
		var coded *xerrors.CodedError
		require.ErrorAs(t, err, &coded)
		require.Equal(t, code, coded.Code)
	}

	err := f.admin.DeleteAPIKeys(staleOwnerCtx, []int{personalKey.ID})
	requireCoded(err, xerrors.ErrCodeForbidden)

	newName := "hijack-name"
	row := []*KeyManagementRow{{RowID: "r1", Action: "updateKey", TargetID: &personalKey.ID, UpdatedAt: &personalKey.UpdatedAt, Name: &newName}}
	preview, err := f.admin.PreviewKeyManagement(staleOwnerCtx, row)
	require.NoError(t, err)
	require.False(t, preview[0].Success)
	require.Contains(t, preview[0].Error, "creator or a system owner")

	applied, err := f.admin.ApplyKeyManagement(staleOwnerCtx, nil, "stale-owner-apply", row)
	require.NoError(t, err)
	require.False(t, applied[0].Success)

	_, err = f.admin.UpdateAPIKey(staleOwnerCtx, personalKey.ID, ent.UpdateAPIKeyInput{Name: &newName})
	require.Error(t, err)

	_, err = f.admin.SaveBudget(staleOwnerCtx, "key", personalKey.ID, BudgetSettingsInput{
		Timezone:    "UTC",
		OperationID: "stale-budget-save",
		Rules:       []*BudgetRuleInput{{Period: budget.Daily, Mode: budget.Fixed, Limit: "5"}},
	})
	requireCoded(err, xerrors.ErrCodeForbidden)

	_, err = f.admin.PreviewBudgetReset(staleOwnerCtx, "key", personalKey.ID, BudgetResetInput{
		OperationID: "stale-budget-preview",
		Periods:     []budget.Period{budget.Daily},
		Options:     []*BudgetResetOption{{Period: budget.Daily, Action: budget.ClearUsage}},
	})
	requireCoded(err, xerrors.ErrCodeForbidden)

	// Direction 2: Stale cached user claims IsOwner=false, while DB has IsOwner=true.
	f.db.User.UpdateOneID(other.ID).SetIsOwner(true).ExecX(f.ctx)
	staleNonOwner := *other
	staleNonOwner.IsOwner = false
	staleNonOwnerCtx := contexts.WithProjectID(contexts.WithUser(authz.WithTestBypass(ent.NewContext(context.Background(), f.db)), &staleNonOwner), projectID)

	previewOK, err := f.admin.PreviewKeyManagement(staleNonOwnerCtx, row)
	require.NoError(t, err)
	require.True(t, previewOK[0].Success, previewOK[0].Error)

	fiveRules := []*BudgetRuleInput{
		{Period: budget.FiveHour, Mode: budget.Fixed, Limit: "0"},
		{Period: budget.Daily, Mode: budget.Fixed, Limit: "5"},
		{Period: budget.Weekly, Mode: budget.Fixed, Limit: "0"},
		{Period: budget.Monthly, Mode: budget.Fixed, Limit: "0"},
		{Period: budget.Total, Mode: budget.Fixed, Limit: "0"},
	}
	savedBudget, err := f.admin.SaveBudget(staleNonOwnerCtx, "key", personalKey.ID, BudgetSettingsInput{
		Timezone:    "UTC",
		OperationID: "fresh-owner-budget-save",
		Rules:       fiveRules,
	})
	require.NoError(t, err)
	require.NotNil(t, savedBudget)

	// noauth key is rejected across single-key budget, channel rates, and management even for authoritative system owner.
	_, err = f.admin.SaveBudget(staleNonOwnerCtx, "key", noauthKey.ID, BudgetSettingsInput{
		Timezone:    "UTC",
		OperationID: "noauth-budget",
		Rules:       []*BudgetRuleInput{{Period: budget.Daily, Mode: budget.Fixed, Limit: "5"}},
	})
	requireCoded(err, xerrors.ErrCodeForbidden)

	err = f.admin.SaveKeyChannelRates(staleNonOwnerCtx, &noauthKey.ID, nil, "", []*objects.KeyChannelRate{}, nil)
	requireCoded(err, xerrors.ErrCodeForbidden)

	noauthRow := []*KeyManagementRow{{RowID: "noauth", Action: "updateKey", TargetID: &noauthKey.ID, UpdatedAt: &noauthKey.UpdatedAt, Name: &newName}}
	noauthRes, err := f.admin.ApplyKeyManagement(staleNonOwnerCtx, nil, "noauth-mgmt", noauthRow)
	require.NoError(t, err)
	require.False(t, noauthRes[0].Success)

	// Authoritative system owner can delete another user's personal key even with stale cache IsOwner=false.
	require.NoError(t, f.admin.DeleteAPIKeys(staleNonOwnerCtx, []int{personalKey.ID}))
}

func TestApplyKeyManagement_PostWriteRollbackZeroCacheInvalidation(t *testing.T) {
	f := newBudgetFixture(t)
	projectID := f.key.ProjectID
	owner, _ := contexts.GetUser(f.ctx)
	ctx := contexts.WithProjectID(contexts.WithUser(authz.WithTestBypass(ent.NewContext(context.Background(), f.db)), owner), projectID)

	goodKey := f.db.APIKey.Create().
		SetUserID(owner.ID).
		SetProjectID(projectID).
		SetKey("ah-good-key").
		SetName("good-before").
		SetType(apikey.TypePersonal).
		SetStatus(apikey.StatusEnabled).
		SaveX(ctx)
	rollbackKey := f.db.APIKey.Create().
		SetUserID(owner.ID).
		SetProjectID(projectID).
		SetKey("ah-rollback-key").
		SetName("rollback-before").
		SetType(apikey.TypePersonal).
		SetStatus(apikey.StatusEnabled).
		SaveX(ctx)

	// Populate cache for both keys and record cross-instance invalidation broadcasts.
	notifierSpy := &recordingAPIKeyNotifier{Notifier: f.admin.apiKeyNotifier}
	f.admin.apiKeyNotifier = notifierSpy
	f.admin.APIKeyCache.Set(buildAPIKeyCacheKey(goodKey.Key), goodKey)
	f.admin.APIKeyCache.Set(buildAPIKeyCacheKey(rollbackKey.Key), rollbackKey)

	goodAfter := "good-after"
	rollbackAfter := "rollback-after"
	// Prove UpdateAPIKey actually executes inside the row tx and then force a
	// deterministic post-write failure on receipt creation for the rollback row.
	rollbackWriteReached := false
	f.db.APIKey.Use(hook.On(func(next ent.Mutator) ent.Mutator {
		return hook.APIKeyFunc(func(mCtx context.Context, m *ent.APIKeyMutation) (ent.Value, error) {
			if name, ok := m.Name(); ok && name == rollbackAfter {
				rollbackWriteReached = true
			}
			return next.Mutate(mCtx, m)
		})
	}, ent.OpUpdateOne))
	f.db.APIKeyOperation.Use(hook.On(func(next ent.Mutator) ent.Mutator {
		return hook.APIKeyOperationFunc(func(mCtx context.Context, m *ent.APIKeyOperationMutation) (ent.Value, error) {
			if rowID, ok := m.RowID(); ok && rowID == "rollback" {
				return nil, errors.New("injected post-write failure before commit")
			}
			return next.Mutate(mCtx, m)
		})
	}, ent.OpCreate))

	rows := []*KeyManagementRow{
		{
			RowID:     "good",
			Action:    "updateKey",
			TargetID:  &goodKey.ID,
			UpdatedAt: &goodKey.UpdatedAt,
			Name:      &goodAfter,
		},
		{
			RowID:     "rollback",
			Action:    "updateKey",
			TargetID:  &rollbackKey.ID,
			UpdatedAt: &rollbackKey.UpdatedAt,
			Name:      &rollbackAfter,
		},
	}

	results, err := f.admin.ApplyKeyManagement(ctx, nil, "post-write-rollback", rows)
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.True(t, results[0].Success, results[0].Error)
	require.False(t, results[1].Success)
	require.Equal(t, "operation failed due to an internal error", results[1].Error)
	require.True(t, rollbackWriteReached, "test must actually reach UpdateAPIKey before rolling back")

	// DB state: goodKey updated, rollbackKey untouched.
	require.Equal(t, goodAfter, f.db.APIKey.GetX(ctx, goodKey.ID).Name)
	require.Equal(t, "rollback-before", f.db.APIKey.GetX(ctx, rollbackKey.ID).Name)

	// Cache invalidation & cross-instance notification: goodKey invalidated and broadcast
	// exactly once (deduplicated); rollbackKey has zero local eviction and zero broadcasts.
	_, errGood := f.admin.APIKeyCache.Get(ctx, buildAPIKeyCacheKey(goodKey.Key))
	require.Error(t, errGood, "committed row must invalidate its cached key")
	cachedRollback, errRollback := f.admin.APIKeyCache.Get(ctx, buildAPIKeyCacheKey(rollbackKey.Key))
	require.NoError(t, errRollback, "rolled-back row must NOT invalidate its cached key")
	require.Equal(t, rollbackKey.ID, cachedRollback.ID)
	require.Equal(t, 1, notifierSpy.countKey(buildAPIKeyCacheKey(goodKey.Key)), "committed row must emit exactly one deduplicated cross-instance notification")
	require.Equal(t, 0, notifierSpy.countKey(buildAPIKeyCacheKey(rollbackKey.Key)), "rolled-back row must emit zero cross-instance notifications")

	// Idempotent replay of the committed row returns stored receipt without re-executing
	// UpdateAPIKey (reconciling cache invalidation once in case a prior process died pre-evict).
	replayUpdates := 0
	f.db.APIKey.Use(hook.On(func(next ent.Mutator) ent.Mutator {
		return hook.APIKeyFunc(func(mCtx context.Context, m *ent.APIKeyMutation) (ent.Value, error) {
			replayUpdates++
			return next.Mutate(mCtx, m)
		})
	}, ent.OpUpdateOne))
	replayed, err := f.admin.ApplyKeyManagement(ctx, nil, "post-write-rollback", rows[:1])
	require.NoError(t, err)
	require.Len(t, replayed, 1)
	require.True(t, replayed[0].Success)
	require.Equal(t, 0, replayUpdates, "idempotent replay must not re-run UpdateAPIKey")
	require.Equal(t, 0, notifierSpy.countKey(buildAPIKeyCacheKey(rollbackKey.Key)), "rolled-back key still has zero broadcasts")
}

func TestBudgetSaveAndResetRejectDeletedKeyUnderLock(t *testing.T) {
	allFiveRules := func(dailyLimit string) []*BudgetRuleInput {
		return []*BudgetRuleInput{
			{Period: budget.FiveHour, Mode: budget.Fixed, Limit: "0"},
			{Period: budget.Daily, Mode: budget.Fixed, Limit: dailyLimit},
			{Period: budget.Weekly, Mode: budget.Fixed, Limit: "0"},
			{Period: budget.Monthly, Mode: budget.Fixed, Limit: "0"},
			{Period: budget.Total, Mode: budget.Fixed, Limit: "0"},
		}
	}

	// Subcase 1: SaveBudget — key is alive during initial budgetOwnerWithUser, then
	// soft-deleted right when LockBudgetAccount queries the budget account under lock.
	t.Run("save races with concurrent delete under budget lock", func(t *testing.T) {
		f := newBudgetFixture(t)
		f.configure(t, "key", f.key.ID, "10")
		before, err := f.admin.Budget(f.ctx, "key", f.key.ID)
		require.NoError(t, err)
		changesBefore := f.db.BudgetChange.Query().CountX(f.ctx)

		// 1st APIKey query is budgetOwnerWithUser (sees live key); 2nd APIKey query is
		// verifyKeyLiveUnderBudgetLock inside RunAsHost on the tx client (simulates concurrent delete).
		keyQueryCount := 0
		raceTriggered := false
		f.db.APIKey.Intercept(intercept.TraverseAPIKey(func(qCtx context.Context, _ *ent.APIKeyQuery) error {
			keyQueryCount++
			if keyQueryCount == 2 && !raceTriggered {
				raceTriggered = true
				return ent.FromContext(qCtx).APIKey.UpdateOneID(f.key.ID).SetDeletedAt(int(time.Now().Unix())).Exec(qCtx)
			}
			return nil
		}))

		_, err = f.admin.SaveBudget(f.ctx, "key", f.key.ID, BudgetSettingsInput{
			Revision:    before.Revision,
			Timezone:    "UTC",
			OperationID: "save-race-under-lock",
			Rules:       allFiveRules("20"),
		})
		require.True(t, raceTriggered, "interceptor must fire at verifyKeyLiveUnderBudgetLock after initial owner check")
		var coded *xerrors.CodedError
		require.ErrorAs(t, err, &coded)
		require.Equal(t, xerrors.ErrCodeNotFound, coded.Code)

		// Budget revision and ledger must remain unchanged after rollback.
		acct := f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindKey), budgetaccount.OwnerIDEQ(f.key.ID)).OnlyX(f.ctx)
		require.Equal(t, int64(before.Revision), acct.Revision)
		require.Equal(t, changesBefore, f.db.BudgetChange.Query().Where(budgetchange.AccountIDEQ(acct.ID)).CountX(f.ctx))
	})

	// Subcase 2: ResetBudget — key is alive during initial budgetOwnerWithUser, then
	// soft-deleted right when LockBudgetAccount queries the budget account under lock.
	t.Run("reset races with concurrent delete under budget lock", func(t *testing.T) {
		f := newBudgetFixture(t)
		f.configure(t, "key", f.key.ID, "10")
		before, err := f.admin.Budget(f.ctx, "key", f.key.ID)
		require.NoError(t, err)
		changesBefore := f.db.BudgetChange.Query().CountX(f.ctx)

		keyQueryCount := 0
		raceTriggered := false
		f.db.APIKey.Intercept(intercept.TraverseAPIKey(func(qCtx context.Context, _ *ent.APIKeyQuery) error {
			keyQueryCount++
			if keyQueryCount == 2 && !raceTriggered {
				raceTriggered = true
				return ent.FromContext(qCtx).APIKey.UpdateOneID(f.key.ID).SetDeletedAt(int(time.Now().Unix())).Exec(qCtx)
			}
			return nil
		}))

		_, err = f.admin.ResetBudget(f.ctx, "key", f.key.ID, BudgetResetInput{
			Revision:    before.Revision,
			OperationID: "reset-race-under-lock",
			Periods:     []budget.Period{budget.Daily},
			Options:     []*BudgetResetOption{{Period: budget.Daily, Action: budget.ClearUsage}},
		})
		require.True(t, raceTriggered, "interceptor must fire at verifyKeyLiveUnderBudgetLock after initial owner check")
		var coded *xerrors.CodedError
		require.ErrorAs(t, err, &coded)
		require.Equal(t, xerrors.ErrCodeNotFound, coded.Code)

		acct := f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindKey), budgetaccount.OwnerIDEQ(f.key.ID)).OnlyX(f.ctx)
		require.Equal(t, int64(before.Revision), acct.Revision)
		require.Equal(t, changesBefore, f.db.BudgetChange.Query().Where(budgetchange.AccountIDEQ(acct.ID)).CountX(f.ctx))
	})
}

func TestDelegatedPluginAndRateAdminAuthoritativeRefresh(t *testing.T) {
	f := newBudgetFixture(t)
	projectID := f.key.ProjectID

	// 1. Delegated plugin with read/write API key grants can update its creator's own personal key
	//    without failing RunWithSystemBypass AND without escalating to owner on someone else's personal key.
	ownerUser := f.db.User.Create().SetEmail("plugin-owner@example.test").SetPassword("pw").SetIsOwner(true).SaveX(f.ctx)
	otherUser := f.db.User.Create().SetEmail("plugin-other@example.test").SetPassword("pw").SetIsOwner(false).SaveX(f.ctx)
	f.db.UserProject.Create().SetUserID(ownerUser.ID).SetProjectID(projectID).SetIsOwner(true).SaveX(f.ctx)
	f.db.UserProject.Create().SetUserID(otherUser.ID).SetProjectID(projectID).SetScopes([]string{string(scopes.ScopeReadAPIKeys), string(scopes.ScopeWriteAPIKeys)}).SaveX(f.ctx)

	ownerKey := f.db.APIKey.Create().
		SetName("plugin-own-personal").
		SetKey("ah-plugin-own").
		SetProjectID(projectID).
		SetUserID(ownerUser.ID).
		SetType(apikey.TypePersonal).
		SetStatus(apikey.StatusEnabled).
		SaveX(f.ctx)
	otherKey := f.db.APIKey.Create().
		SetName("plugin-other-personal").
		SetKey("ah-plugin-other").
		SetProjectID(projectID).
		SetUserID(otherUser.ID).
		SetType(apikey.TypePersonal).
		SetStatus(apikey.StatusEnabled).
		SaveX(f.ctx)

	baseOwnerCtx := contexts.WithProjectID(contexts.WithUser(ent.NewContext(authz.NewUserContext(context.Background(), ownerUser.ID), f.db), ownerUser), projectID)
	pluginCtx, err := authz.DelegatePlugin(baseOwnerCtx, 42, []string{string(scopes.ScopeReadAPIKeys), string(scopes.ScopeWriteAPIKeys)})
	require.NoError(t, err)

	// Plugin can update its own delegated user's personal key.
	renamed := "plugin-own-renamed"
	updated, err := f.admin.UpdateAPIKey(pluginCtx, ownerKey.ID, ent.UpdateAPIKeyInput{Name: &renamed})
	require.NoError(t, err)
	require.Equal(t, renamed, updated.Name)

	// Plugin MUST NOT inherit ownerUser.IsOwner to modify another user's personal key.
	otherRenamed := "plugin-escalated"
	_, err = f.admin.UpdateAPIKey(pluginCtx, otherKey.ID, ent.UpdateAPIKeyInput{Name: &otherRenamed})
	require.Error(t, err)
	require.Contains(t, err.Error(), "personal API key can only be modified")

	// 2. Demoted former owner with stale cached IsOwner=true MUST be rejected by SaveKeyChannelRates.
	demoted := f.db.User.Create().SetEmail("demoted-rate@example.test").SetPassword("pw").SetIsOwner(false).SaveX(f.ctx)
	f.db.UserProject.Create().SetUserID(demoted.ID).SetProjectID(projectID).SetScopes([]string{string(scopes.ScopeReadAPIKeys), string(scopes.ScopeWriteAPIKeys)}).SaveX(f.ctx)
	demotedKey := f.db.APIKey.Create().
		SetName("demoted-personal").
		SetKey("ah-demoted-personal").
		SetProjectID(projectID).
		SetUserID(demoted.ID).
		SetType(apikey.TypePersonal).
		SetStatus(apikey.StatusEnabled).
		SaveX(f.ctx)
	staleOwnerCopy := *demoted
	staleOwnerCopy.IsOwner = true
	staleOwnerCtx := authz.WithTestBypass(contexts.WithProjectID(contexts.WithUser(ent.NewContext(context.Background(), f.db), &staleOwnerCopy), projectID))
	err = f.admin.SaveKeyChannelRates(staleOwnerCtx, &demotedKey.ID, nil, "any-rev", nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "write_channels")
}

func TestRoleScopesCreateOnlyAndModelMappingsAndSearchAndPreflight(t *testing.T) {
	f := newBudgetFixture(t)
	projectID := f.key.ProjectID

	// 1. Role.scopes normalized on CreateRole (nil -> []), preserved on name-only UpdateRole, cleared on explicit empty slice.
	userSvc := NewUserService(UserServiceParams{Ent: f.db, CacheConfig: xcache.Config{Mode: xcache.ModeMemory}})
	roleSvc := NewRoleService(RoleServiceParams{Ent: f.db, UserService: userSvc})

	projLevel := role.LevelProject
	createdNil, err := roleSvc.CreateRole(f.ctx, ent.CreateRoleInput{
		Name:      "nil-scopes-role",
		Level:     &projLevel,
		ProjectID: &projectID,
		Scopes:    nil,
	})
	require.NoError(t, err)
	require.NotNil(t, createdNil.Scopes)
	require.Empty(t, createdNil.Scopes)

	createdWithScopes, err := roleSvc.CreateRole(f.ctx, ent.CreateRoleInput{
		Name:      "keep-scopes-role",
		Level:     &projLevel,
		ProjectID: &projectID,
		Scopes:    []string{"read_api_keys"},
	})
	require.NoError(t, err)
	renamed := "keep-scopes-role-renamed"
	afterRename, err := roleSvc.UpdateRole(f.ctx, createdWithScopes.ID, ent.UpdateRoleInput{Name: &renamed})
	require.NoError(t, err)
	require.Equal(t, []string{"read_api_keys"}, afterRename.Scopes, "UpdateRole without Scopes must preserve existing scopes")

	afterExplicitClear, err := roleSvc.UpdateRole(f.ctx, createdWithScopes.ID, ent.UpdateRoleInput{Scopes: []string{}})
	require.NoError(t, err)
	require.NotNil(t, afterExplicitClear.Scopes)
	require.Empty(t, afterExplicitClear.Scopes)

	// 2. ModelMappings nil normalized to [] across UpdateAPIKeyProfiles, CreateTemplate, UpdateTemplate, LoadTemplate.
	tmplSvc := NewAPIKeyProfileTemplateService(APIKeyProfileTemplateServiceParams{Ent: f.db})
	tpl, err := tmplSvc.CreateTemplate(f.ctx, ent.CreateAPIKeyProfileTemplateInput{
		Name:      "nil-mappings-tpl",
		ProjectID: projectID,
	}, &objects.APIKeyProfile{Name: "nil-mappings-tpl", ModelMappings: nil})
	require.NoError(t, err)
	require.NotNil(t, tpl.Profile.ModelMappings)
	require.Empty(t, tpl.Profile.ModelMappings)

	loadedKey, err := tmplSvc.LoadTemplate(f.ctx, tpl.ID, f.key.ID)
	require.NoError(t, err)
	require.NotNil(t, loadedKey.Profiles)
	require.NotEmpty(t, loadedKey.Profiles.Profiles)
	require.NotNil(t, loadedKey.Profiles.Profiles[0].ModelMappings)

	updatedKey, err := f.admin.UpdateAPIKeyProfiles(f.ctx, f.key.ID, objects.APIKeyProfiles{
		ActiveProfile: "default",
		Profiles:      []objects.APIKeyProfile{{Name: "default", ModelMappings: nil}},
	})
	require.NoError(t, err)
	require.NotNil(t, updatedKey.Profiles.Profiles[0].ModelMappings)

	// 3. ManagedKeyGroups search excludes archived and noauth keys.
	archivedGroup := f.db.APIKeyGroup.Create().SetProjectID(projectID).SetName("Hidden Search Group").SaveX(f.ctx)
	owner, _ := contexts.GetUser(f.ctx)
	f.db.APIKey.Create().
		SetUserID(owner.ID).
		SetProjectID(projectID).
		SetGroupRef(archivedGroup.ID).
		SetKey("ah-archived-needle").
		SetName("unique-archived-needle").
		SetStatus(apikey.StatusArchived).
		SetType(apikey.TypePersonal).
		SaveX(f.ctx)
	f.db.APIKey.Create().
		SetUserID(owner.ID).
		SetProjectID(projectID).
		SetGroupRef(archivedGroup.ID).
		SetKey("ah-noauth-needle").
		SetName("unique-noauth-needle").
		SetStatus(apikey.StatusEnabled).
		SetType(apikey.TypeNoauth).
		SaveX(f.ctx)

	resArchived, err := f.admin.ManagedKeyGroups(f.ctx, "unique-archived-needle", "all", 0, 20, true)
	require.NoError(t, err)
	require.Empty(t, resArchived.Items, "archived key names must not match group search")

	resNoauth, err := f.admin.ManagedKeyGroups(f.ctx, "unique-noauth-needle", "all", 0, 20, true)
	require.NoError(t, err)
	require.Empty(t, resNoauth.Items, "noauth key names must not match group search")

	// 4. PreviewKeyManagement enforces user-key admin check & service_account scope grant check.
	regular := f.db.User.Create().SetEmail("regular-preflight@example.test").SetPassword("fixture").SaveX(f.ctx)
	f.db.UserProject.Create().
		SetUserID(regular.ID).
		SetProjectID(projectID).
		SetScopes([]string{"read_api_keys", "write_api_keys"}).
		SaveX(f.ctx)
	regularCtx := contexts.WithProjectID(contexts.WithUser(authz.WithTestBypass(ent.NewContext(context.Background(), f.db)), regular), projectID)
	zeroGroup := 0
	previewRes, err := f.admin.PreviewKeyManagement(regularCtx, []*KeyManagementRow{
		{
			RowID:    "user-denied",
			Action:   "createKey",
			GroupRef: &zeroGroup,
			Keys:     []*ManagedKeyInput{{Name: "proj-key", Type: "user"}},
		},
		{
			RowID:    "sa-denied",
			Action:   "createKey",
			GroupRef: &zeroGroup,
			Keys:     []*ManagedKeyInput{{Name: "sa-key", Type: "service_account", Scopes: []string{"write_users"}}},
		},
	})
	require.NoError(t, err)
	require.Len(t, previewRes, 2)
	require.False(t, previewRes[0].Success)
	require.Contains(t, previewRes[0].Error, "only project owner or admin")
	require.False(t, previewRes[1].Success)
	require.Contains(t, previewRes[1].Error, "insufficient permissions")
}

func TestAuthoritativeUserDeactivationPluginRevocationAndCodedWriteGuards(t *testing.T) {
	f := newBudgetFixture(t)
	projectID := f.key.ProjectID

	// 1. Deactivated user with stale active JWT cache is rejected immediately.
	deactivated := f.db.User.Create().
		SetEmail("deactivated-auth@example.test").
		SetPassword("pw").
		SetStatus(user.StatusDeactivated).
		SetIsOwner(true).
		SaveX(f.ctx)
	f.db.UserProject.Create().SetUserID(deactivated.ID).SetProjectID(projectID).SetIsOwner(true).SaveX(f.ctx)
	staleActive := *deactivated
	staleActive.Status = user.StatusActivated
	deactivatedCtx := contexts.WithProjectID(contexts.WithUser(authz.WithTestBypass(ent.NewContext(context.Background(), f.db)), &staleActive), projectID)
	_, err := f.admin.UpdateAPIKeyStatus(deactivatedCtx, f.key.ID, apikey.StatusDisabled)
	require.Error(t, err)
	var coded *xerrors.CodedError
	require.ErrorAs(t, err, &coded)
	require.Equal(t, xerrors.ErrCodeForbidden, coded.Code)

	// 2. Delegated plugin recomputes its restricted view from fresh DB roles when a role is revoked.
	delegator := f.db.User.Create().SetEmail("plugin-revoke@example.test").SetPassword("pw").SetIsOwner(false).SaveX(f.ctx)
	f.db.UserProject.Create().
		SetUserID(delegator.ID).
		SetProjectID(projectID).
		SetScopes([]string{string(scopes.ScopeReadAPIKeys), string(scopes.ScopeWriteAPIKeys)}).
		SaveX(f.ctx)
	delegatorLoaded := f.db.User.Query().Where(user.IDEQ(delegator.ID)).WithRoles().WithProjectUsers().OnlyX(f.ctx)
	delegatorKey := f.db.APIKey.Create().
		SetName("delegator-personal").
		SetKey("ah-delegator-personal").
		SetProjectID(projectID).
		SetUserID(delegator.ID).
		SetType(apikey.TypePersonal).
		SetStatus(apikey.StatusEnabled).
		SaveX(f.ctx)

	baseCtx := contexts.WithProjectID(contexts.WithUser(ent.NewContext(authz.NewUserContext(context.Background(), delegator.ID), f.db), delegatorLoaded), projectID)
	pluginCtx, err := authz.DelegatePlugin(baseCtx, 77, []string{string(scopes.ScopeReadAPIKeys), string(scopes.ScopeWriteAPIKeys)})
	require.NoError(t, err)

	// Revoke write_api_keys in DB while pluginCtx still carries the old delegated view.
	f.db.UserProject.Update().
		Where(userproject.UserIDEQ(delegator.ID), userproject.ProjectIDEQ(projectID)).
		SetScopes([]string{string(scopes.ScopeReadAPIKeys)}).
		ExecX(f.ctx)

	refreshedCtx, refreshedUser, err := f.admin.resolveAuthoritativeUser(pluginCtx)
	require.NoError(t, err)
	require.NotNil(t, refreshedUser)
	require.False(t, refreshedUser.IsOwner)
	require.False(t, scopes.EffectiveProjectScope(refreshedCtx, refreshedUser, projectID, scopes.ScopeWriteAPIKeys))
	require.True(t, scopes.EffectiveProjectScope(refreshedCtx, refreshedUser, projectID, scopes.ScopeReadAPIKeys))
	// Attempting an actual write through the stale pluginCtx must fail and leave DB unchanged.
	revokedRename := "should-not-persist"
	_, err = f.admin.UpdateAPIKey(pluginCtx, delegatorKey.ID, ent.UpdateAPIKeyInput{Name: &revokedRename})
	require.Error(t, err)
	require.Equal(t, "delegator-personal", f.db.APIKey.GetX(f.ctx, delegatorKey.ID).Name)

	// 3. Direct api_key.go write endpoints return structured CodedError for noauth and other users' personal keys.
	other := f.db.User.Create().SetEmail("other-guard@example.test").SetPassword("pw").SetIsOwner(false).SaveX(f.ctx)
	f.db.UserProject.Create().
		SetUserID(other.ID).
		SetProjectID(projectID).
		SetScopes([]string{string(scopes.ScopeReadAPIKeys), string(scopes.ScopeWriteAPIKeys)}).
		SaveX(f.ctx)
	otherCtx := contexts.WithProjectID(contexts.WithUser(authz.WithTestBypass(ent.NewContext(context.Background(), f.db)), other), projectID)

	noauthKey := f.db.APIKey.Create().
		SetName("guard-noauth").
		SetKey("ah-guard-noauth").
		SetProjectID(projectID).
		SetUserID(delegator.ID).
		SetType(apikey.TypeNoauth).
		SetStatus(apikey.StatusEnabled).
		SaveX(f.ctx)

	for _, call := range []struct {
		name     string
		expected string
		fn       func() error
	}{
		{"UpdateAPIKey personal", "api_key_personal_owner", func() error {
			n := "hijack"
			_, err := f.admin.UpdateAPIKey(otherCtx, delegatorKey.ID, ent.UpdateAPIKeyInput{Name: &n})
			return err
		}},
		{"UpdateAPIKeyStatus noauth", "api_key_noauth", func() error {
			_, err := f.admin.UpdateAPIKeyStatus(otherCtx, noauthKey.ID, apikey.StatusDisabled)
			return err
		}},
		{"UpdateAPIKeyProfiles personal", "api_key_personal_owner", func() error {
			_, err := f.admin.UpdateAPIKeyProfiles(otherCtx, delegatorKey.ID, objects.APIKeyProfiles{ActiveProfile: "default"})
			return err
		}},
		{"RotateAPIKey noauth", "api_key_noauth", func() error {
			_, err := f.admin.RotateAPIKey(otherCtx, noauthKey.ID)
			return err
		}},
		{"BulkDisableAPIKeys personal", "api_key_personal_owner", func() error {
			return f.admin.BulkDisableAPIKeys(otherCtx, []int{delegatorKey.ID})
		}},
	} {
		t.Run(call.name, func(t *testing.T) {
			err := call.fn()
			require.Error(t, err)
			var ce *xerrors.CodedError
			require.ErrorAs(t, err, &ce)
			require.Equal(t, xerrors.ErrCodeForbidden, ce.Code)
			require.Equal(t, call.expected, ce.Extensions["resource"])
		})
	}

	// 4. LoadTemplate normalizes pre-existing nil modelMappings on target key's historical profiles.
	legacyKey := f.db.APIKey.Create().
		SetName("legacy-null-mappings").
		SetKey("ah-legacy-null-mappings").
		SetProjectID(projectID).
		SetUserID(delegator.ID).
		SetType(apikey.TypePersonal).
		SetStatus(apikey.StatusEnabled).
		SetProfiles(&objects.APIKeyProfiles{
			ActiveProfile: "Legacy",
			Profiles:      []objects.APIKeyProfile{{Name: "Legacy", ModelMappings: nil}},
		}).
		SaveX(f.ctx)
	tpl := f.db.APIKeyProfileTemplate.Create().
		SetProjectID(projectID).
		SetName("NewTpl").
		SetProfile(&objects.APIKeyProfile{Name: "NewTpl", ModelMappings: nil}).
		SaveX(f.ctx)
	tplSvc := NewAPIKeyProfileTemplateService(APIKeyProfileTemplateServiceParams{Ent: f.db})
	loadedKey, err := tplSvc.LoadTemplate(f.ctx, tpl.ID, legacyKey.ID)
	require.NoError(t, err)
	require.Len(t, loadedKey.Profiles.Profiles, 2)
	for _, p := range loadedKey.Profiles.Profiles {
		require.NotNil(t, p.ModelMappings)
	}

	// 5. runManagementRowTx explicitly refuses running inside an outer transaction.
	tx, err := f.db.Tx(f.ctx)
	require.NoError(t, err)
	outerTxCtx := ent.NewContext(ent.NewTxContext(f.ctx, tx), tx.Client())
	_, unknownErr := f.admin.runManagementRowTx(outerTxCtx, nil, func(context.Context) error { return nil })
	require.NoError(t, tx.Rollback())
	require.Error(t, unknownErr)
	require.Contains(t, unknownErr.Error(), "outer transaction")

	// 6. Concurrent resolveAuthoritativeUser calls on a shared container isolate their containers
	// and never mutate the parent container's User pointer.
	staleParentUser := *delegatorLoaded
	staleParentUser.Email = "stale-parent-sentinel@example.test"
	sharedCtx := contexts.EnsureContainer(contexts.WithProjectID(contexts.WithUser(f.ctx, &staleParentUser), projectID))
	type isoResult struct {
		user *ent.User
		err  error
	}
	results := make(chan isoResult, 8)
	for range 8 {
		go func() {
			nextCtx, u, e := f.admin.resolveAuthoritativeUser(sharedCtx)
			if e == nil {
				got, _ := contexts.GetUser(nextCtx)
				if got != u {
					e = errors.New("isolated context did not expose refreshed user")
				}
			}
			results <- isoResult{user: u, err: e}
		}()
	}
	for range 8 {
		res := <-results
		require.NoError(t, res.err)
		require.NotNil(t, res.user)
		require.NotSame(t, &staleParentUser, res.user)
		require.Equal(t, delegator.Email, res.user.Email)
	}
	parentAfter, ok := contexts.GetUser(sharedCtx)
	require.True(t, ok)
	require.Same(t, &staleParentUser, parentAfter)
}
