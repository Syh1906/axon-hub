package biz

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionsnapshot"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/stretchr/testify/require"
)

func TestConsumptionMonthWaitsForLastDay(t *testing.T) {
	f := newConsumptionFixture(t)
	ctx := f.viewer(t, f.project.ID, "read_leaderboard")
	// 当地十月从 01:00 开始，十一月从 00:00 开始。
	require.NoError(t, f.service.system.SetGeneralSettings(f.ctx, SystemGeneralSettings{Timezone: "America/Asuncion", CurrencyCode: "USD"}))
	start := time.Date(2023, 10, 1, 1, 0, 0, 0, f.service.system.TimeLocation(f.ctx))
	asOf := start.AddDate(0, 0, 2).Add(12 * time.Hour)
	for i := range 3 {
		f.addRequest(t, start.AddDate(0, 0, i), "a", request.StatusCompleted, 1, 0, 0, 0, float64(i+1), nil)
	}
	group := f.client.APIKeyGroup.Create().SetProjectID(f.project.ID).SetName("group").SaveX(f.ctx)
	f.key.Update().SetGroupRef(group.ID).ExecX(f.ctx)
	input := ConsumptionFilter{Period: ConsumptionPeriodMonth, Dimension: ConsumptionDimensionAPIKeyGroup, Metric: ConsumptionMetricCost, OmitPerformance: true}
	page, err := f.service.RankedPage(ctx, input, false, 0, nil, nil, true, nil, &asOf)
	require.NoError(t, err)
	require.True(t, page.Pending)
	for range 2 {
		require.NoError(t, f.service.fillConsumptionSnapshot(f.ctx))
	}
	last := f.client.ConsumptionSnapshot.Query().Where(consumptionsnapshot.Pending(true)).OnlyX(f.ctx)
	subscribed := func() bool {
		f.service.ready.mu.Lock()
		defer f.service.ready.mu.Unlock()
		return f.service.ready.waiting[last.CacheKey] != nil
	}
	readWhileWaiting := func(ctx context.Context, filter ConsumptionFilter, action func()) {
		t.Helper()
		var wg sync.WaitGroup
		wg.Go(func() {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("read monthly ranking: %v", p)
				}
			}()
			page, err = f.service.RankedPage(ctx, filter, false, 0, nil, nil, true, nil, &asOf)
		})
		defer wg.Wait()
		require.Eventually(t, subscribed, time.Second, time.Millisecond)
		action()
	}
	custom := input
	custom.Period, custom.StartDate, custom.EndDate = ConsumptionPeriodCustom, new("2023-10-01"), new("2023-10-31")
	leaving, cancel := context.WithCancel(ctx)
	defer cancel()
	readWhileWaiting(leaving, custom, cancel)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, subscribed())

	waiting, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	page, err = f.service.RankedPage(waiting, input, false, 0, nil, nil, true, nil, &asOf)
	require.NoError(t, err)
	require.True(t, page.Pending)
	require.True(t, asOf.Equal(page.ResolvedAt))
	require.False(t, subscribed())

	readWhileWaiting(ctx, input, func() { require.NoError(t, f.service.fillConsumptionSnapshot(f.ctx)) })
	require.NoError(t, err)
	require.False(t, subscribed())
	require.False(t, page.Pending)
	require.True(t, asOf.Equal(page.ResolvedAt))
	require.Equal(t, 6.0, page.Result.Entries[0].Metrics.TotalCost)
	export, err := f.service.ExportRanking(ctx, input, RankingSnapshot{Revision: page.Result.Revision, AsOf: asOf}, nil, true, nil, nil, true)
	require.NoError(t, err)
	require.Equal(t, page.Result.Entries, export.Entries)
}

