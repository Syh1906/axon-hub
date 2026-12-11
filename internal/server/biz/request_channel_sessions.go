package biz

import (
	"context"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/llm"
)

// Gemini requests without a trace can only identify a previous channel from
// the history match recorded when the gateway routed that specific turn.
func channelSessionForRequest(current *sql.SelectTable, selection string, traced sql.Querier) sql.Querier {
	return sql.ExprFunc(func(b *sql.Builder) {
		b.WriteString("CASE WHEN ").Join(sql.And(
			sql.EQ(current.C(request.FieldFormat), string(llm.APIFormatGeminiContents)),
			sql.Or(sql.IsNull(current.C(request.FieldTraceID)), sql.EQ(current.C(request.FieldTraceID), 0)),
			sql.Or(sql.IsNull(current.C(request.FieldRoutingThreadID)), sql.EQ(current.C(request.FieldRoutingThreadID), 0)),
		)).WriteString(" THEN COALESCE(").
			Join(sqljson.ValuePath(selection, sqljson.Path("gemini_history_state"), sqljson.Unquote(true))).
			WriteString(", 'unidentified') ELSE ").Join(traced).WriteString(" END")
	})
}

// Each finished request contributes its last dispatched attempt, even if it failed.
func RequestChannelSessions(ctx context.Context, client *ent.Client, ids []int) map[int]string {
	states := make(map[int]string, len(ids))
	if len(ids) == 0 {
		return states
	}
	var rows []struct {
		ID    int    `json:"id"`
		State string `json:"session_state"`
	}
	err := client.RequestExecution.Query().Where(requestexecution.IDIn(ids...)).Modify(func(q *sql.Selector) {
		requestSessionHistoryQuery(q, ids)
	}).Scan(ctx, &rows)
	for _, id := range ids {
		states[id] = ""
	}
	if err != nil {
		log.Warn(ctx, "Failed to read request channel session history", log.Cause(err))
		return states
	}
	for _, row := range rows {
		states[row.ID] = row.State
	}
	return states
}

// 上一次采用的渠道相同就足以判定复用。只有切换渠道时才需要查更早的使用记录。
func requestChannelSessionState(previous, channel string, usedBefore sql.Querier) sql.Querier {
	return sql.ExprFunc(func(b *sql.Builder) {
		b.WriteString("CASE WHEN ").Ident(previous).WriteOp(sql.OpEQ).Ident(channel).WriteString(" THEN 'reused' WHEN ").
			Join(usedBefore).WriteString(" THEN 'returned' ELSE 'new' END")
	})
}
