package biz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	stdsql "database/sql"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionrollup"
	"github.com/looplj/axonhub/internal/ent/consumptionrollupday"
	"github.com/looplj/axonhub/internal/ent/consumptionrolluprow"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/pkg/xcache"
)

func workerTestScope(t *testing.T, f *consumptionFixture, projectID int, input ConsumptionFilter) *ent.ConsumptionRollup {
	t.Helper()
	scope, err := ensureConsumptionRollup(f.ctx, f.client, projectID, input, f.service.system.TimeLocation(f.ctx).String(), "USD", time.Now().UTC())
	require.NoError(t, err)
	return scope
}

func workerTestRefreshScope(t *testing.T, f *consumptionFixture, id int) *ent.ConsumptionRollup {
	t.Helper()
	for range 64 {
		f.client.ConsumptionRollup.Update().Where(consumptionrollup.IDNEQ(id)).SetNextCheck(time.Now().Add(time.Hour)).ExecX(f.ctx)
		f.client.ConsumptionRollup.UpdateOneID(id).SetNextCheck(time.Unix(0, 0).UTC()).ExecX(f.ctx)
		// No viewer heartbeat is allowed to keep this test's date jobs eligible.
		f.service.demand.Store(time.Now().Add(-time.Hour).UnixNano())
		require.NoError(t, f.service.refreshConsumptionRollups(context.Background()))
		scope := f.client.ConsumptionRollup.GetX(f.ctx, id)
		if scope.Revision != "" && scope.ReadyDays == scope.TotalDays && scope.NextCheck.After(time.Now().Add(10*time.Second)) {
			return scope
		}
	}
	t.Fatal("registered consumption history did not finish")
	return nil
}

func workerTestEntry(t *testing.T, f *consumptionFixture, id int) *ConsumptionEntry {
	t.Helper()
	row := f.client.ConsumptionRollupRow.Query().Where(consumptionrolluprow.RollupIDEQ(id)).OnlyX(f.ctx)
	var entry ConsumptionEntry
	require.NoError(t, json.Unmarshal(row.Payload, &entry))
	return &entry
}

func TestConsumptionRollupMaintenancePauseLeavesDueWorkUnclaimed(t *testing.T) {
	f := newConsumptionFixture(t)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll, OmitPerformance: true}
	scope := workerTestScope(t, f, f.project.ID, input)
	f.service.config.PauseRollupMaintenance = true
	require.NoError(t, f.service.refreshConsumptionRollups(context.Background()))
	untouched := f.client.ConsumptionRollup.Query().OnlyX(f.ctx)
	require.Equal(t, scope.NextCheck, untouched.NextCheck)
	require.Empty(t, untouched.Revision)
	require.Empty(t, untouched.LeaseToken)
	f.service.config.PauseRollupMaintenance = false
	require.NotEmpty(t, workerTestRefreshScope(t, f, scope.ID).Revision)
}

func TestConsumptionRollupWorkerRegistersDefaultsWithoutViewers(t *testing.T) {
	f := newConsumptionFixture(t)
	active := f.client.Project.Create().SetName("active").SaveX(f.ctx)
	archived := f.client.Project.Create().SetName("archived").SetStatus(project.StatusArchived).SaveX(f.ctx)
	f.service.demand.Store(time.Now().Add(-time.Hour).UnixNano())
	require.NoError(t, f.service.refreshConsumptionRollups(context.Background()))
	global := f.client.ConsumptionRollup.Query().Where(consumptionrollup.ProjectIDEQ(0)).OnlyX(f.ctx)
	require.Equal(t, string(ConsumptionDimensionChannel), global.Dimension)
	require.False(t, global.OmitPerformance)
	require.NotEmpty(t, global.Revision)
	require.Zero(t, global.TotalDays)
	for _, id := range []int{f.project.ID, active.ID} {
		scope := f.client.ConsumptionRollup.Query().Where(consumptionrollup.ProjectIDEQ(id)).OnlyX(f.ctx)
		require.Equal(t, string(ConsumptionDimensionAPIKeyGroup), scope.Dimension)
		require.True(t, scope.OmitPerformance)
	}
	require.False(t, f.client.ConsumptionRollup.Query().Where(consumptionrollup.ProjectIDEQ(archived.ID)).ExistX(f.ctx))
}

