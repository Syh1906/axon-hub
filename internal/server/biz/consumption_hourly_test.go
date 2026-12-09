package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"entgo.io/ent/dialect"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	stdsql "database/sql"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionsnapshot"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/usagelog"
)

func TestConsumptionColdDayQueryCount(t *testing.T) {
	f := newConsumptionFixture(t)
	start := time.Date(2026, 10, 10, 16, 0, 0, 0, time.UTC)
	day := "2026-10-11"
	group := f.client.APIKeyGroup.Create().SetName("group").SetProjectID(f.project.ID).SaveX(f.ctx)
	f.client.APIKey.UpdateOne(f.key).SetGroupRef(group.ID).ExecX(f.ctx)
	for i := range 48 {
		f.addRequest(t, start.Add(time.Duration(i)*30*time.Minute), fmt.Sprintf("m-%d", i%3), request.StatusCompleted, 100, 20, 10, 0, 2, nil)
	}
	for _, dim := range []ConsumptionDimension{ConsumptionDimensionAPIKeyGroup, ConsumptionDimensionChannel} {
		t.Run(string(dim), func(t *testing.T) {
			reads := 0
			reader := *f.service
			reader.client = ent.NewClient(ent.Driver(dialect.Debug(f.client.Driver(), func(values ...any) {
				if strings.Contains(fmt.Sprint(values...), "query=") {
					reads++
				}
			})))
			input := ConsumptionFilter{Period: ConsumptionPeriodCustom, StartDate: &day, EndDate: &day, Dimension: dim, Metric: ConsumptionMetricCost, OmitPerformance: dim != ConsumptionDimensionChannel}
			query := consumptionDayQuery{Version: consumptionVersion(input), Project: f.project.ID, Timezone: "Asia/Shanghai", Currency: "USD", Start: start, End: start.Add(24 * time.Hour), Filter: input}
			began := time.Now()
			result, _, err := reader.readConsumptionDay(f.ctx, query, &ent.ConsumptionSnapshot{})
			t.Logf("SQL=%d elapsed=%s", reads, time.Since(began))
			require.NoError(t, err)
			require.Len(t, result.Entries, 1)
			require.Equal(t, 48, result.Entries[0].Metrics.RequestCount)
			require.Equal(t, 96.0, result.Entries[0].Metrics.TotalCost)
			require.Less(t, reads, 100, "相邻小时应合并读取")
			if dim == ConsumptionDimensionChannel {
				require.Less(t, reads, 45, "无旧汇总的历史渠道榜应合并读取剩余小时")
			}
		})
	}
}

func TestConsumptionHourlyReusesUnchangedFacts(t *testing.T) {
	f := newConsumptionFixture(t)
	loc := f.service.system.TimeLocation(f.ctx)
	at := time.Now().In(loc).AddDate(0, 0, -2)
	start := time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, loc)
	r, _ := f.addRequest(t, start.Add(2*time.Hour), "model-a", request.StatusCompleted, 100, 20, 10, 0, 2, nil)
	f.addRequest(t, start.Add(15*time.Hour), "model-b", request.StatusCompleted, 200, 40, 0, 0, 3, nil)
	day := start.Format("2006-01-02")
	input := ConsumptionFilter{
		Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost,
		Period: ConsumptionPeriodCustom, StartDate: &day, EndDate: &day, OmitPerformance: true,
	}
	ctx := contexts.WithProjectID(contexts.WithUser(f.ctx, f.user), f.project.ID)
	page, err := f.readSlices(t, ctx, input, nil, "usage")
	require.NoError(t, err)
	require.Equal(t, 5.0, page.Slices[0].Entries[0].Metrics.TotalCost)
	stored := f.client.ConsumptionSnapshot.Query().Where(consumptionsnapshot.QueryIsNil()).AllX(f.ctx)
	require.Len(t, stored, 24)
	before := map[int]*ent.ConsumptionSnapshot{}
	for _, hour := range stored {
		before[hour.ID] = hour
		require.False(t, hour.Pending)
		require.NotContains(t, string(hour.Payload), "request_body")
	}
	f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(r.ID)).SetTotalCost(7).ExecX(f.ctx)
	page, err = f.readSlices(t, ctx, input, nil, "usage")
	require.NoError(t, err)
	require.Equal(t, 10.0, page.Slices[0].Entries[0].Metrics.TotalCost)
	changed := 0
	for _, hour := range f.client.ConsumptionSnapshot.Query().Where(consumptionsnapshot.QueryIsNil()).AllX(f.ctx) {
		if hour.Fingerprint != before[hour.ID].Fingerprint {
			changed++
			require.Equal(t, start.Add(2*time.Hour).Unix(), hour.RangeStart.Unix())
		} else {
			require.Equal(t, before[hour.ID].GeneratedAt, hour.GeneratedAt)
		}
	}
	require.Equal(t, 1, changed, "补价只重建受影响小时")
}

