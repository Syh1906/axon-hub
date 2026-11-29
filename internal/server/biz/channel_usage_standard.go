package biz

import (
	"context"
	"slices"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
)

// 先按请求所属时段取一次账单编号。翻页时只按主键读明细，跨日入账也按请求时间归属。
func pendingChannelBillIDs(ctx context.Context, client *ent.Client, ids []int, start, end time.Time) ([]int, error) {
	q := client.UsageLog.Query().Where(usagelog.StatisticsStandardReadyEQ(false), usagelog.TotalCostNotNil())
	if ids != nil {
		q.Where(usagelog.ChannelIDIn(ids...))
	}
	var bills []int
	err := q.Unique(false).Modify(func(s *sql.Selector) {
		r := requestHistory(s.Dialect()).As("price_request")
		s.Join(r).OnP(sql.And(sql.ColumnsEQ(s.C("request_id"), r.C("id")), sql.ColumnsEQ(s.C("project_id"), r.C("project_id")))).
			Where(sql.And(sql.GTE(r.C("created_at"), start.UTC()), sql.LT(r.C("created_at"), end.UTC()))).
			Select(s.C(usagelog.FieldID)).OrderBy(s.C(usagelog.FieldID))
	}).Scan(ctx, &bills)
	return bills, err
}

type standardCostBatch struct {
	bills  []*ent.UsageLog
	values []*float64
}

type historicalPriceVersions struct {
	prices map[string]objects.ModelPrice
	loaded map[string]bool
}

func newHistoricalPriceVersions() historicalPriceVersions {
	return historicalPriceVersions{map[string]objects.ModelPrice{}, map[string]bool{}}
}

func (v historicalPriceVersions) readBatch(ctx context.Context, client *ent.Client, ids []int) (standardCostBatch, error) {
	var rows []channelUsageRow
	err := client.UsageLog.Query().Where(usagelog.IDIn(ids...), usagelog.StatisticsStandardReadyEQ(false)).
		Select(append(slices.Clone(channelUsageFields), usagelog.FieldStatisticsVersion)...).Scan(ctx, &rows)
	if err != nil {
		return standardCostBatch{}, err
	}
	batch := standardCostBatch{bills: make([]*ent.UsageLog, len(rows)), values: make([]*float64, len(rows))}
	missing := make(map[int]*ent.UsageLog)
	for i := range rows {
		bill := &rows[i].UsageLog
		bill.CostItems = rows[i].CostItems
		batch.bills[i] = bill
		if bill.TotalCost == nil {
			continue
		}
		if cost, known := standardCostFromItems(bill.CostItems); known {
			batch.values[i] = new(cost.InexactFloat64())
		} else {
			missing[bill.ID] = bill
		}
	}
	if len(missing) == 0 {
		return batch, nil
	}
	if err := v.load(ctx, client, missing); err != nil {
		return standardCostBatch{}, err
	}
	for i, bill := range batch.bills {
		if _, needsPrice := missing[bill.ID]; needsPrice {
			if cost, known := usageStandardCost(bill, v.prices); known {
				batch.values[i] = new(cost.InexactFloat64())
			}
		}
	}
	return batch, nil
}

// 页面在自己的只读快照中补足尚未写回的金额，与同一快照中的请求和模型一起汇总。
func readPendingStandardCosts(ctx context.Context, client *ent.Client, ids []int, start, end time.Time) (map[int]float64, error) {
	bills, err := pendingChannelBillIDs(ctx, client, ids, start, end)
	if err != nil || len(bills) == 0 {
		return nil, err
	}
	versions := newHistoricalPriceVersions()
	prices := make(map[int]float64, len(bills))
	for keys := range slices.Chunk(bills, channelUsageBatchSize) {
		batch, err := versions.readBatch(ctx, client, keys)
		if err != nil {
			return nil, err
		}
		for i, v := range batch.values {
			if v != nil {
				prices[batch.bills[i].ID] = *v
			}
		}
	}
	return prices, nil
}

// 只补今日用量可见的旧账。每批单独提交，取消或并发更正后可从未完成的账单继续。
func backfillChannelStandardCosts(ctx context.Context, client *ent.Client, start, end time.Time) error {
	bills, err := pendingChannelBillIDs(ctx, client, nil, start, end)
	if err != nil {
		return err
	}
	for keys := range slices.Chunk(bills, channelUsageBatchSize) {
		_, err := readStatisticsSnapshot(ctx, client, false, func(tx *ent.Client) (struct{}, error) {
			batch, err := newHistoricalPriceVersions().readBatch(ctx, tx, keys)
			if err != nil || len(batch.bills) == 0 {
				return struct{}{}, err
			}
			return struct{}{}, batch.save(ctx, tx)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (batch standardCostBatch) save(ctx context.Context, client *ent.Client) error {
	logs, values := batch.bills, batch.values
	if client.Driver().Dialect() == dialect.Postgres {
		return savePostgresStandardCosts(ctx, client, logs, values)
	}
	keys := make([]int, len(logs))
	conditions := make([]*sql.Predicate, len(logs))
	for i, row := range logs {
		keys[i] = row.ID
		conditions[i] = sql.And(sql.EQ(usagelog.FieldID, row.ID), sql.EQ(usagelog.FieldStatisticsVersion, row.StatisticsVersion))
	}
	update := sql.Dialect(client.Driver().Dialect()).Update(usagelog.Table).
		Set(usagelog.FieldStatisticsStandardReady, true).
		Set(usagelog.FieldStatisticsStandardCost, sql.ExprFunc(func(b *sql.Builder) {
			b.WriteString("CASE ").Ident(usagelog.FieldID)
			for i, id := range keys {
				b.WriteString(" WHEN ").Arg(id).WriteString(" THEN ").Arg(values[i])
			}
			b.WriteString(" ELSE NULLIF(0.0, 0.0) END")
		})).Where(sql.Or(conditions...))
	return saveStatisticsProjection(ctx, client, update, len(logs))
}

// Join each bill to its own price and source revision in one set update.
func savePostgresStandardCosts(ctx context.Context, client *ent.Client, logs []*ent.UsageLog, values []*float64) error {
	b := sql.Builder{}
	b.SetDialect(dialect.Postgres)
	b.WriteString("UPDATE usage_logs AS u SET statistics_standard_ready = TRUE, statistics_standard_cost = v.cost FROM (VALUES ")
	for i, row := range logs {
		if i > 0 {
			b.Comma()
		}
		b.WriteByte('(').Arg(row.ID).WriteString("::bigint, ").Arg(row.StatisticsVersion).WriteString("::bigint, ").Arg(values[i]).WriteString("::double precision)")
	}
	b.WriteString(") AS v(id, version, cost) WHERE u.id = v.id AND u.statistics_version = v.version")
	stmt, args := b.Query()
	return execStatisticsProjection(ctx, client, stmt, args, len(logs))
}