func TestConsumptionRollupWorkerCorrectsOlderHistoryAndRemovals(t *testing.T) {
	f := newConsumptionFixture(t)
	location := f.service.system.TimeLocation(f.ctx)
	start := consumptionDateStart(time.Now().AddDate(0, 0, -3), location)
	first, firstExecution := f.addRequest(t, start.Add(time.Hour), "A", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	last, lastExecution := f.addRequest(t, start.AddDate(0, 0, 2).Add(time.Hour), "B", request.StatusCompleted, 100, 0, 0, 0, 5, nil)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll, OmitPerformance: true}
	scope := workerTestScope(t, f, f.project.ID, input)
	initial := workerTestRefreshScope(t, f, scope.ID)
	require.Equal(t, 7.0, workerTestEntry(t, f, scope.ID).Metrics.TotalCost)

	older, olderExecution := f.addRequest(t, start.AddDate(0, 0, -2).Add(time.Hour), "C", request.StatusCompleted, 100, 0, 0, 0, 3, nil)
	backfilled := workerTestRefreshScope(t, f, scope.ID)
	require.NotEqual(t, initial.Revision, backfilled.Revision)
	require.Equal(t, initial.TotalDays+2, backfilled.TotalDays)
	require.Equal(t, 10.0, workerTestEntry(t, f, scope.ID).Metrics.TotalCost)

	f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(first.ID)).SetTotalCost(9).ExecX(f.ctx)
	corrected := workerTestRefreshScope(t, f, scope.ID)
	require.NotEqual(t, backfilled.Revision, corrected.Revision)
	require.Equal(t, 17.0, workerTestEntry(t, f, scope.ID).Metrics.TotalCost)

	remove := func(req *ent.Request, execution *ent.RequestExecution) {
		f.client.UsageLog.Delete().Where(usagelog.RequestIDEQ(req.ID)).ExecX(f.ctx)
		f.client.RequestExecution.DeleteOne(execution).ExecX(f.ctx)
		f.client.Request.DeleteOne(req).ExecX(f.ctx)
	}
	remove(older, olderExecution)
	removed := workerTestRefreshScope(t, f, scope.ID)
	require.Equal(t, initial.TotalDays, removed.TotalDays)
	require.Equal(t, 14.0, workerTestEntry(t, f, scope.ID).Metrics.TotalCost)
	require.False(t, f.client.ConsumptionRollupDay.Query().Where(consumptionrollupday.RollupIDEQ(scope.ID), consumptionrollupday.StartLT(start.UTC())).ExistX(f.ctx))

	remove(first, firstExecution)
	remove(last, lastExecution)
	empty := workerTestRefreshScope(t, f, scope.ID)
	require.Zero(t, empty.ReadyDays)
	require.Zero(t, empty.TotalDays)
	require.Zero(t, f.client.ConsumptionRollupRow.Query().Where(consumptionrolluprow.RollupIDEQ(scope.ID)).CountX(f.ctx))
	require.Zero(t, f.client.ConsumptionRollupDay.Query().Where(consumptionrollupday.RollupIDEQ(scope.ID)).CountX(f.ctx))
}

func TestConsumptionRollupWorkerPublishesIdentityWithoutReadingDailyPayloads(t *testing.T) {
	f := newConsumptionFixture(t)
	at := consumptionDateStart(time.Now().AddDate(0, 0, -2), f.service.system.TimeLocation(f.ctx)).Add(time.Hour)
	f.addRequest(t, at, "model-a", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll}
	scope := workerTestScope(t, f, 0, input)
	initial := workerTestRefreshScope(t, f, scope.ID)
	before := workerTestEntry(t, f, scope.ID)
	payloadReads := 0
	f.client.ConsumptionSnapshot.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			value, err := next.Query(ctx, query)
			if rows, ok := value.([]*ent.ConsumptionSnapshot); ok {
				for _, row := range rows {
					if len(row.Payload) > 0 {
						payloadReads++
					}
				}
			}
			return value, err
		})
	}))
	f.client.Channel.UpdateOne(f.channel).SetName("renamed channel").SetTags([]string{"second", "first"}).ExecX(f.ctx)
	updated := workerTestRefreshScope(t, f, scope.ID)
	require.NotEqual(t, initial.Revision, updated.Revision)
	require.Zero(t, payloadReads, "label publication must not download unchanged historical blobs")
	after := workerTestEntry(t, f, scope.ID)
	require.Equal(t, "renamed channel", after.Name)
	require.Equal(t, []string{"second", "first"}, after.ChannelTags)
	require.Equal(t, before.Metrics, after.Metrics)

	unchanged := workerTestRefreshScope(t, f, scope.ID)
	require.Equal(t, updated.Revision, unchanged.Revision)
	require.True(t, unchanged.ResolvedAt.After(updated.ResolvedAt))
	require.Zero(t, payloadReads)
}