func TestConsumptionHourlyMatchesWholeDay(t *testing.T) {
	testConsumptionHourlyMatchesWholeDay(t, newConsumptionFixture(t))
}

func TestConsumptionHourBatchAttribution(t *testing.T) {
	for name, fixture := range map[string]func(*testing.T) *consumptionFixture{
		"sqlite": newConsumptionFixture, "postgres": newStatisticsPostgresFixture, "mysql": newStatisticsMySQLFixture,
	} {
		t.Run(name, func(t *testing.T) {
			f := fixture(t)
			// This test compares persisted batch checkpoints. The active hour is
			// materialized separately in the final daily snapshot.
			at := time.Now().UTC().Truncate(time.Hour).Add(-24 * time.Hour)
			req, _ := addCrossChannelBillingAt(t, f, at.Add(15*time.Minute), lo.ToPtr(0.02))
			require.NoError(t, ArchiveRequestStatistics(f.ctx, f.client, []int{req.ID}))
			f.addRequest(t, at.Add(time.Hour), "model-a", request.StatusCompleted, 100, 20, 10, 0, 2, nil)
			for i, end := range []time.Time{at.Add(time.Hour), at.Add(time.Hour + 5*time.Minute)} {
				f.client.CacheEffectivenessWindow.Create().SetProjectID(f.project.ID).SetChannelID(f.channel.ID).
					SetModelID("model-a").SetCacheTTLBucket("5m").SetWindowStart(end.Add(-5 * time.Minute)).SetWindowEnd(end).
					SetSampleCount(int64(i + 1)).SetEligibleCount(1).SetTheoreticalTokens(100).SetObservedTokens(30).SaveX(f.ctx)
			}
			query := consumptionDayQuery{
				Version: 5,
				Project: f.project.ID,
				Start:   at.Add(-30 * time.Minute),
				End:     at.Add(2 * time.Hour),
				Filter:  ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost, DailySnapshot: true},
			}
			require.NoError(t, f.service.prepareConsumptionHours(f.ctx, query, &ent.ConsumptionSnapshot{}))
			hours, err := f.service.consumptionHours(f.ctx, query, true)
			require.NoError(t, err)
			for _, hour := range hours {
				require.NotNil(t, hour.stored, "closed hour starting %s must have a batch checkpoint", hour.start)
				var got consumptionHourPayload
				require.NoError(t, json.Unmarshal(hour.stored.Payload, &got))
				want, err := f.service.queryGroupsFacts(f.ctx, f.project.ID, query.Filter, &hour.start, hour.end)
				require.NoError(t, err)
				require.ElementsMatch(t, want.rows, got.Rows)
				require.ElementsMatch(t, want.attempts, got.Attempts)
				require.ElementsMatch(t, want.cache, got.Cache)
			}
		})
	}
}

func TestConsumptionHourlyMatchesWholeDayPostgres(t *testing.T) {
	testConsumptionHourlyMatchesWholeDay(t, newStatisticsPostgresFixture(t))
}

func TestConsumptionHourlyMatchesWholeDayMySQL(t *testing.T) {
	testConsumptionHourlyMatchesWholeDay(t, newStatisticsMySQLFixture(t))
}

