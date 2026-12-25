package biz

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionsnapshot"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/usagearchive"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/scopes"
)

func TestManagedGroupMonthReusesValidHistory(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) { checkGroupMonthHistory(t, newConsumptionFixture(t)) })
	t.Run("PostgreSQL", func(t *testing.T) { checkGroupMonthHistory(t, newStatisticsPostgresFixture(t)) })
}

func checkGroupMonthHistory(t *testing.T, f *consumptionFixture) {
	t.Helper()
	group := f.client.APIKeyGroup.Create().SetProjectID(f.project.ID).SetName("group").SaveX(f.ctx)
	f.key.Update().SetGroupRef(group.ID).ExecX(f.ctx)
	start := time.Date(2025, 12, 1, 0, 0, 0, 0, f.service.system.TimeLocation(f.ctx))
	today := start.AddDate(0, 0, 4)
	end := start.AddDate(0, 1, 0).UTC()
	f.addRequest(t, start.Add(-time.Second), "a", request.StatusCompleted, 1, 0, 0, 0, 500, nil)
	f.addRequest(t, start, "a", request.StatusCompleted, 1, 0, 0, 0, 1.12345678, nil)
	f.addRequest(t, start, "a", request.StatusCanceled, 0, 0, 0, 0, 0, nil)
	bill, _ := f.addRequest(t, start.AddDate(0, 0, 1), "b", request.StatusCompleted, 1, 0, 0, 0, 2, nil)
	f.addRequest(t, today.Add(-time.Second), "c", request.StatusCompleted, 1, 0, 0, 0, 4, nil)
	f.addRequest(t, today, "d", request.StatusCompleted, 1, 0, 0, 0, 8, nil)
	f.addRequest(t, end, "d", request.StatusCompleted, 1, 0, 0, 0, 1000, nil)
	first, last := start.Format(time.DateOnly), today.Format(time.DateOnly)
	input := ConsumptionFilter{Period: ConsumptionPeriodCustom, StartDate: &first, EndDate: &last, Dimension: ConsumptionDimensionAPIKeyGroup, Metric: ConsumptionMetricCost, OmitPerformance: true}
	viewer := contexts.WithProjectID(contexts.WithUser(f.ctx, f.user), f.project.ID)
	page, err := f.readSlices(t, viewer, input, nil, "usage")
	require.NoError(t, err)
	require.Len(t, page.Slices, 5)
	input.Period, input.StartDate, input.EndDate = ConsumptionPeriodMonth, nil, nil

	var reads []string
	f.service.client = ent.NewClient(ent.Driver(f.client.Driver()), ent.Debug(), ent.Log(func(args ...any) {
		if stmt := fmt.Sprint(args...); strings.Contains(stmt, "usage_logs") {
			reads = append(reads, stmt)
		}
	}))
	check := func(t *testing.T, id int, cost string, expected ...time.Time) {
		t.Helper()
		reads = nil
		facts, err := f.service.groupMonthFacts(f.ctx, f.project.ID, input, start, today, end, "USD")
		require.NoError(t, err)
		require.Len(t, facts.rows, 1)
		row := facts.rows[0]
		require.Equal(t, id, row.EntityID)
		require.Equal(t, cost, fmt.Sprintf("%.8f", row.Cost))
		require.Equal(t, 1, row.UnpricedRequests)
		require.Len(t, reads, 1)
		for _, boundary := range expected {
			require.Contains(t, reads[0], boundary.UTC().Format("2006-01-02 15:04:05"))
		}
	}
	check(t, group.ID, "15.12345678", today, end)
	job := f.client.ConsumptionSnapshot.Query().Where(consumptionsnapshot.QueryNotNil(), consumptionsnapshot.RangeStartEQ(start.UTC())).OnlyX(f.ctx)
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(job.Payload, &payload))
	var entries []json.RawMessage
	require.NoError(t, json.Unmarshal(payload["entries"], &entries))
	duplicate, err := json.Marshal(append(entries, entries[0]))
	require.NoError(t, err)
	for name, value := range map[string]json.RawMessage{"missing": nil, "null": []byte("null"), "empty": []byte("[]"), "duplicate": duplicate} {
		t.Run(name, func(t *testing.T) {
			if value == nil {
				delete(payload, "entries")
			} else {
				payload["entries"] = value
			}
			data, err := json.Marshal(payload)
			require.NoError(t, err)
			f.client.ConsumptionSnapshot.UpdateOneID(job.ID).SetPayload(data).ExecX(f.ctx)
			defer f.client.ConsumptionSnapshot.UpdateOneID(job.ID).SetPayload(job.Payload).ExecX(f.ctx)
			check(t, group.ID, "15.12345678", start, nextConsumptionDay(start), today, end)
		})
	}
	// 补账后，已发布的快照自身仍显示就绪，需要与账单修订号核对。
	f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(bill.ID)).SetTotalCost(12).ExecX(f.ctx)
	check(t, group.ID, "25.12345678", start.AddDate(0, 0, 1), start.AddDate(0, 0, 2), today, end)
	f.client.ConsumptionSnapshot.Update().Where(consumptionsnapshot.QueryNotNil(), consumptionsnapshot.RangeStartEQ(start.UTC())).SetPayload([]byte("{}")).ExecX(f.ctx)
	check(t, group.ID, "25.12345678", start, start.AddDate(0, 0, 2), today, end)
	other := f.client.APIKeyGroup.Create().SetProjectID(f.project.ID).SetName("other").SaveX(f.ctx)
	f.key.Update().SetGroupRef(other.ID).ExecX(f.ctx)
	check(t, other.ID, "25.12345678", start, end)
}

