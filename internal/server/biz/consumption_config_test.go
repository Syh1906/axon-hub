package biz

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionrollup"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
)

func consumptionReadService(f *consumptionFixture, config ConsumptionConfig) *ConsumptionService {
	client := ent.NewClient(ent.Driver(f.client.Driver()))
	return NewConsumptionService(client, f.service.system, xcache.Config{}, config)
}

func readDailyConsumptionRanking(t *testing.T, f *consumptionFixture, service *ConsumptionService, ctx context.Context, input ConsumptionFilter, usage bool) *ConsumptionRankedPage {
	t.Helper()
	var asOf *time.Time
	for range 90 {
		page, err := service.RankedPage(ctx, input, usage, 0, nil, nil, true, nil, asOf)
		require.NoError(t, err)
		if !page.Pending {
			return page
		}
		require.Nil(t, page.Result, "a pending first read cannot masquerade as an empty published ranking")
		asOf = &page.ResolvedAt
		require.NoError(t, service.fillRequestedConsumptionSnapshots(f.ctx))
	}
	t.Fatal("daily ranking did not finish through its requested-date worker")
	return nil
}

func TestConsumptionReadRolloutUsesIndependentEntrypoints(t *testing.T) {
	for _, tc := range []struct {
		name      string
		usage     bool
		scoped    bool
		cache     bool
		dimension ConsumptionDimension
		reads     ConsumptionAllTimeReadConfig
	}{
		{name: "site channels", dimension: ConsumptionDimensionChannel, reads: ConsumptionAllTimeReadConfig{SiteChannels: true}},
		{name: "project usage", usage: true, dimension: ConsumptionDimensionAPIKeyGroup, reads: ConsumptionAllTimeReadConfig{ProjectUsage: true}},
		{name: "other leaderboard", dimension: ConsumptionDimensionUser, reads: ConsumptionAllTimeReadConfig{OtherLeaderboards: true}},
		{name: "project channel leaderboard", scoped: true, dimension: ConsumptionDimensionChannel, reads: ConsumptionAllTimeReadConfig{SiteChannels: true}},
		{name: "cache ignores site cost switch", cache: true, dimension: ConsumptionDimensionChannel, reads: ConsumptionAllTimeReadConfig{SiteChannels: true}},
		{name: "cache uses other leaderboard switch", cache: true, dimension: ConsumptionDimensionChannel, reads: ConsumptionAllTimeReadConfig{OtherLeaderboards: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConsumptionFixture(t)
			group := f.client.APIKeyGroup.Create().SetName("read rollout group").SetProjectID(f.project.ID).SaveX(f.ctx)
			f.key.Update().SetGroupRef(group.ID).ExecX(f.ctx)
			f.addRequest(t, time.Now().Add(-time.Hour), "model-a", request.StatusCompleted, 100, 0, 40, 0, 2, nil)
			input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: tc.dimension, Metric: ConsumptionMetricCost, OmitPerformance: tc.usage}
			if tc.cache {
				input.Metric = ConsumptionMetricCache
			}
			project := 0
			if tc.usage || tc.scoped {
				project = f.project.ID
			}
			if tc.scoped {
				input.ProjectID = &objects.GUID{Type: ent.TypeProject, ID: f.project.ID}
			}
			seedConsumptionReadRollup(t, f, project, input, &ConsumptionResult{Entries: []*ConsumptionEntry{{ID: objects.GUID{ID: f.channel.ID}, Name: "published rollup", Metrics: ConsumptionMetrics{TotalCost: 7, BilledCost: new(7.0)}}}})
			ctx := f.viewer(t, f.project.ID, "read_leaderboard", "read_requests")
			service := consumptionReadService(f, ConsumptionConfig{AllTimeReads: tc.reads})
			page, err := service.RankedPage(ctx, input, tc.usage, 0, nil, nil, true, nil, nil)
			require.NoError(t, err)
			if tc.scoped || tc.cache && !tc.reads.OtherLeaderboards {
				page = readDailyConsumptionRanking(t, f, service, ctx, input, tc.usage)
				require.True(t, strings.HasPrefix(page.Result.Revision, consumptionDailyRevisionPrefix))
				require.Equal(t, 2.0, page.Result.Entries[0].Metrics.TotalCost)
			} else {
				require.False(t, page.Pending)
				require.Equal(t, 7.0, page.Result.Entries[0].Metrics.TotalCost)
				require.True(t, strings.HasPrefix(page.Result.Revision, consumptionRollupRevisionPrefix))
			}
		})
	}
}

