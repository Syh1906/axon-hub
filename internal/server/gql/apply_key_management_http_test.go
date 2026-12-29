package gql

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/apikeygroup"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestApplyKeyManagementHTTP_RowIsolationAndMixedMutationRejection(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:applykeymgmthttp?mode=memory&_fk=0")
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	projectSvc := &biz.ProjectService{
		ProjectCache: xcache.NewFromConfig[xcache.Entry[ent.Project]](xcache.Config{Mode: xcache.ModeMemory}),
	}
	sysSvc := biz.NewSystemService(biz.SystemServiceParams{Ent: db})
	apiKeySvc := biz.NewAPIKeyService(biz.APIKeyServiceParams{
		CacheConfig:    xcache.Config{Mode: xcache.ModeMemory},
		Ent:            db,
		ProjectService: projectSvc,
		SystemService:  sysSvc,
		KeyPrefix:      "ah",
	})
	t.Cleanup(apiKeySvc.Stop)

	srv := handler.New(NewExecutableSchema(Config{Resolvers: &Resolver{
		client:        db,
		apiKeyService: apiKeySvc,
	}}))
	srv.AddTransport(transport.POST{})
	srv.Use(newTransactioner(db))
	srv.Use(&loggingTracer{})
	srv.SetErrorPresenter(presentGraphqlError)

	baseCtx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	owner := db.User.Create().SetEmail("http-mgmt@example.test").SetPassword("fixture").SetIsOwner(true).SaveX(baseCtx)
	proj := db.Project.Create().SetName("http-mgmt-project").SaveX(baseCtx)
	reqCtx := contexts.WithProjectID(contexts.WithUser(baseCtx, owner), proj.ID)

	// 1. Real HTTP applyKeyManagement: Row 1 creates group + key; Row 2 writes group + first key
	// then fails on second key's budget revision conflict -> Row 1 commits, Row 2 rolls back cleanly.
	applyBody := `{
		"query": "mutation Apply($op: String!, $rows: [KeyManagementRow!]!) { applyKeyManagement(operationID: $op, rows: $rows) { rowID success error groupID keyIDs } }",
		"variables": {
			"op": "http-op-1",
			"rows": [
				{
					"rowID": "ok-row",
					"action": "createGroup",
					"name": "HTTP Group OK",
					"keys": [{"name": "ok-key-1"}]
				},
				{
					"rowID": "bad-row",
					"action": "createGroup",
					"name": "HTTP Group Rollback",
					"keys": [
						{"name": "rollback-key-1"},
						{"name": "rollback-key-2", "budget": {"revision": 999, "rules": [{"period": "daily", "mode": "fixed", "limit": "5", "minute": 0}]}}
					]
				}
			]
		}
	}`
	req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/admin/graphql", strings.NewReader(applyBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var applyResp struct {
		Data struct {
			ApplyKeyManagement []struct {
				RowID   string `json:"rowID"`
				Success bool   `json:"success"`
				Error   string `json:"error"`
				GroupID int    `json:"groupID"`
				KeyIDs  []int  `json:"keyIDs"`
			} `json:"applyKeyManagement"`
		} `json:"data"`
		Errors []map[string]any `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &applyResp))
	require.Empty(t, applyResp.Errors)
	require.Len(t, applyResp.Data.ApplyKeyManagement, 2)
	require.True(t, applyResp.Data.ApplyKeyManagement[0].Success, applyResp.Data.ApplyKeyManagement[0].Error)
	require.False(t, applyResp.Data.ApplyKeyManagement[1].Success)

	// Verify DB: ok-row persisted, bad-row completely rolled back.
	require.True(t, db.APIKeyGroup.Query().Where(apikeygroup.NameEQ("HTTP Group OK")).ExistX(baseCtx))
	require.True(t, db.APIKey.Query().Where(apikey.NameEQ("ok-key-1")).ExistX(baseCtx))
	require.False(t, db.APIKeyGroup.Query().Where(apikeygroup.NameEQ("HTTP Group Rollback")).ExistX(baseCtx))
	require.False(t, db.APIKey.Query().Where(apikey.NameEQ("rollback-key-1")).ExistX(baseCtx))

	// 2. Real HTTP mixed mutation (skip-tx applyKeyManagement + tx deleteAPIKeys) is rejected with INVALID_INPUT.
	mixedBody := `{
		"query": "mutation Mixed($op: String!, $rows: [KeyManagementRow!]!, $ids: [ID!]!) { applyKeyManagement(operationID: $op, rows: $rows) { rowID success } deleteAPIKeys(ids: $ids) }",
		"variables": {
			"op": "http-op-mixed",
			"rows": [{"rowID": "m1", "action": "createGroup", "name": "Must Not Exist"}],
			"ids": ["1"]
		}
	}`
	mixedReq := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/admin/graphql", strings.NewReader(mixedBody))
	mixedReq.Header.Set("Content-Type", "application/json")
	mixedRec := httptest.NewRecorder()
	srv.ServeHTTP(mixedRec, mixedReq)
	require.Equal(t, http.StatusOK, mixedRec.Code)

	var mixedResp struct {
		Errors []struct {
			Message    string         `json:"message"`
			Extensions map[string]any `json:"extensions"`
		} `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(mixedRec.Body.Bytes(), &mixedResp))
	require.NotEmpty(t, mixedResp.Errors)
	require.Equal(t, string(xerrors.ErrCodeInvalidInput), mixedResp.Errors[0].Extensions["code"])
	require.False(t, db.APIKeyGroup.Query().Where(apikeygroup.NameEQ("Must Not Exist")).ExistX(baseCtx))

	// 3. Missing required Boolean variable for @skip must return a GraphQL validation error without panicking.
	invalidVarBody := `{
		"query": "mutation MissingFlag($flag: Boolean!, $ids: [ID!]!) { deleteAPIKeys(ids: $ids) @skip(if: $flag) }",
		"variables": {
			"ids": ["1"]
		}
	}`
	invalidReq := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/admin/graphql", strings.NewReader(invalidVarBody))
	invalidReq.Header.Set("Content-Type", "application/json")
	invalidRec := httptest.NewRecorder()
	require.NotPanics(t, func() {
		srv.ServeHTTP(invalidRec, invalidReq)
	})
	var invalidResp struct {
		Errors []struct {
			Message    string         `json:"message"`
			Path       []any          `json:"path"`
			Extensions map[string]any `json:"extensions"`
		} `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(invalidRec.Body.Bytes(), &invalidResp))
	require.NotEmpty(t, invalidResp.Errors)
	require.Equal(t, "must be defined", invalidResp.Errors[0].Message)
	require.Contains(t, invalidResp.Errors[0].Path, "flag")

	// 4. Upstream AroundOperations short-circuiting (e.g. apiKeyReadOnly) must not open a DB transaction.
	openerCalls := 0
	countingOpener := stubTxOpener{
		onOpen: func() error {
			openerCalls++
			return errors.New("pq: simulated secret db connection string")
		},
	}
	txExt := newTransactioner(countingOpener)
	readOnlySrv := handler.New(NewExecutableSchema(Config{Resolvers: &Resolver{
		client:        db,
		apiKeyService: apiKeySvc,
	}}))
	readOnlySrv.AddTransport(transport.POST{})
	readOnlySrv.Use(&loggingTracer{})
	readOnlySrv.AroundOperations(apiKeyReadOnly)
	readOnlySrv.Use(txExt)
	apiKeyCtx := contexts.WithProjectID(
		contexts.WithAPIKey(ent.NewContext(authz.NewAPIKeyContext(context.Background(), 1, proj.ID), db), &ent.APIKey{ID: 1, ProjectID: proj.ID}),
		proj.ID,
	)
	roReq := httptest.NewRequestWithContext(apiKeyCtx, http.MethodPost, "/admin/graphql", strings.NewReader(`{"query":"mutation { deleteAPIKeys(ids: [\"1\"]) }"}`))
	roReq.Header.Set("Content-Type", "application/json")
	roRec := httptest.NewRecorder()
	readOnlySrv.ServeHTTP(roRec, roReq)
	require.Equal(t, 0, openerCalls, "short-circuited read-only API key mutation must never open a DB transaction")
	require.Contains(t, roRec.Body.String(), "read-only")

	// 5. OpenTx errors are sanitized and never leak raw driver errors in GraphQL response.
	txRequiredCtx := context.WithValue(context.Background(), txRequiredContextKey{}, true)
	errResp := txExt.InterceptResponse(txRequiredCtx, func(context.Context) *graphql.Response {
		return &graphql.Response{}
	})
	require.NotEmpty(t, errResp.Errors)
	require.NotContains(t, errResp.Errors[0].Message, "pq:")
	require.NotContains(t, errResp.Errors[0].Message, "secret db")
}

type stubTxOpener struct {
	onOpen func() error
}

func (s stubTxOpener) OpenTx(ctx context.Context) (context.Context, driver.Tx, error) {
	return ctx, nil, s.onOpen()
}
