package biz

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/consumptionsnapshot"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
)

func deletedConsumptionChannel(dialect, column string) *sql.Predicate {
	ch := sql.Table(channel.Table)
	ch.SetDialect(dialect)
	return sql.In(column, sql.Dialect(dialect).Select(ch.C(channel.FieldID)).From(ch).Where(sql.NEQ(ch.C(channel.FieldDeletedAt), 0)))
}

// fork.31 的渠道榜只漏了当时已删除的渠道。旧汇总和当前账目版本相符时，
// 保留其余渠道及所有缓存窗口；补算与版本核对必须读取同一数据库快照。
func (s *ConsumptionService) upgradeChannelDay(ctx context.Context, query consumptionDayQuery) (*ConsumptionResult, string, error) {
	legacy := query
	legacy.Version = 5
	if query.Filter.Metric == ConsumptionMetricCache {
		legacy.Version = 3
	}
	key, _, err := legacy.cacheKey()
	if err != nil {
		return nil, "", err
	}
	var version string
	result, err := readStatisticsSnapshot(ctx, s.client, true, func(client *ent.Client) (*ConsumptionResult, error) {
		revisions, err := readStatisticsRevisions(ctx, client, query.Project, query.Start, query.End, query.Filter.Dimension)
		if err != nil {
			return nil, err
		}
		fingerprint := statisticsFingerprint(revisions, query.Start, query.End, legacy.Version)
		old, err := client.ConsumptionSnapshot.Query().Where(consumptionsnapshot.CacheKeyEQ(key), consumptionsnapshot.Pending(false),
			consumptionsnapshot.FingerprintEQ(fingerprint), consumptionsnapshot.SnapshotVersionEQ(fingerprint)).
			Select(consumptionsnapshot.FieldPayload).Only(ctx)
		if ent.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var day ConsumptionResult
		if err := json.Unmarshal(old.Payload, &day); err != nil {
			return nil, nil
		}
		if day.RangeStart == nil || !day.RangeStart.Equal(query.Start) || !day.RangeEnd.Equal(query.End) || day.CurrencyCode != query.Currency || day.Timezone != query.Timezone {
			return nil, nil
		}
		ids, err := client.Channel.Query().Where(channel.DeletedAtNEQ(0)).IDs(schematype.SkipSoftDelete(ctx))
		if err != nil {
			return nil, err
		}
		if len(ids) > 0 {
			reader := *s
			reader.client = client
			input := query.Filter
			input.deletedChannelsOnly = true
			input.groupByHour = true
			facts, err := reader.queryGroupsFactsSnapshot(ctx, query.Project, input, &query.Start, query.End)
			if err != nil {
				return nil, err
			}
			byHour := splitConsumptionHours(facts)
			parts := make([]*consumptionHourPayload, 0, len(byHour))
			for _, hour := range slices.Sorted(maps.Keys(byHour)) {
				parts = append(parts, byHour[hour])
			}
			delta, err := reader.queryWithFacts(ctx, input, "snapshot", query.Project, mergeConsumptionHours(parts))
			if err != nil {
				return nil, err
			}
			// 按 ID 替换，渠道同名或先后删除时也只保留一份。
			deleted := make(map[int]bool, len(ids))
			for _, id := range ids {
				deleted[id] = true
			}
			day.Entries = slices.DeleteFunc(day.Entries, func(e *ConsumptionEntry) bool { return deleted[e.ID.ID] })
			day.PerformanceSamples = slices.DeleteFunc(day.PerformanceSamples, func(p *ConsumptionPerformanceSample) bool { return deleted[p.ChannelID.ID] })
			day.Entries = append(day.Entries, delta.Entries...)
			day.PerformanceSamples = append(day.PerformanceSamples, delta.PerformanceSamples...)
			sortConsumptionEntries(day.Entries, input)
		}
		version = statisticsFingerprint(revisions, query.Start, query.End, query.Version)
		day.GeneratedAt = time.Now().UTC()
		day.ResolvedAt = day.GeneratedAt
		return &day, nil
	})
	return result, version, err
}
