package biz

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionrolluprow"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
)

func (f *consumptionFixture) readAllRanked(t *testing.T, ctx context.Context, input ConsumptionFilter, usage bool) *ConsumptionRankedPage {
	t.Helper()
	project := 0
	if usage {
		project = f.project.ID
	} else if input.ProjectID != nil {
		project = input.ProjectID.ID
	}
	settings, err := f.service.system.GeneralSettings(f.ctx)
	require.NoError(t, err)
	scope, err := ensureConsumptionRollup(f.ctx, f.client, project, input, f.service.system.TimeLocation(f.ctx).String(), settings.CurrencyCode, time.Now().UTC())
	require.NoError(t, err)
	previous := scope.ResolvedAt
	for range 180 {
		// Drive only this scope, without wall-clock sleeps or a live scheduler.
		f.client.ConsumptionRollup.Update().SetNextCheck(time.Now().Add(time.Hour)).ExecX(f.ctx)
		f.client.ConsumptionRollup.UpdateOneID(scope.ID).SetNextCheck(time.Unix(0, 0)).ExecX(f.ctx)
		require.NoError(t, f.service.refreshConsumptionRollups(f.ctx))
		scope = f.client.ConsumptionRollup.GetX(f.ctx, scope.ID)
		if scope.Revision != "" && scope.ResolvedAt.After(previous) && scope.ReadyDays == scope.TotalDays && !scope.LeaseUntil.After(time.Now()) {
			page, err := f.service.RankedPage(ctx, input, usage, 0, nil, nil, true, nil, nil)
			require.NoError(t, err)
			require.False(t, page.Pending)
			return page
		}
	}
	t.Fatal("all-time rollup did not publish through its scheduler")
	return nil
}

func seedConsumptionReadRollup(t *testing.T, f *consumptionFixture, project int, input ConsumptionFilter, result *ConsumptionResult) *ent.ConsumptionRollup {
	t.Helper()
	now := time.Now().UTC()
	scope, err := ensureConsumptionRollup(f.ctx, f.client, project, input, "Asia/Shanghai", "USD", now)
	require.NoError(t, err)
	version := fmt.Sprintf("%x", sha256.Sum256([]byte(scope.Key+":published")))
	scope = f.client.ConsumptionRollup.UpdateOne(scope).SetRevision(version).SetResolvedAt(now.Add(-time.Minute)).
		SetReadyDays(365).SetTotalDays(365).SetNextCheck(now.Add(time.Hour)).SaveX(f.ctx)
	sortConsumptionEntries(result.Entries, input)
	sortConsumptionModels(result.ModelEntries, input)
	create := func(rank, entity int, key string, payload, summary []byte) {
		f.client.ConsumptionRollupRow.Create().SetRollupID(scope.ID).SetEntityKey(fmt.Sprintf("%x", sha256.Sum256([]byte(key)))).
			SetEntityID(entity).SetName(key).SetRankPosition(rank).SetPayload(payload).SetSummary(summary).SetAccumulator([]byte(`{}`)).SaveX(f.ctx)
	}
	for rank, entry := range result.Entries {
		payload, err := json.Marshal(entry)
		require.NoError(t, err)
		summary := *entry
		summary.Models = nil
		short, err := json.Marshal(summary)
		require.NoError(t, err)
		create(rank, entry.ID.ID, fmt.Sprintf("entry:%d", entry.ID.ID), payload, short)
	}
	for rank, model := range result.ModelEntries {
		payload, err := json.Marshal(model)
		require.NoError(t, err)
		create(rank, 0, model.Model, payload, payload)
	}
	return scope
}