func TestManagedGroupMonthSnapshotPrecision(t *testing.T) {
	for name, fixture := range map[string]func(*testing.T) *consumptionFixture{
		"SQLite": newConsumptionFixture, "PostgreSQL": newStatisticsPostgresFixture, "MySQL": newStatisticsMySQLFixture,
	} {
		t.Run(name, func(t *testing.T) {
			f := fixture(t)
			start := time.Date(2025, 12, 1, 0, 0, 0, 0, f.service.system.TimeLocation(f.ctx))
			today := start.AddDate(0, 0, 2)
			end := start.AddDate(0, 1, 0).UTC()
			want := map[int]float64{}
			addGroup := func(name string, total float64) {
				group := f.client.APIKeyGroup.Create().SetProjectID(f.project.ID).SetName(name).SaveX(f.ctx)
				f.key = f.client.APIKey.Create().SetName(name).SetKey("fixture-" + name).SetUserID(f.user.ID).
					SetProjectID(f.project.ID).SetGroupRef(group.ID).SaveX(f.ctx)
				want[group.ID] = total
			}
			addGroup("hourly", 5000000.0002)
			f.addRequest(t, start, "a", request.StatusCompleted, 1, 0, 0, 0, 5000000, nil)
			for h := 1; h <= 20; h++ {
				f.addRequest(t, start.Add(time.Duration(h)*time.Hour), "a", request.StatusCompleted, 1, 0, 0, 0, 0.00001, nil)
			}
			// 插件读取最短十进制字符串后按第九位舍入。逐日舍入也会改变跨日合计。
			for i, name := range []string{"same-hour", "two-days", "today"} {
				addGroup(name, 0.100000005)
				f.addRequest(t, start, "a", request.StatusCompleted, 1, 0, 0, 0, 0.01, nil)
				f.addRequest(t, start.AddDate(0, 0, i), "a", request.StatusCompleted, 1, 0, 0, 0, 0.090000005, nil)
			}
			addGroup("archived", 0.100000005)
			req, _ := f.addRequest(t, start, "a", request.StatusCompleted, 1, 0, 0, 0, 0.01, nil)
			f.client.UsageLog.Create().SetRequestID(req.ID).SetProjectID(f.project.ID).SetAPIKeyID(f.key.ID).
				SetChannelID(f.channel.ID).SetModelID("a").SetTotalCost(0.090000005).SaveX(f.ctx)
			require.NoError(t, ArchiveRequestStatistics(f.ctx, f.client, []int{req.ID}))
			bills := f.client.UsageLog.Query().Where(usagelog.RequestIDEQ(req.ID)).Select(ArchivedUsageFields...).AllX(f.ctx)
			require.NoError(t, ArchiveUsageStatistics(f.ctx, f.client, bills))
			f.client.UsageLog.Delete().Where(usagelog.RequestIDEQ(req.ID)).ExecX(f.ctx)
			input := ConsumptionFilter{Period: ConsumptionPeriodMonth, Dimension: ConsumptionDimensionAPIKeyGroup, Metric: ConsumptionMetricCost, OmitPerformance: true}
			check := func(t *testing.T, entries []*ConsumptionEntry) {
				t.Helper()
				got := make(map[int]float64)
				for _, entry := range entries {
					got[entry.ID.ID] = entry.Metrics.TotalCost
				}
				require.Equal(t, want, got)
			}
			checkSummary := func(t *testing.T) {
				facts, err := f.service.groupMonthFacts(f.ctx, f.project.ID, input, start, today, end, "USD")
				require.NoError(t, err)
				check(t, consumptionEntries(facts.rows, input))
			}
			t.Run("direct", checkSummary)
			ctx := f.viewer(t, f.project.ID, "read_leaderboard")
			input.ProjectID = &objects.GUID{Type: ent.TypeProject, ID: f.project.ID}
			asOf := today.Add(12 * time.Hour)
			page, err := f.service.RankedPage(ctx, input, false, 0, nil, nil, true, nil, &asOf)
			require.NoError(t, err)
			require.True(t, page.Pending)
			for range 3 {
				require.NoError(t, f.service.fillConsumptionSnapshot(f.ctx))
			}
			t.Run("snapshots", checkSummary)
			// 损坏的日榜不能作为已完成的月榜或导出结果发布。
			job := f.client.ConsumptionSnapshot.Query().Where(consumptionsnapshot.QueryNotNil(), consumptionsnapshot.RangeStartEQ(start.UTC())).OnlyX(f.ctx)
			var broken map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(job.Payload, &broken))
			delete(broken, "entries")
			data, err := json.Marshal(broken)
			require.NoError(t, err)
			f.client.ConsumptionSnapshot.UpdateOneID(job.ID).SetPayload(data).ExecX(f.ctx)
			page, err = f.service.RankedPage(ctx, input, false, 0, nil, nil, true, nil, &asOf)
			require.NoError(t, err)
			require.True(t, page.Pending)
			require.NoError(t, f.service.fillConsumptionSnapshot(f.ctx))
			page, err = f.service.RankedPage(ctx, input, false, 0, nil, nil, true, nil, &asOf)
			require.NoError(t, err)
			require.False(t, page.Pending)
			t.Run("ranking", func(t *testing.T) { check(t, page.Result.Entries) })
			export, err := f.service.ExportRanking(ctx, input, RankingSnapshot{Revision: page.Result.Revision, AsOf: asOf}, nil, true, nil, nil, true)
			require.NoError(t, err)
			check(t, export.Entries)

			t.Run("shared-key-hour", func(t *testing.T) {
				// 同一请求的两笔费用按原有密钥榜口径求和，不能受分组榜的十进制合计影响。
				day := start.Format(time.DateOnly)
				keys := input
				keys.Dimension, keys.GroupRef = ConsumptionDimensionAPIKey, f.key.GroupRef
				keys.Period, keys.StartDate, keys.EndDate = ConsumptionPeriodCustom, &day, &day
				direct, err := f.service.query(f.ctx, keys, "leaderboard", f.project.ID)
				require.NoError(t, err)
				require.Len(t, direct.Entries, 1)
				daily, err := f.readSlices(t, ctx, keys, nil, "leaderboard")
				require.NoError(t, err)
				require.Len(t, daily.Slices, 1)
				require.Len(t, daily.Slices[0].Entries, 1)
				require.Equal(t, direct.Entries[0].Metrics.TotalCost, daily.Slices[0].Entries[0].Metrics.TotalCost)
			})
		})
	}
}

