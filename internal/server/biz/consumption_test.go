package biz

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/usagearchive"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestConsumptionExecutionLookupScope(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dialect string
		filter  ConsumptionFilter
	}{
		{name: "postgres leaderboard", dialect: dialect.Postgres},
		{name: "empty search", dialect: dialect.Postgres, filter: ConsumptionFilter{Search: lo.ToPtr("")}},
		{name: "narrow search", dialect: dialect.Postgres, filter: ConsumptionFilter{Search: lo.ToPtr("one channel")}},
		{name: "selected group", dialect: dialect.Postgres, filter: ConsumptionFilter{GroupRef: lo.ToPtr(1)}},
		{name: "sqlite", dialect: dialect.SQLite},
		{name: "mysql", dialect: dialect.MySQL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := sql.Dialect(tc.dialect).Select().From(sql.Table(request.Table))
			_, _, performance := joinConsumptionGroups(q, 1, tc.filter, nil, time.Now())
			q.SelectExpr(sql.Expr(performance.outcome), sql.Expr(performance.speed))
			query, _ := q.Query()
			if tc.dialect == dialect.Postgres {
				require.NotContains(t, query, "`", "PostgreSQL identifiers must never contain MySQL quoting")
			}
			require.NotContains(t, query, "DISTINCT ON", "recorded results avoid sorting the entire date")
			require.Contains(t, query, "COALESCE(")
			require.Contains(t, query, "MAX(", "unlinked published history still uses bounded legacy lookup")
		})
	}
}

type consumptionFixture struct {
	client  *ent.Client
	service *ConsumptionService
	ctx     context.Context
	project *ent.Project
	user    *ent.User
	key     *ent.APIKey
	channel *ent.Channel
}

func newConsumptionFixture(t *testing.T) *consumptionFixture {
	t.Helper()
	client := enttest.NewEntClient(t, "sqlite3", fmt.Sprintf("file:consumption_%d?mode=memory&_fk=0", time.Now().UnixNano()))
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	return newConsumptionFixtureWithClient(t, client)
}

func newConsumptionFixtureWithClient(t *testing.T, client *ent.Client) *consumptionFixture {
	t.Helper()
	ctx := authz.WithTestBypass(context.Background())
	project := client.Project.Create().SetName("stats").SaveX(ctx)
	user := client.User.Create().SetEmail("stats@example.test").SetPassword("unused-test-hash").SetFirstName("统计用户").SaveX(ctx)
	key := client.APIKey.Create().SetName("测试 Key").SetKey("fixture-not-a-credential").SetUserID(user.ID).SetProjectID(project.ID).SaveX(ctx)
	channel := client.Channel.Create().SetName("测试渠道").SetType("openai").SetBaseURL("https://example.test").SetSupportedModels([]string{"model-a", "model-b"}).SetDefaultTestModel("model-a").SetCredentials(objects.ChannelCredentials{}).SaveX(ctx)
	system := NewSystemService(SystemServiceParams{Ent: client})
	require.NoError(t, system.SetGeneralSettings(ctx, SystemGeneralSettings{Timezone: "Asia/Shanghai", CurrencyCode: "USD"}))
	return &consumptionFixture{client: client, service: NewConsumptionService(client, system, xcache.Config{}, ConsumptionConfig{AllTimeReads: ConsumptionAllTimeReadConfig{SiteChannels: true, ProjectUsage: true, OtherLeaderboards: true}}), ctx: ctx, project: project, user: user, key: key, channel: channel}
}

func (f *consumptionFixture) addRequest(t *testing.T, at time.Time, model string, status request.Status, input, output, read, write int64, cost float64, byteLatency *int64) (*ent.Request, *ent.RequestExecution) {
	t.Helper()
	at = at.UTC()
	req := f.client.Request.Create().SetProjectID(f.project.ID).SetAPIKeyID(f.key.ID).SetChannelID(f.channel.ID).SetModelID("public-model").SetStatus(status).SetRequestBody([]byte(`{}`)).SetCreatedAt(at).SaveX(f.ctx)
	exec := f.client.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(f.project.ID).SetChannelID(f.channel.ID).SetModelID(model).SetStatus(requestexecution.Status(status)).SetRequestBody([]byte(`{}`)).SetCreatedAt(at).
		SetStream(true).SetMetricsLatencyMs(1200).SetMetricsFirstTokenLatencyMs(700).SetNillableMetricsFirstByteLatencyMs(byteLatency).
		SetCacheCompatibilityKey("fixture-prefix").SetTheoreticalCacheTokens(1000).SetCacheTTLBucket("5m").SaveX(f.ctx)
	if input+output > 0 {
		f.client.UsageLog.Create().SetRequestID(req.ID).SetProjectID(f.project.ID).SetChannelID(f.channel.ID).SetAPIKeyID(f.key.ID).SetModelID(model).
			SetPromptTokens(input).SetCompletionTokens(output).SetTotalTokens(input + output).SetPromptCachedTokens(read).SetPromptWriteCachedTokens(write).SetTotalCost(cost).SaveX(f.ctx)
	}
	return req, exec
}

func (f *consumptionFixture) viewer(t *testing.T, projectID int, grants ...string) context.Context {
	t.Helper()
	viewer := &ent.User{ID: f.user.ID, Scopes: grants}
	ctx := contexts.WithUser(context.Background(), viewer)
	ctx = contexts.WithProjectID(ctx, projectID)
	ctx, err := authz.WithPrincipal(ctx, authz.Principal{Type: authz.PrincipalTypeUser, UserID: &viewer.ID})
	require.NoError(t, err)
	return ctx
}