func TestConsumptionRollupReadyPageReadsNoHistoricalSources(t *testing.T) {
	for _, tc := range []struct {
		name      string
		usage     bool
		dimension ConsumptionDimension
	}{
		{"leaderboard", false, ConsumptionDimensionChannel},
		{"usage", true, ConsumptionDimensionAPIKeyGroup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConsumptionFixture(t)
			input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: tc.dimension, Metric: ConsumptionMetricCost}
			project := 0
			if tc.usage {
				project = f.project.ID
			}
			rows := &ConsumptionResult{}
			for id := 1; id <= 130; id++ {
				cost := float64(id)
				rows.Entries = append(rows.Entries, &ConsumptionEntry{
					ID: objects.GUID{ID: id}, Name: fmt.Sprintf("row-%03d", id),
					Metrics: ConsumptionMetrics{TotalCost: cost, BilledCost: &cost},
					Models:  []*ConsumptionModel{{Model: "detail", Metrics: ConsumptionMetrics{TotalCost: cost}}},
				})
			}
			scope := seedConsumptionReadRollup(t, f, project, input, rows)
			f.client.ConsumptionRollupRow.Create().SetRollupID(scope.ID).SetEntityKey(strings.Repeat("0", 64)).
				SetEntityID(999).SetName("").SetRankPosition(-1).SetPayload([]byte(`null`)).SetAccumulator([]byte(`{}`)).SaveX(f.ctx)
			other := input
			other.Metric = ConsumptionMetricCache
			seedConsumptionReadRollup(t, f, project, other, &ConsumptionResult{Entries: []*ConsumptionEntry{{ID: objects.GUID{ID: 999}, Metrics: ConsumptionMetrics{TotalCost: 999}}}})
			ctx := f.viewer(t, f.project.ID, "read_leaderboard", "read_requests")
			var historical, mutations, payloadRows, rowQueries atomic.Int64
			f.client.Use(func(next ent.Mutator) ent.Mutator {
				return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
					mutations.Add(1)
					return next.Mutate(ctx, mutation)
				})
			})
			f.client.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
				return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
					switch query.(type) {
					case *ent.RequestQuery, *ent.RequestExecutionQuery, *ent.UsageLogQuery, *ent.UsageArchiveQuery, *ent.ConsumptionSnapshotQuery, *ent.ConsumptionRollupDayQuery:
						historical.Add(1)
					}
					value, err := next.Query(ctx, query)
					if rows, ok := value.([]*ent.ConsumptionRollupRow); ok {
						rowQueries.Add(1)
						require.LessOrEqual(t, len(rows), consumptionRankPageSize)
						for _, row := range rows {
							require.Empty(t, row.Accumulator)
							if len(row.Payload) > 0 {
								payloadRows.Add(1)
							}
						}
					}
					return value, err
				})
			}))
			first, err := f.service.RankedPage(ctx, input, tc.usage, 0, nil, nil, true, nil, nil)
			require.NoError(t, err)
			require.False(t, first.Pending)
			require.False(t, first.Refreshing)
			require.Equal(t, 365, first.ReadyDays)
			require.Equal(t, 365, first.TotalDays)
			require.Equal(t, 130, first.TotalCount)
			require.Len(t, first.Result.Entries, 64)
			require.Equal(t, 130, first.Result.Entries[0].ID.ID)
			require.Equal(t, "detail", first.Result.Entries[0].Models[0].Model)
			require.Equal(t, scope.ResolvedAt, first.Result.RangeEnd)
			second, err := f.service.RankedPage(ctx, input, tc.usage, *first.NextOffset, &first.Result.Revision, nil, true, nil, &first.ResolvedAt)
			require.NoError(t, err)
			require.Equal(t, 66, second.Result.Entries[0].ID.ID)
			require.Equal(t, first.ResolvedAt, second.ResolvedAt)
			require.Zero(t, historical.Load())
			require.Zero(t, mutations.Load())
			require.EqualValues(t, 2, rowQueries.Load())
			require.EqualValues(t, 128, payloadRows.Load())
		})
	}
}

