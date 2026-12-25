package biz

import (
	"context"
	"fmt"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/shopspring/decimal"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/pkg/usageanalytics"
)

type consumptionGroup struct {
	ParentRow  bool  `json:"parent_row,omitempty"`
	HourBucket int64 `json:"hour_bucket,omitempty"`
	// Channel totals use one billing sample per request/channel, even when a
	// retried request has charges for several models on that channel.
	ChannelTotal        *consumptionBillingTotals `json:"channelTotal,omitempty"`
	EntityID            int                       `json:"entity_id"`
	SourceProjectID     int                       `json:"source_project_id,omitempty"`
	Name                string                    `json:"name"`
	FirstName           string                    `json:"first_name"`
	LastName            string                    `json:"last_name"`
	Email               string                    `json:"email"`
	Model               string                    `json:"model"`
	Requests            int                       `json:"requests"`
	Tokens              int64                     `json:"tokens"`
	Cost                float64                   `json:"cost"`
	ExactCost           *decimal.Decimal          `json:"exact_cost,omitempty"`
	BilledCost          float64                   `json:"billed_cost"`
	ChannelCost         float64                   `json:"channel_cost"`
	ChannelRecords      int                       `json:"channel_records"`
	BilledRecords       int                       `json:"billed_records"`
	UnpricedRequests    int                       `json:"unpriced_requests"`
	PricedRequests      int                       `json:"priced_requests"`
	PricedCost          float64                   `json:"priced_cost"`
	TokenPricedRequests int                       `json:"token_priced_requests"`
	TokenPricedCost     float64                   `json:"token_priced_cost"`
	PricedTokens        int64                     `json:"priced_tokens"`
	CacheRequests       int                       `json:"cache_requests"`
	CacheRead           int64                     `json:"cache_read"`
	CacheInput          int64                     `json:"cache_input"`
	CacheCreationCost   float64                   `json:"cache_creation_cost"`
	SuccessCount        int64                     `json:"success_count"`
	OutcomeCount        int64                     `json:"outcome_count"`
	FirstTokenSum       float64                   `json:"first_token_sum"`
	FirstTokenCount     int64                     `json:"first_token_count"`
	SpeedSum            float64                   `json:"speed_sum"`
	SpeedCount          int64                     `json:"speed_count"`
}

// 分组榜使用共享的密钥小时数据。每次尝试先按十进制计入请求，再合并到小时和分组。
func (input ConsumptionFilter) exactGroupCost() bool {
	return input.Metric == ConsumptionMetricCost && (input.Dimension == consumptionKeyModelFacts || input.Dimension == ConsumptionDimensionAPIKeyGroup)
}

func decimalCostValue(db, column string) string {
	switch db {
	case dialect.Postgres:
		return "CAST((" + column + ") AS numeric)"
	case dialect.MySQL:
		return "CAST((" + column + ") AS DECIMAL(65,30))"
	default:
		return column
	}
}

func decimalCostSum(db, column string) string {
	if db == dialect.SQLite {
		return "axon_decimal_sum(" + column + ")"
	}
	return "COALESCE(SUM(" + decimalCostValue(db, column) + "),0)"
}

func (input ConsumptionFilter) appendRequestCost(q *sql.Selector, column string) {
	// 密钥、用户和模型榜共用小时数据，仍按原口径计算每个请求的金额。
	q.AppendSelect(sql.As("COALESCE(SUM("+column+"),0)", "total_cost"))
	if input.exactGroupCost() {
		q.AppendSelect(sql.As(decimalCostSum(q.Dialect(), column), "exact_total_cost"))
	}
}

