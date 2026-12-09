package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionrollupday"
	"github.com/looplj/axonhub/internal/ent/consumptionrolluprow"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/scopes"
)

// These experiments require an explicitly selected disposable database. They log
// measured distributions instead of making machine-dependent latency assertions.
func requireConsumptionRollupExperiment(t *testing.T, dsnKey string) {
	t.Helper()
	if os.Getenv("AXONHUB_TEST_CONSUMPTION_SCALE") != "1" {
		t.Skip("set AXONHUB_TEST_CONSUMPTION_SCALE=1 with an isolated local database")
	}
	require.NotEmpty(t, os.Getenv(dsnKey), "an explicitly requested experiment must not silently skip its database fixture")
}

func TestConsumptionRollupScalePostgres(t *testing.T) {
	requireConsumptionRollupExperiment(t, "AXONHUB_TEST_PG_DSN")
	testConsumptionRollupScale(t, newStatisticsPostgresFixture)
}

func TestConsumptionRollupScaleMySQL(t *testing.T) {
	requireConsumptionRollupExperiment(t, "AXONHUB_TEST_MYSQL_DSN")
	testConsumptionRollupScale(t, newStatisticsMySQLFixture)
}

func testConsumptionRollupScale(t *testing.T, fixture func(*testing.T) *consumptionFixture) {
	const entities, samples = 96, 24
	t.Log("measurement_scope=authenticated-service-call-not-GraphQL application_cold=fresh-services-with-persisted-contributions db_buffers=not-flushed")
	for _, projectUsage := range []bool{false, true} {
		view := "site-channel"
		if projectUsage {
			view = "project-key-group"
		}
		began := time.Now()
		f := fixture(t)
		t.Logf("view=%s fixture_schema_and_identity_setup=%s", view, time.Since(began))
		var seededIDs []int
		for _, days := range []int{41, 180, 365} {
			t.Run(fmt.Sprintf("%s/%d-days", view, days), func(t *testing.T) {
				input := ConsumptionFilter{Period: ConsumptionPeriodAll, Metric: ConsumptionMetricCost, Dimension: ConsumptionDimensionChannel}
				project := 0
				grant := scopes.ScopeReadLeaderboard
				if projectUsage {
					project, grant = f.project.ID, scopes.ScopeReadRequests
					input.Dimension, input.OmitPerformance = ConsumptionDimensionAPIKeyGroup, true
				}
				ids, daily, scopeID := seedConsumptionRollupScale(t, f, input, project, days, entities, seededIDs)
				seededIDs = ids
				explainConsumptionRollupScale(t, f, scopeID)
				ctx := f.viewer(t, f.project.ID, string(grant))
				capture := &consumptionRollupSQLCapture{}
				newReader := func() *ConsumptionService {
					client := ent.NewClient(ent.Driver(dialect.Debug(f.client.Driver(), capture.log)))
					return NewConsumptionService(client, NewSystemService(SystemServiceParams{Ent: client}), xcache.Config{}, ConsumptionConfig{AllTimeReads: ConsumptionAllTimeReadConfig{SiteChannels: true, ProjectUsage: true, OtherLeaderboards: true}})
				}
				reader := newReader()
				for _, phase := range []string{"application-cold", "warm"} {
					var elapsed, encoded []time.Duration
					var bytes int
					capture.reset()
					for range samples {
						if phase == "application-cold" {
							reader = newReader()
						}
						began := time.Now()
						page, err := reader.RankedPage(ctx, input, projectUsage, 0, nil, nil, true, nil, nil)
						elapsed = append(elapsed, time.Since(began))
						require.NoError(t, err)
						require.False(t, page.Pending)
						require.Equal(t, days, page.ReadyDays)
						require.Equal(t, days, page.TotalDays)
						require.Equal(t, entities, page.TotalCount)
						require.Len(t, page.Result.Entries, 64)
						require.Equal(t, ids[0], page.Result.Entries[0].ID.ID)
						require.Equal(t, float64(days*entities), page.Result.Entries[0].Metrics.TotalCost)
						require.Len(t, page.Result.Entries[0].Models, 3)
						began = time.Now()
						payload, err := json.Marshal(page)
						encoded = append(encoded, time.Since(began))
						require.NoError(t, err)
						bytes = len(payload)
					}
					require.GreaterOrEqual(t, capture.statements, samples, "SQL capture must observe the measured database reads")
					require.Zero(t, capture.historyReads, "published ALL pages must not revisit facts, hourly/daily snapshots or day contributions")
					require.Zero(t, capture.writes, "ready page reads do not publish or modify source data")
					t.Logf("view=%s days=%d entities=%d phase=%s samples=%d instrumented_service_p50=%s instrumented_service_p95=%s service_json_p95=%s service_json_bytes=%d sql_statements=%d historical_statements=%d sql_writes=%d logical_daily_payload_bytes=%d db_buffers=unchanged", view, days, entities, phase, samples, consumptionRollupPercentile(elapsed, .5), consumptionRollupPercentile(elapsed, .95), consumptionRollupPercentile(encoded, .95), bytes, capture.statements, capture.historyReads, capture.writes, daily)
				}
				first, err := reader.RankedPage(ctx, input, projectUsage, 0, nil, nil, true, nil, nil)
				require.NoError(t, err)
				require.NotNil(t, first.NextOffset)
				second, err := reader.RankedPage(ctx, input, projectUsage, *first.NextOffset, &first.Result.Revision, nil, true, nil, &first.ResolvedAt)
				require.NoError(t, err)
				require.Len(t, second.Result.Entries, entities-64)
				require.Equal(t, ids[64], second.Result.Entries[0].ID.ID)
				require.Equal(t, first.Result.Revision, second.Result.Revision)
			})
		}
	}
}