func TestConsumptionRollupAlternateSortHydratesOnlyPage(t *testing.T) {
	f := newConsumptionFixture(t)
	input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: ConsumptionDimensionAPIKeyGroup, Metric: ConsumptionMetricCost}
	full := &ConsumptionResult{}
	for id := 1; id <= 130; id++ {
		full.Entries = append(full.Entries, &ConsumptionEntry{
			ID: objects.GUID{ID: id}, Name: fmt.Sprintf("row-%03d", id),
			Metrics: ConsumptionMetrics{TotalCost: float64(id), RequestCount: 1}, Models: []*ConsumptionModel{{Model: fmt.Sprintf("detail-%d", id)}},
		})
	}
	seedConsumptionReadRollup(t, f, f.project.ID, input, full)
	var payloadRows int
	f.client.ConsumptionRollupRow.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			value, err := next.Query(ctx, query)
			if rows, ok := value.([]*ent.ConsumptionRollupRow); ok {
				for _, row := range rows {
					if len(row.Payload) > 0 {
						payloadRows++
					}
					require.Empty(t, row.Accumulator)
				}
			}
			return value, err
		})
	}))
	ctx := f.viewer(t, f.project.ID, "read_requests")
	order := "requestCount"
	page, err := f.service.RankedPage(ctx, input, true, 0, nil, &order, true, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 130, page.TotalCount)
	require.Equal(t, 130, page.Result.Entries[0].ID.ID, "alternate ties retain default cumulative order")
	require.Equal(t, "detail-130", page.Result.Entries[0].Models[0].Model)
	require.Equal(t, 64, payloadRows)
	input.Search = new("row-001")
	page, err = f.service.RankedPage(ctx, input, true, 0, nil, &order, false, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 1, page.TotalCount)
	require.Equal(t, 1, page.Result.Entries[0].ID.ID)
	require.Nil(t, page.NextOffset)
	require.Equal(t, 65, payloadRows)
}

func TestConsumptionRollupUsesFrozenRawIdentityFilters(t *testing.T) {
	for _, dimension := range []ConsumptionDimension{ConsumptionDimensionAPIKey, ConsumptionDimensionUser} {
		t.Run(string(dimension), func(t *testing.T) {
			f := newConsumptionFixture(t)
			input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: dimension, Metric: ConsumptionMetricCost}
			scope := seedConsumptionReadRollup(t, f, f.project.ID, input, &ConsumptionResult{Entries: []*ConsumptionEntry{
				{ID: objects.GUID{ID: f.key.ID}, Name: "rendered fallback", Metrics: ConsumptionMetrics{TotalCost: 3}},
			}})
			terms := []string{"Raw Name", "old-email@example.test"}
			input.Search = new(" OLD-EMAIL@EXAMPLE.TEST ")
			if dimension == ConsumptionDimensionAPIKey {
				terms = []string{"Raw Name"}
				input.Search = new(" RAW NAME ")
			}
			f.client.ConsumptionRollupRow.Update().Where(consumptionrolluprow.RollupIDEQ(scope.ID)).SetSearchTerms(terms).SetGroupRef(9).ExecX(f.ctx)
			ctx := f.viewer(t, f.project.ID, "read_requests")
			if dimension == ConsumptionDimensionAPIKey {
				input.GroupRef = new(9)
			}
			page, err := f.service.RankedPage(ctx, input, true, 0, nil, nil, true, nil, nil)
			require.NoError(t, err)
			require.Equal(t, 1, page.TotalCount)
			require.Equal(t, "rendered fallback", page.Result.Entries[0].Name)
			f.user.Update().SetEmail("changed@example.test").ExecX(f.ctx)
			f.key.Update().SetName("changed key").ExecX(f.ctx)
			pinned, err := f.service.RankedPage(ctx, input, true, 0, &page.Result.Revision, nil, true, nil, &page.ResolvedAt)
			require.NoError(t, err)
			require.Equal(t, 1, pinned.TotalCount, "live identity changes cannot move a committed row")
			input.Search = new("rendered fallback")
			page, err = f.service.RankedPage(ctx, input, true, 0, nil, nil, true, nil, nil)
			require.NoError(t, err)
			require.Zero(t, page.TotalCount, "rendered labels do not replace raw name/email semantics")
			if dimension == ConsumptionDimensionAPIKey {
				input.Search = nil
				input.GroupRef = new(10)
				page, err = f.service.RankedPage(ctx, input, true, 0, nil, nil, true, nil, nil)
				require.NoError(t, err)
				require.Zero(t, page.TotalCount)
			}
		})
	}
}