func TestConsumptionReadRolloutDailyPendingWarmupAndVersionCutover(t *testing.T) {
	f := newConsumptionFixture(t)
	f.addRequest(t, time.Now().Add(-time.Hour), "model-a", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost}
	ctx := f.viewer(t, f.project.ID, "read_leaderboard")
	daily := consumptionReadService(f, ConsumptionConfig{})
	pending, err := daily.RankedPage(ctx, input, false, 0, nil, nil, true, nil, nil)
	require.NoError(t, err)
	require.True(t, pending.Pending)
	require.Nil(t, pending.Result)
	scope := f.client.ConsumptionRollup.Query().OnlyX(f.ctx)
	require.Empty(t, scope.Revision, "registering shadow work does not publish an empty scope")
	first := readDailyConsumptionRanking(t, f, daily, ctx, input, false)
	require.Equal(t, 2.0, first.Result.Entries[0].Metrics.TotalCost)
	require.Equal(t, first.ResolvedAt, first.Result.RangeEnd)
	page, err := daily.RankedPage(ctx, input, false, 1, &first.Result.Revision, nil, true, nil, &first.ResolvedAt)
	require.NoError(t, err)
	require.Empty(t, page.Result.Entries)
	require.Equal(t, first.Result.Revision, page.Result.Revision)
	snapshot := RankingSnapshot{Revision: first.Result.Revision, AsOf: first.ResolvedAt}
	exported, err := daily.ExportRanking(ctx, input, snapshot, nil, true, nil, nil, true)
	require.NoError(t, err)
	require.Equal(t, first.Result.Entries, exported.Entries)

	rollup := consumptionReadService(f, ConsumptionConfig{AllTimeReads: ConsumptionAllTimeReadConfig{SiteChannels: true}})
	_, err = rollup.RankedPage(ctx, input, false, 1, &first.Result.Revision, nil, true, nil, &first.ResolvedAt)
	require.ErrorIs(t, err, ErrRankingChanged)
	_, err = rollup.ExportRanking(ctx, input, snapshot, nil, true, nil, nil, false)
	require.ErrorIs(t, err, ErrRankingChanged)
	pending, err = rollup.RankedPage(ctx, input, false, 0, nil, nil, true, nil, &first.ResolvedAt)
	require.NoError(t, err)
	require.True(t, pending.Pending)
	require.Nil(t, pending.Result)
	seedConsumptionReadRollup(t, f, 0, input, &ConsumptionResult{Entries: first.Result.Entries})
	published, err := rollup.RankedPage(ctx, input, false, 0, nil, nil, true, nil, nil)
	require.NoError(t, err)
	require.False(t, published.Pending)
	publishedSnapshot := RankingSnapshot{Revision: published.Result.Revision, AsOf: published.ResolvedAt}
	_, err = daily.RankedPage(ctx, input, false, 1, &published.Result.Revision, nil, true, nil, &published.ResolvedAt)
	require.ErrorIs(t, err, ErrRankingChanged)
	_, err = daily.ExportRanking(ctx, input, publishedSnapshot, nil, true, nil, nil, false)
	require.ErrorIs(t, err, ErrRankingChanged)
	paused := consumptionReadService(f, ConsumptionConfig{PauseRollupMaintenance: true, AllTimeReads: ConsumptionAllTimeReadConfig{SiteChannels: true, ProjectUsage: true, OtherLeaderboards: true}})
	fallback := readDailyConsumptionRanking(t, f, paused, ctx, input, false)
	require.True(t, strings.HasPrefix(fallback.Result.Revision, consumptionDailyRevisionPrefix))
	require.Equal(t, first.Result.Entries, fallback.Result.Entries)
	_, err = paused.ExportRanking(ctx, input, publishedSnapshot, nil, true, nil, nil, false)
	require.ErrorIs(t, err, ErrRankingChanged)
}

