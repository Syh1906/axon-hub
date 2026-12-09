package biz

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent/consumptionsnapshot"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/statisticsrevision"
)

func TestConsumptionKeyMoveReusesNumericHours(t *testing.T) {
	f := newConsumptionFixture(t)
	first := f.client.APIKeyGroup.Create().SetName("before").SetProjectID(f.project.ID).SaveX(f.ctx)
	second := f.client.APIKeyGroup.Create().SetName("after").SetProjectID(f.project.ID).SaveX(f.ctx)
	f.key.Update().SetGroupRef(first.ID).ExecX(f.ctx)
	at := time.Now().AddDate(0, 0, -3)
	f.addRequest(t, at, "m", request.StatusCompleted, 12, 3, 0, 0, 5, nil)
	date := at.In(f.service.system.TimeLocation(f.ctx)).Format(time.DateOnly)
	read := func(dim ConsumptionDimension) *ConsumptionResult {
		input := ConsumptionFilter{Dimension: dim, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodCustom, StartDate: &date, EndDate: &date, OmitPerformance: true}
		page, err := f.readSlices(t, f.viewer(t, f.project.ID, "read_leaderboard"), input, nil, "leaderboard")
		require.NoError(t, err)
		require.Len(t, page.Slices, 1)
		return page.Slices[0]
	}
	channel := read(ConsumptionDimensionChannel)
	group := read(ConsumptionDimensionAPIKeyGroup)
	require.Equal(t, first.ID, group.Entries[0].ID.ID)
	before := f.client.ConsumptionSnapshot.Query().Where(consumptionsnapshot.QueryIsNil()).CountX(f.ctx)
	f.key.Update().SetGroupRef(second.ID).ExecX(f.ctx)
	reused := read(ConsumptionDimensionChannel)
	require.Equal(t, channel.GeneratedAt, reused.GeneratedAt)
	moved := read(ConsumptionDimensionAPIKeyGroup)
	require.Len(t, moved.Entries, 1)
	require.Equal(t, second.ID, moved.Entries[0].ID.ID)
	require.Equal(t, 5.0, moved.Entries[0].Metrics.TotalCost)
	for _, dim := range []ConsumptionDimension{ConsumptionDimensionAPIKey, ConsumptionDimensionUser, ConsumptionDimensionModel} {
		r := read(dim)
		if dim == ConsumptionDimensionModel {
			require.Equal(t, 5.0, r.ModelEntries[0].Metrics.TotalCost)
		} else {
			require.Equal(t, 5.0, r.Entries[0].Metrics.TotalCost)
		}
	}
	require.Equal(t, before, f.client.ConsumptionSnapshot.Query().Where(consumptionsnapshot.QueryIsNil()).CountX(f.ctx), "the four request dimensions share the same numeric hours")
}

func TestConsumptionMetadataMixedVersion(t *testing.T) {
	f := newConsumptionFixture(t)
	epoch := time.Unix(0, 0).UTC()
	old := f.client.StatisticsRevision.Create().SetProjectID(f.project.ID).SetOccurredAt(epoch).SetVersion("legacy").SaveX(f.ctx)
	f.key.Update().SetName("changed").ExecX(f.ctx)
	read := func(dim ConsumptionDimension) string {
		rows, err := readStatisticsRevisions(f.ctx, f.client, f.project.ID, time.Now(), time.Now().Add(time.Hour), dim)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		return rows[0].Version
	}
	require.Equal(t, "legacy", read(ConsumptionDimensionChannel))
	require.NotEqual(t, "legacy", read(ConsumptionDimensionAPIKey))
	f.client.StatisticsRevision.Update().Where(statisticsrevision.IDEQ(old.ID)).SetVersion("other-instance").ExecX(f.ctx)
	require.Equal(t, "other-instance", read(ConsumptionDimensionChannel))
	require.Equal(t, "other-instance", read(ConsumptionDimensionAPIKey))
}

func TestConsumptionKeyFactsRequireCurrentProjectOwner(t *testing.T) {
	f := newConsumptionFixture(t)
	other := f.client.Project.Create().SetName("other").SaveX(f.ctx)
	makeRows := func() []consumptionGroup {
		return []consumptionGroup{{EntityID: f.key.ID, SourceProjectID: f.project.ID, Model: "m", Requests: 1, Cost: 2}, {EntityID: f.key.ID, SourceProjectID: other.ID, Model: "m", Requests: 1, Cost: 7}, {SourceProjectID: f.project.ID, Model: "m", Requests: 1, Cost: 3}}
	}
	for _, tc := range []struct {
		dim  ConsumptionDimension
		want float64
	}{{ConsumptionDimensionAPIKey, 2}, {ConsumptionDimensionUser, 2}, {ConsumptionDimensionModel, 12}} {
		got, err := projectConsumptionKeys(f.ctx, f.client, 0, ConsumptionFilter{Dimension: tc.dim}, makeRows())
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, tc.want, got[0].Cost)
	}
}