func TestConsumptionRollupWorkerCancellationPreservesPublishedVersion(t *testing.T) {
	f := newConsumptionFixture(t)
	req, _ := f.addRequest(t, time.Now().AddDate(0, 0, -1), "model-a", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll, OmitPerformance: true}
	scope := workerTestScope(t, f, f.project.ID, input)
	initial := workerTestRefreshScope(t, f, scope.ID)
	f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(req.ID)).SetTotalCost(9).ExecX(f.ctx)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	armed := true
	f.client.ConsumptionRollupRow.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			if armed {
				armed = false
				cancel()
				return nil, context.Canceled
			}
			return next.Mutate(ctx, mutation)
		})
	})
	f.client.ConsumptionRollup.Update().Where(consumptionrollup.IDNEQ(scope.ID)).SetNextCheck(time.Now().Add(time.Hour)).ExecX(f.ctx)
	f.client.ConsumptionRollup.UpdateOneID(scope.ID).SetNextCheck(time.Unix(0, 0).UTC()).ExecX(f.ctx)
	require.ErrorIs(t, f.service.refreshConsumptionRollups(ctx), context.Canceled)
	interrupted := f.client.ConsumptionRollup.GetX(f.ctx, scope.ID)
	require.Equal(t, initial.Revision, interrupted.Revision)
	require.False(t, interrupted.LeaseUntil.After(time.Now()))
	require.Equal(t, 2.0, workerTestEntry(t, f, scope.ID).Metrics.TotalCost)
	resumed := workerTestRefreshScope(t, f, scope.ID)
	require.NotEqual(t, initial.Revision, resumed.Revision)
	require.Equal(t, 9.0, workerTestEntry(t, f, scope.ID).Metrics.TotalCost)
}

func TestConsumptionRollupWorkerClaimsFairlyAndRejectsStaleOwner(t *testing.T) {
	f := newConsumptionFixture(t)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll, OmitPerformance: true}
	first := workerTestScope(t, f, f.project.ID, input)
	input.Dimension = ConsumptionDimensionUser
	second := workerTestScope(t, f, f.project.ID, input)
	now := time.Now().UTC()
	f.client.ConsumptionRollup.UpdateOneID(first.ID).SetNextCheck(now.Add(-2 * time.Minute)).ExecX(f.ctx)
	f.client.ConsumptionRollup.UpdateOneID(second.ID).SetNextCheck(now.Add(-time.Minute)).ExecX(f.ctx)
	claimed, err := f.service.claimConsumptionRollup(f.ctx, now, "old-worker", 1)
	require.NoError(t, err)
	require.Equal(t, first.ID, claimed.ID)
	peer := *f.service
	blocked, err := peer.claimConsumptionRollup(f.ctx, now, "peer", 1)
	require.NoError(t, err)
	require.Nil(t, blocked, "replicas share the scope concurrency budget")
	f.client.ConsumptionRollup.UpdateOneID(first.ID).SetLeaseUntil(now.Add(-time.Second)).SetNextCheck(now.Add(time.Hour)).ExecX(f.ctx)
	claimedSecond, err := peer.claimConsumptionRollup(f.ctx, now, "peer", 1)
	require.NoError(t, err)
	require.Equal(t, second.ID, claimedSecond.ID)
	f.client.ConsumptionRollup.UpdateOneID(first.ID).SetLeaseToken("new-owner").SetLeaseUntil(now.Add(time.Minute)).ExecX(f.ctx)
	err = f.service.publishConsumptionRollup(f.ctx, first, "old-worker", consumptionRollupFilter(first), f.service.system.TimeLocation(f.ctx), now)
	require.ErrorIs(t, err, errStatisticsSourceChanged)
	require.Empty(t, f.client.ConsumptionRollup.GetX(f.ctx, first.ID).Revision)
	require.Zero(t, f.client.ConsumptionRollupRow.Query().CountX(f.ctx))
}

