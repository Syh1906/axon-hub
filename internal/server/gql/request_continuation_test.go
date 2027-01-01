package gql

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/contrib/entgql"
	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/99designs/gqlgen/client"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
)

type continuationFixture struct {
	db      *ent.Client
	ctx     context.Context
	project *ent.Project
	traceID int
	at      time.Time
}

func newContinuationFixture(t *testing.T) *continuationFixture {
	db := enttest.NewEntClient(t, "sqlite3", fmt.Sprintf("file:continuation-%d?mode=memory&_fk=0", time.Now().UnixNano()))
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	ctx := authz.WithTestBypass(context.Background())
	project := db.Project.Create().SetName("continuation").SaveX(ctx)
	trace := db.Trace.Create().SetProjectID(project.ID).SetTraceID("session").SaveX(ctx)
	return &continuationFixture{
		db:      db,
		ctx:     ctx,
		project: project,
		traceID: trace.ID,
		at:      time.Date(2026, 11, 7, 23, 59, 40, 0, time.UTC),
	}
}

func (f *continuationFixture) add(at time.Time, status, identity string) *ent.Request {
	r := f.db.Request.Create().SetProjectID(f.project.ID).SetAPIKeyID(1).SetTraceID(f.traceID).
		SetModelID("model").SetSource("api").SetStream(true).SetStatus(request.Status(status)).
		SetContinuationKey(identity).SetRequestBody(objects.JSONRawMessage(`{}`)).SetCreatedAt(at).SaveX(f.ctx)
	f.db.RequestExecution.Create().SetProjectID(f.project.ID).SetRequestID(r.ID).SetChannelID(1).
		SetModelID("model").SetRequestBody(objects.JSONRawMessage(`{}`)).SetStatus(requestexecution.Status(status)).
		SetCreatedAt(at).SetMetricsLatencyMs(1000).SaveX(f.ctx)
	return r
}

func TestRequestLogOffsetBySessionCreationTime(t *testing.T) {
	f := newContinuationFixture(t)
	session := "session"
	add := func(at time.Time) *ent.Request {
		return f.db.Request.UpdateOne(f.add(at, "completed", "")).SetClientSessionID(session).SaveX(f.ctx)
	}
	last := add(f.at.Add(time.Minute))
	first := add(f.at)
	second := add(f.at)
	f.add(f.at, "completed", "unrelated")
	resolver := &queryResolver{&Resolver{client: f.db}}
	for offset, expected := range []*ent.Request{first, second, last} {
		page, err := resolver.RequestLogs(f.ctx, nil, lo.ToPtr(1), nil, nil,
			&ent.RequestOrder{Direction: entgql.OrderDirectionAsc, Field: ent.RequestOrderFieldCreatedAt},
			&ent.RequestWhereInput{ClientSessionID: &session}, &RequestLogFilterInput{Offset: &offset})
		require.NoError(t, err)
		require.Equal(t, 3, page.TotalCount)
		require.Len(t, page.Edges, 1)
		require.Equal(t, expected.ID, page.Edges[0].Node.ID)
	}
}