func TestConsumptionRollupModelSortNullsAndExportVersion(t *testing.T) {
	f := newConsumptionFixture(t)
	input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: ConsumptionDimensionModel, Metric: ConsumptionMetricCost}
	scope := seedConsumptionReadRollup(t, f, 0, input, &ConsumptionResult{ModelEntries: []*ConsumptionModel{
		{Model: "zero", Metrics: ConsumptionMetrics{TotalCost: 1, AvgCostPerRequest: new(0.0)}},
		{Model: "unknown", Metrics: ConsumptionMetrics{TotalCost: 4}},
		{Model: "tie-b", Metrics: ConsumptionMetrics{TotalCost: 2, AvgCostPerRequest: new(2.0)}},
		{Model: "tie-a", Metrics: ConsumptionMetrics{TotalCost: 3, AvgCostPerRequest: new(2.0)}},
	}})
	ctx := f.viewer(t, f.project.ID, "read_leaderboard")
	order := "avgCostPerRequest"
	page, err := f.service.RankedPage(ctx, input, false, 0, nil, &order, false, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"zero", "tie-a", "tie-b", "unknown"}, []string{page.Result.ModelEntries[0].Model, page.Result.ModelEntries[1].Model, page.Result.ModelEntries[2].Model, page.Result.ModelEntries[3].Model})
	snapshot := RankingSnapshot{Revision: page.Result.Revision, AsOf: page.ResolvedAt}
	exported, err := f.service.ExportRanking(ctx, input, snapshot, &order, false, nil, new(2), false)
	require.NoError(t, err)
	require.Len(t, exported.ModelEntries, 2)
	require.Equal(t, page.Result.ModelEntries[:2], exported.ModelEntries)
	require.Equal(t, snapshot.AsOf, exported.ResolvedAt)
	_, err = f.service.ExportRanking(ctx, input, snapshot, nil, false, nil, new(0), false)
	require.ErrorContains(t, err, "positive")
	f.client.ConsumptionRollup.UpdateOne(scope).SetRevision(strings.Repeat("f", 64)).SetResolvedAt(time.Now()).SaveX(f.ctx)
	_, err = f.service.ExportRanking(ctx, input, snapshot, nil, false, nil, nil, false)
	require.ErrorIs(t, err, ErrRankingChanged)
	_, err = f.service.RankedPage(ctx, input, false, 1, &snapshot.Revision, nil, false, nil, &snapshot.AsOf)
	require.ErrorIs(t, err, ErrRankingChanged)
}

func TestConsumptionRollupAuthorizationBeforeHostReads(t *testing.T) {
	f := newConsumptionFixture(t)
	input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: ConsumptionDimensionAPIKeyGroup, Metric: ConsumptionMetricCost}
	var reads atomic.Int64
	f.client.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			reads.Add(1)
			return next.Query(ctx, query)
		})
	}))
	_, err := f.service.RankedPage(f.ctx, input, false, 0, nil, nil, false, nil, nil)
	require.ErrorIs(t, err, ErrLeaderboardPermission)
	_, err = f.service.RankedPage(f.ctx, input, true, 0, nil, nil, false, nil, nil)
	require.Error(t, err)
	_, err = f.service.ExportRanking(f.ctx, input, RankingSnapshot{Revision: strings.Repeat("a", 64), AsOf: time.Now()}, nil, false, nil, nil, false)
	require.ErrorIs(t, err, ErrLeaderboardPermission)
	ctx := f.viewer(t, f.project.ID, "read_requests")
	input.ProjectID = &objects.GUID{Type: ent.TypeProject, ID: f.project.ID + 100}
	_, err = f.service.RankedPage(ctx, input, true, 0, nil, nil, false, nil, nil)
	require.ErrorContains(t, err, "must match")
	require.Zero(t, reads.Load())
}

