package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/shopspring/decimal"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/apikeygroup"
	"github.com/looplj/axonhub/internal/ent/consumptionsnapshot"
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

type groupBillingRange struct {
	start, end time.Time
}

// 月度摘要只读取日榜的分组合计。指针用于区分缺失字段和明确的零值。
type groupBillingDay struct {
	RangeStart   time.Time               `json:"rangeStart"`
	RangeEnd     time.Time               `json:"rangeEnd"`
	Timezone     string                  `json:"timezone"`
	CurrencyCode string                  `json:"currencyCode"`
	GroupCosts   map[int]decimal.Decimal `json:"groupCosts"`
	Entries      []struct {
		ID      objects.GUID `json:"id"`
		Metrics struct {
			TotalCost            *float64 `json:"totalCost"`
			PricedRequestCount   *int     `json:"pricedRequestCount"`
			UnpricedRequestCount *int     `json:"unpricedRequestCount"`
		} `json:"metrics"`
	} `json:"entries"`
}

func (d *groupBillingDay) decode(payload []byte, start time.Time, currency string) bool {
	if json.Unmarshal(payload, d) != nil || !d.RangeStart.Equal(start) || !d.RangeEnd.Equal(nextConsumptionDay(start)) ||
		d.Timezone != start.Location().String() || d.CurrencyCode != currency ||
		d.Entries == nil || len(d.Entries) != len(d.GroupCosts) {
		return false
	}
	seen := make(map[int]bool, len(d.Entries))
	for _, entry := range d.Entries {
		id := entry.ID.ID
		amount, ok := d.GroupCosts[id]
		if entry.ID.Type != ent.TypeAPIKeyGroup || id <= 0 || seen[id] || !ok ||
			entry.Metrics.TotalCost == nil || amount.InexactFloat64() != *entry.Metrics.TotalCost ||
			entry.Metrics.PricedRequestCount == nil || *entry.Metrics.PricedRequestCount < 0 ||
			entry.Metrics.UnpricedRequestCount == nil || *entry.Metrics.UnpricedRequestCount < 0 {
			return false
		}
		seen[id] = true
	}
	return true
}

// 修订、日榜和补查的账单须来自同一数据库快照，避免补账或移组时混用不同版本。
func (s *ConsumptionService) groupMonthFacts(ctx context.Context, projectID int, input ConsumptionFilter, start, today, end time.Time, currency string) (*consumptionFacts, error) {
	return readStatisticsSnapshot(ctx, s.client, true, func(client *ent.Client) (*consumptionFacts, error) {
		history, err := groupMonthHistory(ctx, client, projectID, input, start, today, currency)
		if err != nil {
			return nil, err
		}

		var missing []groupBillingRange
		from := start.UTC()
		for _, day := range history {
			if from.Before(day.RangeStart) {
				missing = append(missing, groupBillingRange{from, day.RangeStart.UTC()})
			}
			from = day.RangeEnd.UTC()
		}
		// 最后一段包含今天。没有可用日榜时，仍然只查一次整月账单。
		missing = append(missing, groupBillingRange{from, end})
		facts, err := groupBillingRows(ctx, client, projectID, missing)
		if err != nil || len(history) == 0 {
			return facts, err
		}

		// 跨日用十进制累加，插件按整月合计做一次舍入。
		type total struct {
			cost     decimal.Decimal
			priced   int
			unpriced int
		}
		totals := make(map[int]*total)
		add := func(id int, cost decimal.Decimal, priced, unpriced int) {
			sum := rangeGroup(totals, id)
			sum.cost = sum.cost.Add(cost)
			sum.priced += priced
			sum.unpriced += unpriced
		}
		for _, day := range history {
			for _, entry := range day.Entries {
				add(entry.ID.ID, day.GroupCosts[entry.ID.ID], *entry.Metrics.PricedRequestCount, *entry.Metrics.UnpricedRequestCount)
			}
		}
		for _, row := range facts.rows {
			add(row.EntityID, *row.ExactCost, row.PricedRequests, row.UnpricedRequests)
		}
		facts.rows = facts.rows[:0]
		for id, sum := range totals {
			facts.rows = append(facts.rows, consumptionGroup{EntityID: id, Cost: sum.cost.InexactFloat64(), PricedRequests: sum.priced, UnpricedRequests: sum.unpriced})
		}
		return facts, nil
	})
}