func TestRequestContinuationGroupsBeforePagination(t *testing.T) {
	f := newContinuationFixture(t)
	first := f.add(f.at, "canceled", "same-turn")
	second := f.add(f.at.Add(2*time.Second), "canceled", "same-turn")
	latest := f.add(f.at.Add(4*time.Second), "completed", "same-turn")
	standalone := f.add(f.at.Add(6*time.Second), "completed", "same-turn")
	resolver := &queryResolver{&Resolver{client: f.db}}
	filter := &RequestLogFilterInput{CollapseContinuations: lo.ToPtr(true)}
	page, err := resolver.RequestLogs(f.ctx, nil, lo.ToPtr(1), nil, nil,
		&ent.RequestOrder{Direction: entgql.OrderDirectionDesc, Field: ent.RequestOrderFieldCreatedAt}, nil, filter)
	require.NoError(t, err)
	require.Equal(t, 2, page.TotalCount)
	require.Equal(t, standalone.ID, page.Edges[0].Node.ID)
	next, err := resolver.RequestLogs(f.ctx, page.PageInfo.EndCursor, lo.ToPtr(1), nil, nil,
		&ent.RequestOrder{Direction: entgql.OrderDirectionDesc, Field: ent.RequestOrderFieldCreatedAt}, nil, filter)
	require.NoError(t, err)
	require.Equal(t, latest.ID, next.Edges[0].Node.ID)
	counts, err := queryRequestContinuationCounts(f.ctx, f.db, []int{latest.ID, standalone.ID})
	require.NoError(t, err)
	require.Equal(t, map[int]int{latest.ID: 2, standalone.ID: 0}, counts)
	history, err := requestContinuationHistoryQuery(f.db, latest.ID).Order(ent.Desc(request.FieldID)).All(f.ctx)
	require.NoError(t, err)
	require.Equal(t, []int{second.ID, first.ID}, []int{history[0].ID, history[1].ID})
	statuses, err := resolver.RequestLogStatusCounts(f.ctx, nil, filter)
	require.NoError(t, err)
	for _, status := range statuses {
		if status.Status == request.StatusCanceled {
			require.Zero(t, status.Count)
		}
		if status.Status == request.StatusCompleted {
			require.Equal(t, 2, status.Count)
		}
	}
	// Original requests remain independently readable and unmodified.
	require.Equal(t, request.StatusCanceled, f.db.Request.GetX(f.ctx, first.ID).Status)
}

func TestRequestContinuationRejectsAmbiguousRelations(t *testing.T) {
	for _, scenario := range []string{"missing-key", "other-turn", "other-project", "other-caller", "other-trace", "overlap", "late", "final-not-canceled", "failure", "missing-timing", "non-stream"} {
		t.Run(scenario, func(t *testing.T) {
			f := newContinuationFixture(t)
			previous := f.add(f.at, "canceled", "same-turn")
			at := f.at.Add(2 * time.Second)
			if scenario == "overlap" {
				at = f.at.Add(500 * time.Millisecond)
			}
			if scenario == "late" {
				at = f.at.Add(12 * time.Second)
			}
			next := f.add(at, "completed", "same-turn")
			switch scenario {
			case "missing-key":
				f.db.Request.UpdateOne(previous).ClearContinuationKey().SaveX(f.ctx)
			case "other-turn":
				f.db.Request.UpdateOne(next).SetContinuationKey("other").SaveX(f.ctx)
			case "other-project":
				// Immutable scope fields are set by the fixture through a new row.
				f.db.Request.DeleteOne(next).ExecX(f.ctx)
				f.project = f.db.Project.Create().SetName("other").SaveX(f.ctx)
				next = f.add(at, "completed", "same-turn")
			case "other-caller", "other-trace", "non-stream":
				f.db.Request.DeleteOne(next).ExecX(f.ctx)
				create := f.db.Request.Create().SetProjectID(f.project.ID).SetAPIKeyID(1).SetTraceID(f.traceID).
					SetModelID("model").SetSource("api").SetStream(true).SetStatus("completed").SetContinuationKey("same-turn").SetRequestBody(objects.JSONRawMessage(`{}`)).SetCreatedAt(at)
				if scenario == "other-caller" {
					create.SetAPIKeyID(2)
				}
				if scenario == "other-trace" {
					create.SetTraceID(f.traceID + 1)
				}
				if scenario == "non-stream" {
					create.SetStream(false)
				}
				next = create.SaveX(f.ctx)
			case "final-not-canceled":
				f.db.RequestExecution.Create().SetRequestID(previous.ID).SetProjectID(f.project.ID).SetChannelID(1).
					SetModelID("model").SetStatus("completed").SetRequestBody(objects.JSONRawMessage(`{}`)).SetCreatedAt(f.at).SetMetricsLatencyMs(1000).SaveX(f.ctx)
			case "failure":
				f.db.Request.UpdateOne(previous).SetFailure(&objects.RequestFailure{Code: "request_deadline_exceeded"}).SaveX(f.ctx)
			case "missing-timing":
				f.db.RequestExecution.Update().ClearMetricsLatencyMs().ExecX(f.ctx)
			}
			counts, err := queryRequestContinuationCounts(f.ctx, f.db, []int{next.ID})
			require.NoError(t, err)
			require.Zero(t, counts[next.ID])
			rows, err := f.db.Request.Query().Where(excludeContinuedRequests).All(f.ctx)
			require.NoError(t, err)
			require.Len(t, rows, 2)
		})
	}
}