func TestConsumptionRollupWorkerFailuresBackOffWithoutAbandoningScope(t *testing.T) {
	f := newConsumptionFixture(t)
	f.addRequest(t, time.Now().AddDate(0, 0, -1), "model-a", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll, OmitPerformance: true}
	scope := workerTestScope(t, f, f.project.ID, input)
	failed := errors.New("fixture history unavailable")
	armed := true
	f.client.ConsumptionSnapshot.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			if armed && mutation.Op().Is(ent.OpCreate) {
				return nil, failed
			}
			return next.Mutate(ctx, mutation)
		})
	})
	f.client.ConsumptionRollup.UpdateOneID(scope.ID).SetNextCheck(time.Unix(0, 0).UTC()).ExecX(f.ctx)
	require.ErrorIs(t, f.service.refreshConsumptionRollups(context.Background()), failed)
	cooled := f.client.ConsumptionRollup.GetX(f.ctx, scope.ID)
	require.True(t, cooled.NextCheck.After(time.Now().Add(20*time.Second)))
	require.False(t, cooled.LeaseUntil.After(time.Now()))
	armed = false
	resumed := workerTestRefreshScope(t, f, scope.ID)
	require.NotEmpty(t, resumed.Revision)
	require.Equal(t, 2.0, workerTestEntry(t, f, scope.ID).Metrics.TotalCost)
}

func TestConsumptionRollupWorkerRetainsIdleRankingUntilLedgerExpires(t *testing.T) {
	f := newConsumptionFixture(t)
	req, _ := f.addRequest(t, time.Now().AddDate(0, 0, -2), "m1", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll, OmitPerformance: true}
	scope := workerTestScope(t, f, f.project.ID, input)
	f.client.ConsumptionRollup.UpdateOneID(scope.ID).SetLastRequestedAt(time.Now().Add(-consumptionRollupRetention - time.Hour)).ExecX(f.ctx)
	published := workerTestRefreshScope(t, f, scope.ID)
	stillPublished := workerTestRefreshScope(t, f, scope.ID)
	require.Equal(t, published.Revision, stillPublished.Revision)
	require.Equal(t, 2.0, workerTestEntry(t, f, scope.ID).Metrics.TotalCost)

	f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(req.ID)).SetTotalCost(5).ExecX(f.ctx)
	require.NoError(t, ArchiveRequestStatistics(f.ctx, f.client, []int{req.ID}))
	bills := f.client.UsageLog.Query().Where(usagelog.RequestIDEQ(req.ID)).Select(ArchivedUsageFields...).AllX(f.ctx)
	require.NoError(t, ArchiveUsageStatistics(f.ctx, f.client, bills))
	f.client.UsageLog.Delete().ExecX(f.ctx)
	f.client.RequestExecution.Delete().ExecX(f.ctx)
	f.client.Request.DeleteOne(req).ExecX(f.ctx)
	archived := workerTestRefreshScope(t, f, scope.ID)
	require.NotEqual(t, published.Revision, archived.Revision)
	require.Equal(t, 5.0, workerTestEntry(t, f, scope.ID).Metrics.TotalCost)

	f.client.UsageArchive.Delete().ExecX(f.ctx)
	empty := workerTestRefreshScope(t, f, scope.ID)
	require.Zero(t, empty.TotalDays)
	f.client.ConsumptionRollup.UpdateOneID(scope.ID).SetNextCheck(time.Unix(1, 0).UTC()).ExecX(f.ctx)
	require.NoError(t, f.service.refreshConsumptionRollups(context.Background()))
	require.False(t, f.client.ConsumptionRollup.Query().Where(consumptionrollup.IDEQ(scope.ID)).ExistX(f.ctx))
	require.False(t, f.client.ConsumptionRollupRow.Query().Where(consumptionrolluprow.RollupIDEQ(scope.ID)).ExistX(f.ctx))
}