// usageForConsumption collapses usage rows before joining attempts, so neither
// retries nor a multi-row usage join can multiply request counts or token sums.
func usageForConsumption(projectID int, dialect string, start *time.Time, end time.Time, input ConsumptionFilter, channelIDs ...int) *sql.Selector {
	table := usageHistory(dialect).As("ul")
	keys := []string{table.C("request_id"), table.C("project_id")}
	if input.Dimension == ConsumptionDimensionChannel {
		keys = append(keys, table.C("channel_id"))
	}
	query := sql.Dialect(dialect).Select(keys...).From(table).GroupBy(keys...)
	if input.deletedChannelsOnly {
		query.Where(deletedConsumptionChannel(dialect, table.C("channel_id")))
	}
	if projectID > 0 {
		query.Where(sql.EQ(table.C("project_id"), projectID))
	}
	requests := requestHistory(dialect).As("usage_request")
	boundedRequests := sql.Dialect(dialect).Select(requests.C("id")).From(requests).Where(sql.LT(requests.C("created_at"), end))
	if len(channelIDs) > 0 {
		query.Where(sql.InInts(table.C("channel_id"), channelIDs...))
	}
	if start != nil {
		boundedRequests.Where(sql.GTE(requests.C("created_at"), *start))
	}
	if projectID > 0 {
		boundedRequests.Where(sql.EQ(requests.C("project_id"), projectID))
	}
	query.Where(sql.In(table.C("request_id"), boundedRequests))
	amount := table.C("total_cost")
	billed := billedCostExpression(table.C("billing_group_id"), amount, table.C("billed_cost"))
	if input.Dimension != ConsumptionDimensionChannel {
		if input.Metric == ConsumptionMetricCost {
			query.AppendSelect(sql.As("SUM("+amount+")", "channel_cost"))
		}
		amount = billed
	} else if input.channelCostRanking() {
		query.AppendSelect(sql.As("SUM("+billed+")", "billed_cost"))
	}
	for _, field := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "prompt_cached_tokens", "prompt_write_cached_tokens"} {
		query.AppendSelect(sql.As("COALESCE(SUM("+table.C(field)+"), 0)", field))
	}
	input.appendRequestCost(query, amount)
	query.AppendSelect(sql.As(sql.Count("*"), "usage_count"))
	query.AppendSelect(sql.As("COUNT("+amount+")", "priced_count"))
	return query.As("usage")
}

func joinConsumption(s *sql.Selector, projectID int, start *time.Time, end time.Time) (*sql.Selector, *sql.SelectTable) {
	u, execution := joinConsumptionUsage(s, projectID, start, end, ConsumptionFilter{}), joinLatestConsumptionExecution(s)
	joinExecutionUsage(s, execution)
	return u, execution
}

func joinExecutionUsage(s *sql.Selector, execution *sql.SelectTable) *sql.SelectTable {
	if s.Dialect() == dialect.Postgres {
		// 每个已选执行最多查一条账目，防止优化器先物化整批执行×用量再嵌套匹配。
		id := usageanalytics.ExecutionUsageIDSQL(execution.C("id"), execution.C("request_id"), execution.C("channel_id"), execution.C("project_id"))
		u := sql.Table("LATERAL (SELECT matched_usage.completion_tokens, matched_usage.completion_reasoning_tokens, matched_usage.cost_snapshot, matched_usage.completion_audio_tokens FROM usage_logs matched_usage WHERE matched_usage.id = " + id +
			" AND matched_usage.request_id = " + execution.C("request_id") + " AND matched_usage.project_id = " + execution.C("project_id") + " AND matched_usage.channel_id = " + execution.C("channel_id") + " OFFSET 0) AS execution_usage").Unquote().As("execution_usage")
		s.LeftJoin(u).OnP(sql.ExprP("TRUE"))
		return u
	}
	u := sql.Table(usagelog.Table).As("execution_usage")
	s.LeftJoin(u).OnP(sql.And(sql.ColumnsEQ(u.C("request_id"), execution.C("request_id")),
		sql.ColumnsEQ(u.C("channel_id"), execution.C("channel_id")), sql.ColumnsEQ(u.C("project_id"), execution.C("project_id")),
		sql.ExprP(usageanalytics.ExecutionUsageMatchSQL(execution.C("id"), execution.C("request_id"), execution.C("channel_id"), execution.C("project_id"), u.C("id")))))
	return u
}

func joinConsumptionUsage(s *sql.Selector, projectID int, start *time.Time, end time.Time, input ConsumptionFilter) *sql.Selector {
	u := usageForConsumption(projectID, s.Dialect(), start, end, input)
	match := sql.And(sql.ColumnsEQ(s.C("id"), u.C("request_id")), sql.ColumnsEQ(s.C("project_id"), u.C("project_id")))
	if input.Dimension == ConsumptionDimensionChannel {
		match = sql.And(match, sql.ColumnsEQ(s.C("channel_id"), u.C("channel_id")))
	}
	s.LeftJoin(u).OnP(match)
	return u
}