func (f *continuationFixture) responsesRequest(at time.Time) *ent.RequestCreate {
	return f.db.Request.Create().SetProjectID(f.project.ID).SetAPIKeyID(1).SetTraceID(f.traceID).
		SetClientSessionID("session").SetRoutingThreadID(0).SetRequestHeaders(objects.JSONRawMessage(`{"Thread-Id":["thread"]}`)).
		SetFormat(string(llm.APIFormatOpenAIResponseWebSocket)).SetStream(true).SetModelID("model").
		SetRequestBody(objects.JSONRawMessage(`{}`)).SetCreatedAt(at).SetUpdatedAt(at.Add(15 * time.Millisecond))
}

func (f *continuationFixture) historyMiss() *ent.RequestCreate {
	return f.responsesRequest(f.at).SetStatus(request.StatusFailed).SetBillingDispatched(false).
		SetFailure(&objects.RequestFailure{Stage: "continuation", Type: "invalid_request_error", Code: "previous_response_not_found"})
}

func (f *continuationFixture) fullInput(at time.Time) *ent.RequestCreate {
	return f.responsesRequest(at).SetStatus(request.StatusCompleted).SetChannelID(1).SetContinuationKey("turn").
		SetBillingDispatched(true).SetUpdatedAt(at.Add(11 * time.Second))
}

func (f *continuationFixture) recordInput(r *ent.Request, mode string) *ent.RequestExecution {
	return f.db.RequestExecution.Create().SetProjectID(r.ProjectID).SetRequestID(r.ID).SetChannelID(1).
		SetModelID(r.ModelID).SetRequestBody(objects.JSONRawMessage(`{}`)).SetStatus(requestexecution.StatusCompleted).
		SetSelection(&objects.RequestExecutionSelection{
			Dispatch: objects.RequestExecutionDispatchStarted,
			Transfer: &objects.ResponsesTransfer{ClientMode: mode, UpstreamMode: "full"},
		}).SetBillingDispatched(true).SetCreatedAt(r.CreatedAt).SaveX(f.ctx)
}

func TestRequestContinuationFullInputRecovery(t *testing.T) {
	f := newContinuationFixture(t)
	// A reused WebSocket can carry prewarm headers with no turn ID.
	first := f.historyMiss().SaveX(f.ctx)
	next := f.fullInput(f.at.Add(2084 * time.Millisecond)).SaveX(f.ctx)
	f.recordInput(next, "full")
	resolver := &queryResolver{&Resolver{client: f.db}}
	filter := &RequestLogFilterInput{CollapseContinuations: lo.ToPtr(true)}
	page, err := resolver.RequestLogs(f.ctx, nil, lo.ToPtr(1), nil, nil, nil, nil, filter)
	require.NoError(t, err)
	require.Equal(t, 1, page.TotalCount)
	require.Equal(t, next.ID, page.Edges[0].Node.ID)
	statuses, err := resolver.RequestLogStatusCounts(f.ctx, nil, filter)
	require.NoError(t, err)
	for _, status := range statuses {
		require.Equal(t, lo.Ternary(status.Status == request.StatusCompleted, 1, 0), status.Count)
	}
	counts, err := queryRequestContinuationCounts(f.ctx, f.db, []int{first.ID, next.ID})
	require.NoError(t, err)
	require.Equal(t, map[int]int{first.ID: 0, next.ID: 1}, counts)
	history, err := resolver.RequestContinuations(f.ctx, objects.GUID{Type: ent.TypeRequest, ID: next.ID}, lo.ToPtr(1), nil)
	require.NoError(t, err)
	require.Len(t, history.Edges, 1)
	original := history.Edges[0].Node
	require.Equal(t, first.ID, original.ID)
	require.Equal(t, request.StatusFailed, original.Status)
	require.Equal(t, first.Failure, original.Failure)
	require.Zero(t, original.QueryExecutions().CountX(f.ctx))
	failed, err := resolver.RequestLogs(f.ctx, nil, lo.ToPtr(1), nil, nil, nil,
		&ent.RequestWhereInput{StatusIn: []request.Status{request.StatusFailed}}, filter)
	require.NoError(t, err)
	require.Empty(t, failed.Edges)
	raw, err := resolver.RequestLogs(f.ctx, nil, lo.ToPtr(2), nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 2, raw.TotalCount)
}

