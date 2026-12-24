package biz

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/apikeygroup"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/ent/usagearchive"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/scopes"
)

// Management uses the signed-in user and explicit project, never a member key.
// Disabled/empty groups can therefore inspect their permitted historical usage.
func (s *APIKeyService) managedUsageGroup(ctx context.Context, groupRef int) (int, *ent.APIKeyGroup, error) {
	if user, ok := contexts.GetUser(ctx); !ok || user == nil {
		return 0, nil, fmt.Errorf("authenticated user is required")
	}
	if err := authz.RequireScope(ctx, scopes.ScopeReadAPIKeys); err != nil {
		return 0, nil, err
	}
	projectID, err := s.groupProject(ctx, false)
	if err != nil {
		return 0, nil, err
	}
	if groupRef < 0 {
		return 0, nil, fmt.Errorf("invalid group")
	}
	if groupRef == 0 {
		return projectID, nil, nil
	}
	group, err := s.entFromContext(ctx).APIKeyGroup.Query().Where(apikeygroup.IDEQ(groupRef), apikeygroup.ProjectIDEQ(projectID)).Only(ctx)
	return projectID, group, err
}

func (s *APIKeyService) ManagedGroupUsageMeta(ctx context.Context, system *SystemService, groupRef int) (*SelfUsageMeta, error) {
	_, group, err := s.managedUsageGroup(ctx, groupRef)
	if err != nil {
		return nil, err
	}
	return authz.RunWithSystemBypass(ctx, "managed-group-usage-settings", func(ctx context.Context) (*SelfUsageMeta, error) {
		settings, err := system.GeneralSettings(ctx)
		if err != nil {
			return nil, err
		}
		meta := &SelfUsageMeta{APIKeyType: "group", CurrencyCode: settings.CurrencyCode, CurrencyDisplayDecimals: settings.CurrencyDisplayDecimals, Timezone: system.TimeLocation(ctx).String(), MaxRangeDays: selfUsageMaxRangeDays}
		if group != nil {
			meta.GroupName = &group.Name
			meta.APIKeyName = group.Name
		}
		return meta, nil
	})
}

const managedGroupMonthView = "managed-group-month"

// ManagedGroupMonth 只返回当前用户有权查看的分组，费用与未计价请求数沿用月榜口径。
func (s *APIKeyService) ManagedGroupMonth(ctx context.Context, stats *ConsumptionService, groupRef int) (*ConsumptionResult, error) {
	project, group, err := s.managedUsageGroup(contexts.WithPrimaryRead(ctx), groupRef)
	if err != nil {
		return nil, err
	}
	if group == nil {
		return nil, fmt.Errorf("a managed group is required")
	}
	// 项目内各组共享月度查询和缓存，避免精简后的结果覆盖完整榜单。
	filter := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKeyGroup, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodMonth, OmitPerformance: true}
	result, err := stats.query(ctx, filter, managedGroupMonthView, project)
	if err != nil {
		return nil, err
	}
	entry := &ConsumptionEntry{ID: objects.GUID{Type: ent.TypeAPIKeyGroup, ID: groupRef}, Name: group.Name}
	for _, row := range result.Entries {
		if row.ID.ID == groupRef {
			entry.Metrics = row.Metrics
			break
		}
	}
	return &ConsumptionResult{
		Entries: []*ConsumptionEntry{entry}, ResolvedAt: result.ResolvedAt, GeneratedAt: result.GeneratedAt,
		RangeStart: result.RangeStart, RangeEnd: result.RangeEnd, Timezone: result.Timezone, CurrencyCode: result.CurrencyCode,
	}, nil
}

// 同一条查询合计在线和归档请求，避免归档过程中重复或遗漏账单。
func (s *ConsumptionService) groupMonthFacts(ctx context.Context, projectID int, start, end time.Time) (*consumptionFacts, error) {
	var rows []consumptionGroup
	err := s.client.Request.Query().Modify(func(q *sql.Selector) {
		q.From(groupMonthRequests(q.Dialect(), projectID, start, end))
		key := sql.Table(apikey.Table)
		q.Join(key).OnP(sql.And(sql.ColumnsEQ(q.C("api_key_id"), key.C("id")), sql.ColumnsEQ(q.C("project_id"), key.C("project_id"))))
		group := key.C("group_ref")
		bills := usageHistory(q.Dialect()).As("bill")
		q.LeftJoin(bills).OnP(sql.And(sql.ColumnsEQ(q.C("id"), bills.C("request_id")), sql.ColumnsEQ(q.C("project_id"), bills.C("project_id"))))

		// 有账单时按每次尝试计费。仅在账单全部缺失时使用请求快照。
		amount := CallerCostColumn(bills)
		noBill := bills.C("request_id") + " IS NULL"
		cost := "CASE WHEN " + noBill + " THEN " + q.C("saved_cost") + " ELSE " + amount + " END"
		if q.Dialect() == dialect.Postgres {
			// 整月逐笔累加浮点数时，小额账单的误差可能影响第八位小数。
			cost = "CAST((" + cost + ") AS numeric)"
		}
		priced := "(" + amount + ") IS NOT NULL OR (" + noBill + " AND " + q.C("saved_complete") + ")"
		q.Where(sql.NotNull(group)).GroupBy(group).Select(
			sql.As(group, "entity_id"),
			sql.As("COALESCE(SUM("+cost+"), 0)", "cost"),
			sql.As("COUNT(DISTINCT CASE WHEN "+priced+" THEN NULL ELSE "+q.C("id")+" END)", "unpriced_requests"),
		)
	}).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("query group monthly costs: %w", err)
	}
	return &consumptionFacts{rows: rows}, nil
}