// Resolve a recorded final execution by primary key. Only published legacy
// requests without that link need the per-request last-execution lookup.
func joinConsumptionGroups(s *sql.Selector, projectID int, input ConsumptionFilter, start *time.Time, end time.Time) (*sql.Selector, *sql.SelectTable, consumptionPerformanceSQL) {
	var u *sql.Selector
	if s.Dialect() == dialect.Postgres {
		u = joinPostgresConsumptionUsage(s, s.C("id"), input)
	} else {
		u = joinConsumptionUsage(s, projectID, start, end, input)
	}
	execution := joinLatestConsumptionExecution(s)
	if input.Dimension == ConsumptionDimensionChannel || input.OmitPerformance {
		return u, execution, consumptionPerformanceSQL{}
	}
	if input.DailySnapshot {
		joinExecutionUsage(s, execution)
		outcome, speed := consumptionOutcomeAndSpeed(u, execution)
		first := usageanalytics.FirstTokenSQL(execution.C("metrics_first_token_latency_ms"), execution.C("metrics_latency_ms"), execution.C("stream"), execution.C("status"))
		return u, execution, consumptionPerformanceSQL{outcome: outcome, firstToken: first, speed: speed}
	}
	return u, execution, consumptionPerformanceExpressions(u, execution)
}

func joinLatestConsumptionExecution(s *sql.Selector) *sql.SelectTable {
	execution := sql.Table(requestexecution.Table).As("execution")
	latest := sql.Table(requestexecution.Table).As("latest")
	execution.SetDialect(s.Dialect())
	latest.SetDialect(s.Dialect())
	resultID, executionID := s.C("result_execution_id"), execution.C("id")
	legacy := sql.Dialect(s.Dialect()).Select(sql.Max(latest.C("id"))).From(latest).
		Where(sql.And(sql.ColumnsEQ(latest.C("request_id"), s.C("id")), sql.ColumnsEQ(latest.C("project_id"), s.C("project_id")), sql.ColumnsEQ(latest.C("channel_id"), s.C("channel_id"))))
	if s.Dialect() == dialect.Postgres {
		// Resolve only this request's adopted execution. A normal join can make
		// PostgreSQL hash every historical execution for a one-hour/date query.
		legacySQL, _ := legacy.Query()
		columns := "id, request_id, project_id, channel_id, model_id, statistics_outcome, statistics_first_token_ms, statistics_output_speed, " +
			"status, error_message, response_status_code, metrics_first_byte_latency_ms, metrics_first_byte_recorded, " +
			"content_batches, content_batch_span_ms, metrics_first_token_latency_ms, metrics_latency_ms, stream, format, cache_compatibility_key, cache_ttl_bucket, theoretical_cache_tokens"
		execution = sql.Table("LATERAL (SELECT " + columns + " FROM request_executions WHERE id = COALESCE(" + resultID + ", (" + legacySQL + ")) AND request_id = " + s.C("id") + " AND project_id = " + s.C("project_id") + " AND channel_id = " + s.C("channel_id") + " OFFSET 0) AS execution").Unquote().As("execution")
		s.LeftJoin(execution).OnP(sql.ExprP("TRUE"))
		return execution
	}
	s.LeftJoin(execution).OnP(sql.And(
		sql.P(func(b *sql.Builder) {
			b.WriteString(executionID).WriteString(" = COALESCE(").WriteString(resultID).WriteString(", (").Join(legacy).WriteString("))")
		}),
		sql.ColumnsEQ(execution.C("request_id"), s.C("id")), sql.ColumnsEQ(execution.C("project_id"), s.C("project_id")), sql.ColumnsEQ(execution.C("channel_id"), s.C("channel_id"))))
	return execution
}

type consumptionFacts struct {
	rows     []consumptionGroup
	attempts []consumptionGroup
	cache    []consumptionCacheGroup
}

func (s *ConsumptionService) queryGroups(ctx context.Context, projectID int, input ConsumptionFilter, start *time.Time, end time.Time) ([]consumptionGroup, error) {
	facts, err := s.queryGroupsFacts(ctx, projectID, input, start, end)
	if err != nil {
		return nil, err
	}
	return facts.rows, nil
}