func TestRequestContinuationCancellationThenHistoryMiss(t *testing.T) {
	f := newContinuationFixture(t)
	canceled := f.add(f.at.Add(-2*time.Second), "canceled", "turn")
	f.db.Request.UpdateOne(canceled).SetUpdatedAt(f.at.Add(-time.Second)).ExecX(f.ctx)
	miss := f.historyMiss().SetContinuationKey("turn").SaveX(f.ctx)
	retry := f.fullInput(f.at.Add(time.Second)).SaveX(f.ctx)
	f.recordInput(retry, "full")

	require.Equal(t, []int{retry.ID}, f.db.Request.Query().Where(excludeContinuedRequests).IDsX(f.ctx))
	counts, err := queryRequestContinuationCounts(f.ctx, f.db, []int{retry.ID})
	require.NoError(t, err)
	require.Equal(t, 2, counts[retry.ID])
	history := requestContinuationHistoryQuery(f.db, retry.ID).Order(ent.Desc(request.FieldID)).IDsX(f.ctx)
	require.Equal(t, []int{miss.ID, canceled.ID}, history)
}

func TestRequestContinuationFullInputBoundaries(t *testing.T) {
	for _, scenario := range []string{
		"ten-seconds", "same-turn", "routed-thread", "different-turn", "missing-thread", "other-thread", "other-routing-thread",
		"no-turns", "blank-turns", "missing-retry-turn", "same-turn-first-header", "same-turn-second-header", "same-turn-conflict",
		"sub-ms-overlap", "sub-ms-late", "exact-midnight-boundary",
		"other-session", "other-model", "other-trace", "other-caller", "other-project", "overlap", "late", "intervening",
		"other-transport", "non-stream", "playground", "simultaneous",
		"unknown-dispatch", "dispatched", "previous-attempt", "upstream-rejection", "other-code", "other-type",
		"delta", "no-attempt", "failed-retry", "loser-full", "parallel-full", "already-running",
	} {
		t.Run(scenario, func(t *testing.T) {
			f := newContinuationFixture(t)
			at := f.at.Add(2 * time.Second)
			miss, retry := f.historyMiss(), f.fullInput(at)
			mode := "full"
			want := 0
			switch scenario {
			case "ten-seconds":
				retry = f.fullInput(f.at.Add(10015 * time.Millisecond))
				want = 1
			case "same-turn":
				miss.SetContinuationKey("turn").SetRequestHeaders(objects.JSONRawMessage(`{}`))
				retry.SetRequestHeaders(objects.JSONRawMessage(`{}`))
				want = 1
			case "routed-thread":
				miss.SetRoutingThreadID(1).SetRequestHeaders(objects.JSONRawMessage(`{}`))
				retry.SetRoutingThreadID(1).SetRequestHeaders(objects.JSONRawMessage(`{}`))
				want = 1
			case "no-turns":
				retry.Mutation().ResetContinuationKey()
			case "blank-turns":
				miss.SetContinuationKey("")
				retry.SetContinuationKey("")
			case "missing-retry-turn":
				miss.SetContinuationKey("turn")
				retry.Mutation().ResetContinuationKey()
			case "same-turn-first-header":
				miss.SetContinuationKey("turn")
				retry.SetRequestHeaders(objects.JSONRawMessage(`{}`))
				want = 1
			case "same-turn-second-header":
				miss.SetContinuationKey("turn").SetRequestHeaders(objects.JSONRawMessage(`{}`))
				want = 1
			case "same-turn-conflict":
				miss.SetContinuationKey("turn")
				retry.SetRequestHeaders(objects.JSONRawMessage(`{"Thread-Id":["other"]}`))
			case "different-turn":
				miss.SetContinuationKey("other")
			case "missing-thread":
				miss.SetRequestHeaders(objects.JSONRawMessage(`{}`))
			case "other-thread":
				retry.SetRequestHeaders(objects.JSONRawMessage(`{"Thread-Id":["other"]}`))
			case "other-routing-thread":
				retry.SetRoutingThreadID(2)
			case "other-session":
				retry.SetClientSessionID("other")
			case "other-model":
				retry.SetModelID("other")
			case "other-trace":
				retry.SetTraceID(f.traceID + 1)
			case "other-caller":
				retry.SetAPIKeyID(2)
			case "other-project":
				retry.SetProjectID(f.db.Project.Create().SetName("other").SaveX(f.ctx).ID)
			case "other-transport":
				retry.SetFormat(string(llm.APIFormatOpenAIResponse))
			case "non-stream":
				retry.SetStream(false)
			case "playground":
				miss.SetSource(request.SourcePlayground)
			case "simultaneous":
				miss.SetUpdatedAt(f.at)
				retry = f.fullInput(f.at)
			case "overlap":
				miss.SetUpdatedAt(at.Add(time.Millisecond))
			case "sub-ms-overlap":
				miss.SetUpdatedAt(at.Add(400 * time.Microsecond))
				retry = f.fullInput(at.Add(100 * time.Microsecond))
			case "sub-ms-late", "exact-midnight-boundary":
				end := f.at.Add(19*time.Second + 100*time.Microsecond)
				miss.SetUpdatedAt(end)
				start := end.Add(10 * time.Second)
				if scenario == "sub-ms-late" {
					start = start.Add(300 * time.Microsecond)
				} else {
					want = 1
				}
				retry = f.fullInput(start)
			case "late":
				retry = f.fullInput(f.at.Add(10016 * time.Millisecond))
			case "intervening":
				f.add(f.at.Add(time.Second), "completed", "other-turn")
			case "already-running":
				f.responsesRequest(f.at.Add(-time.Second)).SetStatus(request.StatusProcessing).SaveX(f.ctx)
			case "unknown-dispatch":
				miss.Mutation().ResetBillingDispatched()
			case "dispatched":
				miss.SetBillingDispatched(true)
			case "upstream-rejection":
				miss.SetFailure(&objects.RequestFailure{Stage: "execution", Type: "invalid_request_error", Code: "previous_response_not_found"})
			case "other-code":
				miss.SetFailure(&objects.RequestFailure{Stage: "continuation", Type: "invalid_request_error", Code: "continuation_origin_persistence_failed"})
			case "other-type":
				miss.SetFailure(&objects.RequestFailure{Stage: "continuation", Type: "upstream_response_error", Code: "previous_response_not_found"})
			case "delta", "loser-full":
				mode = "delta"
			case "failed-retry":
				retry.SetStatus(request.StatusFailed)
			}
			first := miss.SaveX(f.ctx)
			next := retry.SaveX(f.ctx)
			if scenario == "previous-attempt" {
				f.recordInput(first, "delta")
			}
			if scenario != "no-attempt" {
				winner := f.recordInput(next, mode)
				if scenario == "loser-full" {
					f.recordInput(next, "full")
					f.db.Request.UpdateOne(next).SetResultExecutionID(winner.ID).ExecX(f.ctx)
				}
			}
			if scenario == "parallel-full" {
				f.recordInput(f.fullInput(at.Add(time.Millisecond)).SaveX(f.ctx), "full")
			}
			counts, err := queryRequestContinuationCounts(f.ctx, f.db, []int{next.ID})
			require.NoError(t, err)
			require.Equal(t, want, counts[next.ID])
			require.Equal(t, want, f.db.Request.Query().CountX(f.ctx)-f.db.Request.Query().Where(excludeContinuedRequests).CountX(f.ctx))
		})
	}
}