func TestConsumptionCountsModelsAndCacheDenominator(t *testing.T) {
	f := newConsumptionFixture(t)
	at := time.Now().Add(-30 * time.Minute)
	req, _ := f.addRequest(t, at, "model-a", request.StatusCompleted, 1000, 100, 800, 100, 2, lo.ToPtr(int64(200)))
	f.addRequest(t, at, "model-b", request.StatusCompleted, 2000, 200, 0, 0, 3, nil)
	// A failed prior attempt must neither multiply usage nor lower final success rate.
	f.client.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(f.project.ID).SetChannelID(f.channel.ID + 999).SetModelID("retried-model").SetStatus(requestexecution.StatusFailed).SetRequestBody([]byte(`{}`)).SaveX(f.ctx)
	ctx := f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard))
	for _, dimension := range []ConsumptionDimension{ConsumptionDimensionUser, ConsumptionDimensionAPIKey, ConsumptionDimensionChannel} {
		result, err := f.service.Leaderboard(ctx, ConsumptionFilter{Dimension: dimension, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll})
		require.NoError(t, err)
		require.Len(t, result.Entries, 1)
		entry := result.Entries[0]
		require.Equal(t, 2, entry.Metrics.RequestCount)
		require.Equal(t, int64(3300), entry.Metrics.TotalTokens)
		require.Equal(t, 5.0, entry.Metrics.TotalCost)
		require.Len(t, entry.Models, 2)
		require.Equal(t, "model-b", entry.Models[0].Model)
		require.Equal(t, 1.0, *entry.Metrics.SuccessRate)
		require.Equal(t, 100.0, *entry.Metrics.AvgTokensPerSecond)        // 缺少首字节的记录不参与速度平均
		require.InDelta(t, 800.0/3000, *entry.Metrics.CacheHitRate, 1e-9) // all input, including cache misses
	}
	result, err := f.service.Leaderboard(ctx, ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCache, Period: ConsumptionPeriodAll})
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
	require.Equal(t, 1, result.Entries[0].Metrics.RequestCount)
	require.Equal(t, 2.0, result.Entries[0].Metrics.CacheCreationCost)
	require.Len(t, result.Entries[0].Models, 1)
}

func TestConsumptionRetainsDeletedChannelHistory(t *testing.T) {
	f := newConsumptionFixture(t)
	f.channel.Update().SetTags([]string{"retired"}).ExecX(f.ctx)
	at := time.Now().AddDate(0, 0, -3)
	archived, _ := f.addRequest(t, at, "model-a", request.StatusCompleted, 100, 10, 40, 0, 2, nil)
	f.addRequest(t, at, "model-b", request.StatusCompleted, 200, 20, 80, 0, 3, nil)
	require.NoError(t, ArchiveRequestStatistics(f.ctx, f.client, []int{archived.ID}))
	bills := f.client.UsageLog.Query().Where(usagelog.RequestIDEQ(archived.ID)).Select(ArchivedUsageFields...).AllX(f.ctx)
	require.NoError(t, ArchiveUsageStatistics(f.ctx, f.client, bills))
	f.client.UsageLog.Delete().Where(usagelog.RequestIDEQ(archived.ID)).ExecX(f.ctx)

	ctx := f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard))
	channels := NewChannelServiceForTest(f.client)
	require.NoError(t, channels.DeleteChannel(f.ctx, f.channel.ID))
	_, err := f.client.Channel.Get(f.ctx, f.channel.ID)
	require.True(t, ent.IsNotFound(err))

	loc := f.service.system.TimeLocation(f.ctx)
	day := at.In(loc).Format("2006-01-02")
	for _, tc := range []struct {
		metric        ConsumptionMetric
		legacyVersion int
	}{{ConsumptionMetricCost, 5}, {ConsumptionMetricCache, 3}} {
		t.Run(string(tc.metric), func(t *testing.T) {
			filter := ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: tc.metric, Period: ConsumptionPeriodCustom, StartDate: &day, EndDate: &day}
			// 旧版在渠道删除后已把这个日期算成空榜，升级时仍可读到该汇总。
			start, end, err := consumptionRange(filter, time.Now(), loc)
			require.NoError(t, err)
			legacy := consumptionDayQuery{Version: tc.legacyVersion, Timezone: loc.String(), Currency: "USD", Start: start.UTC(), End: end.UTC(), Filter: filter}
			query, err := json.Marshal(legacy)
			require.NoError(t, err)
			version, err := f.service.consumptionFingerprint(f.ctx, legacy)
			require.NoError(t, err)
			payload, err := json.Marshal(ConsumptionResult{RangeStart: &legacy.Start, RangeEnd: legacy.End, CurrencyCode: legacy.Currency, Timezone: legacy.Timezone, Entries: []*ConsumptionEntry{}})
			require.NoError(t, err)
			f.client.ConsumptionSnapshot.Create().SetCacheKey(fmt.Sprintf("%x", sha256.Sum256(query))).SetQuery(query).
				SetProjectID(0).SetRangeStart(legacy.Start).SetRangeEnd(legacy.End).SetGeneratedAt(time.Now()).
				SetSourceVersion(version).SetSnapshotVersion(version).SetFingerprint(version).SetPending(false).SetPayload(payload).ExecX(f.ctx)

			page, err := f.readSlices(t, ctx, filter, nil, "leaderboard")
			require.NoError(t, err)
			require.Len(t, page.Slices, 1)
			require.Len(t, page.Slices[0].Entries, 1)
			entry := page.Slices[0].Entries[0]
			require.Equal(t, f.channel.ID, entry.ID.ID)
			require.Equal(t, f.channel.Name, entry.Name)
			require.Equal(t, []string{"retired"}, entry.ChannelTags)
			require.Equal(t, 2, entry.Metrics.RequestCount)
			require.EqualValues(t, 330, entry.Metrics.TotalTokens)
			require.Len(t, entry.Models, 2)
			if tc.metric == ConsumptionMetricCost {
				require.Equal(t, lo.ToPtr(5.0), entry.Metrics.BilledCost)
				require.Equal(t, lo.ToPtr(5.0), entry.Metrics.ChannelCost)
			}
			// 新实例没有进程内缓存，首次读取应直接返回数据库中已完成的同一天。
			client := ent.NewClient(ent.Driver(f.client.Driver()))
			reader := NewConsumptionService(client, NewSystemService(SystemServiceParams{Ent: client}), xcache.Config{}, ConsumptionConfig{})
			reopened, err := reader.Slices(ctx, filter, nil, "leaderboard")
			require.NoError(t, err)
			require.False(t, reopened.Pending)
			require.Len(t, reopened.Slices, 1)
			require.Equal(t, page.Slices[0].GeneratedAt, reopened.Slices[0].GeneratedAt)
			require.Equal(t, page.Slices[0].Entries, reopened.Slices[0].Entries)
		})
	}
}