func TestConsumptionRollupWorkerRetiresInactiveScopeOnly(t *testing.T) {
	f := newConsumptionFixture(t)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll, OmitPerformance: true}
	scope := workerTestScope(t, f, f.project.ID, input)
	f.client.ConsumptionRollup.UpdateOneID(scope.ID).SetLastRequestedAt(time.Now().Add(-consumptionRollupRetention - time.Hour)).SetNextCheck(time.Unix(0, 0).UTC()).ExecX(f.ctx)
	require.NoError(t, f.service.refreshConsumptionRollups(context.Background()))
	require.False(t, f.client.ConsumptionRollup.Query().Where(consumptionrollup.IDEQ(scope.ID)).ExistX(f.ctx))
	require.True(t, f.client.Project.Query().Where(project.IDEQ(f.project.ID)).ExistX(f.ctx))
	require.True(t, f.client.APIKey.Query().ExistX(f.ctx))
	require.True(t, f.client.Channel.Query().ExistX(f.ctx))
}

func TestConsumptionRollupReopensConcurrentlyRetiredEmptyScope(t *testing.T) {
	f := newConsumptionFixture(t)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionUser, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll}
	scope := workerTestScope(t, f, f.project.ID, input)
	f.client.ConsumptionRollup.UpdateOne(scope).SetLastRequestedAt(time.Now().Add(-consumptionRollupRetention - time.Hour)).ExecX(f.ctx)
	f.client.ConsumptionRollup.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			if mutation.Op() == ent.OpUpdate {
				if _, touched := mutation.Field(consumptionrollup.FieldLastRequestedAt); touched {
					f.client.ConsumptionRollup.DeleteOneID(scope.ID).ExecX(ctx)
				}
			}
			return next.Mutate(ctx, mutation)
		})
	})
	reopened := workerTestScope(t, f, f.project.ID, input)
	require.NotEqual(t, scope.ID, reopened.ID)
	require.Equal(t, scope.Key, reopened.Key)
	require.Equal(t, reopened.ID, f.client.ConsumptionRollup.Query().OnlyIDX(f.ctx))
}

func TestConsumptionRollupWorkerDoesNotPublishCorrectedClosedDayAsFresh(t *testing.T) {
	f := newConsumptionFixture(t)
	location := f.service.system.TimeLocation(f.ctx)
	at := consumptionDateStart(time.Now().AddDate(0, 0, -2), location).Add(time.Hour)
	req, _ := f.addRequest(t, at, "model-a", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll, OmitPerformance: true, revisionsOnly: true}
	scope := workerTestScope(t, f, f.project.ID, input)
	dates, err := f.service.consumptionRollupDates(f.ctx, f.client, scope, location, time.Now())
	require.NoError(t, err)
	jobs, err := requestConsumptionRollupDays(f.ctx, f.client, scope, input, dates, time.Now())
	require.NoError(t, err)
	for _, job := range jobs {
		_, err := f.service.fillConsumptionDateJobs(f.ctx, 1, []string{job.CacheKey})
		require.NoError(t, err)
	}
	f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(req.ID)).SetTotalCost(9).ExecX(f.ctx)
	f.client.ConsumptionRollup.UpdateOneID(scope.ID).SetLeaseToken("initial-publication").SetLeaseUntil(time.Now().Add(time.Minute)).ExecX(f.ctx)
	require.NoError(t, f.service.publishConsumptionRollup(f.ctx, scope, "initial-publication", input, location, time.Now()))
	unpublished := f.client.ConsumptionRollup.GetX(f.ctx, scope.ID)
	require.Empty(t, unpublished.Revision, "epoch initial cutoff must not turn an ended historical day into today's tolerated stale snapshot")
	require.Less(t, unpublished.ReadyDays, unpublished.TotalDays)
	require.Zero(t, f.client.ConsumptionRollupRow.Query().Where(consumptionrolluprow.RollupIDEQ(scope.ID)).CountX(f.ctx))
	f.client.ConsumptionRollup.UpdateOneID(scope.ID).SetLeaseToken("").SetLeaseUntil(time.Unix(1, 0).UTC()).ExecX(f.ctx)
	workerTestRefreshScope(t, f, scope.ID)
	require.Equal(t, 9.0, workerTestEntry(t, f, scope.ID).Metrics.TotalCost)
}