func TestConsumptionRankedPageRevisions(t *testing.T) {
	f := newConsumptionFixture(t)
	now := time.Now().Add(-3 * time.Hour)
	req, _ := f.addRequest(t, now.AddDate(0, 0, -32), "A", request.StatusCompleted, 100, 0, 40, 0, 2, nil)
	f.addRequest(t, now, "B", request.StatusCompleted, 900, 0, 60, 0, 8, nil)
	ctx := contexts.WithProjectID(contexts.WithUser(f.ctx, f.user), f.project.ID)
	input := ConsumptionFilter{Period: ConsumptionPeriodAll, Metric: ConsumptionMetricCost, Dimension: ConsumptionDimensionAPIKey, OmitPerformance: true}
	read := func() *ConsumptionResult {
		return f.readAllRanked(t, ctx, input, true).Result
	}
	first := read()
	require.Len(t, first.Entries, 1)
	e := first.Entries[0]
	require.Equal(t, 10.0, e.Metrics.TotalCost)
	require.Len(t, e.Models, 2)
	require.Equal(t, "B", e.Models[0].Model)
	require.InDelta(t, 0.1, *e.Metrics.CacheHitRate, 1e-9)
	again := read()
	require.Equal(t, first.Revision, again.Revision, "unchanged ALL dates reuse their ranking")
	require.Equal(t, again.ResolvedAt, again.RangeEnd)
	require.Equal(t, first.Entries, again.Entries, "persisted rows survive a process cache miss")
	f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(req.ID)).SetTotalCost(9).ExecX(f.ctx)
	fixed, err := f.service.RankedPage(ctx, input, true, 0, &first.Revision, nil, true, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 10.0, fixed.Result.Entries[0].Metrics.TotalCost)
	f.service.rankings.Purge()
	latest := read()
	_, err = f.service.RankedPage(ctx, input, true, 1, &first.Revision, nil, true, nil, &first.ResolvedAt)
	require.ErrorIs(t, err, ErrRankingChanged)
	require.NotEqual(t, first.Revision, latest.Revision)
	require.Equal(t, 17.0, latest.Entries[0].Metrics.TotalCost)
	_, err = f.service.RankedPage(f.ctx, input, true, 0, &first.Revision, nil, true, nil, nil)
	require.Error(t, err)
}

func TestConsumptionRankedPageRechecksFirstDateAfterBackfill(t *testing.T) {
	f := newConsumptionFixture(t)
	now := time.Now()
	f.addRequest(t, now, "A", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	ctx := contexts.WithProjectID(contexts.WithUser(f.ctx, f.user), f.project.ID)
	input := ConsumptionFilter{Period: ConsumptionPeriodAll, Metric: ConsumptionMetricCost, Dimension: ConsumptionDimensionAPIKey, OmitPerformance: true}
	first := f.readAllRanked(t, ctx, input, true)
	require.Equal(t, 2.0, first.Result.Entries[0].Metrics.TotalCost)
	f.addRequest(t, now.AddDate(0, 0, -1), "B", request.StatusCompleted, 100, 0, 0, 0, 7, nil)
	stale, err := f.service.RankedPage(ctx, input, true, 0, nil, nil, true, nil, nil)
	require.NoError(t, err)
	require.False(t, stale.Pending)
	require.Equal(t, first.ResolvedAt, stale.ResolvedAt, "stale results retain their published cutoff")
	require.Equal(t, 2.0, stale.Result.Entries[0].Metrics.TotalCost)
	page := f.readAllRanked(t, ctx, input, true)
	require.Equal(t, 9.0, page.Result.Entries[0].Metrics.TotalCost)
	require.NotEqual(t, first.Result.Revision, page.Result.Revision)
}

func TestConsumptionRankWindowSortsAllRows(t *testing.T) {
	full := &ConsumptionResult{}
	for i := 1; i <= 130; i++ {
		full.Entries = append(full.Entries, &ConsumptionEntry{ID: objects.GUID{ID: i}, Name: fmt.Sprintf("key-%03d", i), Metrics: ConsumptionMetrics{TotalCost: float64(i)}, Models: []*ConsumptionModel{{Model: "m", Metrics: ConsumptionMetrics{TotalCost: float64(i)}}}})
	}
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKeyGroup}
	key := "totalCost"
	ordered, err := orderConsumptionRanking(full, input, nil, &key, true)
	require.NoError(t, err)
	page, err := consumptionRankWindow(ordered, input.Dimension, 0)
	require.NoError(t, err)
	require.Equal(t, 64, *page.NextOffset)
	require.Equal(t, 130.0, page.Result.Entries[0].Models[0].Metrics.TotalCost)
	page, err = consumptionRankWindow(ordered, input.Dimension, *page.NextOffset)
	require.NoError(t, err)
	require.Equal(t, 66.0, page.Result.Entries[0].Metrics.TotalCost)
	require.Equal(t, 1, full.Entries[0].ID.ID)
	search := "key-130"
	input.Search = &search
	ordered, err = orderConsumptionRanking(full, input, nil, nil, false)
	require.NoError(t, err)
	require.Len(t, ordered.Entries, 1)
	require.Equal(t, 130, ordered.Entries[0].ID.ID)
}