func TestConsumptionRollupPendingAndStaleProgress(t *testing.T) {
	f := newConsumptionFixture(t)
	input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: ConsumptionDimensionAPIKeyGroup, Metric: ConsumptionMetricCost}
	ctx := f.viewer(t, f.project.ID, "read_requests")
	scope, err := ensureConsumptionRollup(f.ctx, f.client, f.project.ID, input, "Asia/Shanghai", "USD", time.Now())
	require.NoError(t, err)
	f.client.ConsumptionRollup.UpdateOne(scope).SetReadyDays(3).SetTotalDays(8).SaveX(f.ctx)
	page, err := f.service.RankedPage(ctx, input, true, 0, nil, nil, true, nil, nil)
	require.NoError(t, err)
	require.True(t, page.Pending)
	require.True(t, page.Refreshing)
	require.Equal(t, 3, page.ReadyDays)
	require.Equal(t, 8, page.TotalDays)
	require.Nil(t, page.Result)
	cutoff := time.Now().Add(-time.Hour).UTC()
	f.client.ConsumptionRollup.UpdateOne(scope).SetRevision(strings.Repeat("a", 64)).SetResolvedAt(cutoff).SaveX(f.ctx)
	page, err = f.service.RankedPage(ctx, input, true, 0, nil, nil, true, nil, new(time.Now()))
	require.NoError(t, err)
	require.False(t, page.Pending)
	require.True(t, page.Refreshing)
	require.Equal(t, cutoff, page.ResolvedAt)
	require.Equal(t, cutoff, page.Result.RangeEnd)
	_, err = f.service.RankedPage(ctx, input, true, 0, &page.Result.Revision, nil, true, nil, new(time.Now()))
	require.ErrorIs(t, err, ErrRankingChanged)

	f.client.ConsumptionRollup.UpdateOne(scope).SetReadyDays(8).SetNextCheck(cutoff).SaveX(f.ctx)
	page, err = f.service.RankedPage(ctx, input, true, 0, nil, nil, true, nil, nil)
	require.NoError(t, err)
	require.False(t, page.Refreshing, "a due check can wait for foreground database capacity")
	require.Equal(t, cutoff, page.Result.RangeEnd)

	f.client.ConsumptionRollup.UpdateOne(scope).SetLeaseToken("worker").SetLeaseUntil(time.Now().Add(time.Minute)).SaveX(f.ctx)
	page, err = f.service.RankedPage(ctx, input, true, 0, nil, nil, true, nil, nil)
	require.NoError(t, err)
	require.True(t, page.Refreshing)
}

func TestConsumptionRollupExportWindowLimits(t *testing.T) {
	require.ErrorIs(t, consumptionRollupWindow(MaxLeaderboardExportRows+1, 0, MaxLeaderboardExportRows+1, true), ErrExportTooLarge)
	require.NoError(t, consumptionRollupWindow(MaxLeaderboardExportRows+1, 0, 10, true))
	require.NoError(t, consumptionRollupWindow(100, 100, 64, false))
	require.ErrorContains(t, consumptionRollupWindow(100, 101, 64, false), "offset")
}

func TestConsumptionRollupChannelAndModelGroupSelectors(t *testing.T) {
	for _, dimension := range []ConsumptionDimension{ConsumptionDimensionChannel, ConsumptionDimensionModel} {
		t.Run(string(dimension), func(t *testing.T) {
			f := newConsumptionFixture(t)
			input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: dimension, Metric: ConsumptionMetricCost}
			full := &ConsumptionResult{}
			if dimension == ConsumptionDimensionChannel {
				full.Entries = []*ConsumptionEntry{
					{ID: objects.GUID{ID: 1}, Name: "first", Metrics: ConsumptionMetrics{BilledCost: new(10.0)}},
					{ID: objects.GUID{ID: 2}, Name: "second", Metrics: ConsumptionMetrics{BilledCost: new(2.0)}},
				}
			} else {
				full.ModelEntries = []*ConsumptionModel{{Model: "first", Metrics: ConsumptionMetrics{TotalCost: 10}}, {Model: "second", Metrics: ConsumptionMetrics{TotalCost: 2}}}
			}
			seedConsumptionReadRollup(t, f, 0, input, full)
			input.GroupRef = new(2)
			ctx := f.viewer(t, f.project.ID, "read_leaderboard")
			page, err := f.service.RankedPage(ctx, input, false, 0, nil, nil, true, nil, nil)
			require.NoError(t, err)
			if dimension == ConsumptionDimensionChannel {
				require.Equal(t, 1, page.TotalCount)
				require.Equal(t, 2, page.Result.Entries[0].ID.ID)
			} else {
				require.Equal(t, 2, page.TotalCount, "model scopes ignore groupRef")
			}
		})
	}
}