func seedConsumptionRollupScale(t *testing.T, f *consumptionFixture, input ConsumptionFilter, project, days, entities int, ids []int) ([]int, int, int) {
	t.Helper()
	kind := ent.TypeChannel
	if input.Dimension == ConsumptionDimensionAPIKeyGroup {
		kind = ent.TypeAPIKeyGroup
	}
	if len(ids) == 0 {
		ids = make([]int, entities)
		if input.Dimension == ConsumptionDimensionChannel {
			builders := make([]*ent.ChannelCreate, entities)
			for i := range builders {
				builders[i] = f.client.Channel.Create().SetName(fmt.Sprintf("scale-channel-%03d", i)).SetType("openai").SetBaseURL("https://example.test").SetSupportedModels([]string{"m0", "m1", "m2"}).SetDefaultTestModel("m0").SetCredentials(objects.ChannelCredentials{})
			}
			for i, channel := range f.client.Channel.CreateBulk(builders...).SaveX(f.ctx) {
				ids[i] = channel.ID
			}
		} else {
			builders := make([]*ent.APIKeyGroupCreate, entities)
			for i := range builders {
				builders[i] = f.client.APIKeyGroup.Create().SetProjectID(project).SetName(fmt.Sprintf("scale-group-%03d", i))
			}
			for i, group := range f.client.APIKeyGroup.CreateBulk(builders...).SaveX(f.ctx) {
				ids[i] = group.ID
			}
		}
	}
	daily := &ConsumptionResult{Timezone: "Asia/Shanghai", CurrencyCode: "USD"}
	for i, id := range ids {
		cost := float64(entities - i)
		metrics := ConsumptionMetrics{RequestCount: 3, TotalTokens: 300, TotalCost: cost, BilledCost: lo.ToPtr(cost), ChannelCost: lo.ToPtr(cost), PricedRequestCount: 3, PricedCost: cost}
		entry := &ConsumptionEntry{ID: objects.GUID{Type: kind, ID: id}, Name: fmt.Sprintf("scale-%03d", i), Metrics: metrics}
		for m := range 3 {
			modelCost := cost / 3
			entry.Models = append(entry.Models, &ConsumptionModel{Model: fmt.Sprintf("m%d", m), Metrics: ConsumptionMetrics{RequestCount: 1, TotalTokens: 100, TotalCost: modelCost, BilledCost: lo.ToPtr(modelCost), ChannelCost: lo.ToPtr(modelCost), PricedRequestCount: 1, PricedCost: modelCost}})
		}
		daily.Entries = append(daily.Entries, entry)
	}
	payload, err := json.Marshal(daily)
	require.NoError(t, err)
	now := time.Now().UTC()
	scope, err := ensureConsumptionRollup(f.ctx, f.client, project, input, daily.Timezone, daily.CurrencyCode, now)
	require.NoError(t, err)
	first := consumptionDateStart(now, f.service.system.TimeLocation(f.ctx)).AddDate(0, 0, 1-days)
	changes := make([]consumptionRollupChange, days)
	for day := range changes {
		start := first.AddDate(0, 0, day)
		changes[day] = consumptionRollupChange{Start: start.UTC(), Revision: fmt.Sprintf("fixture-day-%d", day), Result: daily}
	}
	began := time.Now()
	tx, err := f.client.Tx(f.ctx)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.Client().ConsumptionRollupDay.Delete().Where(consumptionrollupday.RollupIDEQ(scope.ID)).Exec(f.ctx)
	require.NoError(t, err)
	_, err = tx.Client().ConsumptionRollupRow.Delete().Where(consumptionrolluprow.RollupIDEQ(scope.ID)).Exec(f.ctx)
	require.NoError(t, err)
	require.NoError(t, writeConsumptionRollupDays(f.ctx, tx.Client(), scope, changes))
	require.NoError(t, tx.Client().ConsumptionRollup.UpdateOneID(scope.ID).SetRevision(fmt.Sprintf("fixture-%d", days)).SetResolvedAt(now).SetReadyDays(days).SetTotalDays(days).SetNextCheck(now.Add(time.Hour)).Exec(f.ctx))
	require.NoError(t, tx.Commit())
	publishElapsed := time.Since(began)
	var rows entsql.Rows
	require.NoError(t, f.client.Driver().Query(f.ctx, fmt.Sprintf("SELECT COUNT(*), COALESCE(SUM(OCTET_LENGTH(payload)),0) FROM consumption_rollup_days WHERE rollup_id = %d", scope.ID), []any{}, &rows))
	require.True(t, rows.Next())
	var storedDays, storedBytes int64
	require.NoError(t, rows.Scan(&storedDays, &storedBytes))
	require.NoError(t, rows.Close())
	require.EqualValues(t, days, storedDays)
	t.Logf("prepared_days=%d entities=%d contribution_publish=%s logical_daily_payload_bytes=%d stored_daily_payload_octets=%d fixture=prepared-contributions-not-raw-history", days, entities, publishElapsed, len(payload)*days, storedBytes)
	return ids, len(payload) * days, scope.ID
}