func TestConsumptionRangeUsesStableModelOrderForChannelSpeed(t *testing.T) {
	input := ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost}
	day := &ConsumptionResult{}
	speeds := map[string]float64{"a": 40.1, "b": 40.1, "c": 100.4}
	for i, order := range [][]string{{"c", "a", "b"}, {"a", "b", "c"}} {
		entry := &ConsumptionEntry{ID: objects.GUID{Type: ent.TypeChannel, ID: i + 1}}
		for _, name := range order {
			entry.Models = append(entry.Models, &ConsumptionModel{Model: name})
			day.PerformanceSamples = append(day.PerformanceSamples, &ConsumptionPerformanceSample{
				ChannelID: entry.ID, Model: name, Metrics: ConsumptionMetrics{SpeedSum: speeds[name], SpeedSampleCount: 1},
			})
		}
		day.Entries = append(day.Entries, entry)
	}
	totals := newConsumptionRangeTotals()
	totals.add(day)
	ranking := totals.finish(input, &ConsumptionSlicePage{}, "test")
	want := (speeds["a"] + speeds["b"] + speeds["c"]) / 3
	for _, entry := range ranking.Entries {
		require.NotNil(t, entry.Metrics.AvgTokensPerSecond)
		require.Equal(t, want, *entry.Metrics.AvgTokensPerSecond)
	}
}

func TestConsumptionRankMatchesBrowserSearch(t *testing.T) {
	rows := &ConsumptionResult{Entries: []*ConsumptionEntry{{Name: "İstanbul"}, {Name: "Istanbul"}, {Name: "ΟΣ"}}}
	for _, tc := range []struct{ search, want string }{
		{"istan", "Istanbul"},
		{"\ufeffİs\ufeff", "İstanbul"},
		{"ος", "ΟΣ"},
	} {
		result, err := orderConsumptionRanking(rows, ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Search: &tc.search}, nil, nil, false)
		require.NoError(t, err)
		require.Len(t, result.Entries, 1)
		require.Equal(t, tc.want, result.Entries[0].Name)
	}
}

func TestConsumptionAdaptivePoolLimits(t *testing.T) {
	base := sql.DBStats{MaxOpenConnections: 16}
	require.GreaterOrEqual(t, consumptionWorkerLimit(dialect.Postgres, 3, base, base), 1)
	busy := base
	busy.InUse = 8
	require.Equal(t, 1, consumptionWorkerLimit(dialect.Postgres, 3, base, busy))
	busy = base
	busy.WaitCount++
	require.Equal(t, 1, consumptionWorkerLimit(dialect.Postgres, 3, base, busy))
	busy.InUse = 16
	require.Zero(t, consumptionWorkerLimit(dialect.Postgres, 3, base, busy))
	require.Equal(t, 1, consumptionWorkerLimit(dialect.SQLite, 3, base, base))
	var p consumptionWritePressure
	p.usual.Store(int64(time.Millisecond))
	p.observe(time.Now().Add(-50 * time.Millisecond))
	require.Greater(t, p.yieldUntil.Load(), time.Now().UnixNano())
	now := time.Now()
	p.yieldUntil.Store(0)
	require.Equal(t, 1, p.limit(4, now, 2))
	require.Equal(t, 2, p.limit(4, now, 4))
	require.Equal(t, 4, p.limit(4, now.Add(3*time.Second), 4))
}