func TestConsumptionChannelVersion7InvalidatesStaleAlphaSearchSnapshot(t *testing.T) {
	f := newConsumptionFixture(t)
	loc := f.service.system.TimeLocation(f.ctx)
	at := time.Date(2026, 11, 10, 12, 0, 0, 0, loc)
	day := at.Format("2006-01-02")
	f.client.Request.Create().SetProjectID(f.project.ID).SetAPIKeyID(f.key.ID).SetChannelID(f.channel.ID).
		SetModelID("model-a").SetFormat("openai/alpha_search").SetStatus(request.StatusCompleted).
		SetBillingDispatched(true).SetRequestBody([]byte(`{}`)).SetCreatedAt(at.UTC()).SaveX(f.ctx)

	filter := ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodCustom, StartDate: &day, EndDate: &day}
	start, end, err := consumptionRange(filter, time.Now(), loc)
	require.NoError(t, err)
	// 模拟升级前版本 6 的旧渠道快照把有渠道的 alpha_search 错算成未计价。
	stale := consumptionDayQuery{Version: 6, Timezone: loc.String(), Currency: "USD", Start: start.UTC(), End: end.UTC(), Filter: filter}
	query, err := json.Marshal(stale)
	require.NoError(t, err)
	version, err := f.service.consumptionFingerprint(f.ctx, stale)
	require.NoError(t, err)
	payload, err := json.Marshal(ConsumptionResult{
		RangeStart: &stale.Start, RangeEnd: stale.End, CurrencyCode: stale.Currency, Timezone: stale.Timezone,
		Entries: []*ConsumptionEntry{{ID: objects.GUID{Type: "Channel", ID: f.channel.ID}, Name: f.channel.Name, Metrics: ConsumptionMetrics{RequestCount: 1, UnpricedRequestCount: 1}}},
	})
	require.NoError(t, err)
	f.client.ConsumptionSnapshot.Create().SetCacheKey(fmt.Sprintf("%x", sha256.Sum256(query))).SetQuery(query).
		SetProjectID(0).SetRangeStart(stale.Start).SetRangeEnd(stale.End).SetGeneratedAt(time.Now()).
		SetSourceVersion(version).SetSnapshotVersion(version).SetFingerprint(version).SetPending(false).SetPayload(payload).ExecX(f.ctx)

	ctx := f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard))
	page, err := f.readSlices(t, ctx, filter, nil, "leaderboard")
	require.NoError(t, err)
	require.Len(t, page.Slices, 1)
	require.Len(t, page.Slices[0].Entries, 1)
	require.Equal(t, 1, page.Slices[0].Entries[0].Metrics.RequestCount)
	require.Zero(t, page.Slices[0].Entries[0].Metrics.UnpricedRequestCount)
}

