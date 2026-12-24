package biz

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/usagearchive"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/scopes"
)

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