func TestConsumptionSharedWorkerSlotsPostgres(t *testing.T) {
	f := newStatisticsPostgresFixture(t)
	now := time.Now()
	for i := 0; i < 5; i++ {
		f.client.ConsumptionSnapshot.Create().SetCacheKey(fmt.Sprintf("date-%d", i)).SetProjectID(f.project.ID).SetRangeStart(now.AddDate(0, 0, -i)).SetRangeEnd(now).SetGeneratedAt(time.Unix(0, 0)).SetRequestedAt(now).SetQuery([]byte("{}")).SaveX(f.ctx)
	}
	var wg sync.WaitGroup
	type claim struct {
		job *ent.ConsumptionSnapshot
		err error
	}
	results := make(chan claim, 5)
	for i := range 5 {
		wg.Go(func() {
			j, err := f.service.claimConsumptionDate(f.ctx, now, fmt.Sprint(i), 2)
			results <- claim{j, err}
		})
	}
	wg.Wait()
	close(results)
	ids := map[int]bool{}
	for res := range results {
		require.NoError(t, res.err)
		if res.job != nil {
			require.False(t, ids[res.job.ID])
			ids[res.job.ID] = true
		}
	}
	require.Len(t, ids, 2)
}

func TestConsumptionRankedChannelSamplesAcrossDays(t *testing.T) {
	id := objects.GUID{Type: ent.TypeChannel, ID: 3}
	totals := newConsumptionRangeTotals()
	totals.add(&ConsumptionResult{PerformanceSamples: []*ConsumptionPerformanceSample{
		{ChannelID: id, Model: "A", Metrics: ConsumptionMetrics{OutcomeCount: 2, SuccessCount: 1, FirstTokenSum: 900, FirstTokenCount: 2}},
		{ChannelID: id, Model: "never billed", Metrics: ConsumptionMetrics{OutcomeCount: 4, SuccessCount: 4}},
	}, CacheSamples: []*ConsumptionCacheSample{{ChannelID: id, Model: "A", Samples: 10, Eligible: 10, Observed: 40, Theoretical: 100}}})
	totals.add(&ConsumptionResult{Entries: []*ConsumptionEntry{{ID: id, Metrics: ConsumptionMetrics{RequestCount: 1, TotalCost: 2}, Models: []*ConsumptionModel{
		{Model: "A", Metrics: ConsumptionMetrics{TotalCost: 2}},
	}}}})
	row := totals.finish(ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost}, &ConsumptionSlicePage{}, "r").Entries[0]
	require.Equal(t, 1, row.Metrics.RequestCount)
	for _, m := range []ConsumptionMetrics{row.Metrics, row.Models[0].Metrics} {
		require.Equal(t, 2.0, m.TotalCost)
		require.Equal(t, 0.5, *m.SuccessRate)
		require.Equal(t, 450.0, *m.AvgFirstTokenMs)
		require.EqualValues(t, 10, m.CoefficientSamples)
	}
}

func TestConsumptionEmptyDayReopensAfterBackdatedUsage(t *testing.T) {
	f := newConsumptionFixture(t)
	at := time.Now().AddDate(0, 0, -3)
	day := at.In(f.service.system.TimeLocation(f.ctx)).Format("2006-01-02")
	input := ConsumptionFilter{Period: ConsumptionPeriodCustom, StartDate: &day, EndDate: &day, Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost}
	viewer := contexts.WithProjectID(contexts.WithUser(f.ctx, f.user), f.project.ID)
	empty, err := f.readSlices(t, viewer, input, nil, "usage")
	require.NoError(t, err)
	require.Len(t, empty.Slices, 1)
	require.Empty(t, empty.Slices[0].Entries)
	require.Equal(t, 1, f.client.ConsumptionSnapshot.Query().CountX(f.ctx))
	f.addRequest(t, at, "new", request.StatusCompleted, 40, 60, 0, 0, 3, nil)
	fresh, err := f.readSlices(t, viewer, input, nil, "usage")
	require.NoError(t, err)
	require.Equal(t, 3.0, fresh.Slices[0].Entries[0].Models[0].Metrics.TotalCost)
}