func TestConsumptionModelTotalsSearchAndArchive(t *testing.T) {
	f := newConsumptionFixture(t)
	at := time.Now().Add(-time.Hour)
	archived, _ := f.addRequest(t, at, "model-a", request.StatusCompleted, 1000, 100, 800, 0, 2, lo.ToPtr(int64(200)))
	f.channel = f.client.Channel.Create().SetName("second").SetType("openai").SetBaseURL("https://example.test").
		SetSupportedModels([]string{"model-a"}).SetDefaultTestModel("model-a").SetCredentials(objects.ChannelCredentials{}).SaveX(f.ctx)
	f.addRequest(t, at, "model-a", request.StatusCompleted, 2000, 200, 0, 0, 3, nil)
	_, missingPerformance := f.addRequest(t, at, "model-b", request.StatusCompleted, 500, 50, 450, 0, 1, nil)
	missingPerformance.Update().ClearMetricsLatencyMs().ClearMetricsFirstTokenLatencyMs().SaveX(f.ctx)
	require.NoError(t, ArchiveRequestStatistics(f.ctx, f.client, []int{archived.ID}))
	ctx := f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard))
	input := ConsumptionFilter{Dimension: ConsumptionDimensionModel, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll}
	result, err := f.service.Leaderboard(ctx, input)
	require.NoError(t, err)
	require.Empty(t, result.Entries)
	require.Len(t, result.ModelEntries, 2)
	model := result.ModelEntries[0]
	require.Equal(t, "model-a", model.Model)
	require.Equal(t, 2, model.Metrics.RequestCount)
	require.Equal(t, 5.0, model.Metrics.TotalCost)
	require.Equal(t, int64(3300), model.Metrics.TotalTokens)
	require.InDelta(t, 800.0/3000, *model.Metrics.CacheHitRate, 1e-9)
	require.Equal(t, 700.0, *model.Metrics.AvgFirstTokenMs)
	require.Equal(t, 100.0, *model.Metrics.AvgTokensPerSecond)
	require.Nil(t, result.ModelEntries[1].Metrics.AvgTokensPerSecond)
	require.Nil(t, result.ModelEntries[1].Metrics.AvgFirstTokenMs)

	input.Search = lo.ToPtr("MODEL-A")
	filtered, err := f.service.Leaderboard(ctx, input)
	require.NoError(t, err)
	require.Len(t, filtered.ModelEntries, 1)
	require.Equal(t, model.Metrics, filtered.ModelEntries[0].Metrics)

	input.Search = nil
	input.Metric = ConsumptionMetricCache
	cached, err := f.service.Leaderboard(ctx, input)
	require.NoError(t, err)
	require.Len(t, cached.ModelEntries, 2)
	require.Equal(t, "model-b", cached.ModelEntries[0].Model)
	require.Equal(t, 0.9, *cached.ModelEntries[0].Metrics.CacheHitRate)
	require.Equal(t, 1, cached.ModelEntries[1].Metrics.RequestCount)
	require.Equal(t, 0.8, *cached.ModelEntries[1].Metrics.CacheHitRate)
}

func TestConsumptionModelProjectScope(t *testing.T) {
	f := newConsumptionFixture(t)
	firstProject := f.project
	f.addRequest(t, time.Now().Add(-time.Hour), "same-model", request.StatusCompleted, 100, 10, 0, 0, 1, nil)
	f.project = f.client.Project.Create().SetName("other").SaveX(f.ctx)
	f.key = f.client.APIKey.Create().SetName("other").SetKey("other-fixture").SetUserID(f.user.ID).SetProjectID(f.project.ID).SaveX(f.ctx)
	f.addRequest(t, time.Now().Add(-time.Hour), "same-model", request.StatusCompleted, 200, 20, 0, 0, 2, nil)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionModel, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll}
	reader := f.viewer(t, firstProject.ID, string(scopes.ScopeReadLeaderboard), string(scopes.ScopeReadRequests))
	all, err := f.service.Leaderboard(reader, input)
	require.NoError(t, err)
	require.Len(t, all.ModelEntries, 1)
	require.Equal(t, 3.0, all.ModelEntries[0].Metrics.TotalCost)
	current, err := f.service.UsageStatistics(reader, input)
	require.NoError(t, err)
	require.Len(t, current.ModelEntries, 1)
	require.Equal(t, 1.0, current.ModelEntries[0].Metrics.TotalCost)
	input.ProjectID = &objects.GUID{Type: ent.TypeProject, ID: f.project.ID}
	other, err := f.service.Leaderboard(reader, input)
	require.NoError(t, err)
	require.Equal(t, 2.0, other.ModelEntries[0].Metrics.TotalCost)
	_, err = f.service.UsageStatistics(reader, input)
	require.Error(t, err)
	_, err = f.service.Leaderboard(f.viewer(t, firstProject.ID, string(scopes.ScopeReadRequests)), input)
	require.Error(t, err)
}

func TestConsumptionPermissionsAndProjectIsolation(t *testing.T) {
	f := newConsumptionFixture(t)
	f.addRequest(t, time.Now().Add(-time.Hour), "model-a", request.StatusCompleted, 100, 10, 0, 0, 1, nil)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll}
	_, err := f.service.Leaderboard(f.viewer(t, f.project.ID), input)
	require.Error(t, err)
	_, err = f.service.Leaderboard(contexts.WithAPIKey(context.Background(), f.key), input)
	require.Error(t, err)
	_, err = f.service.Leaderboard(contexts.WithUser(context.Background(), f.user), input)
	require.Error(t, err)
	ctx := f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard))
	_, err = f.service.UsageStatistics(ctx, input)
	require.Error(t, err)
	other := f.client.Project.Create().SetName("other").SaveX(f.ctx)
	input.ProjectID = &objects.GUID{Type: ent.TypeProject, ID: other.ID}
	result, err := f.service.Leaderboard(f.viewer(t, other.ID, string(scopes.ScopeReadLeaderboard)), input)
	require.NoError(t, err)
	require.Empty(t, result.Entries)
	input.ProjectID = nil
	result, err = f.service.Leaderboard(f.viewer(t, other.ID, string(scopes.ScopeReadLeaderboard)), input)
	require.NoError(t, err)
	require.Len(t, result.Entries, 1) // Admin queries ignore ambient project context.
	member := &ent.User{ID: f.user.ID, Edges: ent.UserEdges{ProjectUsers: []*ent.UserProject{{ProjectID: f.project.ID, Scopes: []string{string(scopes.ScopeReadLeaderboard)}}}}}
	ctx = contexts.WithUser(f.viewer(t, other.ID), member)
	_, err = f.service.Leaderboard(ctx, input)
	require.Error(t, err)
	owner := &ent.User{ID: f.user.ID, IsOwner: true}
	ctx = contexts.WithUser(f.viewer(t, f.project.ID), owner)
	result, err = f.service.UsageStatistics(ctx, input)
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
}