func testConsumptionHourlyMatchesWholeDay(t *testing.T, f *consumptionFixture) {
	loc := f.service.system.TimeLocation(f.ctx)
	at := time.Now().In(loc).AddDate(0, 0, -2)
	start := time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, loc)
	f.addRequest(t, start.Add(2*time.Hour), "model-a", request.StatusCompleted, 100, 20, 10, 0, 2, nil)
	f.addRequest(t, start.Add(15*time.Hour), "model-b", request.StatusFailed, 200, 40, 0, 0, 3, nil)
	for _, dim := range []ConsumptionDimension{ConsumptionDimensionChannel, ConsumptionDimensionModel, ConsumptionDimensionAPIKey} {
		for _, metric := range []ConsumptionMetric{ConsumptionMetricCost, ConsumptionMetricCache} {
			day := start.Format("2006-01-02")
			input := ConsumptionFilter{
				Dimension: dim, Metric: metric, Period: ConsumptionPeriodCustom,
				StartDate: &day, EndDate: &day, Uncached: true, DailySnapshot: true,
			}
			query := consumptionDayQuery{Version: consumptionSnapshotVersion, Project: f.project.ID, Timezone: loc.String(), Currency: "USD", Start: start.UTC(), End: start.AddDate(0, 0, 1).UTC(), Filter: input}
			whole, err := f.service.query(f.ctx, input, "snapshot", f.project.ID)
			require.NoError(t, err)
			parts, _, err := f.service.readConsumptionDay(f.ctx, query, &ent.ConsumptionSnapshot{})
			require.NoError(t, err)
			require.Equal(t, whole.Entries, parts.Entries, "%s/%s", dim, metric)
			require.Equal(t, whole.ModelEntries, parts.ModelEntries)
			require.ElementsMatch(t, whole.PerformanceSamples, parts.PerformanceSamples)
		}
	}
}

func TestConsumptionHourlyBillingArchivePostgres(t *testing.T) {
	f := newStatisticsPostgresFixture(t)
	r, _ := addCrossChannelBilling(t, f, lo.ToPtr(0.02))
	start := r.CreatedAt.UTC().Truncate(time.Hour)
	filter := ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost, DailySnapshot: true}
	check := func() {
		rows, err := f.service.queryGroups(f.ctx, f.project.ID, filter, &start, start.Add(time.Hour))
		require.NoError(t, err)
		total := 0.0
		for _, row := range rows {
			total += row.Cost
		}
		require.InDelta(t, 0.05, total, 1e-10)
		speeds, err := RequestOutputSpeeds(f.ctx, f.client, []int{r.ID})
		require.NoError(t, err)
		require.NotNil(t, speeds[r.ID])
	}
	check()
	require.NoError(t, f.service.writeCacheWindow(f.ctx, f.project.ID, start, start.Add(time.Hour)))
	require.NoError(t, ArchiveRequestStatistics(f.ctx, f.client, []int{r.ID}))
	check()
	logs := f.client.UsageLog.Query().Where(usagelog.RequestIDEQ(r.ID)).Select(ArchivedUsageFields...).AllX(f.ctx)
	require.NoError(t, ArchiveUsageStatistics(f.ctx, f.client, logs))
	f.client.UsageLog.Delete().Where(usagelog.RequestIDEQ(r.ID)).ExecX(f.ctx)
	rows, err := f.service.queryGroups(f.ctx, f.project.ID, filter, &start, start.Add(time.Hour))
	require.NoError(t, err)
	total := 0.0
	for _, row := range rows {
		total += row.Cost
	}
	require.InDelta(t, 0.05, total, 1e-10)
}

func TestConsumptionHourlyKeepsCommittedProgress(t *testing.T) {
	f := newConsumptionFixture(t)
	loc := f.service.system.TimeLocation(f.ctx)
	at := time.Now().In(loc).AddDate(0, 0, -2)
	start := time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, loc)
	f.addRequest(t, start.Add(time.Hour), "model-a", request.StatusCompleted, 100, 20, 0, 0, 2, nil)
	day := start.Format("2006-01-02")
	query := consumptionDayQuery{
		Version: consumptionSnapshotVersion, Project: f.project.ID, Timezone: loc.String(), Currency: "USD", Start: start.UTC(), End: start.AddDate(0, 0, 1).UTC(),
		Filter: ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodCustom, StartDate: &day, EndDate: &day, OmitPerformance: true},
	}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	writes := 0
	f.client.ConsumptionSnapshot.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if m.Op().Is(ent.OpCreate) {
				writes++
				if writes == 4 {
					cancel()
					return nil, context.Canceled
				}
			}
			return next.Mutate(ctx, m)
		})
	})
	_, _, err := f.service.readConsumptionDay(ctx, query, &ent.ConsumptionSnapshot{})
	require.ErrorIs(t, err, context.Canceled)
	before := f.client.ConsumptionSnapshot.Query().Where(consumptionsnapshot.QueryIsNil()).AllX(f.ctx)
	require.Len(t, before, 3, "后续小时取消不回滚已提交进度")
	result, _, err := f.service.readConsumptionDay(f.ctx, query, &ent.ConsumptionSnapshot{})
	require.NoError(t, err)
	require.Equal(t, 2.0, result.Entries[0].Metrics.TotalCost)
	for _, hour := range before {
		after := f.client.ConsumptionSnapshot.GetX(f.ctx, hour.ID)
		require.Equal(t, hour.GeneratedAt, after.GeneratedAt)
	}
}

