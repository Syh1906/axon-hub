package biz

import (
	"context"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/usagelog"
)

// Version 2 起用 pricing_complete = NULL 表示确证非计费归档行（与 version 0 未知归档区分）。
const (
	requestNonBillableBillingVersion = 2
	requestBillingVersion            = 2
)

// Parent billing samples are independent of model-level execution performance.
type consumptionBillingTotals struct {
	PricedRequests      int     `json:"PricedRequests"`
	PricedCost          float64 `json:"PricedCost"`
	TokenPricedRequests int     `json:"TokenPricedRequests"`
	TokenPricedCost     float64 `json:"TokenPricedCost"`
	PricedTokens        int64   `json:"PricedTokens"`
	UnpricedRequests    int     `json:"UnpricedRequests"`
	CacheRequests       int     `json:"CacheRequests"`
}

func (total *consumptionBillingTotals) add(row consumptionGroup) {
	total.PricedRequests += row.PricedRequests
	total.PricedCost += row.PricedCost
	total.TokenPricedRequests += row.TokenPricedRequests
	total.TokenPricedCost += row.TokenPricedCost
	total.PricedTokens += row.PricedTokens
	total.UnpricedRequests += row.UnpricedRequests
	total.CacheRequests += row.CacheRequests
}

// Final-channel rows already carry their own usage. Add only bills charged to
// other channels, leaving the logical request count and adopted performance
// untouched. Both retained and archived bills follow their request's date.
func queryAdditionalChannelBilling(ctx context.Context, client *ent.Client, projectID int, input ConsumptionFilter, channelIDs []int, start *time.Time, end time.Time, finishedOnly, groupModels bool) ([]consumptionGroup, error) {
	var rows []consumptionGroup
	err := client.UsageLog.Query().Modify(func(q *sql.Selector) {
		u := usageHistory(q.Dialect()).As("billing_usage")
		r := requestHistory(q.Dialect()).As("billing_request")
		model := "COALESCE(NULL, '')"
		keys := []string{u.C("request_id"), u.C("project_id"), u.C("channel_id")}
		if groupModels {
			model = "COALESCE(NULLIF(TRIM(" + u.C("model_id") + "), ''), " + r.C("model_id") + ")"
			keys = append(keys, model)
		}
		units := sql.Dialect(q.Dialect()).Select(u.C("request_id"), u.C("project_id"), u.C("channel_id"), sql.As(model, "model_id")).
			From(u).Join(r).OnP(sql.And(sql.ColumnsEQ(u.C("request_id"), r.C("id")), sql.ColumnsEQ(u.C("project_id"), r.C("project_id")))).
			Where(sql.And(sql.GT(u.C("channel_id"), 0), sql.Or(sql.IsNull(r.C("channel_id")), sql.ColumnsNEQ(u.C("channel_id"), r.C("channel_id"))), sql.LT(r.C("created_at"), end))).
			GroupBy(keys...)
		if q.Dialect() == dialect.Postgres {
			// Drive the ledger lookup from the bounded request range. Rebuild
			// the FROM/JOIN so the same ledger is not joined twice.
			bills := postgresConsumptionUsage(r.C("id"), r.C("project_id"), "billing_usage")
			units = sql.Dialect(q.Dialect()).Select(u.C("request_id"), u.C("project_id"), u.C("channel_id"), sql.As(model, "model_id")).
				From(r).Join(bills).OnP(sql.ExprP("TRUE")).
				Where(sql.And(sql.GT(u.C("channel_id"), 0), sql.Or(sql.IsNull(r.C("channel_id")), sql.ColumnsNEQ(u.C("channel_id"), r.C("channel_id"))), sql.LT(r.C("created_at"), end))).GroupBy(keys...)
		}
		if input.groupByHour {
			units.AppendSelect(sql.As(statisticsTimeBucket(q.Dialect(), r.C("created_at"), 3600), "hour_bucket")).GroupBy("hour_bucket")
		}
		if start != nil {
			units.Where(sql.GTE(r.C("created_at"), *start))
		}
		if projectID > 0 {
			units.Where(sql.EQ(r.C("project_id"), projectID))
		}
		if len(channelIDs) == 1 {
			units.Where(sql.Or(sql.IsNull(r.C("channel_id")), sql.NEQ(r.C("channel_id"), channelIDs[0])))
		}
		if len(channelIDs) > 0 {
			units.Where(sql.InInts(u.C("channel_id"), channelIDs...))
		}
		if finishedOnly {
			units.Where(sql.In(r.C("status"), "completed", "failed", "canceled"))
		}
		if input.Metric == ConsumptionMetricCache {
			// Select the whole request/channel billing unit before splitting it
			// into models, so a cached retry keeps its other model charges too.
			cached := usageHistory(q.Dialect()).As("cached_billing")
			units.Where(sql.Exists(sql.Dialect(q.Dialect()).Select(cached.C("id")).From(cached).Where(sql.And(
				sql.ColumnsEQ(cached.C("request_id"), u.C("request_id")), sql.ColumnsEQ(cached.C("project_id"), u.C("project_id")),
				sql.ColumnsEQ(cached.C("channel_id"), u.C("channel_id")), sql.Or(sql.GT(cached.C("prompt_cached_tokens"), 0), sql.GT(cached.C("prompt_write_cached_tokens"), 0))))))
		}
		for _, field := range []string{"prompt_tokens", "completion_tokens", "prompt_cached_tokens", "prompt_write_cached_tokens", "total_cost"} {
			units.AppendSelect(sql.As("COALESCE(SUM("+u.C(field)+"), 0)", field))
		}
		units.AppendSelect(sql.As(sql.Count("*"), "usage_count"), sql.As(sql.Count(u.C("total_cost")), "priced_count"))
		includeBilled := groupModels && input.Metric == ConsumptionMetricCost
		if includeBilled {
			amount := billedCostExpression(u.C("billing_group_id"), u.C("total_cost"), u.C("billed_cost"))
			units.AppendSelect(sql.As("SUM("+amount+")", "billed_cost"), sql.As("COUNT("+amount+")", "billed_records"))
		}
		if groupModels {
			// Aggregate both the per-model and per-request denominators from
			// the same bounded set of bills. Empty model names remain valid.
			d := sql.Dialect(q.Dialect())
			cte := d.With("billed_models").As(units)
			t := sql.Table("billed_models")
			t.SetDialect(q.Dialect())
			values := []string{"prompt_tokens", "completion_tokens", "prompt_cached_tokens", "prompt_write_cached_tokens", "total_cost", "usage_count", "priced_count"}
			if includeBilled {
				values = append(values, "billed_cost", "billed_records")
			}
			byModel := d.Select(t.C("channel_id"), t.C("model_id"), "0 AS parent_row").From(t)
			byRequest := d.Select(t.C("channel_id"), "'' AS model_id", "1 AS parent_row").From(t).
				GroupBy(t.C("request_id"), t.C("project_id"), t.C("channel_id"))
			if input.groupByHour {
				byModel.AppendSelect(t.C("hour_bucket"))
				byRequest.AppendSelect(t.C("hour_bucket")).GroupBy(t.C("hour_bucket"))
			}
			for _, v := range values {
				byModel.AppendSelect(t.C(v))
				byRequest.AppendSelect(sql.As(sql.Sum(t.C(v)), v))
			}
			units = byModel.UnionAll(byRequest)
			q.Prefix(cte)
		}
		units.As(usagelog.Table)
		q.From(units).As(usagelog.Table)
		selectConsumptionEntity(q, input, q.C("model_id"))
		if input.groupByHour {
			q.AppendSelect(q.C("hour_bucket")).GroupBy(q.C("hour_bucket"))
		}
		if groupModels {
			q.AppendSelect(q.C("parent_row")).GroupBy(q.C("parent_row"))
		}
		cacheRead, cacheWrite := q.C("prompt_cached_tokens"), q.C("prompt_write_cached_tokens")
		cache := "(" + cacheRead + " > 0 OR " + cacheWrite + " > 0)"
		unpriced := consumptionUnpricedUsage(units)
		tokens := "(" + q.C("prompt_tokens") + " + " + q.C("completion_tokens") + ")"
		appendConsumptionPricing(q, "("+unpriced+") = 0", q.C("total_cost"), tokens)
		if includeBilled {
			q.AppendSelect(sql.As("COALESCE(SUM("+q.C("billed_cost")+"),0)", "billed_cost"), sql.As(sql.Sum(q.C("billed_records")), "billed_records"),
				sql.As(sql.Sum(q.C("total_cost")), "channel_cost"), sql.As(sql.Sum(q.C("priced_count")), "channel_records"))
		}
		q.AppendSelect("0 AS requests", sql.As("SUM("+unpriced+")", "unpriced_requests"),
			sql.As("SUM("+tokens+")", "tokens"), sql.As(sql.Sum(q.C("total_cost")), "cost"),
			sql.As("SUM(CASE WHEN "+cache+" THEN 1 ELSE 0 END)", "cache_requests"),
			sql.As(sql.Sum(cacheRead), "cache_read"), sql.As(sql.Sum(q.C("prompt_tokens")), "cache_input"),
			sql.As("SUM(CASE WHEN "+cacheWrite+" > 0 THEN "+q.C("total_cost")+" ELSE 0 END)", "cache_creation_cost"))
	}).Scan(ctx, &rows)
	return rows, err
}