func TestConsumptionRollupWorkerRunsBeforeSystemInitialization(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", fmt.Sprintf("file:consumption_rollup_fresh_%d?mode=memory&_fk=0", time.Now().UnixNano()))
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	service := NewConsumptionService(client, NewSystemService(SystemServiceParams{Ent: client}), xcache.Config{}, ConsumptionConfig{})
	require.NoError(t, service.refreshConsumptionRollups(context.Background()))
	ctx := authz.WithTestBypass(context.Background())
	scope := client.ConsumptionRollup.Query().OnlyX(ctx)
	require.Equal(t, 0, scope.ProjectID)
	require.NotEmpty(t, scope.Revision)
	require.Zero(t, client.User.Query().CountX(ctx), "host maintenance must not create or impersonate a project user")
}

func TestConsumptionRollupWorkerPagesDefaultDiscovery(t *testing.T) {
	f := newConsumptionFixture(t)
	for i := range consumptionSlicePageDays + 3 {
		f.client.Project.Create().SetName(fmt.Sprintf("default-%02d", i)).SaveX(f.ctx)
	}
	now := time.Now().UTC()
	require.NoError(t, f.service.registerConsumptionRollupDefaults(f.ctx, "Asia/Shanghai", "USD", now))
	require.Equal(t, consumptionSlicePageDays, f.client.ConsumptionRollup.Query().Where(consumptionrollup.ProjectIDGT(0)).CountX(f.ctx))
	require.NoError(t, f.service.registerConsumptionRollupDefaults(f.ctx, "Asia/Shanghai", "USD", now.Add(time.Second)))
	require.Equal(t, consumptionSlicePageDays, f.client.ConsumptionRollup.Query().Where(consumptionrollup.ProjectIDGT(0)).CountX(f.ctx))
	require.NoError(t, f.service.registerConsumptionRollupDefaults(f.ctx, "Asia/Shanghai", "USD", now.Add(time.Minute)))
	require.Equal(t, consumptionSlicePageDays+4, f.client.ConsumptionRollup.Query().Where(consumptionrollup.ProjectIDGT(0)).CountX(f.ctx))
	require.Zero(t, f.service.rollups.projectCursor)
}

func TestConsumptionRollupWorkerFinishesHistoryDuringContinuousTodayWrites(t *testing.T) {
	f := newConsumptionFixture(t)
	location := f.service.system.TimeLocation(f.ctx)
	today := consumptionDateStart(time.Now().In(location), location)
	for i := 1; i <= 9; i++ {
		f.addRequest(t, today.AddDate(0, 0, -i).Add(time.Hour), "history", request.StatusCompleted, 100, 0, 0, 0, 1, nil)
	}
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll, OmitPerformance: true}
	scope := workerTestScope(t, f, f.project.ID, input)
	var threshold time.Time
	published := false
	for turn := range 12 {
		f.addRequest(t, time.Now(), "active", request.StatusCompleted, 100, 0, 0, 0, 1, nil)
		f.client.ConsumptionRollup.Update().Where(consumptionrollup.IDNEQ(scope.ID)).SetNextCheck(time.Now().Add(time.Hour)).ExecX(f.ctx)
		f.client.ConsumptionRollup.UpdateOneID(scope.ID).SetNextCheck(time.Unix(1, 0).UTC()).ExecX(f.ctx)
		require.NoError(t, f.service.refreshConsumptionRollups(context.Background()))
		current := f.client.ConsumptionRollup.GetX(f.ctx, scope.ID)
		if plan, ok := f.service.rollups.plans.Peek(scope.ID); ok {
			if threshold.IsZero() {
				threshold = plan.refreshAt
			}
			require.Equal(t, threshold, plan.refreshAt, "new writes must not reset the refresh boundary of an unfinished historical plan")
		}
		if current.Revision != "" {
			published = true
			require.Greater(t, turn, 0, "ten days require multiple four-day turns")
			require.Equal(t, current.TotalDays, current.ReadyDays)
			require.Equal(t, float64(10+turn), workerTestEntry(t, f, scope.ID).Metrics.TotalCost)
			break
		}
	}
	require.True(t, published, "ongoing writes to today's date must not starve completion of older dates")
}

func TestConsumptionRollupWorkerReplicaClaimsPostgres(t *testing.T) {
	testConsumptionRollupWorkerReplicaClaims(t, newStatisticsPostgresFixture(t))
}

func TestConsumptionRollupWorkerReplicaClaimsMySQL(t *testing.T) {
	testConsumptionRollupWorkerReplicaClaims(t, newStatisticsMySQLFixture(t))
}