func TestConsumptionDailyReadRegistersOnlyAuthorizedWarmupScopes(t *testing.T) {
	f := newConsumptionFixture(t)
	input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: ConsumptionDimensionUser, Metric: ConsumptionMetricCost, Search: new("raw search"), GroupRef: new(5)}
	service := consumptionReadService(f, ConsumptionConfig{})
	_, err := service.RankedPage(f.ctx, input, false, 0, nil, nil, true, nil, nil)
	require.ErrorIs(t, err, ErrLeaderboardPermission)
	_, err = service.RankedPage(f.ctx, input, true, 0, nil, nil, true, nil, nil)
	require.Error(t, err)
	require.Zero(t, f.client.ConsumptionRollup.Query().CountX(f.ctx))
	ctx := f.viewer(t, f.project.ID, "read_leaderboard")
	_, err = service.RankedPage(ctx, input, false, 0, nil, nil, true, nil, nil)
	require.NoError(t, err)
	scope := f.client.ConsumptionRollup.Query().OnlyX(f.ctx)
	require.Equal(t, string(ConsumptionDimensionUser), scope.Dimension)
	require.Equal(t, new(5), scope.GroupRef)
	input.Search = new("different search")
	_, err = service.RankedPage(ctx, input, false, 0, nil, nil, true, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 1, f.client.ConsumptionRollup.Query().CountX(f.ctx), "selectors do not multiply warmup scopes")
	paused := consumptionReadService(f, ConsumptionConfig{PauseRollupMaintenance: true})
	input.Dimension, input.GroupRef = ConsumptionDimensionAPIKey, nil
	_, err = paused.RankedPage(ctx, input, false, 0, nil, nil, true, nil, nil)
	require.NoError(t, err)
	require.Zero(t, f.client.ConsumptionRollup.Query().Where(consumptionrollup.DimensionEQ(string(ConsumptionDimensionAPIKey))).CountX(f.ctx))
}

func TestConsumptionDailyReadSurvivesShadowRegistrationFailure(t *testing.T) {
	f := newConsumptionFixture(t)
	f.addRequest(t, time.Now().Add(-time.Hour), "model-a", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	service := consumptionReadService(f, ConsumptionConfig{})
	var attempts atomic.Int64
	service.client.ConsumptionRollup.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			attempts.Add(1)
			return nil, errors.New("shadow store unavailable")
		})
	})
	input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost}
	ctx := f.viewer(t, f.project.ID, "read_leaderboard")
	page := readDailyConsumptionRanking(t, f, service, ctx, input, false)
	require.Positive(t, attempts.Load())
	require.Equal(t, 2.0, page.Result.Entries[0].Metrics.TotalCost)
}