func groupMonthRequests(dialect string, projectID int, start, end time.Time) *sql.Selector {
	d := sql.Dialect(dialect)
	r := sql.Table(request.Table)
	r.SetDialect(dialect)
	live := d.Select(r.C("id"), r.C("project_id"), r.C("api_key_id"), "NULL AS saved_cost", "FALSE AS saved_complete").From(r)
	live.Where(sql.And(
		sql.EQ(r.C("project_id"), projectID), sql.GTE(r.C("created_at"), start), sql.LT(r.C("created_at"), end),
		sql.In(r.C("status"), string(request.StatusCompleted), string(request.StatusFailed), string(request.StatusCanceled)),
	))
	excludeArchivedRequests(live)

	a := sql.Table(usagearchive.Table)
	a.SetDialect(dialect)
	complete := "(" + a.C("billing_version") + " = " + strconv.Itoa(requestBillingVersion) + " AND " + a.C("pricing_complete") + ")"
	archived := d.Select(sql.As(a.C("request_id"), "id"), a.C("project_id"), a.C("api_key_id"),
		sql.As(a.C("total_cost"), "saved_cost"), sql.As(complete, "saved_complete")).From(a)
	archived.Where(sql.And(
		sql.EQ(a.C("kind"), string(usagearchive.KindRequest)), sql.EQ(a.C("project_id"), projectID),
		sql.GTE(a.C("occurred_at"), start), sql.LT(a.C("occurred_at"), end),
	))
	return live.UnionAll(archived).As(request.Table)
}

func (s *APIKeyService) managedGroupUsageScope(ctx context.Context, system *SystemService, groupRef int, start, end string) (selfUsageScope, time.Time, error) {
	projectID, group, err := s.managedUsageGroup(ctx, groupRef)
	if err != nil {
		return selfUsageScope{}, time.Time{}, err
	}
	first, last, err := selfUsageDateRange(start, end, system.TimeLocation(ctx))
	if err != nil {
		return selfUsageScope{}, time.Time{}, err
	}
	scope := selfUsageScope{id: fmt.Sprintf("managed-group:%d:%d", projectID, groupRef), projectID: projectID, start: first.UTC(), end: last.AddDate(0, 0, 1).UTC()}
	q := s.entFromContext(ctx).APIKey.Query().Where(apikey.ProjectIDEQ(projectID))
	if group != nil {
		q.Where(apikey.GroupRefEQ(group.ID))
		scope.groupName, scope.apiKeyName = &group.Name, group.Name
		scope.channelVisible = group.ShowChannelInSelfUsage
	} else {
		q.Where(apikey.GroupRefIsNil())
	}
	// Deleted credentials still own historical requests and usage.
	scope.keyIDs, err = q.IDs(schematype.SkipSoftDelete(ctx))
	scope.includeMembershipInID()
	return scope, first, err
}

func (s *APIKeyService) ManagedGroupUsageStats(ctx context.Context, system *SystemService, groupRef int, start, end string, sessionID string) (*SelfUsageStats, error) {
	scope, first, err := s.managedGroupUsageScope(ctx, system, groupRef, start, end)
	if err != nil {
		return nil, err
	}
	scope.sessionID = strings.TrimSpace(sessionID)
	return NewSelfUsageService(s.entFromContext(ctx), system).statsForScope(ctx, scope, first, start, end)
}

func (s *APIKeyService) ManagedGroupUsageRequests(ctx context.Context, system *SystemService, groupRef int, start, end string, model *string, status string, page, pageSize int, sessionID string, after *SelfUsageRequestCursor) (*SelfUsageRequestPage, error) {
	scope, _, err := s.managedGroupUsageScope(ctx, system, groupRef, start, end)
	if err != nil {
		return nil, err
	}
	scope.sessionID = strings.TrimSpace(sessionID)
	return NewSelfUsageService(s.entFromContext(ctx), system).requestsForScope(ctx, scope, model, status, page, pageSize, after)
}