func workerTestReplica(t *testing.T, f *consumptionFixture) *ConsumptionService {
	t.Helper()
	db := f.client.Driver().(*entsql.Driver).DB()
	var namespace string
	var pool *stdsql.DB
	switch f.client.Driver().Dialect() {
	case dialect.Postgres:
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT current_schema()").Scan(&namespace))
		config, err := pgx.ParseConfig(os.Getenv("AXONHUB_TEST_PG_DSN"))
		require.NoError(t, err)
		config.RuntimeParams["search_path"] = namespace
		pool = stdlib.OpenDB(*config)
	case dialect.MySQL:
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT DATABASE()").Scan(&namespace))
		config, err := mysql.ParseDSN(os.Getenv("AXONHUB_TEST_MYSQL_DSN"))
		require.NoError(t, err)
		config.DBName = namespace
		pool, err = stdsql.Open("mysql", config.FormatDSN())
		require.NoError(t, err)
	default:
		t.Fatal("replica acceptance requires PostgreSQL or MySQL")
	}
	pool.SetMaxOpenConns(4)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(f.client.Driver().Dialect(), pool)))
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	require.NoError(t, pool.PingContext(t.Context()))
	return NewConsumptionService(client, NewSystemService(SystemServiceParams{Ent: client}), xcache.Config{}, ConsumptionConfig{})
}

func testConsumptionRollupWorkerReplicaClaims(t *testing.T, f *consumptionFixture) {
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	req, _ := f.addRequest(t, time.Now().AddDate(0, 0, -1), "model-a", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll, OmitPerformance: true}
	scope := workerTestScope(t, f, f.project.ID, input)
	published := workerTestRefreshScope(t, f, scope.ID)
	priorRow := f.client.ConsumptionRollupRow.Query().Where(consumptionrolluprow.RollupIDEQ(scope.ID)).OnlyX(ctx)
	replica := workerTestReplica(t, f)
	require.NotSame(t, f.service, replica)
	require.NotSame(t, f.client, replica.client)
	require.NotSame(t, f.client.Driver().(*entsql.Driver).DB(), replica.client.Driver().(*entsql.Driver).DB())
	f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(req.ID)).SetTotalCost(9).ExecX(ctx)
	f.client.ConsumptionRollup.Update().Where(consumptionrollup.IDNEQ(scope.ID)).SetNextCheck(time.Now().Add(time.Hour)).ExecX(ctx)
	f.client.ConsumptionRollup.UpdateOneID(scope.ID).SetNextCheck(time.Unix(1, 0).UTC()).ExecX(ctx)
	services := []*ConsumptionService{f.service, replica}
	tokens := []string{"replica-first", "replica-second"}
	claims := make([]*ent.ConsumptionRollup, len(services))
	start := make(chan struct{})
	var group errgroup.Group
	now := time.Now().UTC()
	for i, service := range services {
		group.Go(func() (err error) {
			defer func() {
				if recovered := recover(); recovered != nil {
					err = fmt.Errorf("replica claim panic: %v", recovered)
					log.Error(ctx, "claim consumption rollup test replica", log.Cause(err))
				}
			}()
			<-start
			claims[i], err = service.claimConsumptionRollup(ctx, now, tokens[i], 1)
			return err
		})
	}
	close(start)
	require.NoError(t, group.Wait())
	winner, loser := -1, -1
	for i, claimed := range claims {
		if claimed == nil {
			loser = i
		} else {
			require.Equal(t, -1, winner, "only one replica may acquire the durable scope lease")
			winner = i
			require.Equal(t, scope.ID, claimed.ID)
		}
	}
	require.NotEqual(t, -1, winner)
	require.NotEqual(t, -1, loser)
	header := f.client.ConsumptionRollup.GetX(ctx, scope.ID)
	require.Equal(t, tokens[winner], header.LeaseToken)
	require.Equal(t, published.Revision, header.Revision)
	require.True(t, published.ResolvedAt.Equal(header.ResolvedAt))
	location := f.service.system.TimeLocation(ctx)
	err := services[loser].publishConsumptionRollup(ctx, published, tokens[loser], input, location, now)
	require.ErrorIs(t, err, errStatisticsSourceChanged)
	unchanged := f.client.ConsumptionRollup.GetX(ctx, scope.ID)
	require.Equal(t, header.Revision, unchanged.Revision)
	require.True(t, header.ResolvedAt.Equal(unchanged.ResolvedAt))
	require.Equal(t, tokens[winner], unchanged.LeaseToken)
	row := f.client.ConsumptionRollupRow.Query().Where(consumptionrolluprow.RollupIDEQ(scope.ID)).OnlyX(ctx)
	require.Equal(t, priorRow.Payload, row.Payload)
	require.Equal(t, priorRow.Accumulator, row.Accumulator)
	require.NoError(t, services[winner].refreshConsumptionRollup(ctx, claims[winner], tokens[winner], location.String(), "USD", now))
	refreshed := f.client.ConsumptionRollup.GetX(ctx, scope.ID)
	require.NotEqual(t, published.Revision, refreshed.Revision)
	require.Empty(t, refreshed.LeaseToken)
	require.Equal(t, 9.0, workerTestEntry(t, f, scope.ID).Metrics.TotalCost)
	err = services[loser].publishConsumptionRollup(ctx, published, tokens[loser], input, location, now)
	require.ErrorIs(t, err, errStatisticsSourceChanged)
	require.Equal(t, refreshed.Revision, f.client.ConsumptionRollup.GetX(ctx, scope.ID).Revision)
	require.Equal(t, 9.0, workerTestEntry(t, f, scope.ID).Metrics.TotalCost)
}