func TestConsumptionOutcomeAndSpeedSamples(t *testing.T) {
	f := newConsumptionFixture(t)
	at := time.Now().Add(-time.Hour)
	f.addRequest(t, at, "model", request.StatusCompleted, 100, 100, 0, 0, 1, lo.ToPtr(int64(200)))
	f.addRequest(t, at, "model", request.StatusCompleted, 100, 900, 0, 0, 1, lo.ToPtr(int64(1150)))
	f.addRequest(t, at, "model", request.StatusFailed, 0, 0, 0, 0, 0, nil)
	_, quota := f.addRequest(t, at, "model", request.StatusFailed, 0, 0, 0, 0, 0, nil)
	f.client.RequestExecution.UpdateOne(quota).SetResponseStatusCode(429).SetErrorMessage("rate limit exceeded").SaveX(f.ctx)
	_, missing := f.addRequest(t, at, "model", request.StatusFailed, 0, 0, 0, 0, 0, nil)
	f.client.RequestExecution.UpdateOne(missing).SetResponseStatusCode(404).SaveX(f.ctx)
	f.addRequest(t, at, "model", request.StatusCanceled, 0, 0, 0, 0, 0, lo.ToPtr(int64(100)))
	_, proxyAbort := f.addRequest(t, at, "model", request.StatusFailed, 0, 0, 0, 0, 0, lo.ToPtr(int64(100)))
	f.client.RequestExecution.UpdateOne(proxyAbort).SetResponseStatusCode(499).SaveX(f.ctx)
	_, earlyAbort := f.addRequest(t, at, "model", request.StatusCanceled, 0, 0, 0, 0, 0, nil)
	f.client.RequestExecution.UpdateOne(earlyAbort).SetMetricsFirstByteRecorded(true).SaveX(f.ctx)
	f.addRequest(t, at, "model", request.StatusCanceled, 0, 0, 0, 0, 0, nil) // Legacy cancellation has unknown observation evidence.
	result, err := f.service.Leaderboard(f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard)), ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll})
	require.NoError(t, err)
	metrics := result.Entries[0].Metrics
	require.Equal(t, 9, metrics.RequestCount)
	require.Equal(t, 0.4, *metrics.SuccessRate) // 两次成功、三次实际失败；客户端取消与499不计入渠道成功率。
	require.InDelta(t, 100.0, *metrics.AvgTokensPerSecond, 1e-9)
}

func TestConsumptionTextSpeedAndPricingCompleteness(t *testing.T) {
	f := newConsumptionFixture(t)
	at := time.Now().Add(-time.Hour)
	first, _ := f.addRequest(t, at, "model", request.StatusCompleted, 1000, 100, 0, 0, 0, lo.ToPtr(int64(200)))
	f.addRequest(t, at, "model", request.StatusCompleted, 1000, 500, 0, 0, 2, lo.ToPtr(int64(200)))
	for _, sample := range []struct {
		stream              bool
		format              string
		duration, firstByte int64
		image               bool
	}{
		{false, "openai/chat_completions", 60000, 59000, false},
		{true, "openai/image_generations", 60000, 59000, false},
		{true, "openai/chat_completions", 0, 1150, false},
		{true, "gemini/contents", 60000, 59000, true},
	} {
		req, _ := f.addRequest(t, at, "model", request.StatusCompleted, 1000, 4000, 0, 0, 0, lo.ToPtr(sample.firstByte))
		f.client.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(f.project.ID).SetChannelID(f.channel.ID).SetModelID("model").SetStatus(requestexecution.StatusCompleted).SetStream(sample.stream).SetFormat(sample.format).SetRequestBody([]byte(`{}`)).SetMetricsLatencyMs(sample.duration).SetMetricsFirstByteLatencyMs(sample.firstByte).SaveX(f.ctx)
		if sample.image {
			f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(req.ID)).SetCostSnapshot(&objects.RequestCostSnapshot{Images: []objects.ImageOutput{{Source: "file", Width: 1024, Height: 1024}}}).SaveX(f.ctx)
		}
	}
	filter := ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll}
	rows, err := f.service.queryGroups(f.ctx, f.project.ID, filter, nil, time.Now())
	require.NoError(t, err)
	metrics := rows[0].metrics()
	require.EqualValues(t, 2, metrics.SpeedSampleCount)
	require.Equal(t, 300.0, *metrics.AvgTokensPerSecond)
	require.Zero(t, metrics.UnpricedRequestCount)
	speeds, err := RequestOutputSpeeds(f.ctx, f.client, []int{first.ID})
	require.NoError(t, err)
	require.InDelta(t, 99000.0/500, *speeds[first.ID], 1e-9)
	usage := f.client.UsageLog.Query().Where(usagelog.RequestIDEQ(first.ID)).OnlyX(f.ctx)
	f.client.UsageLog.UpdateOne(usage).ClearTotalCost().SaveX(f.ctx)
	rows, err = f.service.queryGroups(f.ctx, f.project.ID, filter, nil, time.Now())
	require.NoError(t, err)
	metrics = rows[0].metrics()
	require.Equal(t, 1, metrics.UnpricedRequestCount)
	require.Equal(t, 5, metrics.PricedRequestCount)
	require.InDelta(t, 0.4, *metrics.AvgCostPerRequest, 1e-9)
	require.InDelta(t, 2_000_000.0/21_500, *metrics.AvgCostPerMillionTokens, 1e-9)
	require.Equal(t, 2.0, metrics.TotalCost)
	require.NoError(t, ArchiveRequestStatistics(f.ctx, f.client, []int{first.ID}))
	archived, err := f.service.queryGroups(f.ctx, f.project.ID, filter, nil, time.Now())
	require.NoError(t, err)
	require.Equal(t, rows, archived)
}