// 按日期返回可复用的项目日榜。摘要读取不登记任务，也不修改原有任务的状态。
func groupMonthHistory(ctx context.Context, client *ent.Client, projectID int, input ConsumptionFilter, start, today time.Time, currency string) ([]groupBillingDay, error) {
	var dates []time.Time
	var keys []string
	for day := start; day.Before(today); {
		next := nextConsumptionDay(day)
		key, _, err := consumptionDayKey(projectID, input, day, next, currency)
		if err != nil {
			return nil, err
		}
		dates = append(dates, day)
		keys = append(keys, key)
		day = next
	}
	if len(keys) == 0 {
		return nil, nil
	}
	jobs, err := client.ConsumptionSnapshot.Query().Where(
		consumptionsnapshot.ProjectIDEQ(projectID), consumptionsnapshot.CacheKeyIn(keys...),
		consumptionsnapshot.Pending(false), consumptionsnapshot.Failed(false), consumptionsnapshot.GeneratedAtGT(time.Unix(0, 0).UTC()),
	).Select(consumptionsnapshot.FieldCacheKey, consumptionsnapshot.FieldSourceVersion, consumptionsnapshot.FieldSnapshotVersion,
		consumptionsnapshot.FieldFingerprint, consumptionsnapshot.FieldPayload).All(ctx)
	if err != nil || len(jobs) == 0 {
		return nil, err
	}
	revisions, err := readStatisticsRevisions(ctx, client, projectID, start.UTC(), today.UTC(), input.Dimension)
	if err != nil {
		return nil, err
	}
	versions := statisticsDayVersions(revisions, dates, consumptionVersion(input))
	byKey := make(map[string]*ent.ConsumptionSnapshot, len(jobs))
	for _, job := range jobs {
		byKey[job.CacheKey] = job
	}
	history := make([]groupBillingDay, 0, len(jobs))
	for i, key := range keys {
		job := byKey[key]
		if job == nil || job.SourceVersion != versions[i] || job.SnapshotVersion != versions[i] || job.Fingerprint != versions[i] {
			continue
		}
		var day groupBillingDay
		if day.decode(job.Payload, dates[i], currency) {
			history = append(history, day)
		}
	}
	return history, nil
}