func TestConsumptionOversizeDaySelectsRankedPage(t *testing.T) {
	f := newConsumptionFixture(t)
	today := time.Now()
	f.addRequest(t, today, "A", request.StatusCompleted, 30, 20, 0, 0, 1, nil)
	ctx := contexts.WithProjectID(contexts.WithUser(f.ctx, f.user), f.project.ID)
	in := ConsumptionFilter{Period: ConsumptionPeriodToday, Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost}
	page, err := f.readSlices(t, ctx, in, nil, "usage")
	require.NoError(t, err)
	row := page.Slices[0].Entries[0]
	for len(row.Models) < 10000 {
		row.Models = append(row.Models, row.Models[0])
	}
	payload, err := json.Marshal(page.Slices[0])
	require.NoError(t, err)
	job := f.client.ConsumptionSnapshot.Query().Where(consumptionsnapshot.QueryNotNil()).OnlyX(f.ctx)
	f.client.ConsumptionSnapshot.UpdateOne(job).SetPayload(payload).ExecX(f.ctx)
	in.AllowRankedPage = true
	page, err = f.service.Slices(ctx, in, nil, "usage")
	require.NoError(t, err)
	require.True(t, page.UseRankedPage)
	require.Empty(t, page.Slices)
	in.AllowRankedPage = false
	page, err = f.service.Slices(ctx, in, nil, "usage")
	require.NoError(t, err)
	require.Len(t, page.Slices[0].Entries[0].Models, 10000)
}

func TestConsumptionConcurrentColdSQLite(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:consumption_shared_read?mode=memory&cache=shared&_pragma=busy_timeout(5000)")
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	client.Driver().(*entsql.Driver).DB().SetMaxOpenConns(4)
	f := newConsumptionFixtureWithClient(t, client)
	ctx, cancel := context.WithTimeout(contexts.WithProjectID(contexts.WithUser(f.ctx, f.user), f.project.ID), 5*time.Second)
	defer cancel()
	var arrived atomic.Int32
	both := make(chan struct{})
	client.ConsumptionSnapshot.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if m.Op().Is(ent.OpCreate) {
				switch arrived.Add(1) {
				case 1:
					select {
					case <-both:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				case 2:
					close(both)
				}
			}
			return next.Mutate(ctx, m)
		})
	})
	input := ConsumptionFilter{Period: ConsumptionPeriodToday, Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost}
	errors := make(chan error, 2)
	for range 2 {
		go func() { _, err := f.service.Slices(ctx, input, nil, "usage"); errors <- err }()
	}
	for range 2 {
		require.NoError(t, <-errors)
	}
	require.Equal(t, 1, client.ConsumptionSnapshot.Query().CountX(ctx))
}

func TestConsumptionExportUsesDisplayedSnapshot(t *testing.T) {
	f := newConsumptionFixture(t)
	at := time.Now().UTC().Add(-48 * time.Hour)
	location, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	date := at.In(location).Format(time.DateOnly)
	f.addRequest(t, at, "model-2", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	f.addRequest(t, at, "model-10", request.StatusCompleted, 200, 0, 0, 0, 9, nil)
	input := ConsumptionFilter{Period: ConsumptionPeriodCustom, StartDate: &date, EndDate: &date, Dimension: ConsumptionDimensionModel, Metric: ConsumptionMetricCost}
	ctx := f.viewer(t, f.project.ID, "read_leaderboard")
	daily, err := f.readSlices(t, ctx, input, nil, "leaderboard")
	require.NoError(t, err)
	snapshot := RankingSnapshot{AsOf: daily.ResolvedAt, Days: daily.Days, Currency: daily.CurrencyCode, Timezone: daily.Timezone}
	desc := true
	order := "totalCost"
	result, err := f.service.ExportRanking(ctx, input, snapshot, &order, desc, nil, new(1), false)
	require.NoError(t, err)
	require.Len(t, result.ModelEntries, 1)
	require.Equal(t, "model-10", result.ModelEntries[0].Model)
	require.Equal(t, 9.0, result.ModelEntries[0].Metrics.TotalCost)

	page, err := f.service.RankedPage(ctx, input, false, 0, &result.Revision, &order, desc, nil, &daily.ResolvedAt)
	require.NoError(t, err)
	require.Equal(t, 2, page.TotalCount)
	snapshot = RankingSnapshot{Revision: page.Result.Revision, AsOf: page.ResolvedAt}
	// 命中整榜缓存时，导出全部行也应直接使用已核对的数据。
	var queries atomic.Int64
	f.client.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, q ent.Query) (ent.Value, error) { queries.Add(1); return next.Query(ctx, q) })
	}))
	all, err := f.service.ExportRanking(ctx, input, snapshot, &order, desc, nil, nil, false)
	require.NoError(t, err)
	require.Len(t, all.ModelEntries, 2)
	require.Same(t, result.ModelEntries[0], all.ModelEntries[0])
	input.Search = new("model-2")
	matches, err := f.service.ExportRanking(ctx, input, snapshot, &order, desc, nil, nil, false)
	require.NoError(t, err)
	require.Len(t, matches.ModelEntries, 1)
	require.Equal(t, "model-2", matches.ModelEntries[0].Model)
	require.Zero(t, queries.Load())
	input.Search = nil
	_, err = f.service.ExportRanking(f.ctx, input, snapshot, nil, false, nil, nil, false)
	require.ErrorIs(t, err, ErrLeaderboardPermission)
	snapshot.Revision = strings.Repeat("0", 64)
	_, err = f.service.ExportRanking(ctx, input, snapshot, nil, false, nil, nil, false)
	require.ErrorIs(t, err, ErrRankingChanged)
}