func TestRequestContinuationGraphQLPreservesHistoryAccess(t *testing.T) {
	f := newContinuationFixture(t)
	previous := f.add(f.at, "canceled", "same-turn")
	latest := f.add(f.at.Add(2*time.Second), "failed", "same-turn")
	ctx := contexts.WithUser(f.ctx, &ent.User{ID: 1, IsOwner: true})
	h := NewGraphqlHandlers(Dependencies{Ent: f.db, SystemService: biz.NewSystemService(biz.SystemServiceParams{Ent: f.db})})
	c := client.New(h.Graphql, func(r *client.Request) { r.HTTP = r.HTTP.WithContext(ctx) })
	var result struct {
		RequestContinuations struct {
			Edges []struct {
				Node struct {
					ID     string
					Status string
				}
			}
		}
	}
	err := c.Post(`query($id:ID!) { requestContinuations(requestID:$id,first:20) { edges { node { id status } } } }`, &result,
		client.Var("id", fmt.Sprintf("gid://axonhub/Request/%d", latest.ID)))
	require.NoError(t, err)
	require.Len(t, result.RequestContinuations.Edges, 1)
	require.Equal(t, fmt.Sprintf("gid://axonhub/Request/%d", previous.ID), result.RequestContinuations.Edges[0].Node.ID)
	require.Equal(t, "canceled", result.RequestContinuations.Edges[0].Node.Status)
}