func TestManagedGroupMonthReadsOnlyBillingFacts(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) { checkManagedGroupMonth(t, newConsumptionFixture(t)) })
	t.Run("PostgreSQL", func(t *testing.T) { checkManagedGroupMonth(t, newStatisticsPostgresFixture(t)) })
}

func checkManagedGroupMonth(t *testing.T, f *consumptionFixture) {
	t.Helper()
	f.service.cache = xcache.NewFromConfig[*ConsumptionResult](xcache.Config{Mode: xcache.ModeMemory})
	group := f.client.APIKeyGroup.Create().SetProjectID(f.project.ID).SetName("group").SaveX(f.ctx)
	f.key.Update().SetGroupRef(group.ID).ExecX(f.ctx)
	at := time.Now().In(f.service.system.TimeLocation(f.ctx))
	paid, _ := f.addRequest(t, at, "model-a", request.StatusCompleted, 10, 0, 0, 0, 3, nil)
	f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(paid.ID)).SetBillingGroupID(group.ID).SetBilledCost(6).ExecX(f.ctx)
	partial, _ := f.addRequest(t, at, "model-b", request.StatusFailed, 10, 0, 0, 0, 2, nil)
	f.client.UsageLog.Create().SetRequestID(partial.ID).SetProjectID(f.project.ID).SetChannelID(f.channel.ID).
		SetAPIKeyID(f.key.ID).SetModelID("model-b").SetTotalCost(1.25).SaveX(f.ctx)
	for range 2 {
		f.client.UsageLog.Create().SetRequestID(partial.ID).SetProjectID(f.project.ID).SetChannelID(f.channel.ID).
			SetAPIKeyID(f.key.ID).SetModelID("model-b").SaveX(f.ctx)
	}
	f.addRequest(t, at, "model-b", request.StatusCanceled, 0, 0, 0, 0, 0, nil)
	f.addRequest(t, at, "model-b", request.StatusCompleted, 1, 0, 0, 0, 0, nil)
	f.addRequest(t, at.AddDate(0, 0, -32), "model-b", request.StatusCompleted, 1, 0, 0, 0, 100, nil)
	logs := f.client.UsageLog.Query().Where(usagelog.RequestIDEQ(paid.ID)).Select(ArchivedUsageFields...).AllX(f.ctx)
	require.NoError(t, ArchiveUsageStatistics(f.ctx, f.client, logs))
	f.client.UsageLog.Delete().Where(usagelog.RequestIDEQ(paid.ID)).ExecX(f.ctx)
	f.client.UsageArchive.Create().SetKind(usagearchive.KindRequest).SetSourceID(1000).SetRequestID(1000).
		SetProjectID(f.project.ID).SetAPIKeyID(f.key.ID).SetModelID("model-c").SetOccurredAt(at.UTC()).
		SetBillingVersion(requestBillingVersion).SetPricingComplete(true).SetTotalCost(5).SaveX(f.ctx)
	// 请求和归档同时存在时只统计一次，保留的账单优先于快照金额。
	overlap, _ := f.addRequest(t, at, "model-a", request.StatusCompleted, 10, 0, 0, 0, 3, nil)
	f.client.UsageArchive.Create().SetKind(usagearchive.KindRequest).SetSourceID(overlap.ID).SetRequestID(overlap.ID).
		SetProjectID(f.project.ID).SetAPIKeyID(f.key.ID).SetModelID("model-a").SetOccurredAt(at.UTC()).
		SetTotalCost(99).SaveX(f.ctx)
	f.client.UsageArchive.Create().SetKind(usagearchive.KindRequest).SetSourceID(1001).SetRequestID(1001).
		SetProjectID(f.project.ID).SetAPIKeyID(f.key.ID).SetModelID("model-c").SetOccurredAt(at.UTC()).
		SetTotalCost(4).SaveX(f.ctx)

	var readExecutions bool
	var billingReads int
	f.service.client = ent.NewClient(ent.Driver(f.client.Driver()), ent.Debug(), ent.Log(func(args ...any) {
		stmt := fmt.Sprint(args...)
		if strings.Contains(stmt, "request_executions") {
			readExecutions = true
		}
		if strings.Contains(stmt, "usage_logs") {
			billingReads++
		}
	}))
	service := &APIKeyService{AbstractService: &AbstractService{db: f.client}}
	ctx := ent.NewContext(f.viewer(t, f.project.ID, string(scopes.ScopeReadAPIKeys)), f.client)
	result, err := service.ManagedGroupMonth(ctx, f.service, group.ID)
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
	m := result.Entries[0].Metrics
	require.Equal(t, 21.25, m.TotalCost)
	require.Equal(t, 3, m.UnpricedRequestCount)
	require.False(t, readExecutions, "摘要不需要读取模型执行明细")
	require.Equal(t, 1, billingReads, "在线和归档请求应在同一条查询中汇总")
	again, err := service.ManagedGroupMonth(ctx, f.service, group.ID)
	require.NoError(t, err)
	require.True(t, result.ResolvedAt.Equal(again.ResolvedAt))
	require.Equal(t, 1, billingReads, "重复读取应命中摘要缓存")

	filter := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKeyGroup, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodMonth, OmitPerformance: true}
	full, err := f.service.query(f.ctx, filter, "leaderboard", f.project.ID)
	require.NoError(t, err)
	require.Len(t, full.Entries, 1)
	require.Len(t, full.Entries[0].Models, 3, "完整月榜应保留模型明细")
	require.Equal(t, full.Entries[0].Metrics.TotalCost, m.TotalCost)
	require.Equal(t, full.Entries[0].Metrics.UnpricedRequestCount, m.UnpricedRequestCount)
	after, err := service.ManagedGroupMonth(ctx, f.service, group.ID)
	require.NoError(t, err)
	require.True(t, result.ResolvedAt.Equal(after.ResolvedAt), "完整月榜不应覆盖摘要缓存")
}