func TestConsumptionHourlyCalendarBoundaries(t *testing.T) {
	f := newConsumptionFixture(t)
	for _, tc := range []struct {
		zone, day string
		hours     int
	}{
		{"America/New_York", "2026-03-08", 23},
		{"America/New_York", "2026-11-01", 25},
		{"Asia/Kolkata", "2026-11-16", 25},
	} {
		loc, err := time.LoadLocation(tc.zone)
		require.NoError(t, err)
		start, err := time.ParseInLocation("2006-01-02", tc.day, loc)
		require.NoError(t, err)
		end := start.AddDate(0, 0, 1)
		hours, err := f.service.consumptionHours(f.ctx, consumptionDayQuery{Project: f.project.ID, Start: start.UTC(), End: end.UTC(), Timezone: tc.zone}, false)
		require.NoError(t, err)
		require.Len(t, hours, tc.hours)
		next := start.UTC()
		for _, hour := range hours {
			require.Equal(t, next, hour.start)
			require.True(t, hour.end.After(hour.start))
			require.LessOrEqual(t, hour.end.Sub(hour.start), time.Hour)
			next = hour.end
		}
		require.Equal(t, end.UTC(), next, "夏令时与半小时时区必须完整覆盖、没有重叠")
	}
}

func TestConsumptionHourlyRechecksCorrectionPostgres(t *testing.T) {
	f := newStatisticsPostgresFixture(t)
	start := time.Date(2026, 11, 10, 16, 0, 0, 0, time.UTC)
	r, _ := f.addRequest(t, start.Add(time.Minute), "model-a", request.StatusCompleted, 100, 20, 0, 0, 2, nil)
	f.addRequest(t, start.Add(time.Hour+time.Minute), "model-a", request.StatusCompleted, 100, 20, 0, 0, 3, nil)
	injected := false
	f.client.ConsumptionSnapshot.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if at, ok := m.Field("range_start"); m.Op().Is(ent.OpCreate) && ok && at.(time.Time).Equal(start.Add(time.Hour)) && !injected {
				injected = true
				// Another connection corrects an already committed hour while a
				// later hour is being prepared in its own repeatable-read snapshot.
				f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(r.ID)).SetTotalCost(7).ExecX(f.ctx)
			}
			return next.Mutate(ctx, m)
		})
	})
	day := "2026-11-11"
	query := consumptionDayQuery{
		Version: consumptionSnapshotVersion, Project: f.project.ID, Start: start, End: start.Add(24 * time.Hour), Timezone: "Asia/Shanghai", Currency: "USD",
		Filter: ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodCustom, StartDate: &day, EndDate: &day, OmitPerformance: true},
	}
	result, _, err := f.service.readConsumptionDay(f.ctx, query, &ent.ConsumptionSnapshot{})
	require.NoError(t, err)
	require.True(t, injected)
	require.Equal(t, 10.0, result.Entries[0].Metrics.TotalCost, "最终复核必须替换准备后被修正的小时")
}

type consumptionActiveHourProbe struct {
	dialect.Driver

	key          string
	aggregations int
	commits      int
	afterCommit  func()
}

func (d *consumptionActiveHourProbe) BeginTx(ctx context.Context, opts *stdsql.TxOptions) (dialect.Tx, error) {
	tx, err := d.Driver.(interface {
		BeginTx(context.Context, *stdsql.TxOptions) (dialect.Tx, error)
	}).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &consumptionActiveHourProbeTx{Tx: tx, probe: d}, nil
}