func TestConsumptionSpeedUsesMeasuredWindowAndRejectsUnknownArchives(t *testing.T) {
	f := newConsumptionFixture(t)
	at := time.Now().Add(-time.Hour)
	var ids []int
	for _, firstByte := range []*int64{lo.ToPtr(int64(1593)), lo.ToPtr(int64(12193)), nil} {
		req, execution := f.addRequest(t, at, "forwarded", request.StatusCompleted, 1000, 486, 0, 0, 1, firstByte)
		execution.Update().SetMetricsLatencyMs(13442).SaveX(f.ctx)
		ids = append(ids, req.ID)
	}
	speeds, err := RequestOutputSpeeds(f.ctx, f.client, ids)
	require.NoError(t, err)
	for _, id := range ids {
		require.InDelta(t, 485000.0/(13442-700), *speeds[id], 1e-8)
	}
	require.NoError(t, ArchiveRequestStatistics(f.ctx, f.client, ids[:1]))
	archives := f.client.UsageArchive.Query().Where(usagearchive.RequestIDEQ(ids[0])).AllX(f.ctx)
	for _, archive := range archives {
		require.Equal(t, 3, archive.SpeedVersion)
		archive.Update().SetSpeedVersion(2).SetSpeedSum(9999).SaveX(f.ctx)
	}
	rows, err := f.service.queryGroups(f.ctx, f.project.ID, ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost}, nil, time.Now())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.EqualValues(t, 3, rows[0].Requests)
	require.EqualValues(t, 1, rows[0].SpeedCount)
	require.InDelta(t, 486000.0/1249, *rows[0].metrics().AvgTokensPerSecond, 1e-8)
}

func TestConsumptionLocalAdmissionOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name         string
		success      bool
		upstreamFail bool
		wantRate     *float64
	}{
		{name: "only local rejections"},
		{name: "success and local rejections", success: true, wantRate: lo.ToPtr(1.0)},
		{name: "upstream 429 still counts", success: true, upstreamFail: true, wantRate: lo.ToPtr(0.5)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConsumptionFixture(t)
			at := time.Now().Add(-time.Hour)
			messages := []string{
				"channel 测试渠道 is at capacity (queue_full); please retry shortly",
				"channel 测试渠道 is at capacity (queue_timeout); please retry shortly",
				"channel 测试渠道 exhausted local RPM limit 10; please retry shortly",
			}
			if tc.upstreamFail {
				messages = append(messages, "upstream is overloaded")
			}
			for _, message := range messages {
				_, execution := f.addRequest(t, at, "model", request.StatusFailed, 0, 0, 0, 0, 0, nil)
				f.client.RequestExecution.UpdateOne(execution).SetResponseStatusCode(429).SetErrorMessage(message).SaveX(f.ctx)
			}
			wantCount := len(messages)
			wantCost := 0.0
			if tc.success {
				f.addRequest(t, at, "model", request.StatusCompleted, 100, 10, 0, 0, 2, nil)
				wantCount++
				wantCost = 2
			}
			result, err := f.service.Leaderboard(f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard)), ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll})
			require.NoError(t, err)
			require.Len(t, result.Entries, 1)
			entry := result.Entries[0]
			require.Equal(t, wantCount, entry.Metrics.RequestCount)
			require.Equal(t, wantCost, entry.Metrics.TotalCost)
			require.Equal(t, tc.wantRate, entry.Metrics.SuccessRate)
			require.Equal(t, tc.wantRate, entry.Models[0].Metrics.SuccessRate)
		})
	}
}

func TestConsumptionUserDisplayNameSearch(t *testing.T) {
	for _, tc := range []struct {
		name, first, last, search, display string
	}{
		{"full name", "John", "Smith", "John Smith", "John Smith"},
		{"case insensitive", "John", "Smith", "john SMITH", "John Smith"},
		{"partial full name", "John", "Smith", "ohn Smi", "John Smith"},
		{"first name", "John", "Smith", "John", "John Smith"},
		{"last name", "John", "Smith", "Smith", "John Smith"},
		{"empty last", "John", "", "John", "John"},
		{"empty first", "", "Smith", "Smith", "Smith"},
		{"email fallback", "", "", "stats@example.test", "stats@example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConsumptionFixture(t)
			f.client.User.UpdateOne(f.user).SetFirstName(tc.first).SetLastName(tc.last).SaveX(f.ctx)
			f.addRequest(t, time.Now().Add(-time.Hour), "model", request.StatusCompleted, 100, 10, 0, 0, 1, nil)
			ctx := f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard))
			input := ConsumptionFilter{Dimension: ConsumptionDimensionUser, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll, Search: &tc.search}
			result, err := f.service.Leaderboard(ctx, input)
			require.NoError(t, err)
			require.Len(t, result.Entries, 1)
			require.Equal(t, tc.display, result.Entries[0].Name)
			other := f.client.Project.Create().SetName("other").SaveX(f.ctx)
			input.ProjectID = &objects.GUID{Type: ent.TypeProject, ID: other.ID}
			result, err = f.service.Leaderboard(ctx, input)
			require.NoError(t, err)
			require.Empty(t, result.Entries)
		})
	}
}