func explainConsumptionRollupScale(t *testing.T, f *consumptionFixture, scopeID int) {
	t.Helper()
	var statement string
	var args []any
	_, err := f.client.ConsumptionRollupRow.Query().Where(consumptionrolluprow.RollupIDEQ(scopeID), consumptionrolluprow.RankPositionGTE(0)).
		Order(ent.Asc(consumptionrolluprow.FieldRankPosition)).Limit(64).
		Modify(func(selector *entsql.Selector) { statement, args = selector.Clone().Query() }).
		Select(consumptionrolluprow.FieldPayload).All(f.ctx)
	require.NoError(t, err)
	require.NotEmpty(t, statement)
	prefix := "EXPLAIN (FORMAT JSON) "
	if f.client.Driver().Dialect() == dialect.MySQL {
		prefix = "EXPLAIN FORMAT=JSON "
	}
	var rows entsql.Rows
	require.NoError(t, f.client.Driver().Query(f.ctx, prefix+statement, args, &rows))
	defer rows.Close()
	plans := 0
	for rows.Next() {
		var plan string
		require.NoError(t, rows.Scan(&plan))
		t.Logf("real_explain_sql=%s args=%v plan=%s planner_settings=unchanged", statement, args, plan)
		plans++
	}
	require.NoError(t, rows.Err())
	require.Positive(t, plans)
}

type consumptionRollupSQLCapture struct {
	statements   int
	historyReads int
	writes       int
}

func (c *consumptionRollupSQLCapture) reset() { *c = consumptionRollupSQLCapture{} }

func (c *consumptionRollupSQLCapture) log(values ...any) {
	_, query, found := strings.Cut(fmt.Sprint(values...), "query=")
	if !found {
		return
	}
	query, _, _ = strings.Cut(query, " args=")
	c.statements++
	upper := strings.ToUpper(strings.TrimSpace(query))
	if strings.HasPrefix(upper, "INSERT") || strings.HasPrefix(upper, "UPDATE") || strings.HasPrefix(upper, "DELETE") {
		c.writes++
	}
	for _, table := range []string{"requests", "request_executions", "usage_logs", "request_archives", "usage_archives", "consumption_snapshots", "consumption_rollup_days"} {
		if strings.Contains(query, `"`+table+`"`) || strings.Contains(query, "`"+table+"`") {
			c.historyReads++
		}
	}
}

func consumptionRollupPercentile(values []time.Duration, quantile float64) time.Duration {
	ordered := slices.Clone(values)
	slices.Sort(ordered)
	return ordered[int(math.Ceil(float64(len(ordered))*quantile))-1]
}

func TestConsumptionRollupWriteExperimentPostgres(t *testing.T) {
	requireConsumptionRollupExperiment(t, "AXONHUB_TEST_PG_DSN")
	testConsumptionRollupWriteExperiment(t, newStatisticsPostgresFixture(t), false)
}

func TestConsumptionRollupWriteExperimentMySQL(t *testing.T) {
	requireConsumptionRollupExperiment(t, "AXONHUB_TEST_MYSQL_DSN")
	testConsumptionRollupWriteExperiment(t, newStatisticsMySQLFixture(t), false)
}

func TestConsumptionRollupNaturalWritePostgres(t *testing.T) {
	requireConsumptionRollupExperiment(t, "AXONHUB_TEST_PG_DSN")
	testConsumptionRollupWriteExperiment(t, newStatisticsPostgresFixture(t), true)
}

func TestConsumptionRollupNaturalWriteMySQL(t *testing.T) {
	requireConsumptionRollupExperiment(t, "AXONHUB_TEST_MYSQL_DSN")
	testConsumptionRollupWriteExperiment(t, newStatisticsMySQLFixture(t), true)
}

