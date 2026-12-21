package gql

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
)

type controlTestRun struct{ stopped atomic.Bool }

func (run *controlTestRun) CanInterrupt() bool { return !run.stopped.Load() }
func (run *controlTestRun) Interrupt() bool    { return run.stopped.CompareAndSwap(false, true) }
func (run *controlTestRun) LiveStreamTiming() *objects.RequestStreamTiming {
	return &objects.RequestStreamTiming{FirstEvent: "axonhub.reasoning.started", FirstEventMs: new(int64(2100)), Attempts: 1}
}

func TestRequestControlsProjectPermissions(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:request_controls_graphql?mode=memory&_fk=0")
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	setup := authz.WithTestBypass(t.Context())
	project := db.Project.Create().SetName("project").SaveX(setup)
	other := db.Project.Create().SetName("other").SaveX(setup)
	tr := db.Trace.Create().SetProjectID(project.ID).SetTraceID("conversation").SaveX(setup)
	row := db.Request.Create().SetProjectID(project.ID).SetTraceID(tr.ID).SetRoutingThreadID(0).SetModelID("model").
		SetStatus("processing").SetStream(true).SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(setup)
	service := biz.NewRequestService(db, xcache.Config{Mode: xcache.ModeMemory}, nil, nil, nil, nil, nil)
	run := &controlTestRun{}
	defer service.TrackActiveRequest(row.ID, run)()
	service.UpdateSessionOwner(setup, 0, tr.ID, func(biz.SessionOwner, bool) (biz.SessionOwner, bool) {
		return biz.SessionOwner{ChannelID: 1}, true
	})
	server := handler.NewDefaultServer(NewExecutableSchema(Config{Resolvers: &Resolver{client: db, requestService: service}}))
	query := func(ctx context.Context, operation string) map[string]any {
		t.Helper()
		body, err := json.Marshal(map[string]string{"query": operation})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(body)).
			WithContext(ent.NewContext(withRequestControlCache(ctx), db))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, req)
		var result map[string]any
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		return result
	}
	viewer := &ent.User{ID: 3, Scopes: []string{"read_requests"}}
	ctx, err := authz.WithPrincipal(contexts.WithUser(t.Context(), viewer), authz.Principal{Type: authz.PrincipalTypeUser, UserID: &viewer.ID})
	require.NoError(t, err)
	writer := contexts.WithProjectID(contexts.ForkRequest(ctx), project.ID)
	live := "{ requestLogs(first:1) { edges { node { stream status streamTiming { firstEvent firstEventMs contentWriteMs } } } } }"
	preview := query(writer, live)
	require.NotContains(t, preview, "errors")
	require.Equal(t, map[string]any{"data": map[string]any{"requestLogs": map[string]any{"edges": []any{map[string]any{
		"node": map[string]any{"stream": true, "status": "processing", "streamTiming": map[string]any{
			"firstEvent": "axonhub.reasoning.started", "firstEventMs": float64(2100), "contentWriteMs": nil,
		}},
	}}}}}, preview)
	require.Nil(t, db.Request.GetX(setup, row.ID).StreamTiming)
	target := fmt.Sprintf(`"gid://axonhub/Request/%d"`, row.ID)
	interrupt := "mutation { interruptRequest(requestID:" + target + ") }"
	terminate := "mutation { terminateRequestSession(requestID:" + target + ", bindingVersion:\"\") }"
	list := "{ requestLogs(first:1) { edges { node { controls { canInterrupt sessionID bindingVersion } } } } }"
	detail := "{ node(id:" + target + ") { ... on Request { controls { canInterrupt sessionID bindingVersion } } } }"
	require.Equal(t, map[string]any{"data": map[string]any{"node": map[string]any{"controls": nil}}}, query(writer, detail))
	for _, action := range []string{interrupt, terminate} {
		require.Contains(t, query(writer, action), "errors")
	}
	viewer.Scopes = append(viewer.Scopes, "write_requests")
	for _, action := range []string{interrupt, terminate} {
		require.Contains(t, query(contexts.WithProjectID(contexts.ForkRequest(ctx), other.ID), action), "errors")
		require.Contains(t, query(ctx, action), "errors")
	}
	control := map[string]any{"controls": map[string]any{"canInterrupt": true, "sessionID": "conversation", "bindingVersion": ""}}
	require.Equal(t, map[string]any{"data": map[string]any{"node": control}}, query(writer, detail))
	require.Equal(t, map[string]any{"data": map[string]any{"requestLogs": map[string]any{"edges": []any{map[string]any{"node": control}}}}}, query(writer, list))
	viewer.Scopes = []string{"read_requests"}
	viewer.Edges.ProjectUsers = []*ent.UserProject{{ProjectID: project.ID, Scopes: []string{"read_requests", "write_requests"}}}
	require.Equal(t, map[string]any{"data": map[string]any{"node": control}}, query(ctx, detail))
	require.Equal(t, map[string]any{"data": map[string]any{"requestLogs": map[string]any{"edges": []any{map[string]any{"node": control}}}}}, query(ctx, list))
	require.Equal(t, map[string]any{"data": map[string]any{"terminateRequestSession": true}}, query(writer, terminate))
	require.True(t, run.CanInterrupt())
	require.Equal(t, map[string]any{"data": map[string]any{"interruptRequest": true}}, query(writer, interrupt))
	require.Equal(t, map[string]any{"data": map[string]any{"interruptRequest": false}}, query(writer, interrupt))
}