func TestConsumptionCacheWindowsIdempotenceAndConfidence(t *testing.T) {
	f := newConsumptionFixture(t)
	now := time.Now().Truncate(cacheWindowInterval)
	for i := range 5 {
		f.addRequest(t, now.Add(-30*time.Minute), fmt.Sprintf("model-%d", i%2), request.StatusCompleted, 1000, 10, 800, 0, 1, nil)
	}
	f.addRequest(t, now.Add(-30*time.Minute), "model-0", request.StatusFailed, 0, 0, 0, 0, 0, nil)
	f.addRequest(t, now.Add(-5*time.Minute), "recent-model", request.StatusCompleted, 1000, 10, 1000, 0, 1, nil)
	require.NoError(t, f.service.aggregateCacheWindows(f.ctx, now))
	count := f.client.CacheEffectivenessWindow.Query().CountX(f.ctx)
	require.Equal(t, 2, count)
	require.NoError(t, f.service.writeCacheWindow(f.ctx, f.project.ID, now.Add(-30*time.Minute), now.Add(-25*time.Minute)))
	require.Equal(t, count, f.client.CacheEffectivenessWindow.Query().CountX(f.ctx))
	result, err := f.service.Leaderboard(f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard)), ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll})
	require.NoError(t, err)
	// floor(5/6*10000)=8333; floor(8333*3000/10000)=2499; floor(8000*2499/10000)=1999.
	require.Equal(t, 1999, *result.Entries[0].Metrics.CacheCoefficient)
	for _, model := range result.Entries[0].Models {
		if model.Model == "recent-model" {
			require.Nil(t, model.Metrics.CacheCoefficient)
		}
	}
}

func TestConsumptionCacheWindowsExcludeAmbiguousUsage(t *testing.T) {
	f := newConsumptionFixture(t)
	at := time.Now().UTC().Add(-time.Hour).Truncate(cacheWindowInterval)
	f.addRequest(t, at, "model-a", request.StatusCompleted, 1000, 100, 800, 0, 1, nil)
	ambiguous, _ := f.addRequest(t, at, "model-a", request.StatusCompleted, 1000, 100, 400, 0, 1, nil)
	f.client.UsageLog.Create().SetRequestID(ambiguous.ID).SetProjectID(f.project.ID).
		SetChannelID(f.channel.ID).SetAPIKeyID(f.key.ID).SetModelID("model-a").
		SetPromptTokens(1000).SetCompletionTokens(50).SetTotalTokens(1050).
		SetPromptCachedTokens(500).SetTotalCost(0.5).SaveX(f.ctx)

	require.NoError(t, f.service.writeCacheWindow(f.ctx, f.project.ID, at, at.Add(cacheWindowInterval)))
	window := f.client.CacheEffectivenessWindow.Query().OnlyX(f.ctx)
	require.EqualValues(t, 2, window.SampleCount, "ambiguous requests remain observable samples")
	require.EqualValues(t, 1, window.EligibleCount)
	require.EqualValues(t, 1000, window.TheoreticalTokens)
	require.EqualValues(t, 800, window.ObservedTokens, "retry usage must not inflate final-execution cache reads")

	// This gate only changes cache effectiveness. Billing and token totals still
	// retain all recorded usage, including the additional charged attempt.
	result, err := f.service.Leaderboard(f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard)), ConsumptionFilter{
		Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll,
	})
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
	require.Equal(t, 2, result.Entries[0].Metrics.RequestCount)
	require.InDelta(t, 2.5, result.Entries[0].Metrics.TotalCost, 1e-9)
	require.EqualValues(t, 3250, result.Entries[0].Metrics.TotalTokens)
}

func TestConsumptionCacheWindowsCombineModelsTTLsAndProjects(t *testing.T) {
	f := newConsumptionFixture(t)
	at := time.Now().UTC().Add(-time.Hour).Truncate(cacheWindowInterval)
	f.addRequest(t, at, "model", request.StatusCompleted, 1000, 10, 500, 0, 1, nil)
	for _, bucket := range []struct {
		projectID  int
		model, ttl string
		samples    int64
	}{
		{f.project.ID, " model ", "5m", 99},
		{f.project.ID, "model", "1h", 1},
		{f.project.ID + 1, "model", "5m", 100},
	} {
		observed := bucket.samples * 500
		if bucket.projectID != f.project.ID {
			observed = bucket.samples * 1000
		}
		f.client.CacheEffectivenessWindow.Create().SetProjectID(bucket.projectID).SetChannelID(f.channel.ID).
			SetModelID(bucket.model).SetCacheTTLBucket(bucket.ttl).SetWindowStart(at).SetWindowEnd(at.Add(cacheWindowInterval)).
			SetSampleCount(bucket.samples).SetEligibleCount(bucket.samples).SetTheoreticalTokens(bucket.samples * 1000).SetObservedTokens(observed).SaveX(f.ctx)
	}
	input := ConsumptionFilter{ProjectID: &objects.GUID{Type: ent.TypeProject, ID: f.project.ID}, Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCache, Period: ConsumptionPeriodAll}
	result, err := f.service.Leaderboard(f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard)), input)
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
	entry := result.Entries[0]
	require.Equal(t, 5000, *entry.Metrics.CacheCoefficient, "combine samples before applying the 100-sample confidence threshold")
	require.Equal(t, 5000, *entry.Models[0].Metrics.CacheCoefficient, "model names are normalized before combining TTL buckets")
}