func testConsumptionRollupWriteExperiment(t *testing.T, f *consumptionFixture, natural bool) {
	const warmup = 10
	samples, deadline := 100, 150*time.Second
	if natural {
		samples, deadline = 1400, 12*time.Minute
	}
	preflight := natural && os.Getenv("AXONHUB_TEST_CONSUMPTION_PREFLIGHT") == "1"
	if preflight {
		samples, deadline = 1, 30*time.Second
	}
	const interval = 25 * time.Millisecond
	ctx, cancel := context.WithTimeout(f.ctx, deadline)
	defer cancel()
	var sqlStatements, sqlWrites atomic.Int64
	driver := f.client.Driver()
	if !natural {
		driver = dialect.Debug(driver, func(values ...any) {
			_, query, found := strings.Cut(fmt.Sprint(values...), "query=")
			if !found {
				return
			}
			query, _, _ = strings.Cut(query, " args=")
			sqlStatements.Add(1)
			upper := strings.ToUpper(strings.TrimSpace(query))
			if strings.HasPrefix(upper, "INSERT") || strings.HasPrefix(upper, "UPDATE") || strings.HasPrefix(upper, "DELETE") {
				sqlWrites.Add(1)
			}
		})
	}
	f.client = ent.NewClient(ent.Driver(driver))
	f.service = NewConsumptionService(f.client, NewSystemService(SystemServiceParams{Ent: f.client}), xcache.Config{}, ConsumptionConfig{AllTimeReads: ConsumptionAllTimeReadConfig{SiteChannels: true, ProjectUsage: true, OtherLeaderboards: true}})
	t.Logf("driver_debug=%t natural_scope_expiry=%t planned_writes_per_second=40 maintenance_period=%s phase_samples=%d", !natural, natural, consumptionRollupInterval, samples)
	if natural {
		group := f.client.APIKeyGroup.Create().SetProjectID(f.project.ID).SetName("write-experiment-group").SaveX(ctx)
		f.key = f.key.Update().SetGroupRef(group.ID).SaveX(ctx)
	}
	f.addRequest(t, time.Now().Add(-time.Minute), "m0", request.StatusCompleted, 100, 0, 0, 0, 1, nil)
	requests := seedConsumptionRollupWriteRequests(t, f, 4*(samples+warmup))
	write := func(rows []*ent.Request) ([]time.Duration, []time.Time, []int, time.Time) {
		elapsed := make([]time.Duration, 0, len(rows))
		commits := make([]time.Time, 0, len(rows))
		began := time.Now()
		next := began
		var buckets []int
		for _, row := range rows {
			time.Sleep(max(time.Duration(0), time.Until(next)))
			start := time.Now()
			_, err := f.client.UsageLog.Create().SetRequestID(row.ID).SetProjectID(f.project.ID).SetChannelID(f.channel.ID).SetAPIKeyID(f.key.ID).SetModelID("m0").SetPromptTokens(100).SetTotalTokens(100).SetTotalCost(1).Save(ctx)
			committed := time.Now()
			require.NoError(t, err)
			commits = append(commits, committed)
			elapsed = append(elapsed, committed.Sub(start))
			second := int(committed.Sub(began) / time.Second)
			for len(buckets) <= second {
				buckets = append(buckets, 0)
			}
			buckets[second]++
			next = next.Add(interval)
		}
		return elapsed, commits, buckets, began
	}
	input := ConsumptionFilter{Period: ConsumptionPeriodAll, Metric: ConsumptionMetricCost, Dimension: ConsumptionDimensionChannel}
	viewer, cancelViewer := context.WithTimeout(f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard)), deadline)
	defer cancelViewer()
	projectViewer, cancelProjectViewer := context.WithTimeout(f.viewer(t, f.project.ID, string(scopes.ScopeReadRequests)), deadline)
	defer cancelProjectViewer()
	readCost := func(readCtx context.Context) float64 {
		page, err := f.service.RankedPage(readCtx, input, false, 0, nil, nil, true, nil, nil)
		require.NoError(t, err)
		if page.Pending || len(page.Result.Entries) != 1 {
			return -1
		}
		return page.Result.Entries[0].Metrics.TotalCost
	}
	settle := func(expected int) {
		budget := time.Minute
		if preflight {
			budget = 15 * time.Second
		}
		until := time.Now().Add(budget)
		prepareCtx, stopPreparation := context.WithDeadline(ctx, until)
		defer stopPreparation()
		prepareViewer, stopViewer := context.WithDeadline(viewer, until)
		defer stopViewer()
		prepareProjectViewer, stopProjectViewer := context.WithDeadline(projectViewer, until)
		defer stopProjectViewer()
		require.NoError(t, f.client.ConsumptionRollup.Update().SetNextCheck(time.Unix(1, 0).UTC()).Exec(prepareCtx))
		channelCost, projectCost := -1.0, -1.0
		for {
			require.NoError(t, f.service.refreshConsumptionRollups(prepareCtx), "preparation expected=%d channel_cost=%g project_group_cost=%g", expected, channelCost, projectCost)
			channelCost = readCost(prepareViewer)
			if natural {
				projectInput := ConsumptionFilter{Period: ConsumptionPeriodAll, Metric: ConsumptionMetricCost, Dimension: ConsumptionDimensionAPIKeyGroup, OmitPerformance: true}
				projectPage, err := f.service.RankedPage(prepareProjectViewer, projectInput, true, 0, nil, nil, true, nil, nil)
				require.NoError(t, err)
				if !projectPage.Pending && len(projectPage.Result.Entries) == 1 {
					projectCost = projectPage.Result.Entries[0].Metrics.TotalCost
				}
			}
			t.Logf("preparation expected=%d channel_cost=%g project_group_cost=%g", expected, channelCost, projectCost)
			scopes, err := f.client.ConsumptionRollup.Query().All(prepareCtx)
			require.NoError(t, err)
			for _, scope := range scopes {
				t.Logf("preparation scope=%d dimension=%s ready=%d total=%d revision=%s next_check=%s", scope.ID, scope.Dimension, scope.ReadyDays, scope.TotalDays, scope.Revision, scope.NextCheck)
			}
			if channelCost == float64(expected) && (!natural || projectCost == float64(expected)) {
				return
			}
			require.NoError(t, prepareCtx.Err(), "fixture did not become publishable within %s", budget)
			time.Sleep(250 * time.Millisecond)
		}
	}
	var idleAll, maintainedAll []time.Duration
	var idleDue, maintainedDue []time.Duration
	var lastIdle, lastMaintained time.Duration
	var evidence []consumptionWritePhaseEvidence
	if natural && !preflight {
		defer func() {
			writeConsumptionRollupExperimentEvidence(t, "natural-"+f.client.Driver().Dialect()+".json", evidence)
		}()
	}
	phases := []bool{false, true, true, false}
	if preflight {
		phases = []bool{true}
	}
	for phase, maintained := range phases {
		rows := requests[phase*(samples+warmup) : (phase+1)*(samples+warmup)]
		write(rows[:warmup])
		beforeBills := 1 + phase*(samples+warmup) + warmup
		settle(beforeBills)
		scope, err := ensureConsumptionRollup(ctx, f.client, 0, input, "Asia/Shanghai", "USD", time.Now().UTC())
		require.NoError(t, err)
		beforeRevision := scope.Revision
		if maintained && !natural {
			require.NoError(t, f.client.ConsumptionRollup.Update().SetNextCheck(time.Unix(1, 0).UTC()).Exec(ctx))
		}
		workerCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		failures := make(chan error, 1)
		var passes atomic.Int64
		go func() {
			defer close(done)
			defer func() {
				if recovered := recover(); recovered != nil {
					err := fmt.Errorf("consumption experiment worker panic: %v", recovered)
					log.Error(workerCtx, "consumption experiment worker panic", zap.Error(err))
					failures <- err
				}
			}()
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-workerCtx.Done():
					return
				case <-ticker.C:
					if maintained {
						if err := f.service.refreshConsumptionRollups(workerCtx); err != nil {
							if workerCtx.Err() == nil {
								failures <- err
							}
							return
						}
						passes.Add(1)
					}
				}
			}
		}()
		cleanup := func() { stop(); <-done }
		t.Cleanup(cleanup)
		poolBefore := f.service.primaryPoolStats()
		var maxInUse atomic.Int64
		poolDone := make(chan struct{})
		poolCtx, stopPool := context.WithCancel(ctx)
		go func() {
			defer close(poolDone)
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Error(poolCtx, "consumption pool sampler panic", zap.Any("panic", recovered))
				}
			}()
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				inUse := int64(f.service.primaryPoolStats().InUse)
				if inUse > maxInUse.Load() {
					maxInUse.Store(inUse)
				}
				select {
				case <-poolCtx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		t.Cleanup(func() { stopPool(); <-poolDone })
		if preflight {
			for passes.Load() == 0 {
				select {
				case err := <-failures:
					require.NoError(t, err)
				default:
				}
				require.NoError(t, ctx.Err(), "preflight worker did not start")
				time.Sleep(10 * time.Millisecond)
			}
			cleanup()
			stopPool()
			<-poolDone
			t.Logf("preflight_complete=true channel_cost=%d project_group_cost=%d worker_started=true worker_stopped=true driver_debug=false", beforeBills, beforeBills)
			return
		}
		sqlStatements.Store(0)
		sqlWrites.Store(0)
		began := time.Now()
		elapsed, commits, buckets, scheduled := write(rows[warmup:])
		phaseElapsed := time.Since(began)
		poolAfter := f.service.primaryPoolStats()
		statements, writes := sqlStatements.Load(), sqlWrites.Load()
		stopPool()
		<-poolDone
		if !natural {
			require.GreaterOrEqual(t, statements, int64(samples))
		}
		p95 := consumptionRollupPercentile(elapsed, .95)
		t.Logf("phase=%d maintenance=%t samples=%d warmup=%d planned_bill_interval=%s bill_p50=%s bill_p95=%s phase_elapsed=%s commits_per_second=%v sql_statements=%d sql_writes=%d sql_instrumentation_enabled=%t pool_wait_count_delta=%d pool_wait_duration_delta=%s pool_max_in_use=%d pool_sample_interval=5ms foreground_rank_queries=0 scheduler_poll=1s", phase, maintained, samples, warmup, interval, consumptionRollupPercentile(elapsed, .5), p95, phaseElapsed, buckets, statements, writes, !natural, poolAfter.WaitCount-poolBefore.WaitCount, poolAfter.WaitDuration-poolBefore.WaitDuration, maxInUse.Load())
		lateness := make([]time.Duration, len(commits))
		for index, committed := range commits {
			lateness[index] = committed.Sub(scheduled.Add(time.Duration(index) * interval))
		}
		actualRate := float64(samples) / phaseElapsed.Seconds()
		t.Logf("phase=%d maintenance=%t reserved_rate=40 actual_completed_per_second=%.6f reserved_rate_met=%t scheduled_commit_lateness_p95=%s", phase, maintained, actualRate, actualRate >= 40, consumptionRollupPercentile(lateness, .95))
		evidence = append(evidence, consumptionWritePhaseEvidence{Maintenance: maintained, ScheduledAt: scheduled, DueAt: scope.NextCheck, CommitReturnedAt: commits, CommitElapsed: elapsed, PoolWaitCount: poolAfter.WaitCount - poolBefore.WaitCount, PoolWaitDuration: poolAfter.WaitDuration - poolBefore.WaitDuration, MaxInUse: maxInUse.Load(), CompletedPerSecond: actualRate})
		if natural {
			require.GreaterOrEqual(t, phaseElapsed, consumptionRollupInterval, "a natural measurement must cover the complete maintenance cadence")
			var due []time.Duration
			from, until := scope.NextCheck.Add(-500*time.Millisecond), scope.NextCheck.Add(1500*time.Millisecond)
			for i, committed := range commits {
				if !committed.Before(from) && committed.Before(until) {
					due = append(due, elapsed[i])
				}
			}
			require.NotEmpty(t, due, "the fixed due window must fall inside the measured phase")
			t.Logf("phase=%d maintenance=%t due_window_samples=%d due_window_bill_p95=%s due_window_definition=scheduled-expiry-minus-500ms-through-plus-1500ms natural_due_after_phase_start=%s", phase, maintained, len(due), consumptionRollupPercentile(due, .95), scope.NextCheck.Sub(began))
			if maintained {
				maintainedDue = append(maintainedDue, due...)
			} else {
				idleDue = append(idleDue, due...)
			}
		}
		if maintained {
			maintainedAll = append(maintainedAll, elapsed...)
			lastMaintained = p95
			updated := f.client.ConsumptionRollup.GetX(ctx, scope.ID)
			require.NotEqual(t, beforeRevision, updated.Revision, "each maintenance writing window must overlap a real active-day publication")
			if !natural {
				for readCost(viewer) != float64(beforeBills+samples) {
					select {
					case err := <-failures:
						require.NoError(t, err)
					default:
					}
					require.NoError(t, ctx.Err(), "committed fixture bills did not become visible")
					time.Sleep(100 * time.Millisecond)
				}
				at := time.Now()
				visibility := make([]time.Duration, len(commits))
				for i, committed := range commits {
					visibility[i] = at.Sub(committed)
				}
				t.Logf("phase=%d batch_bill_visible_p50_upper_bound=%s batch_bill_visible_p95_upper_bound=%s last_bill_visible_after=%s visibility_samples=%d visibility_grouping=final-shared-batch-publication earlier_individual_visibility=not-observed maintenance_calls=%d", phase, consumptionRollupPercentile(visibility, .5), consumptionRollupPercentile(visibility, .95), at.Sub(commits[len(commits)-1]), len(visibility), passes.Load())
			}
		} else {
			idleAll = append(idleAll, elapsed...)
			lastIdle = p95
		}
		cleanup()
		if phase == 1 || phase == 3 {
			t.Logf("pair=%d order=%s idle_bill_p95=%s maintenance_bill_p95=%s p95_change_percent=%.3f target_max_change_percent=5", phase/2, map[bool]string{true: "idle-maintenance", false: "maintenance-idle"}[phase == 1], lastIdle, lastMaintained, 100*(float64(lastMaintained)/float64(lastIdle)-1))
		}
	}
	idleP95, maintainedP95 := consumptionRollupPercentile(idleAll, .95), consumptionRollupPercentile(maintainedAll, .95)
	t.Logf("matched_samples_per_condition=%d idle_bill_p95=%s maintenance_bill_p95=%s p95_change_percent=%.3f target_max_change_percent=5 order=idle-maintenance-maintenance-idle", len(idleAll), idleP95, maintainedP95, 100*(float64(maintainedP95)/float64(idleP95)-1))
	if natural {
		idleDueP95, maintainedDueP95 := consumptionRollupPercentile(idleDue, .95), consumptionRollupPercentile(maintainedDue, .95)
		t.Logf("scheduled_due_samples_idle=%d scheduled_due_samples_maintenance=%d idle_bill_p95=%s maintenance_bill_p95=%s p95_change_percent=%.3f target_max_change_percent=5 driver_debug=false", len(idleDue), len(maintainedDue), idleDueP95, maintainedDueP95, 100*(float64(maintainedDueP95)/float64(idleDueP95)-1))
	}
}