// 同一条查询合计在线和归档请求，避免归档过程中重复或遗漏账单。
func groupBillingRows(ctx context.Context, client *ent.Client, projectID int, ranges []groupBillingRange) (*consumptionFacts, error) {
	var scanned []struct {
		EntityID         int              `json:"entity_id"`
		ExactCost        *decimal.Decimal `json:"exact_cost"`
		BillableRequests int              `json:"billable_requests"`
		UnpricedRequests int              `json:"unpriced_requests"`
	}
	err := client.Request.Query().Modify(func(q *sql.Selector) {
		q.From(groupMonthRequests(q.Dialect(), projectID, ranges))
		key := sql.Table(apikey.Table)
		q.Join(key).OnP(sql.And(sql.ColumnsEQ(q.C("api_key_id"), key.C("id")), sql.ColumnsEQ(q.C("project_id"), key.C("project_id"))))
		group := key.C("group_ref")
		bills := usageHistory(q.Dialect()).As("bill")
		q.LeftJoin(bills).OnP(sql.And(sql.ColumnsEQ(q.C("id"), bills.C("request_id")), sql.ColumnsEQ(q.C("project_id"), bills.C("project_id"))))

		// 有账单时按每次尝试计费。仅在账单全部缺失时使用请求快照。
		// 同一请求有多笔账单时，只要任一笔缺价就归入 unpriced，完整计价数等于可计费请求减去未计价请求。
		amount := CallerCostColumn(bills)
		noBill := bills.C("request_id") + " IS NULL"
		cost := "CASE WHEN " + noBill + " THEN " + q.C("saved_cost") + " ELSE " + amount + " END"
		nonBillable := "(" + noBill + " AND " + q.C("fallback_non_billable") + " = 1)"
		unpriced := "((" + noBill + " AND " + q.C("fallback_priced") + " = 0 AND " + q.C("fallback_non_billable") + " = 0) OR (NOT (" + noBill + ") AND (" + amount + ") IS NULL))"
		q.Where(sql.NotNull(group)).GroupBy(group).Select(
			sql.As(group, "entity_id"),
			sql.As(decimalCostSum(q.Dialect(), cost), "exact_cost"),
			sql.As("COUNT(DISTINCT CASE WHEN "+nonBillable+" THEN NULL ELSE "+q.C("id")+" END)", "billable_requests"),
			sql.As("COUNT(DISTINCT CASE WHEN "+unpriced+" THEN "+q.C("id")+" ELSE NULL END)", "unpriced_requests"),
		)
	}).Scan(ctx, &scanned)
	if err != nil {
		return nil, fmt.Errorf("query group monthly costs: %w", err)
	}
	rows := make([]consumptionGroup, len(scanned))
	for i, r := range scanned {
		rows[i] = consumptionGroup{
			EntityID:         r.EntityID,
			ExactCost:        r.ExactCost,
			Cost:             r.ExactCost.InexactFloat64(),
			PricedRequests:   r.BillableRequests - r.UnpricedRequests,
			UnpricedRequests: r.UnpricedRequests,
		}
	}
	return &consumptionFacts{rows: rows}, nil
}

func groupMonthRequests(dialect string, projectID int, ranges []groupBillingRange) *sql.Selector {
	inRange := func(column string) *sql.Predicate {
		parts := make([]*sql.Predicate, 0, len(ranges))
		for _, span := range ranges {
			parts = append(parts, sql.And(sql.GTE(column, span.start), sql.LT(column, span.end)))
		}
		return sql.Or(parts...)
	}
	d := sql.Dialect(dialect)
	r := sql.Table(request.Table)
	r.SetDialect(dialect)
	live := d.Select(r.C("id"), r.C("project_id"), r.C("api_key_id"),
		"NULL AS saved_cost", "0 AS fallback_priced",
		sql.As("CASE WHEN "+consumptionNonBillable(r)+" THEN 1 ELSE 0 END", "fallback_non_billable")).From(r)
	live.Where(sql.And(
		sql.EQ(r.C("project_id"), projectID), inRange(r.C("created_at")),
		sql.In(r.C("status"), string(request.StatusCompleted), string(request.StatusFailed), string(request.StatusCanceled)),
	))
	excludeArchivedRequests(live)

	a := sql.Table(usagearchive.Table)
	a.SetDialect(dialect)
	fallbackPriced := "CASE WHEN " + archivedRequestPriced(a) + " THEN 1 ELSE 0 END"
	fallbackNonBillable := "CASE WHEN " + archivedRequestNonBillable(a) + " THEN 1 ELSE 0 END"
	archived := d.Select(sql.As(a.C("request_id"), "id"), a.C("project_id"), a.C("api_key_id"),
		sql.As(a.C("total_cost"), "saved_cost"), sql.As(fallbackPriced, "fallback_priced"),
		sql.As(fallbackNonBillable, "fallback_non_billable")).From(a)
	archived.Where(sql.And(
		sql.EQ(a.C("kind"), string(usagearchive.KindRequest)), sql.EQ(a.C("project_id"), projectID),
		inRange(a.C("occurred_at")),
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