func TestConsumptionRollupUserGroupCountsOnlySelectedKeys(t *testing.T) {
	f := newConsumptionFixture(t)
	groupA := f.client.APIKeyGroup.Create().SetName("group A").SetProjectID(f.project.ID).SaveX(f.ctx)
	groupB := f.client.APIKeyGroup.Create().SetName("group B").SetProjectID(f.project.ID).SaveX(f.ctx)
	f.key.Update().SetGroupRef(groupA.ID).ExecX(f.ctx)
	at := time.Now().Add(-time.Hour)
	f.addRequest(t, at, "A", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	keyA := f.key
	f.key = f.client.APIKey.Create().SetName("second key").SetKey("second-fixture-not-a-credential").SetUserID(f.user.ID).SetProjectID(f.project.ID).SetGroupRef(groupB.ID).SaveX(f.ctx)
	f.addRequest(t, at, "B", request.StatusCompleted, 100, 0, 0, 0, 7, nil)
	ctx := f.viewer(t, f.project.ID, "read_requests")
	input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: ConsumptionDimensionUser, Metric: ConsumptionMetricCost, OmitPerformance: true, GroupRef: &groupA.ID}
	first := f.readAllRanked(t, ctx, input, true)
	require.Len(t, first.Result.Entries, 1)
	require.Equal(t, f.user.ID, first.Result.Entries[0].ID.ID)
	require.Equal(t, 2.0, first.Result.Entries[0].Metrics.TotalCost)
	input.GroupRef = &groupB.ID
	second := f.readAllRanked(t, ctx, input, true)
	require.Equal(t, 7.0, second.Result.Entries[0].Metrics.TotalCost)
	_, err := f.service.RankedPage(ctx, input, true, 0, &first.Result.Revision, nil, true, nil, &first.ResolvedAt)
	require.ErrorIs(t, err, ErrRankingChanged, "one group's cursor cannot select another group's contribution")
	keyA.Update().SetGroupRef(groupB.ID).ExecX(f.ctx)
	stale, err := f.service.RankedPage(ctx, input, true, 0, &second.Result.Revision, nil, true, nil, &second.ResolvedAt)
	require.NoError(t, err)
	require.Equal(t, 7.0, stale.Result.Entries[0].Metrics.TotalCost)
	refreshed := f.readAllRanked(t, ctx, input, true)
	require.Equal(t, 9.0, refreshed.Result.Entries[0].Metrics.TotalCost)
	input.GroupRef = &groupA.ID
	empty := f.readAllRanked(t, ctx, input, true)
	require.Empty(t, empty.Result.Entries)
}

func TestConsumptionRollupTraceAccumulatesBatchedStages(t *testing.T) {
	trace := &consumptionRollupReadTrace{started: time.Now().Add(-time.Second)}
	trace.stage("page_payload_read")
	first := trace.stages[0].elapsed
	trace.last = time.Now().Add(-time.Second)
	trace.stage("page_payload_decode")
	trace.last = time.Now().Add(-time.Second)
	trace.stage("page_payload_read")
	require.Len(t, trace.stages, 2, "batched exports produce one unambiguous duration per stage")
	require.Equal(t, "page_payload_read", trace.stages[0].name)
	require.GreaterOrEqual(t, trace.stages[0].elapsed, first+time.Second)
	require.Equal(t, "page_payload_decode", trace.stages[1].name)
	require.GreaterOrEqual(t, trace.stages[1].elapsed, time.Second)
}