func seedConsumptionRollupWriteRequests(t *testing.T, f *consumptionFixture, count int) []*ent.Request {
	t.Helper()
	stamp, args := "$1", []any{time.Now().UTC().Add(-time.Minute)}
	if f.client.Driver().Dialect() == dialect.MySQL {
		stamp, args = "?", []any{args[0], args[0]}
	}
	const digits = "WITH digits AS (SELECT 0 AS n UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7 UNION ALL SELECT 8 UNION ALL SELECT 9) "
	query := fmt.Sprintf("INSERT INTO requests (created_at,updated_at,project_id,api_key_id,channel_id,model_id,status,request_body) "+digits+"SELECT %s,%s,%d,%d,%d,'write-experiment','completed','{}' FROM digits a CROSS JOIN digits b CROSS JOIN digits c CROSS JOIN digits d WHERE a.n+10*b.n+100*c.n+1000*d.n < %d", stamp, stamp, f.project.ID, f.key.ID, f.channel.ID, count)
	require.NoError(t, f.client.Driver().Exec(f.ctx, query, args, nil))
	require.NoError(t, f.client.Driver().Exec(f.ctx, "INSERT INTO request_executions (created_at,updated_at,request_id,project_id,channel_id,model_id,status,request_body,stream,metrics_latency_ms,metrics_first_token_latency_ms,metrics_first_byte_latency_ms) SELECT created_at,updated_at,id,project_id,channel_id,'m0','completed','{}',true,1200,700,200 FROM requests WHERE model_id='write-experiment'", []any{}, nil))
	rows := f.client.Request.Query().Where(request.ModelIDEQ("write-experiment")).Select(request.FieldID).Order(ent.Asc(request.FieldID)).AllX(f.ctx)
	require.Len(t, rows, count)
	return rows
}

