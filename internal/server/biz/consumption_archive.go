package biz

import (
	"context"
	"strconv"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/looplj/axonhub/internal/ent/usagearchive"
	"github.com/looplj/axonhub/internal/pkg/usageanalytics"
)

func (s *ConsumptionService) queryArchivedGroups(ctx context.Context, projectID int, input ConsumptionFilter, start *time.Time, end time.Time) ([]consumptionGroup, error) {
	query := s.client.UsageArchive.Query().Where(usagearchive.KindEQ(usagearchive.KindRequest), usagearchive.OccurredAtLT(end))
	if projectID > 0 {
		query.Where(usagearchive.ProjectIDEQ(projectID))
	}
	if start != nil {
		query.Where(usagearchive.OccurredAtGTE(*start))
	}
	var rows []consumptionGroup
	err := query.Modify(func(q *sql.Selector) {
		speedVersion := strconv.Itoa(usageanalytics.OutputSpeedVersion)
		var u *sql.Selector
		if q.Dialect() == dialect.Postgres && input.Dimension == ConsumptionDimensionChannel {
			u = joinPostgresConsumptionUsage(q, q.C("request_id"), input)
		} else {
			u = usageForConsumption(projectID, q.Dialect(), start, end, input)
			match := sql.And(sql.ColumnsEQ(q.C("request_id"), u.C("request_id")), sql.ColumnsEQ(q.C("project_id"), u.C("project_id")))
			if input.Dimension == ConsumptionDimensionChannel {
				match = sql.And(match, sql.ColumnsEQ(q.C("channel_id"), u.C("channel_id")))
			}
			q.LeftJoin(u).OnP(match)
		}
		// Older snapshots contain only final-channel billing. Prefer preserved
		// bills; if they are gone, retain the known amount without claiming that
		// it proves complete all-attempt pricing.
		value := func(field string) string {
			fallback := "COALESCE(" + q.C(field) + ", 0)"
			if input.Dimension == ConsumptionDimensionChannel {
				// New request snapshots hold all-channel totals. Without the
				// underlying bills, that total cannot be attributed to one channel.
				fallback = "CASE WHEN " + q.C("billing_version") + " = 0 THEN " + fallback + " ELSE 0 END"
			}
			return "CASE WHEN " + u.C("usage_count") + " IS NOT NULL THEN COALESCE(" + u.C(field) + ", 0) ELSE " + fallback + " END"
		}
		savedPriced := archivedRequestPriced(q)
		savedNonBillable := archivedRequestNonBillable(q)
		complete := "CASE WHEN " + u.C("usage_count") + " IS NOT NULL THEN " + u.C("priced_count") + " = " + u.C("usage_count") + " ELSE " + savedPriced + " END"
		if input.Dimension == ConsumptionDimensionChannel {
			complete = "(" + u.C("usage_count") + " IS NOT NULL AND " + u.C("priced_count") + " = " + u.C("usage_count") + ")"
		}
		unpriced := "CASE WHEN " + complete + " THEN 0 WHEN " + u.C("usage_count") + " IS NULL AND " + savedNonBillable + " THEN 0 ELSE 1 END"
		cost, tokens := value("total_cost"), "("+value("prompt_tokens")+" + "+value("completion_tokens")+")"
		cacheRead, cacheWrite := value("prompt_cached_tokens"), value("prompt_write_cached_tokens")
		cache := "(" + cacheRead + " > 0 OR " + cacheWrite + " > 0)"
		selectConsumptionEntity(q, input, q.C("model_id"))
		if input.groupByHour {
			q.AppendSelect(sql.As(statisticsTimeBucket(q.Dialect(), q.C("occurred_at"), 3600), "hour_bucket")).GroupBy("hour_bucket")
		}
		appendConsumptionPricing(q, complete, cost, tokens)
		if input.Metric == ConsumptionMetricCost {
			billed, channel := consumptionCostAmounts(u, input.Dimension)
			// 旧快照只存最终渠道金额。新快照存请求计费总额，无法单凭它拆分到渠道。
			saved := q.C("total_cost")
			known := "(" + saved + " <> 0 OR COALESCE(" + q.C("pricing_complete") + ", FALSE))"
			missingBills := u.C("usage_count") + " IS NULL"
			channel = "CASE WHEN " + missingBills + " AND " + q.C("billing_version") + " = 0 AND " + known + " THEN " + saved + " ELSE " + channel + " END"
			if input.Dimension != ConsumptionDimensionChannel {
				billed = "CASE WHEN " + missingBills + " AND " + known + " THEN " + saved + " ELSE " + billed + " END"
			}
			appendConsumptionAmounts(q, billed, channel)
		}
		if input.Metric == ConsumptionMetricCache {
			q.Where(sql.ExprP(cache))
		}
		if input.exactGroupCost() {
			// CASE 两个分支的类型要一致，避免保留账单被转回浮点数。
			saved := decimalCostValue(q.Dialect(), q.C("total_cost"))
			exact := "CASE WHEN " + u.C("usage_count") + " IS NOT NULL THEN " + u.C("exact_total_cost") + " ELSE " + saved + " END"
			q.AppendSelect(sql.As(decimalCostSum(q.Dialect(), exact), "exact_cost"))
		}
		q.AppendSelect(sql.As(sql.Count("*"), "requests"),
			sql.As("SUM("+unpriced+")", "unpriced_requests"),
			sql.As("SUM(CASE WHEN "+q.C("speed_version")+" = "+speedVersion+" THEN "+q.C("speed_sum")+" ELSE 0 END)", "speed_sum"),
			sql.As("SUM(CASE WHEN "+q.C("speed_version")+" = "+speedVersion+" THEN "+q.C("speed_count")+" ELSE 0 END)", "speed_count"),
			sql.As("COALESCE(SUM("+tokens+"),0)", "tokens"),
			sql.As("COALESCE(SUM("+cost+"),0)", "cost"),
			sql.As("SUM(CASE WHEN "+cache+" THEN 1 ELSE 0 END)", "cache_requests"),
			sql.As("COALESCE(SUM("+cacheRead+"),0)", "cache_read"),
			sql.As("COALESCE(SUM("+value("prompt_tokens")+"),0)", "cache_input"),
			sql.As("SUM(CASE WHEN "+cacheWrite+" > 0 THEN "+cost+" ELSE 0 END)", "cache_creation_cost"))
		for _, field := range [][2]string{
			{"success_count", "success_count"}, {"outcome_count", "outcome_count"},
			{"first_token_sum", "first_token_sum"}, {"first_token_count", "first_token_count"},
		} {
			q.AppendSelect(sql.As("COALESCE(SUM("+q.C(field[0])+"),0)", field[1]))
		}
	}).Scan(ctx, &rows)
	return rows, err
}

func mergeConsumptionGroups(live, archived []consumptionGroup) []consumptionGroup {
	type key struct {
		hour    int64
		id      int
		project int
		model   string
	}
	index := make(map[key]int, len(live))
	for i, row := range live {
		index[key{row.HourBucket, row.EntityID, row.SourceProjectID, row.Model}] = i
	}
	for _, row := range archived {
		k := key{row.HourBucket, row.EntityID, row.SourceProjectID, row.Model}
		i, found := index[k]
		if !found {
			index[k] = len(live)
			live = append(live, row)
			continue
		}
		live[i].add(row)
	}
	return live
}
