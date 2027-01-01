package gql

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/99designs/gqlgen/graphql"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/pkg/usageanalytics"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/transformer/openai/codex"
)

const (
	continuationGapSeconds      = 10
	continuationGapMilliseconds = continuationGapSeconds * 1000
	continuationChainTable      = "request_continuation_chain"
)

func sameContinuationTrace(neighbor, current *sql.SelectTable) *sql.Predicate {
	return sql.And(
		sql.ColumnsEQ(neighbor.C(request.FieldProjectID), current.C(request.FieldProjectID)),
		sql.ColumnsEQ(neighbor.C(request.FieldAPIKeyID), current.C(request.FieldAPIKeyID)),
		sql.ColumnsEQ(neighbor.C(request.FieldTraceID), current.C(request.FieldTraceID)),
	)
}

// Cancellations follow one explicit turn. A local history miss can lack a
// turn ID, so every intervening request in the caller's trace breaks that link.
func adjacentContinuationRequest(db string, current *sql.SelectTable, forward, sameTurn bool) *sql.Selector {
	neighbor := sql.Table(request.Table).As("continuation_neighbor")
	query := sql.Dialect(db).Select(neighbor.C(request.FieldID)).From(neighbor).Where(sameContinuationTrace(neighbor, current))
	created, id := neighbor.C(request.FieldCreatedAt), neighbor.C(request.FieldID)
	currentCreated, currentID := current.C(request.FieldCreatedAt), current.C(request.FieldID)
	// Without a guaranteed turn, simultaneous requests cannot establish
	// an order. The overlap check also rejects ties with a third request.
	if !sameTurn {
		if forward {
			return query.Where(sql.ColumnsGT(created, currentCreated)).OrderBy(created, id).Limit(1)
		}
		return query.Where(sql.ColumnsLT(created, currentCreated)).OrderBy(sql.Desc(created), sql.Desc(id)).Limit(1)
	}
	query.Where(sql.ColumnsEQ(neighbor.C(request.FieldContinuationKey), current.C(request.FieldContinuationKey)))
	if forward {
		query.Where(sql.Or(sql.ColumnsGT(created, currentCreated), sql.And(sql.ColumnsEQ(created, currentCreated), sql.ColumnsGT(id, currentID)))).OrderBy(created, id)
	} else {
		query.Where(sql.Or(sql.ColumnsLT(created, currentCreated), sql.And(sql.ColumnsEQ(created, currentCreated), sql.ColumnsLT(id, currentID)))).OrderBy(sql.Desc(created), sql.Desc(id))
	}
	return query.Limit(1)
}

func continuationFinalExecution(db string, owner *sql.SelectTable) (*sql.Selector, *sql.SelectTable) {
	execution := sql.Table(requestexecution.Table).As("continuation_execution")
	last := sql.Table(requestexecution.Table).As("continuation_last_execution")
	finalID := sql.Dialect(db).Select(sql.Max(last.C(requestexecution.FieldID))).From(last).
		Where(sql.And(sql.ColumnsEQ(last.C(requestexecution.FieldRequestID), owner.C(request.FieldID)),
			sql.ExprP(usageanalytics.RequestResultMatchSQL(owner.C, last.C, db))))
	query := sql.Dialect(db).Select(execution.C(requestexecution.FieldID)).From(execution).
		Where(sql.EQ(execution.C(requestexecution.FieldID), finalID)).
		Where(sql.ColumnsEQ(execution.C(requestexecution.FieldProjectID), owner.C(request.FieldProjectID)))
	return query, execution
}

func continuationElapsedMS(db, start, finish string) string {
	switch db {
	case dialect.Postgres:
		return fmt.Sprintf("EXTRACT(EPOCH FROM (%s - %s)) * 1000.0", finish, start)
	case dialect.MySQL:
		return fmt.Sprintf("TIMESTAMPDIFF(MICROSECOND, %s, %s) / 1000.0", start, finish)
	default:
		// The SQLite driver stores UTC Go timestamps with a trailing zone name.
		// Remove that suffix while retaining fractional seconds for short gaps.
		julian := func(column string) string {
			return fmt.Sprintf("julianday(substr(%s, 1, 19) || substr(%s, 20, instr(substr(%s, 20) || ' ', ' ') - 1))", column, column, column)
		}
		return fmt.Sprintf("ROUND((%s - %s) * 86400000.0)", julian(finish), julian(start))
	}
}