func TestConsumptionRollupWorkerStableRefreshChecksOnceWithoutProgressWrites(t *testing.T) {
	f := newConsumptionFixture(t)
	f.addRequest(t, time.Now().AddDate(0, 0, -1), "model-a", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKey, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll, OmitPerformance: true}
	scope := workerTestScope(t, f, f.project.ID, input)
	published := workerTestRefreshScope(t, f, scope.ID)
	f.client.ConsumptionRollup.Update().Where(consumptionrollup.IDNEQ(scope.ID)).SetNextCheck(time.Now().Add(time.Hour)).ExecX(f.ctx)
	f.client.ConsumptionRollup.UpdateOneID(scope.ID).SetNextCheck(time.Unix(1, 0).UTC()).ExecX(f.ctx)
	progressWrites, publishedHeaders := 0, 0
	f.client.ConsumptionRollup.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			_, ready := mutation.Field(consumptionrollup.FieldReadyDays)
			_, total := mutation.Field(consumptionrollup.FieldTotalDays)
			if ready || total {
				progressWrites++
			}
			if _, resolved := mutation.Field(consumptionrollup.FieldResolvedAt); resolved {
				publishedHeaders++
			}
			return next.Mutate(ctx, mutation)
		})
	})
	dayReads, revisionReads := 0, 0
	f.client.ConsumptionSnapshot.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			dayReads++
			return next.Query(ctx, query)
		})
	}))
	f.client.StatisticsRevision.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			revisionReads++
			return next.Query(ctx, query)
		})
	}))
	require.NoError(t, f.service.refreshConsumptionRollups(context.Background()))
	current := f.client.ConsumptionRollup.GetX(f.ctx, scope.ID)
	require.Equal(t, published.Revision, current.Revision)
	require.True(t, current.ResolvedAt.After(published.ResolvedAt))
	require.Equal(t, published.ReadyDays, current.ReadyDays)
	require.Equal(t, published.TotalDays, current.TotalDays)
	require.Zero(t, progressWrites, "unchanged coverage must not acquire separate progress writes or assign redundant fields at publication")
	require.Equal(t, 1, publishedHeaders, "freshness advances in the one consistent publication")
	require.Equal(t, 1, dayReads, "a ready scope must not perform an outside preflight followed by a duplicate full date scan")
	require.Equal(t, 1, revisionReads, "the consistent publication check must reuse its source revision scan")
	sourceReads := 0
	observeSource := ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			sourceReads++
			return next.Query(ctx, query)
		})
	})
	f.client.Request.Intercept(observeSource)
	f.client.RequestExecution.Intercept(observeSource)
	f.client.UsageArchive.Intercept(observeSource)
	f.client.Project.Intercept(observeSource)
	require.NoError(t, f.service.refreshConsumptionRollups(context.Background()))
	require.Zero(t, sourceReads, "idle ticks must not rediscover existing global/project defaults or query source bounds")
	require.Equal(t, 1, dayReads)
	require.Equal(t, 1, revisionReads)
	require.Equal(t, 1, publishedHeaders)
}