func TestRequestContinuationCrossDayFiltersAndHistoryPermissions(t *testing.T) {
	f := newContinuationFixture(t)
	f.at = time.Date(2026, 11, 7, 23, 59, 59, 123000000, time.UTC)
	previous := f.add(f.at, "canceled", "same-turn")
	latest := f.add(f.at.Add(2*time.Second), "failed", "same-turn")
	resolver := &queryResolver{&Resolver{client: f.db}}
	filter := &RequestLogFilterInput{CollapseContinuations: lo.ToPtr(true)}
	midnight := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	priorDay, err := resolver.RequestLogs(f.ctx, nil, lo.ToPtr(20), nil, nil, nil,
		&ent.RequestWhereInput{CreatedAtLT: &midnight}, filter)
	require.NoError(t, err)
	require.Empty(t, priorDay.Edges, "a chain belongs to the representative's date")
	filtered, err := resolver.RequestLogs(f.ctx, nil, lo.ToPtr(20), nil, nil, nil,
		&ent.RequestWhereInput{StatusIn: []request.Status{request.StatusFailed}, CreatedAtGTE: &midnight}, filter)
	require.NoError(t, err)
	require.Len(t, filtered.Edges, 1)
	require.Equal(t, latest.ID, filtered.Edges[0].Node.ID)

	viewer := &ent.User{ID: 1, Edges: ent.UserEdges{ProjectUsers: []*ent.UserProject{{ProjectID: f.project.ID, Scopes: []string{"read_requests"}}}}}
	ctx := contexts.WithProjectID(contexts.WithUser(context.Background(), viewer), f.project.ID)
	ctx, err = authz.WithPrincipal(ctx, authz.Principal{Type: authz.PrincipalTypeUser, UserID: &viewer.ID})
	require.NoError(t, err)
	history, err := resolver.RequestContinuations(ctx, objects.GUID{Type: ent.TypeRequest, ID: latest.ID}, lo.ToPtr(1), nil)
	require.NoError(t, err)
	require.Equal(t, previous.ID, history.Edges[0].Node.ID)
	original, err := f.db.Request.Get(ctx, previous.ID)
	require.NoError(t, err)
	require.Equal(t, request.StatusCanceled, original.Status)
	f.project = f.db.Project.Create().SetName("other-project").SaveX(f.ctx)
	other := f.add(f.at, "completed", "same-turn")
	_, err = resolver.RequestContinuations(ctx, objects.GUID{Type: ent.TypeRequest, ID: other.ID}, lo.ToPtr(20), nil)
	require.Error(t, err, "unauthorized representatives must not expose their history")
}

