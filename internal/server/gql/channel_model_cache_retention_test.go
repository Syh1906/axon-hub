package gql

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/middleware"
)

func TestAdminGraphql_ChannelModelCacheRetentionStats(t *testing.T) {
	gin.SetMode(gin.TestMode)

	db := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })

	setupCtx := authz.WithTestBypass(ent.NewContext(context.Background(), db))

	hashed, err := biz.HashPassword("test-password")
	require.NoError(t, err)

	owner := db.User.Create().
		SetEmail("cache-owner@example.com").
		SetPassword(hashed).
		SetFirstName("Owner").
		SetLastName("User").
		SetIsOwner(true).
		SetStatus(user.StatusActivated).
		SaveX(setupCtx)

	proj1 := db.Project.Create().SetName("Project One").SetStatus(project.StatusActive).SaveX(setupCtx)
	proj2 := db.Project.Create().SetName("Project Two").SetStatus(project.StatusActive).SaveX(setupCtx)

	mustKey := func(name string, projID int, typ apikey.Type, keyScopes []string) (*ent.APIKey, string) {
		val, err := biz.GenerateAPIKey("ah")
		require.NoError(t, err)
		k := db.APIKey.Create().
			SetName(name).
			SetKey(val).
			SetUserID(owner.ID).
			SetProjectID(projID).
			SetType(typ).
			SetStatus(apikey.StatusEnabled).
			SetScopes(keyScopes).
			SaveX(setupCtx)
		return k, val
	}

	_, saFull := mustKey("sa-full", proj1.ID, apikey.TypeServiceAccount, []string{
		string(scopes.ScopeReadRequests),
		string(scopes.ScopeReadChannels),
	})
	_, saOnlyReq := mustKey("sa-req", proj1.ID, apikey.TypeServiceAccount, []string{
		string(scopes.ScopeReadRequests),
	})
	_, saOnlyCh := mustKey("sa-ch", proj1.ID, apikey.TypeServiceAccount, []string{
		string(scopes.ScopeReadChannels),
	})
	_, personalVal := mustKey("personal-key", proj1.ID, apikey.TypePersonal, []string{
		string(scopes.ScopeReadRequests),
		string(scopes.ScopeReadChannels),
	})
	callerP1, _ := mustKey("caller-p1", proj1.ID, apikey.TypeUser, nil)
	callerP2, _ := mustKey("caller-p2", proj2.ID, apikey.TypeUser, nil)

	ch := db.Channel.Create().
		SetName("Anthropic Prod").
		SetType(channel.TypeAnthropic).
		SetStatus(channel.StatusEnabled).
		SetWebsiteURL("https://Console.Anthropic.COM/settings?tab=keys").
		SetBaseURL("https://secret-proxy.internal.invalid/v1").
		SetTags([]string{"prod"}).
		SetCredentials(objects.ChannelCredentials{APIKey: "sk-ant-secret"}).
		SetSupportedModels([]string{"claude-sonnet-4"}).
		SetDefaultTestModel("claude-sonnet-4").
		SaveX(setupCtx)

	now := time.Now().UTC().Truncate(time.Second)
	winStart := now.Add(-2 * time.Hour)
	winEnd := now.Add(time.Minute)
	t1 := now.Add(-30 * time.Minute)
	t2 := now.Add(-20 * time.Minute)

	// Seed large (> 32-bit Int) token counts to verify Int64 scalar serialization!
	const hugeInput int64 = 3_000_000_000
	const hugeCached int64 = 2_400_000_000

	seedPair := func(projID, keyID int, session string, baseInput, baseCached int64) {
		r1 := db.Request.Create().
			SetProjectID(projID).SetAPIKeyID(keyID).SetSource(request.SourceAPI).
			SetClientSessionID(session).SetModelID("claude-sonnet-4").SetChannelID(ch.ID).
			SetStatus(request.StatusCompleted).SetMetricsLatencyMs(2000).
			SetCreatedAt(t1).SetUpdatedAt(t1).SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(setupCtx)
		e1 := db.RequestExecution.Create().
			SetProjectID(projID).SetRequestID(r1.ID).SetChannelID(ch.ID).SetModelID("claude-sonnet-4").
			SetStatus(requestexecution.StatusCompleted).SetMetricsLatencyMs(2000).SetBillingDispatched(true).
			SetSelection(&objects.RequestExecutionSelection{KeyRef: "internal-key-ref-secret", ChannelName: "Anthropic Prod"}).
			SetCreatedAt(t1).SetUpdatedAt(t1).SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(setupCtx)
		db.Request.UpdateOneID(r1.ID).SetResultExecutionID(e1.ID).ExecX(setupCtx)
		db.UsageLog.Create().
			SetProjectID(projID).SetRequestID(r1.ID).SetExecutionID(e1.ID).SetAPIKeyID(keyID).
			SetChannelID(ch.ID).SetModelID("claude-sonnet-4").SetSource(usagelog.SourceAPI).
			SetPromptTokens(baseInput).SetPromptCachedTokens(0).SetPromptCachedTokensReported(true).
			SetCompletionTokens(100).SetTotalTokens(baseInput + 100).
			SetCreatedAt(t1).SetUpdatedAt(t1).SaveX(setupCtx)

		r2 := db.Request.Create().
			SetProjectID(projID).SetAPIKeyID(keyID).SetSource(request.SourceAPI).
			SetClientSessionID(session).SetModelID("claude-sonnet-4").SetChannelID(ch.ID).
			SetStatus(request.StatusCompleted).SetMetricsLatencyMs(1000).
			SetCreatedAt(t2).SetUpdatedAt(t2).SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(setupCtx)
		e2 := db.RequestExecution.Create().
			SetProjectID(projID).SetRequestID(r2.ID).SetChannelID(ch.ID).SetModelID("claude-sonnet-4").
			SetStatus(requestexecution.StatusCompleted).SetMetricsLatencyMs(1000).SetBillingDispatched(true).
			SetSelection(&objects.RequestExecutionSelection{KeyRef: "internal-key-ref-secret", ChannelName: "Anthropic Prod"}).
			SetCreatedAt(t2).SetUpdatedAt(t2).SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(setupCtx)
		db.Request.UpdateOneID(r2.ID).SetResultExecutionID(e2.ID).ExecX(setupCtx)
		db.UsageLog.Create().
			SetProjectID(projID).SetRequestID(r2.ID).SetExecutionID(e2.ID).SetAPIKeyID(keyID).
			SetChannelID(ch.ID).SetModelID("claude-sonnet-4").SetSource(usagelog.SourceAPI).
			SetPromptTokens(baseInput + 1000).SetPromptCachedTokens(baseCached).SetPromptCachedTokensReported(true).
			SetCompletionTokens(100).SetTotalTokens(baseInput + 1100).
			SetCreatedAt(t2).SetUpdatedAt(t2).SaveX(setupCtx)
	}

	seedPair(proj1.ID, callerP1.ID, "sess-p1", hugeInput, hugeCached)
	seedPair(proj2.ID, callerP2.ID, "sess-p2", 50000, 40000)

	cacheCfg := xcache.Config{Mode: xcache.ModeMemory}
	systemSvc := biz.NewSystemService(biz.SystemServiceParams{CacheConfig: cacheCfg, Ent: db})
	require.NoError(t, systemSvc.SetSecretKey(setupCtx, "test-cache-retention-secret"))

	projectSvc := &biz.ProjectService{ProjectCache: xcache.NewFromConfig[xcache.Entry[ent.Project]](cacheCfg)}
	apiKeySvc := biz.NewAPIKeyService(biz.APIKeyServiceParams{
		CacheConfig: cacheCfg, Ent: db, ProjectService: projectSvc, KeyPrefix: "ah",
	})
	t.Cleanup(apiKeySvc.Stop)
	userSvc := biz.NewUserService(biz.UserServiceParams{CacheConfig: cacheCfg, Ent: db})
	authSvc := biz.NewAuthService(biz.AuthServiceParams{
		SystemService: systemSvc, APIKeyService: apiKeySvc, UserService: userSvc, Ent: db,
	})
	channelSvc := biz.NewChannelServiceForTest(db)
	t.Cleanup(channelSvc.Stop)
	retentionSvc := biz.NewChannelCacheRetentionService(db, systemSvc, cacheCfg)

	handler := NewGraphqlHandlers(Dependencies{
		Ent:                          db,
		SystemService:                systemSvc,
		ChannelService:               channelSvc,
		ChannelCacheRetentionService: retentionSvc,
	})

	engine := gin.New()
	engine.Use(middleware.WithEntClient(db))
	engine.POST("/admin/graphql",
		middleware.WithAdminGraphqlAuth(authSvc),
		middleware.WithProjectID(),
		func(c *gin.Context) {
			handler.Graphql.ServeHTTP(c.Writer, c.Request)
		},
	)
	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)

	postGQL := func(bearer string, headers map[string]string, query string, variables map[string]any) (int, []byte) {
		payload, err := json.Marshal(map[string]any{"query": query, "variables": variables})
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPost, server.URL+"/admin/graphql", bytes.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bearer)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, body
	}

	const queryStr = `
		query($filter: ChannelModelCacheRetentionFilter) {
			channelModelCacheRetentionStats(filter: $filter) {
				windowStart
				windowEnd
				rawDataAvailableFrom
				partialRawCoverage
				totalCount
				hasMore
				rule {
					minPromptTokens
					minIdleSeconds
					maxGapSeconds
					minHitRate
					minValidSamples
				}
				items {
					channelID
					channelName
					channelType
					channelStatus
					channelDeleted
					channelTags
					websiteHost
					modelID
					requestCount
					totalInputTokens
					totalCachedTokens
					avgCacheHitRate
					validSampleCount
					activeHitCount
					partialHitCount
					invalidationSampleCount
					unknownMissCount
					avgHitGapSeconds
					p90HitGapSeconds
					maxHitGapSeconds
					estimatedTtlSeconds
					sampleSufficient
				}
			}
		}`

	t.Run("service account with both scopes succeeds and stays isolated to its project", func(t *testing.T) {
		code, body := postGQL(saFull, nil, queryStr, map[string]any{
			"filter": map[string]any{
				"startTime": winStart.Format(time.RFC3339),
				"endTime":   winEnd.Format(time.RFC3339),
			},
		})
		require.Equal(t, http.StatusOK, code, "body: %s", body)
		require.False(t, gjson.GetBytes(body, "errors").Exists(), "body: %s", body)
		// Never leak internal baseURL or key_ref
		require.NotContains(t, string(body), "secret-proxy.internal.invalid")
		require.NotContains(t, string(body), "internal-key-ref-secret")
		require.NotContains(t, string(body), "sk-ant-secret")

		res := gjson.GetBytes(body, "data.channelModelCacheRetentionStats")
		require.Equal(t, int64(1), res.Get("totalCount").Int())
		require.False(t, res.Get("hasMore").Bool())
		require.Equal(t, int64(10000), res.Get("rule.minPromptTokens").Int())

		item := res.Get("items.0")
		require.Equal(t, "Anthropic Prod", item.Get("channelName").String())
		require.Equal(t, "console.anthropic.com", item.Get("websiteHost").String())
		require.Equal(t, int64(2), item.Get("requestCount").Int())
		// 64-bit integer sum (> 2^31) must not overflow!
		require.Equal(t, hugeInput*2+1000, item.Get("totalInputTokens").Int())
		require.Equal(t, hugeCached, item.Get("totalCachedTokens").Int())
		require.Equal(t, int64(1), item.Get("validSampleCount").Int())
		require.InDelta(t, 598.0, item.Get("maxHitGapSeconds").Float(), 0.5)
	})

	t.Run("service account with mismatched projectID filter returns FORBIDDEN", func(t *testing.T) {
		code, body := postGQL(saFull, nil, queryStr, map[string]any{
			"filter": map[string]any{
				"projectID": fmt.Sprintf("gid://axonhub/Project/%d", proj2.ID),
			},
		})
		require.Equal(t, http.StatusOK, code, "body: %s", body)
		require.Equal(t, "FORBIDDEN", gjson.GetBytes(body, "errors.0.extensions.code").String(), "body: %s", body)
	})

	t.Run("service account with mismatched X-Project-ID header returns 403", func(t *testing.T) {
		code, body := postGQL(saFull, map[string]string{
			"X-Project-ID": fmt.Sprintf("gid://axonhub/Project/%d", proj2.ID),
		}, queryStr, nil)
		require.Equal(t, http.StatusForbidden, code, "body: %s", body)
	})

	t.Run("service account missing read_channels or read_requests returns FORBIDDEN", func(t *testing.T) {
		for _, tok := range []string{saOnlyReq, saOnlyCh} {
			code, body := postGQL(tok, nil, queryStr, nil)
			require.Equal(t, http.StatusOK, code, "body: %s", body)
			require.Equal(t, "FORBIDDEN", gjson.GetBytes(body, "errors.0.extensions.code").String(), "body: %s", body)
		}
	})

	t.Run("personal API key is rejected", func(t *testing.T) {
		code, body := postGQL(personalVal, nil, queryStr, nil)
		require.Equal(t, http.StatusForbidden, code, "body: %s", body)
	})

	t.Run("service account remains read-only for mutations", func(t *testing.T) {
		code, body := postGQL(saFull, nil,
			fmt.Sprintf(`mutation { deleteChannel(id: "gid://axonhub/Channel/%d") }`, ch.ID), nil)
		require.Equal(t, http.StatusOK, code, "body: %s", body)
		require.Contains(t, string(body), "read-only", "body: %s", body)
	})

	t.Run("owner JWT can query explicit projectID", func(t *testing.T) {
		jwtToken, err := authSvc.GenerateJWTToken(setupCtx, owner)
		require.NoError(t, err)
		code, body := postGQL(jwtToken, nil, queryStr, map[string]any{
			"filter": map[string]any{
				"projectID": fmt.Sprintf("gid://axonhub/Project/%d", proj2.ID),
				"startTime": winStart.Format(time.RFC3339),
				"endTime":   winEnd.Format(time.RFC3339),
			},
		})
		require.Equal(t, http.StatusOK, code, "body: %s", body)
		require.False(t, gjson.GetBytes(body, "errors").Exists(), "body: %s", body)
		item := gjson.GetBytes(body, "data.channelModelCacheRetentionStats.items.0")
		require.Equal(t, int64(101000), item.Get("totalInputTokens").Int())
		require.Equal(t, int64(40000), item.Get("totalCachedTokens").Int())
	})

	t.Run("owner JWT omitting project aggregates across all projects", func(t *testing.T) {
		jwtToken, err := authSvc.GenerateJWTToken(setupCtx, owner)
		require.NoError(t, err)
		code, body := postGQL(jwtToken, nil, queryStr, map[string]any{
			"filter": map[string]any{
				"startTime": winStart.Format(time.RFC3339),
				"endTime":   winEnd.Format(time.RFC3339),
			},
		})
		require.Equal(t, http.StatusOK, code, "body: %s", body)
		require.False(t, gjson.GetBytes(body, "errors").Exists(), "body: %s", body)
		item := gjson.GetBytes(body, "data.channelModelCacheRetentionStats.items.0")
		require.Equal(t, int64(6_000_001_000+101000), item.Get("totalInputTokens").Int())
	})

	t.Run("non-owner user with project read_requests and system read_channels stays isolated to authorized project", func(t *testing.T) {
		member := db.User.Create().
			SetEmail("member@test.local").
			SetPassword("hashed").
			SetFirstName("Proj").
			SetLastName("Member").
			SetIsOwner(false).
			SetScopes([]string{string(scopes.ScopeReadChannels)}).
			SaveX(setupCtx)
		db.UserProject.Create().
			SetUserID(member.ID).
			SetProjectID(proj2.ID).
			SetIsOwner(false).
			SetScopes([]string{string(scopes.ScopeReadRequests)}).
			SaveX(setupCtx)

		memberJWT, err := authSvc.GenerateJWTToken(setupCtx, member)
		require.NoError(t, err)

		// Authorized project via explicit projectID succeeds.
		code, body := postGQL(memberJWT, nil, queryStr, map[string]any{
			"filter": map[string]any{
				"projectID": fmt.Sprintf("gid://axonhub/Project/%d", proj2.ID),
				"startTime": winStart.Format(time.RFC3339),
				"endTime":   winEnd.Format(time.RFC3339),
			},
		})
		require.Equal(t, http.StatusOK, code, "body: %s", body)
		require.False(t, gjson.GetBytes(body, "errors").Exists(), "body: %s", body)
		item := gjson.GetBytes(body, "data.channelModelCacheRetentionStats.items.0")
		require.Equal(t, int64(101000), item.Get("totalInputTokens").Int())

		// Unauthorized projectID returns FORBIDDEN.
		code, body = postGQL(memberJWT, nil, queryStr, map[string]any{
			"filter": map[string]any{
				"projectID": fmt.Sprintf("gid://axonhub/Project/%d", proj1.ID),
				"startTime": winStart.Format(time.RFC3339),
				"endTime":   winEnd.Format(time.RFC3339),
			},
		})
		require.Equal(t, http.StatusOK, code, "body: %s", body)
		require.Equal(t, "FORBIDDEN", gjson.GetBytes(body, "errors.0.extensions.code").String(), "body: %s", body)

		// Omitting project context without system read_requests returns FORBIDDEN.
		code, body = postGQL(memberJWT, nil, queryStr, map[string]any{
			"filter": map[string]any{
				"startTime": winStart.Format(time.RFC3339),
				"endTime":   winEnd.Format(time.RFC3339),
			},
		})
		require.Equal(t, http.StatusOK, code, "body: %s", body)
		require.Equal(t, "FORBIDDEN", gjson.GetBytes(body, "errors.0.extensions.code").String(), "body: %s", body)
	})
}