func TestManagedGroupMonthDecimalCostsPostgres(t *testing.T) {
	f := newStatisticsPostgresFixture(t)
	group := f.client.APIKeyGroup.Create().SetProjectID(f.project.ID).SetName("group").SaveX(f.ctx)
	f.key.Update().SetGroupRef(group.ID).ExecX(f.ctx)
	at := time.Now().UTC()
	f.addRequest(t, at, "model-a", request.StatusCompleted, 1, 0, 0, 0, 1_000_000, nil)
	small, _ := f.addRequest(t, at, "model-b", request.StatusCompleted, 1, 0, 0, 0, 0.001, nil)
	// 合计 200 笔小额账单，逐笔加到大额浮点数上可能在第八位小数产生偏差。
	bills := make([]*ent.UsageLogCreate, 199)
	for i := range bills {
		bills[i] = f.client.UsageLog.Create().SetRequestID(small.ID).SetProjectID(f.project.ID).
			SetChannelID(f.channel.ID).SetAPIKeyID(f.key.ID).SetModelID("model-b").SetTotalCost(0.001)
	}
	f.client.UsageLog.CreateBulk(bills...).ExecX(f.ctx)
	f.addRequest(t, at, "model-a", request.StatusCompleted, 1, 0, 0, 0, 1_000_000, nil)

	filter := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKeyGroup, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodMonth, OmitPerformance: true}
	for _, view := range []string{"leaderboard", managedGroupMonthView} {
		result, err := f.service.query(f.ctx, filter, view, f.project.ID)
		require.NoError(t, err)
		require.Len(t, result.Entries, 1)
		require.Equal(t, "2000000.20000000", fmt.Sprintf("%.8f", result.Entries[0].Metrics.TotalCost), view)
	}
}