// Client delivery can be canceled after upstream completion. The measured
// end of the adopted execution must still precede the next request.
func canceledContinuation(db string, previous, next *sql.SelectTable) *sql.Predicate {
	query, execution := continuationFinalExecution(db, previous)
	elapsed := continuationElapsedMS(db, execution.C(requestexecution.FieldCreatedAt), next.C(request.FieldCreatedAt))
	latency := execution.C(requestexecution.FieldMetricsLatencyMs)
	query.Where(sql.And(
		sql.Or(
			sql.And(sql.IsNull(previous.C(request.FieldFailure)), sql.EQ(execution.C(requestexecution.FieldStatus), requestexecution.StatusCanceled)),
			sql.And(
				sqljson.ValueEQ(previous.C(request.FieldFailure), "delivery", sqljson.Path("stage")),
				sqljson.ValueEQ(previous.C(request.FieldFailure), "gateway_error", sqljson.Path("type")),
				sqljson.ValueEQ(previous.C(request.FieldFailure), "stream_delivery_canceled", sqljson.Path("code")),
				sql.In(execution.C(requestexecution.FieldStatus), requestexecution.StatusCanceled, requestexecution.StatusCompleted),
			),
		),
		sql.GT(latency, 0),
		sql.ExprP("("+elapsed+") >= "+latency),
		sql.P(func(b *sql.Builder) {
			b.WriteString("(" + elapsed + ") <= " + latency + " + ").Arg(continuationGapMilliseconds)
		}),
	))
	return sql.And(sql.NEQ(previous.C(request.FieldContinuationKey), ""), sql.Exists(query))
}

// Prewarm may lack a turn, but the full retry must identify one. A verified
// turn already includes the thread even if only one request sent Thread-Id.
func recoveryThread(previous, next *sql.SelectTable) *sql.Predicate {
	thread := func(r *sql.SelectTable) sql.Querier {
		return sqljson.ValuePath(r.C(request.FieldRequestHeaders), sqljson.Path(codex.ThreadIDHeader, "[0]"), sqljson.Unquote(true))
	}
	turn, retryTurn := previous.C(request.FieldContinuationKey), next.C(request.FieldContinuationKey)
	return sql.And(
		sql.ColumnsEQ(previous.C(request.FieldRoutingThreadID), next.C(request.FieldRoutingThreadID)),
		sql.NEQ(retryTurn, ""),
		sql.Or(sql.IsNull(turn), sql.EQ(turn, ""), sql.ColumnsEQ(turn, retryTurn)),
		sql.Or(
			sql.P(func(b *sql.Builder) {
				b.WriteString("NULLIF(TRIM(").Join(thread(previous)).WriteString("), '') = TRIM(").Join(thread(next)).WriteString(")")
			}),
			sql.And(sql.Or(sql.GT(previous.C(request.FieldRoutingThreadID), 0), sql.NEQ(turn, "")),
				sql.P(func(b *sql.Builder) {
					b.WriteString("(").Join(thread(previous)).WriteString(" IS NULL OR ").Join(thread(next)).WriteString(" IS NULL)")
				})),
		),
	)
}

func withinRecoveryWindow(db, end, start string) *sql.Predicate {
	if db == dialect.SQLite {
		// SQLite's date functions round fractional seconds. Shift only the
		// whole seconds and keep the driver's original UTC fraction and suffix.
		limit := fmt.Sprintf("datetime(substr(%s, 1, 19), '+%d seconds') || substr(%s, 20)", end, continuationGapSeconds, end)
		return sql.ExprP(start + " BETWEEN " + end + " AND (" + limit + ")")
	}
	return sql.P(func(b *sql.Builder) {
		b.WriteString("(" + continuationElapsedMS(db, end, start) + ") BETWEEN 0 AND ").Arg(continuationGapMilliseconds)
	})
}