func TestConsumptionPendingCutoverKeepsBoundaryDuringContinuousWrites(t *testing.T) {
	f := newConsumptionFixture(t)
	f.addRequest(t, time.Now().Add(-time.Hour), "first", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost}
	ctx := f.viewer(t, f.project.ID, "read_leaderboard")
	rollup := consumptionReadService(f, ConsumptionConfig{AllTimeReads: ConsumptionAllTimeReadConfig{SiteChannels: true}})
	daily := consumptionReadService(f, ConsumptionConfig{})
	var preparing *ConsumptionRankedPage
	for _, markerUnix := range []int64{0, 1} {
		marker := time.Unix(markerUnix, 0).UTC()
		var err error
		preparing, err = rollup.RankedPage(ctx, input, false, 0, nil, nil, true, nil, &marker)
		require.NoError(t, err)
		require.True(t, preparing.Pending)
		require.True(t, preparing.ResolvedAt.After(time.Unix(1, 0)), "unpublished timestamp markers normalize to a real preparation boundary")
		oldHint, err := daily.RankedPage(ctx, input, false, 0, nil, nil, true, nil, &marker)
		require.NoError(t, err)
		require.True(t, oldHint.Pending, "an unpublished marker cannot complete as an empty daily ranking")
	}
	continued, err := daily.RankedPage(ctx, input, false, 0, nil, nil, true, nil, &preparing.ResolvedAt)
	require.NoError(t, err)
	require.True(t, continued.Pending)
	require.Equal(t, preparing.ResolvedAt, continued.ResolvedAt)
	require.NoError(t, daily.fillRequestedConsumptionSnapshots(f.ctx))
	for range 3 {
		f.addRequest(t, time.Now(), "later", request.StatusCompleted, 100, 0, 0, 0, 3, nil)
		page, err := daily.RankedPage(ctx, input, false, 0, nil, nil, true, nil, &preparing.ResolvedAt)
		require.NoError(t, err)
		require.False(t, page.Pending, "new writes must not move an unversioned caller's established refresh boundary")
		require.Equal(t, preparing.ResolvedAt, page.ResolvedAt)
		require.Equal(t, 2.0, page.Result.Entries[0].Metrics.TotalCost)
	}
}

func TestConsumptionDailyReadOutlivesBlockedShadowRegistration(t *testing.T) {
	f := newConsumptionFixture(t)
	f.addRequest(t, time.Now().Add(-time.Hour), "model-a", request.StatusCompleted, 100, 0, 0, 0, 2, nil)
	input := ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost}
	viewer := f.viewer(t, f.project.ID, "read_leaderboard")
	_, err := f.readSlices(t, viewer, input, nil, "leaderboard")
	require.NoError(t, err)
	service := consumptionReadService(f, ConsumptionConfig{})
	var registrations atomic.Int64
	service.client.ConsumptionRollup.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			registrations.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		})
	})
	ctx, cancel := context.WithTimeout(viewer, 5*time.Second)
	defer cancel()
	page, err := service.RankedPage(ctx, input, false, 0, nil, nil, true, nil, nil)
	require.NoError(t, err)
	require.NoError(t, ctx.Err(), "optional shadow work must expire before the caller's daily read")
	require.False(t, page.Pending)
	require.Equal(t, 2.0, page.Result.Entries[0].Metrics.TotalCost)
	require.EqualValues(t, 1, registrations.Load())
	_, err = service.RankedPage(ctx, input, false, 1, &page.Result.Revision, nil, true, nil, &page.ResolvedAt)
	require.NoError(t, err)
	snapshot := RankingSnapshot{Revision: page.Result.Revision, AsOf: page.ResolvedAt}
	exported, err := service.ExportRanking(ctx, input, snapshot, nil, true, nil, nil, true)
	require.NoError(t, err)
	require.Equal(t, page.Result.Entries, exported.Entries)
	require.EqualValues(t, 1, registrations.Load(), "pinned pages and Excel reuse their version without shadow registration")
}

func TestConsumptionShadowRegistrationReservesFallbackDeadline(t *testing.T) {
	f := newConsumptionFixture(t)
	service := consumptionReadService(f, ConsumptionConfig{})
	var queries atomic.Int64
	service.client.ConsumptionRollup.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			queries.Add(1)
			return next.Query(ctx, query)
		})
	}))
	ctx, cancel := context.WithTimeout(f.viewer(t, f.project.ID, "read_leaderboard"), consumptionRollupRegistrationBudget)
	defer cancel()
	service.registerConsumptionRollupReadScope(ctx, 0, ConsumptionFilter{Period: ConsumptionPeriodAll, Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost})
	require.Zero(t, queries.Load(), "insufficient request budget skips optional scope registration entirely")
	require.NoError(t, ctx.Err())
}