func TestConsumptionPricingSamplesSurviveMissingEvidenceAndArchive(t *testing.T) {
	f := newConsumptionFixture(t)
	at := time.Now().Add(-time.Hour)
	zero, _ := f.addRequest(t, at, "model", request.StatusCompleted, 100, 0, 0, 0, 0, nil)
	paid, _ := f.addRequest(t, at, "model", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	missing, _ := f.addRequest(t, at, "model", request.StatusCompleted, 10000, 0, 0, 0, 9, nil)
	f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(missing.ID)).ClearTotalCost().SaveX(f.ctx)
	noUsage, _ := f.addRequest(t, at, "model", request.StatusCanceled, 0, 0, 0, 0, 0, nil)
	fixed, _ := f.addRequest(t, at, "model", request.StatusCompleted, 0, 0, 0, 0, 0, nil)
	f.client.UsageLog.Create().SetRequestID(fixed.ID).SetProjectID(f.project.ID).SetChannelID(f.channel.ID).SetAPIKeyID(f.key.ID).SetModelID("model").SetTotalCost(5).SaveX(f.ctx)
	partial, _ := f.addRequest(t, at, "model", request.StatusCompleted, 9000, 0, 0, 0, 1, nil)
	f.client.UsageLog.Create().SetRequestID(partial.ID).SetProjectID(f.project.ID).SetChannelID(f.channel.ID).SetAPIKeyID(f.key.ID).SetModelID("model").SetPromptTokens(1000).SaveX(f.ctx)
	filter := ConsumptionFilter{Dimension: ConsumptionDimensionChannel}
	check := func() {
		rows, err := f.service.queryGroups(f.ctx, f.project.ID, filter, nil, time.Now())
		require.NoError(t, err)
		require.Len(t, rows, 1)
		m := rows[0].metrics()
		require.Equal(t, 6, m.RequestCount)
		require.Equal(t, 3, m.UnpricedRequestCount)
		require.Equal(t, 3, m.PricedRequestCount)
		require.Equal(t, 2, m.TokenPricedRequestCount)
		require.Equal(t, 8.0, m.TotalCost)
		require.InDelta(t, 7.0/3, *m.AvgCostPerRequest, 1e-9)
		require.Equal(t, 10000.0, *m.AvgCostPerMillionTokens)
	}
	check()
	require.NoError(t, ArchiveRequestStatistics(f.ctx, f.client, []int{zero.ID, paid.ID, missing.ID, noUsage.ID, fixed.ID, partial.ID}))
	check()
}