type consumptionActiveHourProbeTx struct {
	dialect.Tx

	probe       *consumptionActiveHourProbe
	activeWrite bool
}

func (tx *consumptionActiveHourProbeTx) Query(ctx context.Context, query string, args, rows any) error {
	if strings.HasPrefix(query, "INSERT INTO") && strings.Contains(query, "consumption_snapshots") {
		for _, arg := range args.([]any) {
			if key, ok := arg.(string); ok && key == tx.probe.key {
				tx.activeWrite = true
			}
		}
	}
	unquoted := strings.NewReplacer("`", "", "\"", "").Replace(query)
	keyFacts := strings.HasPrefix(unquoted, "SELECT COALESCE(requests.api_key_id")
	channelFacts := strings.HasPrefix(unquoted, "SELECT channel.id AS entity_id") && strings.Contains(unquoted, "TRIM(execution.model_id)")
	if (keyFacts || channelFacts) && strings.Contains(unquoted, "SUM(") {
		tx.probe.aggregations++
	}
	return tx.Tx.Query(ctx, query, args, rows)
}

func (tx *consumptionActiveHourProbeTx) Exec(ctx context.Context, query string, args, result any) error {
	if strings.HasPrefix(query, "INSERT INTO") && strings.Contains(query, "consumption_snapshots") {
		for _, arg := range args.([]any) {
			if key, ok := arg.(string); ok && key == tx.probe.key {
				tx.activeWrite = true
			}
		}
	}
	return tx.Tx.Exec(ctx, query, args, result)
}

func (tx *consumptionActiveHourProbeTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	tx.probe.commits++
	if tx.activeWrite && tx.probe.afterCommit != nil {
		after := tx.probe.afterCommit
		tx.probe.afterCommit = nil
		after()
	}
	return nil
}

func TestConsumptionActiveHourDoesNotRepeatAcrossSnapshotBoundary(t *testing.T) {
	for _, dimension := range []ConsumptionDimension{ConsumptionDimensionAPIKeyGroup, ConsumptionDimensionChannel} {
		t.Run(string(dimension), func(t *testing.T) { testConsumptionActiveHourDoesNotRepeatAcrossSnapshotBoundary(t, dimension) })
	}
}

func testConsumptionActiveHourDoesNotRepeatAcrossSnapshotBoundary(t *testing.T, dimension ConsumptionDimension) {
	f := newConsumptionFixture(t)
	if dimension == ConsumptionDimensionAPIKeyGroup {
		group := f.client.APIKeyGroup.Create().SetProjectID(f.project.ID).SetName("active-hour-group").SaveX(f.ctx)
		f.key = f.client.APIKey.UpdateOne(f.key).SetGroupRef(group.ID).SaveX(f.ctx)
	}
	location := f.service.system.TimeLocation(f.ctx)
	now := time.Now().UTC()
	start := consumptionDateStart(now.In(location), location)
	req, _ := f.addRequest(t, now, "model-a", request.StatusCompleted, 100, 20, 0, 0, 2, nil)
	day := start.Format(time.DateOnly)
	input := ConsumptionFilter{Dimension: dimension, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodCustom, StartDate: &day, EndDate: &day, OmitPerformance: dimension != ConsumptionDimensionChannel}
	query := consumptionDayQuery{Version: consumptionVersion(input), Project: f.project.ID, Start: start.UTC(), End: nextConsumptionDay(start).UTC(), Timezone: location.String(), Currency: "USD", Filter: input}
	query.Filter.Uncached, query.Filter.DailySnapshot = true, true
	initial, fingerprint, err := f.service.readConsumptionDay(f.ctx, query, &ent.ConsumptionSnapshot{})
	require.NoError(t, err)
	initialPayload, err := json.Marshal(initial)
	require.NoError(t, err)
	hours, err := f.service.consumptionHours(f.ctx, query, false)
	require.NoError(t, err)
	var activeKey string
	for _, hour := range hours {
		if !now.Before(hour.start) && now.Before(hour.end) {
			activeKey = hour.key
		}
	}
	require.NotEmpty(t, activeKey)
	f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(req.ID)).SetTotalCost(3).ExecX(f.ctx)
	probe := &consumptionActiveHourProbe{Driver: f.client.Driver(), key: activeKey, afterCommit: func() {
		// Simulate a bill committing between a preparatory hour transaction and
		// the final daily snapshot, without adding query logging overhead.
		f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(req.ID)).SetTotalCost(9).ExecX(f.ctx)
	}}
	reader := *f.service
	reader.client = ent.NewClient(ent.Driver(probe))
	result, _, err := reader.readConsumptionDay(f.ctx, query, &ent.ConsumptionSnapshot{Payload: initialPayload, Fingerprint: fingerprint})
	require.NoError(t, err)
	require.Len(t, result.Entries, 1)
	t.Logf("active_hour_aggregations=%d committed_snapshots=%d snapshot_cost=%g", probe.aggregations, probe.commits, result.Entries[0].Metrics.TotalCost)
	require.Equal(t, 1, probe.aggregations, "an unfinished hour must be calculated only in the final consistent snapshot, not committed in preparation and calculated again after a bill")
	require.Equal(t, 1, probe.commits, "the active hour must not need a separate preparatory commit before the final daily snapshot")
	require.Equal(t, 3.0, result.Entries[0].Metrics.TotalCost, "a bill committed after the snapshot keeps the published snapshot's cutoff rather than relabeling newer values")
	latest, _, err := f.service.readConsumptionDay(f.ctx, query, &ent.ConsumptionSnapshot{})
	require.NoError(t, err)
	require.Equal(t, 9.0, latest.Entries[0].Metrics.TotalCost)
}