func fullInputRecovery(db string, previous, next *sql.SelectTable) *sql.Predicate {
	failure := previous.C(request.FieldFailure)
	prior := sql.Table(requestexecution.Table).As("prior_attempt")
	result, execution := continuationFinalExecution(db, next)
	result.Where(sql.EQ(execution.C(requestexecution.FieldStatus), requestexecution.StatusCompleted)).
		Where(sqljson.ValueEQ(execution.C(requestexecution.FieldSelection), "full", sqljson.Path("transfer", "client_mode")))

	// A pre-dispatch failure has no execution clock. The last update is
	// the latest known end of that request. Reject overlapping requests.
	end := previous.C(request.FieldUpdatedAt)
	other := sql.Table(request.Table).As("competing_request")
	competing := sql.Dialect(db).Select(other.C(request.FieldID)).From(other).Where(sql.And(
		sameContinuationTrace(other, previous),
		sql.ColumnsLTE(other.C(request.FieldCreatedAt), next.C(request.FieldUpdatedAt)),
		sql.Or(sql.ColumnsGTE(other.C(request.FieldUpdatedAt), previous.C(request.FieldCreatedAt)),
			sql.In(other.C(request.FieldStatus), request.StatusPending, request.StatusProcessing)),
		sql.ColumnsNEQ(other.C(request.FieldID), previous.C(request.FieldID)),
		sql.ColumnsNEQ(other.C(request.FieldID), next.C(request.FieldID)),
	))
	return sql.And(
		sql.In(previous.C(request.FieldFormat), string(llm.APIFormatOpenAIResponse), string(llm.APIFormatOpenAIResponseWebSocket)),
		sql.ColumnsEQ(previous.C(request.FieldFormat), next.C(request.FieldFormat)),
		sql.EQ(previous.C(request.FieldBillingDispatched), false),
		sqljson.ValueEQ(failure, "continuation", sqljson.Path("stage")),
		sqljson.ValueEQ(failure, "invalid_request_error", sqljson.Path("type")),
		sqljson.ValueEQ(failure, "previous_response_not_found", sqljson.Path("code")),
		sql.Not(sql.Exists(sql.Dialect(db).Select(prior.C(requestexecution.FieldID)).From(prior).
			Where(sql.ColumnsEQ(prior.C(requestexecution.FieldRequestID), previous.C(request.FieldID))))),
		sql.EQ(next.C(request.FieldStatus), request.StatusCompleted),
		sql.ColumnsEQ(previous.C(request.FieldModelID), next.C(request.FieldModelID)),
		sql.NEQ(previous.C(request.FieldClientSessionID), ""),
		sql.ColumnsEQ(previous.C(request.FieldClientSessionID), next.C(request.FieldClientSessionID)),
		recoveryThread(previous, next),
		sql.ColumnsGTE(end, previous.C(request.FieldCreatedAt)),
		withinRecoveryWindow(db, end, next.C(request.FieldCreatedAt)),
		sql.Not(sql.Exists(competing)),
		sql.Exists(result),
	)
}

// Resolve the same directed edges both before pagination and when walking
// backwards through the history of the visible rows.
func continuationLinks(db string, previous, next *sql.SelectTable, forward bool) (*sql.Predicate, *sql.Predicate) {
	current, neighbor := previous, next
	if !forward {
		current, neighbor = next, previous
	}
	link := func(status request.Status, match *sql.Predicate) *sql.Predicate {
		return sql.And(
			sql.EQ(previous.C(request.FieldStatus), status),
			sql.GT(previous.C(request.FieldTraceID), 0), sql.GT(previous.C(request.FieldAPIKeyID), 0),
			sql.EQ(previous.C(request.FieldSource), request.SourceAPI), sql.EQ(previous.C(request.FieldStream), true),
			sql.EQ(next.C(request.FieldSource), request.SourceAPI), sql.EQ(next.C(request.FieldStream), true),
			sql.EQ(neighbor.C(request.FieldID), adjacentContinuationRequest(db, current, forward, status == request.StatusCanceled)),
			match,
		)
	}
	return link(request.StatusCanceled, canceledContinuation(db, previous, next)),
		link(request.StatusFailed, fullInputRecovery(db, previous, next))
}

func excludeContinuedRequests(q *sql.Selector) {
	next := sql.Table(request.Table).As("continuation_next")
	next.SetDialect(q.Dialect())
	canceled, recovered := continuationLinks(q.Dialect(), q.Table(), next, true)
	// Keep the status check outside EXISTS too. Otherwise PostgreSQL can
	// probe both neighbors for every successful row in a status count.
	visible := func(status request.Status, link *sql.Predicate) *sql.Predicate {
		query := sql.Dialect(q.Dialect()).Select(next.C(request.FieldID)).From(next).Where(link)
		return sql.Or(sql.NEQ(q.C(request.FieldStatus), status), sql.Not(sql.Exists(query)))
	}
	q.Where(visible(request.StatusCanceled, canceled)).Where(visible(request.StatusFailed, recovered))
}

