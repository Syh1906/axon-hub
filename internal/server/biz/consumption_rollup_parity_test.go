package biz

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/usagelog"
)

func TestConsumptionRollupMatchesLedgerAcrossArchiveAndCorrection(t *testing.T) {
	f := newConsumptionFixture(t)
	group := f.client.APIKeyGroup.Create().SetName("billable").SetProjectID(f.project.ID).SaveX(f.ctx)
	f.key.Update().SetGroupRef(group.ID).ExecX(f.ctx)
	at := time.Now().AddDate(0, 0, -2)
	req, retry := addCrossChannelBillingAt(t, f, at, new(0.02))
	f.addRequest(t, at.AddDate(0, 0, 1), "different-model", request.StatusCompleted, 40, 10, 0, 0, 0, nil)
	viewer := f.viewer(t, f.project.ID, "read_requests", "read_leaderboard")

	check := func(t *testing.T) {
		for _, dim := range []ConsumptionDimension{ConsumptionDimensionChannel, ConsumptionDimensionAPIKeyGroup, ConsumptionDimensionAPIKey, ConsumptionDimensionUser, ConsumptionDimensionModel} {
			for _, metric := range []ConsumptionMetric{ConsumptionMetricCost, ConsumptionMetricCache} {
				t.Run(string(dim)+"/"+string(metric), func(t *testing.T) {
					usage := dim != ConsumptionDimensionChannel && metric == ConsumptionMetricCost
					filter := ConsumptionFilter{Dimension: dim, Metric: metric, Period: ConsumptionPeriodAll, OmitPerformance: dim != ConsumptionDimensionModel && !(dim == ConsumptionDimensionChannel && metric == ConsumptionMetricCost)}
					published := f.readAllRanked(t, viewer, filter, usage).Result
					// Scope and cutoff come from the page. The independent baseline combines the same dates with the existing range accumulator.
					baseline, _, err := f.service.orderedRanking(viewer, filter, usage, nil, nil, false, nil, &published.ResolvedAt)
					require.NoError(t, err)
					require.NotNil(t, baseline)
					options := cmp.Options{cmpopts.EquateEmpty(), cmpopts.EquateApprox(1e-12, 1e-12)}
					require.Empty(t, cmp.Diff(baseline.Entries, published.Entries, options))
					require.Empty(t, cmp.Diff(baseline.ModelEntries, published.ModelEntries, options))
				})
			}
		}
	}
	t.Run("live", check)
	f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(req.ID), usagelog.ChannelIDEQ(retry.ID)).SetTotalCost(0.04).ExecX(f.ctx)
	t.Run("repriced retry", check)
	require.NoError(t, ArchiveRequestStatistics(f.ctx, f.client, []int{req.ID}))
	bills := f.client.UsageLog.Query().Where(usagelog.RequestIDEQ(req.ID)).Select(ArchivedUsageFields...).AllX(f.ctx)
	require.NoError(t, ArchiveUsageStatistics(f.ctx, f.client, bills))
	f.client.UsageLog.Delete().Where(usagelog.RequestIDEQ(req.ID)).ExecX(f.ctx)
	f.client.RequestExecution.Delete().Where(requestexecution.RequestIDEQ(req.ID)).ExecX(f.ctx)
	f.client.Request.DeleteOneID(req.ID).ExecX(f.ctx)
	t.Run("archived retry", check)
}