func TestConsumptionActiveHourRetainsFutureBatchPreparation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newConsumptionFixture(t)
		start := time.Now().UTC().Truncate(time.Hour)
		f.addRequest(t, start.Add(time.Minute), "active", request.StatusCompleted, 100, 20, 0, 0, 2, nil)
		f.addRequest(t, start.Add(2*time.Hour+time.Minute), "future", request.StatusCompleted, 100, 20, 0, 0, 5, nil)
		input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodCustom, OmitPerformance: true, DailySnapshot: true, Uncached: true}
		query := consumptionDayQuery{Version: consumptionVersion(input), Project: f.project.ID, Start: start, End: start.Add(8 * time.Hour), Timezone: "UTC", Currency: "USD", Filter: input}
		probe := &consumptionActiveHourProbe{Driver: f.client.Driver()}
		reader := *f.service
		reader.client = ent.NewClient(ent.Driver(probe))
		require.NoError(t, reader.prepareConsumptionHours(f.ctx, query, &ent.ConsumptionSnapshot{}))
		hours, err := reader.consumptionHours(f.ctx, query, true)
		require.NoError(t, err)
		require.Len(t, hours, 8)
		require.Nil(t, hours[0].stored, "only the actual active hour is deferred to the final consistent snapshot")
		futureCost := 0.0
		for _, hour := range hours[1:] {
			require.NotNil(t, hour.stored, "not-yet-started hours must retain durable batch checkpoints")
			payload, err := reader.readConsumptionHour(f.ctx, query, hour)
			require.NoError(t, err)
			for _, row := range payload.Rows {
				futureCost += row.Cost
			}
		}
		require.Equal(t, 5.0, futureCost, "preexisting future facts must not disappear when deferring the active hour")
		require.Greater(t, probe.aggregations, 0)
		require.Less(t, probe.aggregations, len(hours)-1, "future hours must be aggregated in batches rather than one query per hour")
		require.Less(t, probe.commits, len(hours)-1, "future preparation must retain its batch transaction semantics")
		before := probe.aggregations
		facts, err := readStatisticsSnapshot(f.ctx, reader.client, false, func(client *ent.Client) (*consumptionFacts, error) {
			final := reader
			final.client = client
			return final.consumptionHourlyFacts(f.ctx, query)
		})
		require.NoError(t, err)
		require.Equal(t, before+1, probe.aggregations, "the final read must reuse every prepared future hour and aggregate only the active hour")
		cost := 0.0
		for _, row := range facts.rows {
			cost += row.Cost
		}
		require.Equal(t, 7.0, cost)
	})
}