func TestRequestContinuationGraphQLCountsAreBatched(t *testing.T) {
	f := newContinuationFixture(t)
	f.add(f.at, "canceled", "same-turn")
	f.add(f.at.Add(2*time.Second), "completed", "same-turn")
	for i := range 24 {
		f.add(f.at.Add(time.Duration(i+4)*time.Second), "completed", fmt.Sprintf("turn-%d", i))
	}
	var queries atomic.Int32
	db := ent.NewClient(ent.Driver(f.db.Driver()), ent.Debug(), ent.Log(func(args ...any) {
		if strings.Contains(fmt.Sprint(args...), "WITH RECURSIVE") {
			queries.Add(1)
		}
	}))
	ctx := contexts.WithUser(f.ctx, &ent.User{ID: 1, IsOwner: true})
	h := NewGraphqlHandlers(Dependencies{Ent: db, SystemService: biz.NewSystemService(biz.SystemServiceParams{Ent: db})})
	c := client.New(h.Graphql, func(r *client.Request) { r.HTTP = r.HTTP.WithContext(ctx) })
	var result struct {
		RequestLogs struct {
			Edges []struct {
				Node struct {
					ID    string
					Count int
				}
			}
		}
	}
	err := c.Post(`{ requestLogs(first:50,filter:{collapseContinuations:true}) { edges { node { id count:continuationCount } } } }`, &result)
	require.NoError(t, err)
	require.Len(t, result.RequestLogs.Edges, 25)
	total := 0
	for _, edge := range result.RequestLogs.Edges {
		total += edge.Node.Count
	}
	require.Equal(t, 1, total)
	require.EqualValues(t, 1, queries.Load(), "one count query per page, including aliased fields")
	queries.Store(0)
	err = c.Post(`{ requestLogs(first:50) { edges { node { id } } } }`, &result)
	require.NoError(t, err)
	require.Zero(t, queries.Load(), "no continuation query when the field is not selected")

	f.add(f.at.Add(time.Minute), "completed", "")
	err = c.Post(`{ requestLogs(first:1,orderBy:{field:CREATED_AT,direction:DESC},filter:{collapseContinuations:true}) { edges { node { id count:continuationCount } } } }`, &result)
	require.NoError(t, err)
	require.Len(t, result.RequestLogs.Edges, 1)
	require.Zero(t, result.RequestLogs.Edges[0].Node.Count)
	require.Zero(t, queries.Load(), "a page without a turn cannot have predecessors, including resolver fallbacks")

	var aliased struct {
		RequestLogs struct {
			Edges []struct {
				Node struct {
					ID     string
					Status string
					Source string
				}
			}
			Other []struct{ Node struct{ Count int } }
		}
	}
	err = c.Post(`{ requestLogs(first:50,filter:{collapseContinuations:true}) {
		edges { node { id status source } }
		other:edges { node { count:continuationCount } }
	} }`, &aliased)
	require.NoError(t, err)
	total = 0
	for _, edge := range aliased.RequestLogs.Other {
		total += edge.Node.Count
	}
	require.Equal(t, 1, total, "a partial node projection must not hide a continuation requested via another alias")
}

func TestRequestContinuationDialectQueries(t *testing.T) {
	for _, db := range []string{dialect.Postgres, dialect.MySQL, dialect.SQLite} {
		t.Run(db, func(t *testing.T) {
			q := sql.Dialect(db).Select().From(sql.Table(request.Table))
			excludeContinuedRequests(q)
			query, args := q.Query()
			require.NotEmpty(t, args)
			chain, _ := requestContinuationChain(db, []int{1, 2}).Query()
			for _, statement := range []string{query, chain} {
				switch db {
				case dialect.Postgres:
					require.Contains(t, statement, "EXTRACT(EPOCH FROM")
					require.NotContains(t, statement, "`")
					require.NotContains(t, statement, "?", "PostgreSQL requires numbered placeholders, including expression arguments")
				case dialect.MySQL:
					require.Contains(t, statement, "TIMESTAMPDIFF(MICROSECOND")
				case dialect.SQLite:
					require.Contains(t, statement, "julianday(substr(")
				}
			}
		})
	}
}

func TestRequestContinuationLookupUsesTurnIndex(t *testing.T) {
	f := newContinuationFixture(t)
	first := f.add(f.at, "canceled", "same-turn")
	f.add(f.at.Add(2*time.Second), "completed", "same-turn")
	q := sql.Dialect(dialect.SQLite).Select().From(sql.Table(request.Table)).Where(sql.EQ(request.FieldID, first.ID))
	excludeContinuedRequests(q)
	query, args := q.Query()
	var rows sql.Rows
	require.NoError(t, f.db.Driver().Query(f.ctx, "EXPLAIN QUERY PLAN "+query, args, &rows))
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	require.Contains(t, strings.Join(plan, "\n"), "requests_by_trace_continuation_created_at")
	t.Log(strings.Join(plan, "\n"))
}
