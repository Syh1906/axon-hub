package biz

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/usagearchive"
	"github.com/looplj/axonhub/internal/ent/usagelog"
)

func TestConsumptionChannelDayUpgrade(t *testing.T) {
	for name, fixture := range map[string]func(*testing.T) *consumptionFixture{
		"sqlite": newConsumptionFixture, "postgres": newStatisticsPostgresFixture,
	} {
		t.Run(name, func(t *testing.T) {
			f := fixture(t)
			loc := f.service.system.TimeLocation(f.ctx)
			day := "2026-11-10"
			start, err := time.ParseInLocation("2006-01-02", day, loc)
			require.NoError(t, err)
			at := start.Add(12 * time.Hour)
			req, retired := addCrossChannelBillingAt(t, f, at, lo.ToPtr(0.02))
			require.NoError(t, ArchiveRequestStatistics(f.ctx, f.client, []int{req.ID}))
			f.client.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(f.project.ID).SetChannelID(retired.ID).
				SetModelID("model-a").SetStatus(requestexecution.StatusCanceled).SetRequestBody([]byte(`{}`)).
				SetCreatedAt(at.Add(time.Hour)).SetStream(true).SetMetricsFirstTokenLatencyMs(800).SetMetricsLatencyMs(1200).ExecX(f.ctx)
			bill := f.client.UsageLog.Query().Where(usagelog.RequestIDEQ(req.ID), usagelog.ChannelIDEQ(retired.ID)).Select(ArchivedUsageFields...).OnlyX(f.ctx)
			require.NoError(t, ArchiveUsageStatistics(f.ctx, f.client, []*ent.UsageLog{bill}))
			f.client.UsageLog.DeleteOneID(bill.ID).ExecX(f.ctx)
			// 同渠道的其他请求或项目即使有归档账单，也不能计入本次请求。
			otherProject := f.client.Project.Create().SetName("other").SaveX(f.ctx)
			for i, foreign := range []struct{ request, project int }{{req.ID + 1, f.project.ID}, {req.ID, otherProject.ID}} {
				f.client.UsageArchive.Create().SetKind(usagearchive.KindUsage).SetSourceID(bill.ID + i + 1).
					SetRequestID(foreign.request).SetProjectID(foreign.project).SetChannelID(f.channel.ID).
					SetModelID("model-a").SetOccurredAt(at.AddDate(0, 0, -2)).SetTotalCost(99).SetPromptTokens(9999).ExecX(f.ctx)
			}
			f.client.CacheEffectivenessWindow.Create().SetProjectID(f.project.ID).SetChannelID(retired.ID).
				SetModelID("model-a").SetCacheTTLBucket("5m").SetWindowStart(at).SetWindowEnd(at.Add(5 * time.Minute)).
				SetSampleCount(3).SetEligibleCount(2).SetTheoreticalTokens(12).SetObservedTokens(8).ExecX(f.ctx)
			require.NoError(t, NewChannelServiceForTest(f.client).DeleteChannel(f.ctx, retired.ID))

			var queries []consumptionDayQuery
			for _, metric := range []ConsumptionMetric{ConsumptionMetricCost, ConsumptionMetricCache} {
				filter := ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: metric, DailySnapshot: true, Uncached: true, Period: ConsumptionPeriodCustom, StartDate: &day, EndDate: &day}
				q := consumptionDayQuery{Version: consumptionVersion(filter), Filter: filter, Project: f.project.ID, Start: start.UTC(), End: start.AddDate(0, 0, 1).UTC(), Timezone: loc.String(), Currency: "USD"}
				full, version, err := f.service.readConsumptionDay(f.ctx, q, &ent.ConsumptionSnapshot{})
				require.NoError(t, err)
				require.Len(t, full.Entries, 2)
				for _, entry := range full.Entries {
					if entry.ID.ID == f.channel.ID {
						require.InDelta(t, 0.03, entry.Metrics.TotalCost, 1e-12)
						require.EqualValues(t, 1100, entry.Metrics.TotalTokens)
					}
				}
				require.NotEmpty(t, full.PerformanceSamples)
				require.Len(t, full.CacheSamples, 1)
				legacyDay := *full
				legacyDay.Entries = slices.DeleteFunc(slices.Clone(full.Entries), func(e *ConsumptionEntry) bool { return e.ID.ID == retired.ID })
				legacyDay.PerformanceSamples = slices.DeleteFunc(slices.Clone(full.PerformanceSamples), func(p *ConsumptionPerformanceSample) bool { return p.ChannelID.ID == retired.ID })
				payload, err := json.Marshal(legacyDay)
				require.NoError(t, err)
				old := q
				old.Version = 5
				if metric == ConsumptionMetricCache {
					old.Version = 3
				}
				key, query, err := old.cacheKey()
				require.NoError(t, err)
				fingerprint, err := f.service.consumptionFingerprint(f.ctx, old)
				require.NoError(t, err)
				f.client.ConsumptionSnapshot.Create().SetCacheKey(key).SetQuery(query).SetRangeStart(q.Start).SetRangeEnd(q.End).
					SetProjectID(q.Project).SetGeneratedAt(at).SetFingerprint(fingerprint).SetSnapshotVersion(fingerprint).SetPending(false).SetPayload(payload).ExecX(f.ctx)
				patched, currentVersion, err := f.service.upgradeChannelDay(f.ctx, q)
				require.NoError(t, err)
				require.NotNil(t, patched)
				require.Equal(t, version, currentVersion)
				require.Equal(t, full.Entries, patched.Entries)
				require.ElementsMatch(t, full.PerformanceSamples, patched.PerformanceSamples)
				require.Equal(t, full.CacheSamples, patched.CacheSamples)

				queries = append(queries, q)
			}
			f.client.UsageLog.Update().Where(usagelog.RequestIDEQ(req.ID), usagelog.ChannelIDEQ(f.channel.ID)).SetTotalCost(0.07).ExecX(f.ctx)
			for _, q := range queries {
				patched, _, err := f.service.upgradeChannelDay(f.ctx, q)
				require.NoError(t, err)
				require.Nil(t, patched, "旧数据版本过期后必须重新读取账目")
				corrected, _, err := f.service.readConsumptionDay(f.ctx, q, &ent.ConsumptionSnapshot{})
				require.NoError(t, err)
				for _, entry := range corrected.Entries {
					if entry.ID.ID == f.channel.ID {
						require.InDelta(t, 0.07, entry.Metrics.TotalCost, 1e-12)
					}
				}
			}
		})
	}
}