func TestConsumptionCivilDayBoundaries(t *testing.T) {
	for _, tc := range []struct{ zone, date, start string }{
		{"America/New_York", "2040-12-31", "2040-12-31T05:00:00Z"},
		{"America/Sao_Paulo", "2018-11-04", "2018-11-04T03:00:00Z"},
		{"America/Havana", "2025-11-02", "2025-11-02T04:00:00Z"},
		{"Pacific/Apia", "2011-12-30", "2011-12-30T10:00:00Z"},
	} {
		location, err := time.LoadLocation(tc.zone)
		require.NoError(t, err)
		date, err := time.Parse(time.DateOnly, tc.date)
		require.NoError(t, err)
		require.Equal(t, tc.start, consumptionDateStart(date, location).UTC().Format(time.RFC3339))
	}
}

func TestConsumptionExportAfterMidnightClockChange(t *testing.T) {
	f := newConsumptionFixture(t)
	require.NoError(t, f.service.system.SetGeneralSettings(f.ctx, SystemGeneralSettings{Timezone: "America/Sao_Paulo", CurrencyCode: "USD"}))
	input := ConsumptionFilter{Period: ConsumptionPeriodCustom, StartDate: new("2018-11-03"), EndDate: new("2018-11-04"), Dimension: ConsumptionDimensionModel, Metric: ConsumptionMetricCost}
	ctx := f.viewer(t, f.project.ID, "read_leaderboard")
	f.addRequest(t, time.Date(2018, 11, 3, 12, 0, 0, 0, time.UTC), "a", request.StatusCompleted, 100, 0, 0, 0, 1, nil)
	f.addRequest(t, time.Date(2018, 11, 4, 12, 0, 0, 0, time.UTC), "b", request.StatusCompleted, 200, 0, 0, 0, 2, nil)
	daily, err := f.readSlices(t, ctx, input, nil, "leaderboard")
	require.NoError(t, err)
	ranking, err := f.service.ExportRanking(ctx, input, RankingSnapshot{AsOf: daily.ResolvedAt, Days: daily.Days, Currency: daily.CurrencyCode, Timezone: daily.Timezone}, nil, false, nil, nil, false)
	require.NoError(t, err)
	require.Len(t, ranking.ModelEntries, 2)
	require.Equal(t, "b", ranking.ModelEntries[0].Model)
}

func TestConsumptionExportCountsOnlySelectedDetailRows(t *testing.T) {
	big := &ConsumptionEntry{Models: make([]*ConsumptionModel, MaxLeaderboardExportRows)}
	result := ConsumptionResult{Entries: []*ConsumptionEntry{{}, big}}
	limited := result
	require.NoError(t, selectExportRows(&limited, ConsumptionDimensionChannel, new(1), true))
	require.Len(t, limited.Entries, 1)
	require.NoError(t, selectExportRows(&result, ConsumptionDimensionChannel, nil, false))
	require.ErrorIs(t, selectExportRows(&result, ConsumptionDimensionChannel, nil, true), ErrExportTooLarge)
	big.Models = big.Models[:MaxLeaderboardExportRows-2]
	require.NoError(t, selectExportRows(&result, ConsumptionDimensionChannel, nil, true))
	require.Equal(t, MaxLeaderboardExportRows-2, result.ModelCount())
}