func (s *ConsumptionService) queryGroupsFacts(ctx context.Context, projectID int, input ConsumptionFilter, start *time.Time, end time.Time) (*consumptionFacts, error) {
	// Live and archived rows must be read from one snapshot; cleanup may move
	// a record between the two sources at any moment.
	return readStatisticsSnapshot(ctx, s.client, false, func(client *ent.Client) (*consumptionFacts, error) {
		reader := *s
		reader.client = client
		return reader.queryGroupsFactsSnapshot(ctx, projectID, input, start, end)
	})
}

func (s *ConsumptionService) queryGroupsSnapshot(ctx context.Context, projectID int, input ConsumptionFilter, start *time.Time, end time.Time) ([]consumptionGroup, error) {
	facts, err := s.queryGroupsFactsSnapshot(ctx, projectID, input, start, end)
	if err != nil {
		return nil, err
	}
	return facts.rows, nil
}

func (s *ConsumptionService) queryGroupsFactsSnapshot(ctx context.Context, projectID int, input ConsumptionFilter, start *time.Time, end time.Time) (*consumptionFacts, error) {
	facts := &consumptionFacts{}
	if input.Dimension != ConsumptionDimensionChannel && !input.OmitPerformance && !input.DailySnapshot {
		if err := prepareStatisticsPerformance(ctx, s.client, projectID, nil, start, end, true); err != nil {
			return nil, err
		}
	}
	query := s.client.Request.Query().Where(request.CreatedAtLT(end), request.StatusIn(request.StatusCompleted, request.StatusFailed, request.StatusCanceled))
	if projectID > 0 {
		query.Where(request.ProjectIDEQ(projectID))
	}
	if start != nil {
		query.Where(request.CreatedAtGTE(*start))
	}
	var rows []consumptionGroup
	err := query.Modify(func(q *sql.Selector) {
		excludeArchivedRequests(q)
		u, execution, performance := joinConsumptionGroups(q, projectID, input, start, end)
		model := "COALESCE(NULLIF(TRIM(" + execution.C("model_id") + "), ''), " + q.C("model_id") + ")"
		selectConsumptionEntity(q, input, model)
		if input.groupByHour {
			q.AppendSelect(sql.As(statisticsTimeBucket(q.Dialect(), q.C("created_at"), 3600), "hour_bucket")).GroupBy("hour_bucket")
		}
		cacheRead, cacheWrite := "COALESCE("+u.C("prompt_cached_tokens")+", 0)", "COALESCE("+u.C("prompt_write_cached_tokens")+", 0)"
		cacheCondition := "(" + cacheRead + " > 0 OR " + cacheWrite + " > 0)"
		if input.Metric == ConsumptionMetricCache {
			q.Where(sql.ExprP(cacheCondition))
		}
		cacheInput := "COALESCE(SUM(" + u.C("prompt_tokens") + "), 0)"
		if input.Metric == ConsumptionMetricCache {
			cacheInput = "COALESCE(SUM(CASE WHEN " + cacheCondition + " THEN " + u.C("prompt_tokens") + " ELSE 0 END), 0)"
		}
		appendConsumptionPricing(q, "("+consumptionUnpriced(u)+") = 0", u.C("total_cost"), "COALESCE("+u.C("prompt_tokens")+" + "+u.C("completion_tokens")+", 0)")
		if input.Metric == ConsumptionMetricCost {
			billed, channel := consumptionCostAmounts(u, input.Dimension)
			appendConsumptionAmounts(q, billed, channel)
		}
		if input.exactGroupCost() {
			q.AppendSelect(sql.As(decimalCostSum(q.Dialect(), u.C("exact_total_cost")), "exact_cost"))
		}
		q.AppendSelect(
			sql.As("SUM("+consumptionUnpriced(u)+")", "unpriced_requests"),
			sql.As(sql.Count("*"), "requests"),
			sql.As("COALESCE(SUM("+u.C("prompt_tokens")+" + "+u.C("completion_tokens")+"), 0)", "tokens"),
			sql.As("COALESCE(SUM("+u.C("total_cost")+"), 0)", "cost"),
			sql.As("SUM(CASE WHEN "+cacheCondition+" THEN 1 ELSE 0 END)", "cache_requests"),
			sql.As("SUM(CASE WHEN "+cacheCondition+" THEN "+cacheRead+" ELSE 0 END)", "cache_read"),
			sql.As(cacheInput, "cache_input"),
			sql.As("COALESCE(SUM(CASE WHEN "+cacheWrite+" > 0 THEN "+u.C("total_cost")+" ELSE 0 END), 0)", "cache_creation_cost"),
		)
		// Channel performance is computed from all attempts below; avoid calculating
		// final-request performance that would immediately be discarded.
		if input.Dimension != ConsumptionDimensionChannel && !input.OmitPerformance {
			outcome, firstToken, speed := performance.outcome, performance.firstToken, performance.speed
			q.AppendSelect(
				sql.As("COALESCE(SUM("+outcome+"), 0)", "success_count"),
				sql.As("COUNT("+outcome+")", "outcome_count"),
				sql.As("COALESCE(SUM("+firstToken+"), 0)", "first_token_sum"),
				sql.As("COUNT("+firstToken+")", "first_token_count"),
				sql.As("COALESCE(SUM("+speed+"), 0)", "speed_sum"),
				sql.As("COUNT("+speed+")", "speed_count"),
			)
		}
	}).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("query consumption groups: %w", err)
	}
	archived, err := s.queryArchivedGroups(ctx, projectID, input, start, end)
	if err != nil {
		return nil, err
	}
	rows = mergeConsumptionGroups(rows, archived)
	if input.Dimension == ConsumptionDimensionChannel {
		type channelHour struct {
			channel int
			hour    int64
		}
		parents := make(map[channelHour]*consumptionBillingTotals)
		for _, row := range rows {
			rangeGroup(parents, channelHour{row.EntityID, row.HourBucket}).add(row)
		}
		additional, err := queryAdditionalChannelBilling(ctx, s.client, projectID, input, nil, start, end, true, true)
		if err != nil {
			return nil, err
		}
		models := additional[:0]
		for _, row := range additional {
			if !row.ParentRow {
				models = append(models, row)
				continue
			}
			rangeGroup(parents, channelHour{row.EntityID, row.HourBucket}).add(row)
		}
		rows = mergeConsumptionGroups(rows, models)
		if !input.OmitPerformance || input.Metric != ConsumptionMetricCache {
			attempts, err := readChannelAttemptGroups(ctx, s.client, projectID, input, nil, start, end, input.groupByHour)
			if err != nil {
				return nil, err
			}
			facts.attempts = attempts
			if !input.DailySnapshot || input.Metric == ConsumptionMetricCost {
				rows = replaceChannelPerformance(rows, attempts, input.Metric != ConsumptionMetricCache)
			}
		}
		for i := range rows {
			rows[i].ChannelTotal = parents[channelHour{rows[i].EntityID, rows[i].HourBucket}]
		}
	}
	// 旧榜的缓存窗口按渠道编号保存，已经包含已删除渠道。
	if input.DailySnapshot && input.Dimension == ConsumptionDimensionChannel && !input.deletedChannelsOnly {
		facts.cache, err = s.readCacheSamples(ctx, projectID, start, end, input.groupByHour)
		if err != nil {
			return nil, err
		}
	}
	facts.rows = rows
	return facts, nil
}

