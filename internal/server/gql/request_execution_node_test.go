package gql

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestRequestExecutionNodeAccess(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	seed := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	db.DataStorage.Create().SetName("primary").SetDescription("test database").SetPrimary(true).SetType("database").
		SetSettings(&objects.DataStorageSettings{}).SetStatus("active").SaveX(seed)
	cache := xcache.Config{Mode: xcache.ModeMemory}
	storage := biz.NewDataStorageService(biz.DataStorageServiceParams{Client: db, CacheConfig: cache})
	service := biz.NewRequestService(db, cache, nil, nil, storage, nil, nil)
	handler := NewGraphqlHandlers(Dependencies{Ent: db, RequestService: service}).Graphql

	type record struct {
		projectID   int
		requestID   string
		executionID string
		label       string
	}
	add := func(label string) record {
		project := db.Project.Create().SetName(label).SaveX(seed)
		request := db.Request.Create().SetProjectID(project.ID).SetModelID(label).SetStatus("completed").
			SetRequestBody([]byte("{}")).SaveX(seed)
		value := func(part string) objects.JSONRawMessage {
			return objects.JSONRawMessage(fmt.Sprintf(`{"value":%q}`, label+part))
		}
		attempt := db.RequestExecution.Create().SetProjectID(project.ID).SetRequestID(request.ID).
			SetModelID(label).SetStatus("completed").SetStream(true).SetRequestBody(value("-input")).
			SetResponseBody(value("-output")).SetResponseChunks([]objects.JSONRawMessage{value("-chunk")}).SaveX(seed)
		return record{
			projectID:   project.ID,
			requestID:   fmt.Sprintf("gid://axonhub/Request/%d", request.ID),
			executionID: fmt.Sprintf("gid://axonhub/RequestExecution/%d", attempt.ID),
			label:       label,
		}
	}
	own, outside := add("current-model"), add("outside-model")
	userCtx := func(permissions ...string) context.Context {
		user := &ent.User{ID: 1}
		user.Edges.ProjectUsers = []*ent.UserProject{{ProjectID: own.projectID, Scopes: permissions}}
		ctx := contexts.WithUser(authz.NewUserContext(t.Context(), user.ID), user)
		return contexts.WithProjectID(ctx, own.projectID)
	}
	keyCtx := func(kind apikey.Type, permissions ...string) context.Context {
		key := &ent.APIKey{ID: 1, ProjectID: own.projectID, Type: kind, Scopes: permissions}
		ctx := contexts.WithAPIKey(authz.NewAPIKeyContext(t.Context(), key.ID, key.ProjectID), key)
		return contexts.WithProjectID(ctx, own.projectID)
	}
	const fields = "id modelID status stream requestBody responseBody responseChunks"
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		allowed bool
	}{
		{"project reader", userCtx("read_requests"), true},
		{"missing user scope", userCtx("read_users"), false},
		{"read-only service account", keyCtx(apikey.TypeServiceAccount, "read_requests"), true},
		{"missing service account scope", keyCtx(apikey.TypeServiceAccount, "read_channels"), false},
		{"personal credential", keyCtx(apikey.TypePersonal, "read_requests"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := func(id, selection string) gjson.Result {
				t.Helper()
				operation := fmt.Sprintf("{ node(id:%q) { %s } }", id, selection)
				body, err := json.Marshal(map[string]string{"query": operation})
				require.NoError(t, err)
				ctx := ent.NewContext(contexts.ForkRequest(tc.ctx), db)
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/admin/graphql", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				return gjson.Parse(rec.Body.String())
			}
			for _, row := range []record{own, outside} {
				detail := query(row.requestID, "... on Request { id modelID }")
				list := query(row.requestID, "... on Request { executions(first: 5) { totalCount edges { node { "+fields+" } } } }")
				execution := query(row.executionID, "... on RequestExecution { "+fields+" }")
				results := []gjson.Result{detail, list, execution}
				if !tc.allowed || row != own {
					for _, result := range results {
						require.True(t, result.Get("errors").Exists(), result.Raw)
						if !tc.allowed {
							require.Equal(t, "FORBIDDEN", result.Get("errors.0.extensions.code").String(), result.Raw)
						}
						require.Equal(t, gjson.Null, result.Get("data.node").Type, result.Raw)
						require.NotContains(t, result.Raw, row.label)
					}
					continue
				}
				for _, result := range results {
					require.False(t, result.Get("errors").Exists(), result.Raw)
				}
				require.Equal(t, row.requestID, detail.Get("data.node.id").String())
				require.EqualValues(t, 1, list.Get("data.node.executions.totalCount").Int())
				for _, node := range []gjson.Result{list.Get("data.node.executions.edges.0.node"), execution.Get("data.node")} {
					require.Equal(t, row.executionID, node.Get("id").String())
					require.Equal(t, row.label, node.Get("modelID").String())
					require.Equal(t, row.label+"-input", node.Get("requestBody.value").String())
					require.Equal(t, row.label+"-output", node.Get("responseBody.value").String())
					require.Equal(t, row.label+"-chunk", node.Get("responseChunks.0.value").String())
				}
			}
		})
	}
}