func TestConsumptionCalendarRanges(t *testing.T) {
	location, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	now := time.Date(2026, 3, 8, 12, 0, 0, 0, location)
	start, end, err := consumptionRange(ConsumptionFilter{Period: ConsumptionPeriodToday}, now, location)
	require.NoError(t, err)
	require.Equal(t, 23*time.Hour, end.Sub(*start))
	start, end, err = consumptionRange(ConsumptionFilter{Period: ConsumptionPeriodWeek}, now, location)
	require.NoError(t, err)
	require.Equal(t, time.Monday, start.Weekday())
	require.Equal(t, 2, start.Day())
	require.Equal(t, 9, end.Day())
	start, end, err = consumptionRange(ConsumptionFilter{Period: ConsumptionPeriodCustom, StartDate: lo.ToPtr("2026-03-08"), EndDate: lo.ToPtr("2026-03-08")}, now, location)
	require.NoError(t, err)
	require.Equal(t, 23*time.Hour, end.Sub(*start))
	_, _, err = consumptionRange(ConsumptionFilter{Period: ConsumptionPeriodCustom, StartDate: lo.ToPtr("2026-03-09"), EndDate: lo.ToPtr("2026-03-08")}, now, location)
	require.Error(t, err)
}

func TestConsumptionFiltersUTCRecordsByLocalDay(t *testing.T) {
	for _, timezone := range []string{"Asia/Shanghai", "America/Los_Angeles"} {
		t.Run(timezone, func(t *testing.T) {
			f := newConsumptionFixture(t)
			location, err := time.LoadLocation(timezone)
			require.NoError(t, err)
			require.NoError(t, f.service.system.SetGeneralSettings(f.ctx, SystemGeneralSettings{Timezone: timezone, CurrencyCode: "USD"}))
			now := time.Now().In(location)
			start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, location)
			end := start.AddDate(0, 0, 1)
			// Production timestamps use UTC even when the configured calendar day does not.
			f.addRequest(t, start.Add(-time.Minute).UTC(), "yesterday", request.StatusCompleted, 100, 10, 0, 0, 1, nil)
			f.addRequest(t, start.Add(time.Minute).UTC(), "today", request.StatusCompleted, 100, 10, 0, 0, 2, nil)
			f.addRequest(t, end.Add(time.Minute).UTC(), "tomorrow", request.StatusCompleted, 100, 10, 0, 0, 3, nil)
			result, err := f.service.Leaderboard(f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard)), ConsumptionFilter{
				Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodToday,
			})
			require.NoError(t, err)
			require.Len(t, result.Entries, 1)
			require.Equal(t, 2.0, result.Entries[0].Metrics.TotalCost)
			require.Len(t, result.Entries[0].Models, 1)
			require.Equal(t, "today", result.Entries[0].Models[0].Model)
		})
	}
}

func TestConsumptionCacheWindowsWithNonUTCClock(t *testing.T) {
	f := newConsumptionFixture(t)
	now := time.Date(2026, 10, 29, 14, 0, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	at := now.Add(-30 * time.Minute).UTC()
	f.addRequest(t, at, "model", request.StatusCompleted, 1000, 100, 800, 0, 2, nil)
	require.NoError(t, f.service.aggregateCacheWindows(f.ctx, now))
	windows, err := f.client.CacheEffectivenessWindow.Query().All(f.ctx)
	require.NoError(t, err)
	require.Len(t, windows, 1)
	require.Equal(t, int64(1), windows[0].EligibleCount)
	require.Equal(t, int64(800), windows[0].ObservedTokens)
	require.True(t, windows[0].WindowStart.Equal(at.Truncate(cacheWindowInterval)))
}

func TestRequestStreamRateRequiresMeasuredTokenInterval(t *testing.T) {
	f := newConsumptionFixture(t)
	for _, sample := range []struct {
		name   string
		tokens int64
		first  *int64
		stream bool
	}{
		{"single token", 1, lo.ToPtr(int64(100)), true},
		{"no token", 0, lo.ToPtr(int64(100)), true},
		{"missing first token", 101, nil, true},
		{"zero interval", 101, lo.ToPtr(int64(1200)), true},
		{"negative first token", 101, lo.ToPtr(int64(-1)), true},
		{"non-streaming", 101, lo.ToPtr(int64(100)), false},
	} {
		t.Run(sample.name, func(t *testing.T) {
			req := f.client.Request.Create().SetProjectID(f.project.ID).SetChannelID(f.channel.ID).
				SetModelID("model").SetStream(sample.stream).SetRequestBody([]byte(`{}`)).SetStatus(request.StatusCompleted).SaveX(f.ctx)
			f.client.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(f.project.ID).SetChannelID(f.channel.ID).
				SetModelID("model").SetStream(sample.stream).SetRequestBody([]byte(`{}`)).SetStatus(requestexecution.StatusCompleted).
				SetMetricsLatencyMs(1200).SetMetricsFirstByteLatencyMs(10).SetNillableMetricsFirstTokenLatencyMs(sample.first).SaveX(f.ctx)
			f.client.UsageLog.Create().SetRequestID(req.ID).SetProjectID(f.project.ID).SetChannelID(f.channel.ID).
				SetModelID("model").SetPromptTokens(100).SetCompletionTokens(sample.tokens).SetTotalTokens(100 + sample.tokens).SaveX(f.ctx)
			speeds, err := RequestOutputSpeeds(f.ctx, f.client, []int{req.ID})
			require.NoError(t, err)
			require.Nil(t, speeds[req.ID])
		})
	}
}