// The primary sum is zero-filled for legacy metrics. Its count distinguishes a
// recorded zero from a request without a priced bill.
func consumptionCostAmounts(u *sql.Selector, dimension ConsumptionDimension) (billed, channel string) {
	primary := "CASE WHEN " + u.C("priced_count") + " > 0 THEN " + u.C("total_cost") + " END"
	if dimension == ConsumptionDimensionChannel {
		return u.C("billed_cost"), primary
	}
	return primary, u.C("channel_cost")
}

func appendConsumptionAmounts(q *sql.Selector, billed, channel string) {
	q.AppendSelect(sql.As("COALESCE(SUM("+billed+"),0)", "billed_cost"), sql.As("COUNT("+billed+")", "billed_records"),
		sql.As("COALESCE(SUM("+channel+"),0)", "channel_cost"), sql.As("COUNT("+channel+")", "channel_records"))
}

// Each average uses matching cost and quantity samples. Unknown costs never
// become zero, and requests without token evidence do not dilute token prices.
func appendConsumptionPricing(q *sql.Selector, complete, cost, tokens string) {
	tokenComplete := "(" + complete + ") AND (" + tokens + ") > 0"
	for _, item := range []struct{ condition, value, name string }{
		{complete, "1", "priced_requests"},
		{complete, cost, "priced_cost"},
		{tokenComplete, "1", "token_priced_requests"},
		{tokenComplete, cost, "token_priced_cost"},
		{tokenComplete, tokens, "priced_tokens"},
	} {
		q.AppendSelect(sql.As("COALESCE(SUM(CASE WHEN "+item.condition+" THEN "+item.value+" ELSE 0 END), 0)", item.name))
	}
}

