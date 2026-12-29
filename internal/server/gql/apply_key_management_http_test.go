package gql

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/apikeygroup"
	"github.com/looplj/axonhub/internal/ent/apikeyoperation"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/gc"
	"github.com/looplj/axonhub/internal/server/middleware"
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

func TestMaintenanceResolversReturnStructuredForbiddenError(t *testing.T) {
	r := &mutationResolver{&Resolver{}}
	noScopeCtx := contexts.WithUser(context.Background(), &ent.User{ID: 42, IsOwner: false})

	_, startErr := r.StartCleanupTask(noScopeCtx, gc.TriggerGcCleanupInput{})
	require.Error(t, startErr)
	presentedStart := presentGraphqlError(noScopeCtx, startErr)
	require.Equal(t, xerrors.ErrorCode("FORBIDDEN"), presentedStart.Extensions["code"])

	_, pauseErr := r.SetCleanupTaskPaused(noScopeCtx, "task-1", true)
	require.Error(t, pauseErr)
	presentedPause := presentGraphqlError(noScopeCtx, pauseErr)
	require.Equal(t, xerrors.ErrorCode("FORBIDDEN"), presentedPause.Extensions["code"])
}

// TestApplyKeyManagementHTTP_ProductionMiddlewareChain exercises POST /admin/graphql
// through the real Gin middleware stack (WithEntClient, WithAdminGraphqlAuth,
// WithProjectID, WithRequestTimeout, NewGraphqlHandlers with transactioner +
// apiKeyReadOnly + ConsumptionService statistics hook) using real JWTs (no WithTestBypass).
func TestApplyKeyManagementHTTP_ProductionMiddlewareChain(t *testing.T) {
	gin.SetMode(gin.TestMode)

	db := enttest.NewEntClient(t, "sqlite3", "file:applykeymgmtprod?mode=memory&_fk=1")
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	cacheCfg := xcache.Config{Mode: xcache.ModeMemory}
	projectSvc := &biz.ProjectService{
		ProjectCache: xcache.NewFromConfig[xcache.Entry[ent.Project]](cacheCfg),
	}
	sysSvc := biz.NewSystemService(biz.SystemServiceParams{CacheConfig: cacheCfg, Ent: db})
	apiKeySvc := biz.NewAPIKeyService(biz.APIKeyServiceParams{
		CacheConfig:    cacheCfg,
		Ent:            db,
		ProjectService: projectSvc,
		SystemService:  sysSvc,
		KeyPrefix:      "ah",
	})
	t.Cleanup(apiKeySvc.Stop)
	consumptionSvc := biz.NewConsumptionService(db, sysSvc, cacheCfg, biz.ConsumptionConfig{})

	setupCtx := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	require.NoError(t, sysSvc.SetSecretKey(setupCtx, "prod-chain-jwt-secret"))
	userSvc := biz.NewUserService(biz.UserServiceParams{
		CacheConfig:   cacheCfg,
		Ent:           db,
		APIKeyService: apiKeySvc,
	})
	authSvc := biz.NewAuthService(biz.AuthServiceParams{
		UserService:   userSvc,
		SystemService: sysSvc,
		APIKeyService: apiKeySvc,
		Ent:           db,
	})

	gqlHandlers := NewGraphqlHandlers(Dependencies{
		Ent:                db,
		AuthService:        authSvc,
		APIKeyService:      apiKeySvc,
		UserService:        userSvc,
		SystemService:      sysSvc,
		ProjectService:     projectSvc,
		ConsumptionService: consumptionSvc,
	})
	adminHandler := WithRequestTimeout(
		gqlHandlers.Graphql,
		30*time.Second, 30*time.Second, 30*time.Second, 30*time.Second,
	)

	engine := gin.New()
	engine.Use(middleware.WithEntClient(db))
	adminGroup := engine.Group("/admin", middleware.WithAdminGraphqlAuth(authSvc), middleware.WithProjectID())
	adminGroup.POST("/graphql", func(c *gin.Context) {
		adminHandler.ServeHTTP(c.Writer, c.Request)
	})

	hashed, err := biz.HashPassword("pwd123456")
	require.NoError(t, err)
	owner := db.User.Create().SetEmail("prod-owner@example.test").SetPassword(hashed).SetIsOwner(true).SetStatus(user.StatusActivated).SaveX(setupCtx)
	admin := db.User.Create().SetEmail("prod-admin@example.test").SetPassword(hashed).SetIsOwner(false).SetStatus(user.StatusActivated).SaveX(setupCtx)
	member := db.User.Create().SetEmail("prod-member@example.test").SetPassword(hashed).SetIsOwner(false).SetStatus(user.StatusActivated).SaveX(setupCtx)
	viewer := db.User.Create().SetEmail("prod-viewer@example.test").SetPassword(hashed).SetIsOwner(false).SetStatus(user.StatusActivated).SaveX(setupCtx)
	proj := db.Project.Create().SetName("prod-chain-proj").SetStatus(project.StatusActive).SaveX(setupCtx)

	db.UserProject.Create().SetUserID(admin.ID).SetProjectID(proj.ID).SetScopes([]string{
		string(scopes.ScopeReadAPIKeys), string(scopes.ScopeWriteAPIKeys),
		string(scopes.ScopeReadUsers), string(scopes.ScopeWriteUsers),
		string(scopes.ScopeReadRoles), string(scopes.ScopeWriteRoles),
	}).SaveX(setupCtx)
	db.UserProject.Create().SetUserID(member.ID).SetProjectID(proj.ID).SetScopes([]string{
		string(scopes.ScopeReadAPIKeys), string(scopes.ScopeWriteAPIKeys),
	}).SaveX(setupCtx)
	db.UserProject.Create().SetUserID(viewer.ID).SetProjectID(proj.ID).SetScopes([]string{
		string(scopes.ScopeReadAPIKeys),
	}).SaveX(setupCtx)

	ownerJWT, err := authSvc.GenerateJWTToken(setupCtx, owner)
	require.NoError(t, err)
	adminJWT, err := authSvc.GenerateJWTToken(setupCtx, admin)
	require.NoError(t, err)
	memberJWT, err := authSvc.GenerateJWTToken(setupCtx, member)
	require.NoError(t, err)
	viewerJWT, err := authSvc.GenerateJWTToken(setupCtx, viewer)
	require.NoError(t, err)

	ts := httptest.NewServer(engine)
	t.Cleanup(ts.Close)

	projectGUID := fmt.Sprintf("gid://axonhub/%s/%d", ent.TypeProject, proj.ID)
	postGQL := func(bearer string, body string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/admin/graphql", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("X-Project-ID", projectGUID)
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, raw
	}

	// 1. Row 1 succeeds; Row 2 writes group + key1 then fails on key2's budget revision conflict ->
	// Row 1 group/key/receipt persist; Row 2 group/keys/budgets/receipts all roll back cleanly.
	applyBody := `{
		"query": "mutation Apply($op: String!, $rows: [KeyManagementRow!]!) { applyKeyManagement(operationID: $op, rows: $rows) { rowID success error groupID keyIDs } }",
		"variables": {
			"op": "prod-op-1",
			"rows": [
				{
					"rowID": "ok-row",
					"action": "createGroup",
					"name": "Prod Group OK",
					"keys": [{"name": "prod-ok-key"}]
				},
				{
					"rowID": "bad-row",
					"action": "createGroup",
					"name": "Prod Group Rollback",
					"keys": [
						{"name": "prod-rb-key-1"},
						{"name": "prod-rb-key-2", "budget": {"revision": 999, "rules": [{"period": "daily", "mode": "fixed", "limit": "5", "minute": 0}]}}
					]
				}
			]
		}
	}`
	code, raw := postGQL(ownerJWT, applyBody)
	require.Equal(t, http.StatusOK, code, string(raw))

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
	require.NoError(t, json.Unmarshal(raw, &applyResp))
	require.Empty(t, applyResp.Errors)
	require.Len(t, applyResp.Data.ApplyKeyManagement, 2)
	require.True(t, applyResp.Data.ApplyKeyManagement[0].Success, applyResp.Data.ApplyKeyManagement[0].Error)
	require.False(t, applyResp.Data.ApplyKeyManagement[1].Success)
	require.Contains(t, strings.ToLower(applyResp.Data.ApplyKeyManagement[1].Error), "budget")

	// Verify DB state across groups, keys, budgets, AND operation receipts.
	require.True(t, db.APIKeyGroup.Query().Where(apikeygroup.NameEQ("Prod Group OK")).ExistX(setupCtx))
	require.True(t, db.APIKey.Query().Where(apikey.NameEQ("prod-ok-key")).ExistX(setupCtx))
	require.False(t, db.APIKeyGroup.Query().Where(apikeygroup.NameEQ("Prod Group Rollback")).ExistX(setupCtx))
	require.False(t, db.APIKey.Query().Where(apikey.NameEQ("prod-rb-key-1")).ExistX(setupCtx))
	require.False(t, db.APIKey.Query().Where(apikey.NameEQ("prod-rb-key-2")).ExistX(setupCtx))
	require.Equal(t, 0, db.BudgetAccount.Query().CountX(setupCtx), "failed row must not leak budget accounts")
	require.Equal(t, 0, db.BudgetChange.Query().CountX(setupCtx), "failed row must not leak budget changes")
	require.True(t, db.APIKeyOperation.Query().Where(apikeyoperation.OperationIDEQ("prod-op-1"), apikeyoperation.RowIDEQ("ok-row")).ExistX(setupCtx))
	require.False(t, db.APIKeyOperation.Query().Where(apikeyoperation.OperationIDEQ("prod-op-1"), apikeyoperation.RowIDEQ("bad-row")).ExistX(setupCtx))

	// 2. Recovery query keyManagementResults returns only committed ok-row, and replaying ok-row is idempotent.
	recoverCode, recoverRaw := postGQL(ownerJWT, `{"query":"query Recover($op: String!) { keyManagementResults(operationID: $op) { rowID success groupID keyIDs } }","variables":{"op":"prod-op-1"}}`)
	require.Equal(t, http.StatusOK, recoverCode, string(recoverRaw))
	var recoverResp struct {
		Data struct {
			KeyManagementResults []struct {
				RowID   string `json:"rowID"`
				Success bool   `json:"success"`
				GroupID int    `json:"groupID"`
				KeyIDs  []int  `json:"keyIDs"`
			} `json:"keyManagementResults"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recoverRaw, &recoverResp))
	origGroupID := applyResp.Data.ApplyKeyManagement[0].GroupID
	origKeyIDs := applyResp.Data.ApplyKeyManagement[0].KeyIDs
	require.Positive(t, origGroupID)
	require.Len(t, origKeyIDs, 1)

	require.Len(t, recoverResp.Data.KeyManagementResults, 1)
	require.Equal(t, "ok-row", recoverResp.Data.KeyManagementResults[0].RowID)
	require.True(t, recoverResp.Data.KeyManagementResults[0].Success)
	require.Equal(t, origGroupID, recoverResp.Data.KeyManagementResults[0].GroupID)
	require.Equal(t, origKeyIDs, recoverResp.Data.KeyManagementResults[0].KeyIDs)

	replayCode, replayRaw := postGQL(ownerJWT, `{
		"query": "mutation Replay($op: String!, $rows: [KeyManagementRow!]!) { applyKeyManagement(operationID: $op, rows: $rows) { rowID success error groupID keyIDs } }",
		"variables": {
			"op": "prod-op-1",
			"rows": [{"rowID": "ok-row", "action": "createGroup", "name": "Prod Group OK", "keys": [{"name": "prod-ok-key"}]}]
		}
	}`)
	require.Equal(t, http.StatusOK, replayCode, string(replayRaw))
	var replayResp struct {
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
	require.NoError(t, json.Unmarshal(replayRaw, &replayResp))
	require.Empty(t, replayResp.Errors, string(replayRaw))
	require.Len(t, replayResp.Data.ApplyKeyManagement, 1)
	require.Equal(t, "ok-row", replayResp.Data.ApplyKeyManagement[0].RowID)
	require.True(t, replayResp.Data.ApplyKeyManagement[0].Success, replayResp.Data.ApplyKeyManagement[0].Error)
	require.Equal(t, origGroupID, replayResp.Data.ApplyKeyManagement[0].GroupID)
	require.Equal(t, origKeyIDs, replayResp.Data.ApplyKeyManagement[0].KeyIDs)
	require.Equal(t, 1, db.APIKeyGroup.Query().Where(apikeygroup.NameEQ("Prod Group OK")).CountX(setupCtx), "replayed operationID must not duplicate group")

	// 3. Real JWT permission matrix across all 6 endpoints (no WithTestBypass):
	//    previewKeyManagement, applyKeyManagement, saveAPIKeyBudget,
	//    previewAPIKeyBudgetReset, resetAPIKeyBudget, deleteAPIKeys.
	memberPersonalVal, err := biz.GenerateAPIKey("ah")
	require.NoError(t, err)
	memberPersonal := db.APIKey.Create().SetName("member-personal").SetKey(memberPersonalVal).SetUserID(member.ID).SetProjectID(proj.ID).SetType(apikey.TypePersonal).SetStatus(apikey.StatusEnabled).SaveX(setupCtx)

	projectUserVal, err := biz.GenerateAPIKey("ah")
	require.NoError(t, err)
	projectUserKey := db.APIKey.Create().SetName("project-user-key").SetKey(projectUserVal).SetUserID(admin.ID).SetProjectID(proj.ID).SetType(apikey.TypeUser).SetStatus(apikey.StatusEnabled).SaveX(setupCtx)

	noauthVal, err := biz.GenerateAPIKey("ah")
	require.NoError(t, err)
	noauthKey := db.APIKey.Create().SetName("system-noauth").SetKey(noauthVal).SetUserID(owner.ID).SetProjectID(proj.ID).SetType(apikey.TypeNoauth).SetStatus(apikey.StatusEnabled).SaveX(setupCtx)

	saVal, err := biz.GenerateAPIKey("ah")
	require.NoError(t, err)
	db.APIKey.Create().SetName("ro-sa").SetKey(saVal).SetUserID(owner.ID).SetProjectID(proj.ID).SetType(apikey.TypeServiceAccount).SetStatus(apikey.StatusEnabled).SetScopes([]string{string(scopes.ScopeReadAPIKeys)}).SaveX(setupCtx)

	type gqlErrResp struct {
		Errors []struct {
			Message    string         `json:"message"`
			Extensions map[string]any `json:"extensions"`
		} `json:"errors"`
	}
	assertForbidden := func(raw []byte, expectedResource string) {
		var p gqlErrResp
		require.NoError(t, json.Unmarshal(raw, &p), string(raw))
		require.NotEmpty(t, p.Errors, string(raw))
		require.Equal(t, "FORBIDDEN", p.Errors[0].Extensions["code"], string(raw))
		if expectedResource != "" {
			require.Equal(t, expectedResource, p.Errors[0].Extensions["resource"], string(raw))
		}
	}

	// 3a. previewKeyManagement matrix.
	previewRowQuery := func(key *ent.APIKey, newName string) string {
		return fmt.Sprintf(`{
			"query": "mutation Preview($rows: [KeyManagementRow!]!) { previewKeyManagement(rows: $rows) { rowID success error } }",
			"variables": {"rows": [{"rowID": "r1", "action": "updateKey", "targetID": %d, "name": %q, "updatedAt": %q}]}
		}`, key.ID, newName, key.UpdatedAt.UTC().Format(time.RFC3339Nano))
	}
	parsePreview := func(raw []byte) (bool, string, []map[string]any) {
		var resp struct {
			Data struct {
				PreviewKeyManagement []struct {
					Success bool   `json:"success"`
					Error   string `json:"error"`
				} `json:"previewKeyManagement"`
			} `json:"data"`
			Errors []map[string]any `json:"errors"`
		}
		require.NoError(t, json.Unmarshal(raw, &resp), string(raw))
		if len(resp.Data.PreviewKeyManagement) == 0 {
			return false, "", resp.Errors
		}
		return resp.Data.PreviewKeyManagement[0].Success, resp.Data.PreviewKeyManagement[0].Error, resp.Errors
	}
	_, rawPrevAdminPersonal := postGQL(adminJWT, previewRowQuery(memberPersonal, "blocked-by-admin"))
	okPrev, errPrev, errsPrev := parsePreview(rawPrevAdminPersonal)
	require.Empty(t, errsPrev)
	require.False(t, okPrev, "project admin must be denied preview on another user's personal key")
	require.NotEmpty(t, errPrev)

	_, rawPrevOwnerNoauth := postGQL(ownerJWT, previewRowQuery(noauthKey, "blocked-noauth"))
	okPrev, errPrev, errsPrev = parsePreview(rawPrevOwnerNoauth)
	require.Empty(t, errsPrev)
	require.False(t, okPrev, "owner must be denied preview on noauth key")
	require.NotEmpty(t, errPrev)

	_, rawPrevViewer := postGQL(viewerJWT, previewRowQuery(projectUserKey, "blocked-viewer"))
	assertForbidden(rawPrevViewer, "")

	_, rawPrevSA := postGQL(saVal, previewRowQuery(projectUserKey, "blocked-sa"))
	require.Contains(t, string(rawPrevSA), "read-only")

	_, rawPrevAdminUser := postGQL(adminJWT, previewRowQuery(projectUserKey, "ok-admin-user"))
	okPrev, errPrev, errsPrev = parsePreview(rawPrevAdminUser)
	require.Empty(t, errsPrev)
	require.True(t, okPrev, errPrev)

	_, rawPrevMemberPersonal := postGQL(memberJWT, previewRowQuery(memberPersonal, "ok-member-personal"))
	okPrev, errPrev, errsPrev = parsePreview(rawPrevMemberPersonal)
	require.Empty(t, errsPrev)
	require.True(t, okPrev, errPrev)

	_, rawPrevOwnerPersonal := postGQL(ownerJWT, previewRowQuery(memberPersonal, "ok-owner-personal"))
	okPrev, errPrev, errsPrev = parsePreview(rawPrevOwnerPersonal)
	require.Empty(t, errsPrev)
	require.True(t, okPrev, errPrev)

	// 3b. applyKeyManagement matrix (non-owner + owner + denied roles).
	applyRowQuery := func(op string, key *ent.APIKey, newName string) string {
		return fmt.Sprintf(`{
			"query": "mutation Apply($op: String!, $rows: [KeyManagementRow!]!) { applyKeyManagement(operationID: $op, rows: $rows) { rowID success error } }",
			"variables": {"op": %q, "rows": [{"rowID": "r1", "action": "updateKey", "targetID": %d, "name": %q, "updatedAt": %q}]}
		}`, op, key.ID, newName, key.UpdatedAt.UTC().Format(time.RFC3339Nano))
	}
	parseApplyOne := func(raw []byte) (bool, string, []map[string]any) {
		var resp struct {
			Data struct {
				ApplyKeyManagement []struct {
					Success bool   `json:"success"`
					Error   string `json:"error"`
				} `json:"applyKeyManagement"`
			} `json:"data"`
			Errors []map[string]any `json:"errors"`
		}
		require.NoError(t, json.Unmarshal(raw, &resp), string(raw))
		if len(resp.Data.ApplyKeyManagement) == 0 {
			return false, "", resp.Errors
		}
		return resp.Data.ApplyKeyManagement[0].Success, resp.Data.ApplyKeyManagement[0].Error, resp.Errors
	}
	_, rawApplyAdminPersonal := postGQL(adminJWT, applyRowQuery("mat-apply-1", memberPersonal, "denied-admin-personal"))
	okApp, _, errsApp := parseApplyOne(rawApplyAdminPersonal)
	require.Empty(t, errsApp)
	require.False(t, okApp)

	_, rawApplyOwnerNoauth := postGQL(ownerJWT, applyRowQuery("mat-apply-2", noauthKey, "denied-owner-noauth"))
	okApp, _, errsApp = parseApplyOne(rawApplyOwnerNoauth)
	require.Empty(t, errsApp)
	require.False(t, okApp)

	_, rawApplyViewer := postGQL(viewerJWT, applyRowQuery("mat-apply-3", projectUserKey, "denied-viewer"))
	assertForbidden(rawApplyViewer, "")

	_, rawApplySA := postGQL(saVal, applyRowQuery("mat-apply-4", projectUserKey, "denied-sa"))
	require.Contains(t, string(rawApplySA), "read-only")

	_, rawApplyAdminUser := postGQL(adminJWT, applyRowQuery("mat-apply-5", projectUserKey, "project-user-key-renamed"))
	okApp, errApp, errsApp := parseApplyOne(rawApplyAdminUser)
	require.Empty(t, errsApp)
	require.True(t, okApp, errApp)

	_, rawApplyMemberPersonal := postGQL(memberJWT, applyRowQuery("mat-apply-6", memberPersonal, "member-personal-renamed"))
	okApp, errApp, errsApp = parseApplyOne(rawApplyMemberPersonal)
	require.Empty(t, errsApp)
	require.True(t, okApp, errApp)

	// 3c. saveAPIKeyBudget, previewAPIKeyBudgetReset, resetAPIKeyBudget matrix.
	saveBudgetQuery := func(ownerID int, rev int, op string, limit string) string {
		return fmt.Sprintf(`{
			"query": "mutation SaveB($ownerID: Int!, $input: BudgetSettingsInput!) { saveAPIKeyBudget(kind: \"key\", ownerID: $ownerID, input: $input) { ownerID revision } }",
			"variables": {
				"ownerID": %d,
				"input": {
					"rules": [
						{"period": "five_hour", "mode": "rolling", "limit": "0", "minute": 0},
						{"period": "daily", "mode": "fixed", "limit": %q, "minute": 0},
						{"period": "weekly", "mode": "fixed", "limit": "0", "minute": 0},
						{"period": "monthly", "mode": "fixed", "limit": "0", "minute": 0},
						{"period": "total", "mode": "fixed", "limit": "0", "minute": 0}
					],
					"timezone": "UTC",
					"revision": %d,
					"operationID": %q
				}
			}
		}`, ownerID, limit, rev, op)
	}
	parseSaveBudgetRev := func(raw []byte) int {
		var resp struct {
			Data struct {
				SaveAPIKeyBudget struct {
					OwnerID  int `json:"ownerID"`
					Revision int `json:"revision"`
				} `json:"saveAPIKeyBudget"`
			} `json:"data"`
			Errors []map[string]any `json:"errors"`
		}
		require.NoError(t, json.Unmarshal(raw, &resp), string(raw))
		require.Empty(t, resp.Errors, string(raw))
		require.Positive(t, resp.Data.SaveAPIKeyBudget.Revision)
		return resp.Data.SaveAPIKeyBudget.Revision
	}
	_, rawSaveAdminPersonal := postGQL(adminJWT, saveBudgetQuery(memberPersonal.ID, 0, "sb-1", "10"))
	assertForbidden(rawSaveAdminPersonal, "api_key_personal_owner")
	_, rawSaveOwnerNoauth := postGQL(ownerJWT, saveBudgetQuery(noauthKey.ID, 0, "sb-2", "10"))
	assertForbidden(rawSaveOwnerNoauth, "api_key_noauth")
	_, rawSaveViewer := postGQL(viewerJWT, saveBudgetQuery(projectUserKey.ID, 0, "sb-3", "10"))
	assertForbidden(rawSaveViewer, "project_scope")
	_, rawSaveSA := postGQL(saVal, saveBudgetQuery(projectUserKey.ID, 0, "sb-4", "10"))
	require.Contains(t, string(rawSaveSA), "read-only")

	_, rawSaveAdminUser := postGQL(adminJWT, saveBudgetQuery(projectUserKey.ID, 0, "sb-5", "10"))
	userKeyRev := parseSaveBudgetRev(rawSaveAdminUser)
	_, rawSaveMemberPersonal := postGQL(memberJWT, saveBudgetQuery(memberPersonal.ID, 0, "sb-6", "5"))
	personalRev := parseSaveBudgetRev(rawSaveMemberPersonal)
	_, rawSaveOwnerPersonal := postGQL(ownerJWT, saveBudgetQuery(memberPersonal.ID, personalRev, "sb-7", "8"))
	personalRev = parseSaveBudgetRev(rawSaveOwnerPersonal)

	previewResetQuery := func(ownerID int, rev int, op string) string {
		return fmt.Sprintf(`{
			"query": "query PrevR($ownerID: Int!, $input: BudgetResetInput!) { previewAPIKeyBudgetReset(kind: \"key\", ownerID: $ownerID, input: $input) { ownerID revision } }",
			"variables": {
				"ownerID": %d,
				"input": {"periods": ["daily"], "resetCycle": false, "revision": %d, "operationID": %q}
			}
		}`, ownerID, rev, op)
	}
	_, rawPrevResetAdminPersonal := postGQL(adminJWT, previewResetQuery(memberPersonal.ID, personalRev, "pr-1"))
	assertForbidden(rawPrevResetAdminPersonal, "api_key_personal_owner")
	_, rawPrevResetOwnerNoauth := postGQL(ownerJWT, previewResetQuery(noauthKey.ID, 0, "pr-2"))
	assertForbidden(rawPrevResetOwnerNoauth, "api_key_noauth")
	_, rawPrevResetViewer := postGQL(viewerJWT, previewResetQuery(projectUserKey.ID, userKeyRev, "pr-3"))
	assertForbidden(rawPrevResetViewer, "project_scope")

	for _, okCase := range []struct {
		jwt string
		id  int
		rev int
		op  string
	}{
		{adminJWT, projectUserKey.ID, userKeyRev, "pr-4"},
		{memberJWT, memberPersonal.ID, personalRev, "pr-5"},
		{ownerJWT, memberPersonal.ID, personalRev, "pr-6"},
	} {
		_, rawOK := postGQL(okCase.jwt, previewResetQuery(okCase.id, okCase.rev, okCase.op))
		var resp struct {
			Data struct {
				PreviewAPIKeyBudgetReset struct {
					OwnerID int `json:"ownerID"`
				} `json:"previewAPIKeyBudgetReset"`
			} `json:"data"`
			Errors []map[string]any `json:"errors"`
		}
		require.NoError(t, json.Unmarshal(rawOK, &resp), string(rawOK))
		require.Empty(t, resp.Errors, string(rawOK))
		require.Equal(t, okCase.id, resp.Data.PreviewAPIKeyBudgetReset.OwnerID)
	}

	resetBudgetQuery := func(ownerID int, rev int, op string) string {
		return fmt.Sprintf(`{
			"query": "mutation ResetB($ownerID: Int!, $input: BudgetResetInput!) { resetAPIKeyBudget(kind: \"key\", ownerID: $ownerID, input: $input) { ownerID revision } }",
			"variables": {
				"ownerID": %d,
				"input": {"periods": ["daily"], "resetCycle": false, "revision": %d, "operationID": %q}
			}
		}`, ownerID, rev, op)
	}
	parseResetRev := func(raw []byte) int {
		var resp struct {
			Data struct {
				ResetAPIKeyBudget struct {
					OwnerID  int `json:"ownerID"`
					Revision int `json:"revision"`
				} `json:"resetAPIKeyBudget"`
			} `json:"data"`
			Errors []map[string]any `json:"errors"`
		}
		require.NoError(t, json.Unmarshal(raw, &resp), string(raw))
		require.Empty(t, resp.Errors, string(raw))
		require.Positive(t, resp.Data.ResetAPIKeyBudget.Revision)
		return resp.Data.ResetAPIKeyBudget.Revision
	}
	_, rawResetAdminPersonal := postGQL(adminJWT, resetBudgetQuery(memberPersonal.ID, personalRev, "rb-1"))
	assertForbidden(rawResetAdminPersonal, "api_key_personal_owner")
	_, rawResetOwnerNoauth := postGQL(ownerJWT, resetBudgetQuery(noauthKey.ID, 0, "rb-2"))
	assertForbidden(rawResetOwnerNoauth, "api_key_noauth")
	_, rawResetViewer := postGQL(viewerJWT, resetBudgetQuery(projectUserKey.ID, userKeyRev, "rb-3"))
	assertForbidden(rawResetViewer, "project_scope")
	_, rawResetSA := postGQL(saVal, resetBudgetQuery(projectUserKey.ID, userKeyRev, "rb-4"))
	require.Contains(t, string(rawResetSA), "read-only")

	_, rawResetAdminUser := postGQL(adminJWT, resetBudgetQuery(projectUserKey.ID, userKeyRev, "rb-5"))
	_ = parseResetRev(rawResetAdminUser)
	_, rawResetMemberPersonal := postGQL(memberJWT, resetBudgetQuery(memberPersonal.ID, personalRev, "rb-6"))
	personalRev = parseResetRev(rawResetMemberPersonal)
	_, rawResetOwnerPersonal := postGQL(ownerJWT, resetBudgetQuery(memberPersonal.ID, personalRev, "rb-7"))
	_ = parseResetRev(rawResetOwnerPersonal)

	// 3d. deleteAPIKeys matrix.
	deleteQuery := func(id int) string {
		return fmt.Sprintf(`{"query":"mutation { deleteAPIKeys(ids: [\"gid://axonhub/%s/%d\"]) }"}`, ent.TypeAPIKey, id)
	}

	// Project admin CANNOT delete another user's personal key -> FORBIDDEN api_key_personal_owner.
	adminDelPersonalCode, adminDelPersonalRaw := postGQL(adminJWT, deleteQuery(memberPersonal.ID))
	require.Equal(t, http.StatusOK, adminDelPersonalCode, string(adminDelPersonalRaw))
	var errPayload gqlErrResp
	require.NoError(t, json.Unmarshal(adminDelPersonalRaw, &errPayload))
	require.NotEmpty(t, errPayload.Errors)
	require.Equal(t, "FORBIDDEN", errPayload.Errors[0].Extensions["code"])
	require.Equal(t, "api_key_personal_owner", errPayload.Errors[0].Extensions["resource"])
	require.True(t, db.APIKey.Query().Where(apikey.IDEQ(memberPersonal.ID)).ExistX(setupCtx))

	// Even System Owner CANNOT delete a noauth key -> FORBIDDEN api_key_noauth.
	ownerDelNoauthCode, ownerDelNoauthRaw := postGQL(ownerJWT, deleteQuery(noauthKey.ID))
	require.Equal(t, http.StatusOK, ownerDelNoauthCode, string(ownerDelNoauthRaw))
	errPayload.Errors = nil
	require.NoError(t, json.Unmarshal(ownerDelNoauthRaw, &errPayload))
	require.NotEmpty(t, errPayload.Errors)
	require.Equal(t, "FORBIDDEN", errPayload.Errors[0].Extensions["code"])
	require.Equal(t, "api_key_noauth", errPayload.Errors[0].Extensions["resource"])
	require.True(t, db.APIKey.Query().Where(apikey.IDEQ(noauthKey.ID)).ExistX(setupCtx))

	// Read-only project viewer (no write_api_keys) CANNOT delete project user key -> FORBIDDEN.
	viewerDelUserKeyCode, viewerDelUserKeyRaw := postGQL(viewerJWT, deleteQuery(projectUserKey.ID))
	require.Equal(t, http.StatusOK, viewerDelUserKeyCode, string(viewerDelUserKeyRaw))
	errPayload.Errors = nil
	require.NoError(t, json.Unmarshal(viewerDelUserKeyRaw, &errPayload))
	require.NotEmpty(t, errPayload.Errors)
	require.Equal(t, "FORBIDDEN", errPayload.Errors[0].Extensions["code"])
	require.True(t, db.APIKey.Query().Where(apikey.IDEQ(projectUserKey.ID)).ExistX(setupCtx))

	// Service-account API key is read-only on /admin/graphql mutations.
	_, saDelRaw := postGQL(saVal, deleteQuery(projectUserKey.ID))
	require.Contains(t, string(saDelRaw), "read-only")
	require.True(t, db.APIKey.Query().Where(apikey.IDEQ(projectUserKey.ID)).ExistX(setupCtx))

	// Project admin CAN delete project user key.
	adminDelUserKeyCode, adminDelUserKeyRaw := postGQL(adminJWT, deleteQuery(projectUserKey.ID))
	require.Equal(t, http.StatusOK, adminDelUserKeyCode, string(adminDelUserKeyRaw))
	errPayload.Errors = nil
	require.NoError(t, json.Unmarshal(adminDelUserKeyRaw, &errPayload))
	require.Empty(t, errPayload.Errors)
	require.False(t, db.APIKey.Query().Where(apikey.IDEQ(projectUserKey.ID)).ExistX(setupCtx))

	// System owner CAN delete member's personal key.
	ownerDelPersonalCode, ownerDelPersonalRaw := postGQL(ownerJWT, deleteQuery(memberPersonal.ID))
	require.Equal(t, http.StatusOK, ownerDelPersonalCode, string(ownerDelPersonalRaw))
	errPayload.Errors = nil
	require.NoError(t, json.Unmarshal(ownerDelPersonalRaw, &errPayload))
	require.Empty(t, errPayload.Errors)
	require.False(t, db.APIKey.Query().Where(apikey.IDEQ(memberPersonal.ID)).ExistX(setupCtx))
}