// Roots have already passed the caller's Ent authorization. Every recursive
// step stays within their project, API key and trace. The outer
// Ent query applies authorization again when returning originals or counts.
func requestContinuationChain(db string, ids []int) *sql.WithBuilder {
	root := sql.Table(request.Table).As("continuation_root")
	anchor := sql.Dialect(db).Select(sql.As(root.C(request.FieldID), "root_id"), sql.As(root.C(request.FieldID), "member_id")).
		From(root).Where(sql.InInts(root.C(request.FieldID), ids...))
	chain := sql.Table(continuationChainTable)
	next := sql.Table(request.Table).As("continuation_current")
	previous := sql.Table(request.Table).As("continuation_previous")
	step := sql.Dialect(db).Select(chain.C("root_id"), previous.C(request.FieldID)).From(chain).
		Join(next).On(chain.C("member_id"), next.C(request.FieldID)).Join(previous)
	canceled, recovered := continuationLinks(db, previous, next, false)
	// Only a completed root can follow a history miss. Seed that edge once
	// so the recursive lookup stays on the explicit-turn index for both roots
	// and recovered failures. No earlier member can itself be completed.
	recovery := sql.Dialect(db).Select(next.C(request.FieldID), previous.C(request.FieldID)).
		From(next).Join(previous).OnP(recovered).Where(sql.InInts(next.C(request.FieldID), ids...))
	step.OnP(canceled)
	w := sql.WithRecursive(continuationChainTable, "root_id", "member_id").As(anchor.UnionAll(recovery).UnionAll(step))
	w.SetDialect(db)
	return w
}

func queryRequestContinuationCounts(ctx context.Context, client *ent.Client, ids []int) (map[int]int, error) {
	counts := make(map[int]int, len(ids))
	for _, id := range ids {
		counts[id] = 0
	}
	if len(ids) == 0 {
		return counts, nil
	}
	var rows []struct {
		ID    int `json:"id"`
		Count int `json:"count"`
	}
	query := client.Request.Query().Where(request.IDIn(ids...)).Modify(func(q *sql.Selector) {
		chain := sql.Table(continuationChainTable)
		q.Prefix(requestContinuationChain(q.Dialect(), ids)).
			Join(chain).On(q.C(request.FieldID), chain.C("root_id")).
			Where(sql.ColumnsNEQ(chain.C("member_id"), chain.C("root_id"))).
			Select(q.C(request.FieldID), sql.As(sql.Count("*"), "count")).GroupBy(q.C(request.FieldID))
	})
	err := query.ReadWithoutJIT(ctx, func(ctx context.Context) error {
		return query.Scan(ctx, &rows)
	})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		counts[row.ID] = row.Count
	}
	return counts, nil
}

func requestContinuationHistoryQuery(client *ent.Client, id int) *ent.RequestQuery {
	return client.Request.Query().Where(func(q *sql.Selector) {
		chain := sql.Table(continuationChainTable)
		q.Prefix(requestContinuationChain(q.Dialect(), []int{id})).Where(sql.In(q.C(request.FieldID),
			sql.Dialect(q.Dialect()).Select(chain.C("member_id")).From(chain).
				Where(sql.ColumnsNEQ(chain.C("member_id"), chain.C("root_id")))))
	})
}

type requestContinuationCacheKey struct{}
type requestContinuationCache struct {
	sync.RWMutex

	counts map[int]int
}

func withRequestContinuationCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, requestContinuationCacheKey{}, &requestContinuationCache{counts: make(map[int]int)})
}

func cacheRequestContinuationCounts(ctx context.Context, client *ent.Client, query *ent.RequestQuery, records []*ent.Request) error {
	cache, ok := ctx.Value(requestContinuationCacheKey{}).(*requestContinuationCache)
	if !ok || len(records) == 0 {
		return nil
	}
	op := graphql.GetOperationContext(ctx)
	fields := graphql.CollectFieldsCtx(ctx, []string{"RequestConnection"})
	fields = requestLogFields(op, requestLogFields(op, fields, "edges"), "node")
	if !slices.ContainsFunc(fields, func(field graphql.CollectedField) bool { return field.Name == "continuationCount" }) {
		return nil
	}
	ids := make([]int, 0, len(records))
	canFilter := query.HasContinuationFields()
	for _, record := range records {
		// Both backward links require a streaming API retry with an explicit
		// turn. A history miss may lack a turn only on the previous request.
		if !canFilter || (record.ContinuationKey != "" && record.Stream && record.Source == request.SourceAPI && record.TraceID > 0 && record.APIKeyID > 0) {
			ids = append(ids, record.ID)
		}
	}
	counts, err := queryRequestContinuationCounts(ctx, client, ids)
	if err != nil {
		return err
	}
	cache.Lock()
	defer cache.Unlock()
	// Cache zeroes as well, or field resolvers would query skipped rows one by one.
	for _, record := range records {
		cache.counts[record.ID] = counts[record.ID]
	}
	return nil
}

func requestContinuationCount(ctx context.Context, client *ent.Client, id int) (int, error) {
	if cache, ok := ctx.Value(requestContinuationCacheKey{}).(*requestContinuationCache); ok {
		cache.RLock()
		count, found := cache.counts[id]
		cache.RUnlock()
		if found {
			return count, nil
		}
	}
	counts, err := queryRequestContinuationCounts(ctx, client, []int{id})
	return counts[id], err
}