func selectConsumptionEntity(q *sql.Selector, input ConsumptionFilter, model string) {
	if input.Dimension == consumptionKeyModelFacts {
		key, project := q.C("api_key_id"), q.C("project_id")
		q.Select(sql.As("COALESCE("+key+", 0)", "entity_id"), sql.As(project, "source_project_id"), sql.As(model, "model"))
		q.GroupBy(project, key, model)
		return
	}
	if input.Dimension == ConsumptionDimensionModel {
		q.Select(sql.As(model, "model"), sql.As(model, "name"))
		q.GroupBy(model)
		if input.Search != nil && *input.Search != "" {
			q.Where(sql.ContainsFold(model, *input.Search))
		}
		return
	}

	var entityID string
	var names []string
	var searchColumns []string
	switch input.Dimension {
	case ConsumptionDimensionUser, ConsumptionDimensionAPIKey, ConsumptionDimensionAPIKeyGroup:
		key := sql.Table(apikey.Table).As("ak")
		q.Join(key).OnP(sql.And(sql.ColumnsEQ(q.C("api_key_id"), key.C("id")), sql.ColumnsEQ(key.C("project_id"), q.C("project_id"))))
		group := sql.Table("api_key_groups").As("key_group")
		q.LeftJoin(group).OnP(sql.And(sql.ColumnsEQ(key.C("group_ref"), group.C("id")), sql.ColumnsEQ(key.C("project_id"), group.C("project_id"))))
		if input.GroupRef != nil {
			q.Where(sql.EQ(group.C("id"), *input.GroupRef))
		}
		if input.Dimension == ConsumptionDimensionAPIKeyGroup {
			q.Where(sql.NotNull(group.C("id")))
			entityID = group.C("id")
			names = []string{group.C("name")}
			searchColumns = names
		} else if input.Dimension == ConsumptionDimensionUser {
			owner := sql.Table(user.Table).As("owner")
			q.Join(owner).On(key.C("user_id"), owner.C("id"))
			q.Where(sql.EQ(owner.C("deleted_at"), 0))
			entityID = owner.C("id")
			names = []string{owner.C("first_name"), owner.C("last_name"), owner.C("email")}
			fullName := "TRIM(" + names[0] + " || ' ' || " + names[1] + ")"
			if q.Dialect() == dialect.MySQL {
				fullName = "TRIM(CONCAT(" + names[0] + ", ' ', " + names[1] + "))"
			}
			searchColumns = append(append([]string{}, names...), fullName)
		} else {
			entityID = key.C("id")
			names = []string{key.C("name")}
			searchColumns = names
		}
	case ConsumptionDimensionChannel:
		ch := sql.Table(channel.Table).As("channel")
		q.Join(ch).On(q.C("channel_id"), ch.C("id"))
		if input.deletedChannelsOnly {
			q.Where(sql.NEQ(ch.C(channel.FieldDeletedAt), 0))
		}
		entityID = ch.C("id")
		names = []string{ch.C("name")}
		searchColumns = names
	}
	if input.Search != nil && *input.Search != "" {
		predicates := make([]*sql.Predicate, 0, len(searchColumns))
		for _, column := range searchColumns {
			predicates = append(predicates, sql.ContainsFold(column, *input.Search))
		}
		q.Where(sql.Or(predicates...))
	}
	q.Select(sql.As(entityID, "entity_id"), sql.As(model, "model"))
	if input.Dimension == ConsumptionDimensionUser {
		q.AppendSelect(sql.As(names[0], "first_name"), sql.As(names[1], "last_name"), sql.As(names[2], "email"), "'' AS name")
	} else {
		q.AppendSelect(sql.As(names[0], "name"), "'' AS first_name", "'' AS last_name", "'' AS email")
	}
	q.GroupBy(append([]string{entityID, "model"}, names...)...)
}