type consumptionWritePhaseEvidence struct {
	Maintenance        bool
	ScheduledAt        time.Time
	DueAt              time.Time
	CommitReturnedAt   []time.Time
	CommitElapsed      []time.Duration
	PoolWaitCount      int64
	PoolWaitDuration   time.Duration
	MaxInUse           int64
	CompletedPerSecond float64
}

func writeConsumptionRollupExperimentEvidence(t *testing.T, name string, value any) {
	t.Helper()
	directory := os.Getenv("AXONHUB_TEST_CONSUMPTION_EVIDENCE_DIR")
	require.NotEmpty(t, directory, "set an evidence directory for this explicitly requested experiment")
	require.NoError(t, os.MkdirAll(directory, 0o700))
	payload, err := json.Marshal(value)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(directory, name), payload, 0o600))
	t.Logf("raw_evidence=%s", name)
}

func TestConsumptionRollupFreshnessPostgres(t *testing.T) {
	requireConsumptionRollupExperiment(t, "AXONHUB_TEST_PG_DSN")
	testConsumptionRollupFreshness(t, newStatisticsPostgresFixture(t))
}

func TestConsumptionRollupFreshnessMySQL(t *testing.T) {
	requireConsumptionRollupExperiment(t, "AXONHUB_TEST_MYSQL_DSN")
	testConsumptionRollupFreshness(t, newStatisticsMySQLFixture(t))
}

type consumptionFreshnessPublication struct {
	View               int
	CoveredBills       int
	Revision           string
	SnapshotAt         time.Time
	FirstObservedAt    time.Time
}

func testConsumptionRollupFreshness(t *testing.T, f *consumptionFixture) {
	samples, deadline := 1400, 5*time.Minute
	preflight := os.Getenv("AXONHUB_TEST_CONSUMPTION_PREFLIGHT") == "1"
	if preflight {
		samples, deadline = 3, 30*time.Second
	}
	const interval, observationInterval = 25 * time.Millisecond, 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(f.ctx, deadline)
	defer cancel()
	f.client = ent.NewClient(ent.Driver(f.client.Driver()))
	f.service = NewConsumptionService(f.client, NewSystemService(SystemServiceParams{Ent: f.client}), xcache.Config{}, ConsumptionConfig{AllTimeReads: ConsumptionAllTimeReadConfig{SiteChannels: true, ProjectUsage: true, OtherLeaderboards: true}})
	group := f.client.APIKeyGroup.Create().SetProjectID(f.project.ID).SetName("freshness-group").SaveX(ctx)
	f.key = f.client.APIKey.UpdateOneID(f.key.ID).SetGroupRef(group.ID).SaveX(ctx)
	f.addRequest(t, time.Now().Add(-time.Minute), "m0", request.StatusCompleted, 100, 0, 0, 0, 1, nil)
	requests := seedConsumptionRollupWriteRequests(t, f, samples)
	views := []struct {
		name    string
		input   ConsumptionFilter
		viewer  context.Context
		project bool
	}{
		{"site-channel", ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost}, f.viewer(t, f.project.ID, string(scopes.ScopeReadLeaderboard)), false},
		{"project-key-group", ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: ConsumptionDimensionAPIKeyGroup, Metric: ConsumptionMetricCost, OmitPerformance: true}, f.viewer(t, f.project.ID, string(scopes.ScopeReadRequests)), true},
	}
	read := func(index int) (*ConsumptionRankedPage, error) {
		viewer, stop := context.WithTimeout(views[index].viewer, 5*time.Second)
		defer stop()
		return f.service.RankedPage(viewer, views[index].input, views[index].project, 0, nil, nil, true, nil, nil)
	}
	prepareBudget := time.Minute
	if preflight {
		prepareBudget = 15 * time.Second
	}
	prepareCtx, stopPreparation := context.WithTimeout(ctx, prepareBudget)
	for {
		require.NoError(t, f.service.refreshConsumptionRollups(prepareCtx))
		ready := 0
		for index := range views {
			page, err := read(index)
			require.NoError(t, err)
			if !page.Pending && len(page.Result.Entries) == 1 && page.Result.Entries[0].Metrics.TotalCost == 1 {
				ready++
			}
		}
		if ready == len(views) {
			break
		}
		require.NoError(t, prepareCtx.Err(), "freshness initial scope coverage is incomplete")
		time.Sleep(250 * time.Millisecond)
	}
	stopPreparation()
	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	failures := make(chan error, 2)
	go func() {
		defer close(workerDone)
		defer func() {
			if recovered := recover(); recovered != nil {
				err := fmt.Errorf("freshness worker panic: %v", recovered)
				log.Error(workerCtx, "freshness worker panic", zap.Error(err))
				failures <- err
			}
		}()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-workerCtx.Done():
				return
			case <-ticker.C:
			}
			if err := f.service.refreshConsumptionRollups(workerCtx); err != nil {
				if workerCtx.Err() == nil {
					failures <- err
				}
				return
			}
		}
	}()
	defer func() { stopWorker(); <-workerDone }()
	observations := make(chan consumptionFreshnessPublication, len(views)*(samples+1))
	observerCtx, stopObserver := context.WithCancel(ctx)
	observerDone := make(chan struct{})
	go func() {
		defer close(observerDone)
		defer func() {
			if recovered := recover(); recovered != nil {
				err := fmt.Errorf("freshness observer panic: %v", recovered)
				log.Error(observerCtx, "freshness observer panic", zap.Error(err))
				failures <- err
			}
		}()
		ticker := time.NewTicker(observationInterval)
		defer ticker.Stop()
		lastRevision := make([]string, len(views))
		for {
			select {
			case <-observerCtx.Done():
				return
			case <-ticker.C:
			}
			for index := range views {
				page, err := read(index)
				if err != nil {
					if observerCtx.Err() == nil {
						failures <- err
					}
					return
				}
				if page.Pending || len(page.Result.Entries) != 1 || page.Result.Revision == lastRevision[index] {
					continue
				}
				lastRevision[index] = page.Result.Revision
				observations <- consumptionFreshnessPublication{View: index, CoveredBills: int(page.Result.Entries[0].Metrics.TotalCost) - 1, Revision: page.Result.Revision, SnapshotAt: page.Result.ResolvedAt, FirstObservedAt: time.Now()}
			}
		}
	}()
	defer func() { stopObserver(); <-observerDone }()
	commits := make([]time.Time, samples)
	scheduled := time.Now()
	firstPublication := [2][]int{make([]int, samples), make([]int, samples)}
	covered := [2]int{}
	var publications []consumptionFreshnessPublication
	defer func() {
		stopObserver()
		<-observerDone
		stopWorker()
		<-workerDone
		for {
			select {
			case observed := <-observations:
				publications = append(publications, observed)
			default:
				writeConsumptionRollupExperimentEvidence(t, "freshness-"+f.client.Driver().Dialect()+".json", struct {
					ScheduledAt                 time.Time
					Interval                    time.Duration
					ObserverInterval            time.Duration
					CommitReturnedAt            []time.Time
					Publications                []consumptionFreshnessPublication
					FirstPublicationIndexByBill [2][]int
					ObservedCoveredBills        [2]int
					Complete                    bool
				}{scheduled, interval, observationInterval, commits, publications, firstPublication, covered, covered[0] == samples && covered[1] == samples})
				return
			}
		}
	}()
	for index, request := range requests {
		time.Sleep(max(time.Duration(0), time.Until(scheduled.Add(time.Duration(index)*interval))))
		_, err := f.client.UsageLog.Create().SetRequestID(request.ID).SetProjectID(f.project.ID).SetChannelID(f.channel.ID).SetAPIKeyID(f.key.ID).SetModelID("m0").SetPromptTokens(100).SetTotalTokens(100).SetTotalCost(1).Save(ctx)
		commits[index] = time.Now()
		require.NoError(t, err)
	}
	writeElapsed := time.Since(scheduled)
	if preflight {
		require.NoError(t, f.client.ConsumptionRollup.Update().SetNextCheck(time.Unix(1, 0).UTC()).Exec(ctx))
	}
	for covered[0] < samples || covered[1] < samples {
		select {
		case observed := <-observations:
			require.GreaterOrEqual(t, observed.CoveredBills, covered[observed.View], "unmodified, serially committed bills cannot disappear from a newer version")
			require.LessOrEqual(t, observed.CoveredBills, samples)
			for index := covered[observed.View]; index < observed.CoveredBills; index++ {
				firstPublication[observed.View][index] = len(publications)
			}
			covered[observed.View] = observed.CoveredBills
			publications = append(publications, observed)
			t.Logf("publication view=%s covered_bills=%d snapshot_at=%s first_observed_at=%s revision=%s", views[observed.View].name, observed.CoveredBills, observed.SnapshotAt.UTC().Format(time.RFC3339Nano), observed.FirstObservedAt.UTC().Format(time.RFC3339Nano), observed.Revision)
		case err := <-failures:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatalf("freshness deadline: covered=%v error=%v", covered, ctx.Err())
		}
	}
	stopObserver()
	<-observerDone
	stopWorker()
	<-workerDone
	for view := range views {
		elapsed := make([]time.Duration, samples)
		alreadyVisible, overTarget := 0, 0
		for index, committed := range commits {
			observed := publications[firstPublication[view][index]]
			elapsed[index] = observed.FirstObservedAt.Sub(committed)
			// A row may be read before Save returns to the writer; it is already
			// visible at the commit-return boundary used by this measurement.
			if elapsed[index] < 0 {
				alreadyVisible++
				elapsed[index] = 0
			}
			if elapsed[index] > time.Minute {
				overTarget++
			}
		}
		t.Logf("view=%s samples=%d first_observed_p50=%s first_observed_p95=%s first_observed_max=%s target=60s above_target=%d visible_by_commit_return=%d observer_poll=%s planned_write_interval=%s actual_completed_per_second=%.6f reservation_met=%t preflight=%t driver_debug=false measurement=commit-return-to-first-observed-containing-version not_GraphQL_or_browser_latency=true separate_from_write_P95_control=true", views[view].name, samples, consumptionRollupPercentile(elapsed, .5), consumptionRollupPercentile(elapsed, .95), consumptionRollupPercentile(elapsed, 1), overTarget, alreadyVisible, observationInterval, interval, float64(samples)/writeElapsed.Seconds(), float64(samples)/writeElapsed.Seconds() >= 40, preflight)
	}
}
