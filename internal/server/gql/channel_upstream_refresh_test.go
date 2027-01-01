package gql

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/99designs/gqlgen/client"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channelupstreamstatus"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/biz/upstream"
	"github.com/looplj/axonhub/internal/server/middleware"
)

func TestUpstreamRefreshDiscardsReplacedManagementAddress(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	newProvider := func(balance int, wait bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/status":
				if wait {
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				fmt.Fprint(w, `{"success":true,"data":{"quota_per_unit":1,"quota_display_type":"USD"}}`)
			case "/api/usage/token/":
				fmt.Fprintf(w, `{"success":true,"data":{"object":"token_usage","total_available":%d,"total_granted":%d,"total_used":0}}`, balance, balance)
			default:
				http.NotFound(w, r)
			}
		}))
	}
	oldAddress, newAddress := newProvider(10, true), newProvider(20, false)
	defer oldAddress.Close()
	defer newAddress.Close()
	db := enttest.NewEntClient(t, "sqlite3", "file:refresh-management-address?mode=memory&cache=shared&_fk=0")
	defer db.Close()
	ctx := authz.WithTestBypass(context.Background())
	const key = "fixture-management-key"
	ch := db.Channel.Create().SetName("management-address").SetType("gemini").SetBaseURL(oldAddress.URL).
		SetCredentials(objects.ChannelCredentials{APIKeys: []string{key}}).SetSupportedModels([]string{"model"}).SetDefaultTestModel("model").
		SetSettings(&objects.ChannelSettings{Upstream: &objects.ChannelUpstreamSettings{NewAPIManagementURL: oldAddress.URL}}).SaveX(ctx)
	oldWorker, newWorker := biz.NewChannelServiceForTest(db), biz.NewChannelServiceForTest(db)
	defer oldWorker.Stop()
	defer newWorker.Stop()
	defer unblock()
	h := NewGraphqlHandlers(Dependencies{Ent: db, ChannelService: oldWorker})
	gql := client.New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.Graphql.ServeHTTP(w, r.WithContext(authz.WithTestBypass(r.Context())))
	}))
	var response struct {
		RefreshChannelUpstreams struct {
			Refreshed, Skipped, Failed int
			Channels                   []struct {
				Settings struct {
					NewAPIManagementURL   string
					ManagementURLRevision int
				}
				Keys []struct {
					Snapshot struct{ Balances []struct{ Amount float64 } }
				}
			}
		}
	}
	keyRef := upstream.KeyRef(key)
	id := fmt.Sprintf("gid://axonhub/Channel/%d", ch.ID)
	done := make(chan error, 1)
	go func() {
		done <- gql.Post(`mutation($id: ID!, $key: String!) {
			refreshChannelUpstreams(channelIds: [$id], keyRef: $key, force: true, includeDisabled: true) {
				refreshed skipped failed channels { settings { newAPIManagementURL managementURLRevision } keys { snapshot { balances { amount } } } }
			}
		}`, &response, client.Var("id", id), client.Var("key", keyRef))
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("refresh ended before contacting the old address: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not contact the old address")
	}
	var saved struct {
		SetChannelNewAPIManagementURL struct {
			Settings struct{ ManagementURLRevision int }
		}
	}
	require.NoError(t, gql.Post(`mutation($id: ID!, $url: String!) {
		setChannelNewAPIManagementURL(channelId: $id, url: $url) { settings { managementURLRevision } }
	}`, &saved, client.Var("id", id), client.Var("url", newAddress.URL)))
	require.Equal(t, 1, saved.SetChannelNewAPIManagementURL.Settings.ManagementURLRevision)
	fresh, err := newWorker.RefreshChannelUpstreams(ctx, []int{ch.ID}, true, true, &keyRef, false)
	require.NoError(t, err)
	require.Equal(t, "20", fresh.Channels[0].Keys[0].Snapshot.Balances[0].Amount.String())
	unblock()
	require.NoError(t, <-done)
	result := response.RefreshChannelUpstreams
	require.Equal(t, 1, result.Skipped)
	require.Zero(t, result.Refreshed)
	require.Zero(t, result.Failed)
	require.Equal(t, newAddress.URL, result.Channels[0].Settings.NewAPIManagementURL)
	require.Equal(t, 1, result.Channels[0].Settings.ManagementURLRevision)
	require.Equal(t, 20.0, result.Channels[0].Keys[0].Snapshot.Balances[0].Amount)
	stored, err := newWorker.ChannelUpstreamStates(ctx, []int{ch.ID})
	require.NoError(t, err)
	require.Equal(t, "20", stored[0].Keys[0].Snapshot.Balances[0].Amount.String())
}

func TestUpstreamRefreshGraphQLCommitsEachKeyOutsideRequestTransaction(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") == "Bearer fixture-slow" {
			<-r.Context().Done()
			return
		}
		switch r.URL.Path {
		case "/v1/usage":
			_, _ = w.Write([]byte(`{"isValid":true,"balance":12}`))
		case "/v1/sub2api/billing":
			_ = json.NewEncoder(w).Encode(map[string]any{"object": "sub2api.key_billing", "schema_version": 1, "billing_scope": "token", "effective_rate_multiplier": 0.5, "observed_at": time.Now().UTC().Format(time.RFC3339)})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	db := enttest.NewEntClient(t, "sqlite3", "file:upstream-gql-refresh?mode=memory&cache=shared&_fk=0")
	defer db.Close()
	ctx := authz.WithTestBypass(context.Background())
	keys := []string{"fixture-first", "fixture-slow", "fixture-last"}
	ch := db.Channel.Create().SetName("refresh").SetType("openai").SetBaseURL(server.URL).
		SetCredentials(objects.ChannelCredentials{APIKeys: keys}).SetSupportedModels([]string{"model"}).SetDefaultTestModel("model").SaveX(ctx)
	var transactionalReads atomic.Int32
	db.ChannelUpstreamStatus.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			if ent.TxFromContext(ctx) != nil {
				transactionalReads.Add(1)
			}
			return next.Query(ctx, query)
		})
	}))
	svc := biz.NewChannelServiceForTest(db)
	defer svc.Stop()
	handler := NewGraphqlHandlers(Dependencies{Ent: db, ChannelService: svc})
	router := gin.New()
	// 缩短真实路由中间件的预算，避免测试等待默认 30 秒。
	router.Use(middleware.WithTimeout(2500 * time.Millisecond))
	router.Any("/*path", func(c *gin.Context) {
		handler.Graphql.ServeHTTP(c.Writer, c.Request.WithContext(authz.WithTestBypass(c.Request.Context())))
	})
	gql := client.New(router)
	query := `mutation Refresh($ids: [ID!]!, $key: String!) { refreshChannelUpstreams(channelIds: $ids, keyRef: $key, force: true, includeDisabled: true) { refreshed failed } }`
	id := fmt.Sprintf("gid://axonhub/Channel/%d", ch.ID)
	for index, key := range keys {
		var response struct {
			RefreshChannelUpstreams struct{ Refreshed, Failed int }
		}
		err := gql.Post(query, &response, client.Var("ids", []string{id}), client.Var("key", upstream.KeyRef(key)))
		require.NoError(t, err)
		require.Equal(t, 1, response.RefreshChannelUpstreams.Refreshed)
		if index == 1 {
			require.Equal(t, 1, response.RefreshChannelUpstreams.Failed)
		} else {
			require.Zero(t, response.RefreshChannelUpstreams.Failed)
		}
	}
	require.Zero(t, transactionalReads.Load(), "读取刷新前后的状态均应在请求级事务之外")
	rows := db.ChannelUpstreamStatus.Query().Order(ent.Asc(channelupstreamstatus.FieldID)).AllX(ctx)
	require.Len(t, rows, 3)
	require.Equal(t, objects.UpstreamQuerySuccess, rows[0].Snapshot.RateState)
	require.Equal(t, objects.UpstreamQueryError, rows[1].Snapshot.RateState)
	require.Equal(t, objects.UpstreamQuerySuccess, rows[2].Snapshot.RateState)
	var response any
	require.Error(t, gql.Post(query, &response, client.Var("ids", []string{id, id}), client.Var("key", upstream.KeyRef(keys[0]))))
	require.Error(t, gql.Post(query, &response, client.Var("ids", []string{id}), client.Var("key", "removed-key")))
}

func TestAccountBalanceRefreshRechecksKeyConfig(t *testing.T) {
	var calls atomic.Int32
	var unavailable atomic.Bool
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if unavailable.Load() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/usage" {
			_, _ = w.Write([]byte(`{"isValid":true,"balance":12}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer provider.Close()
	db := enttest.NewEntClient(t, "sqlite3", "file:balance-refresh-config?mode=memory&cache=shared&_fk=0")
	defer db.Close()
	db.ChannelUpstreamStatus.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			require.Nil(t, ent.TxFromContext(ctx), "外部查询不能占用请求级数据库事务")
			return next.Query(ctx, query)
		})
	}))
	ctx := authz.WithTestBypass(context.Background())
	keys := []string{"fixture-one", "fixture-two"}
	first, second := upstream.KeyRef(keys[0]), upstream.KeyRef(keys[1])
	settings := &objects.ChannelSettings{KeySettings: []objects.ChannelKeySettings{
		{KeyRef: first, AccountRef: "wallet"}, {KeyRef: second, AccountRef: "wallet"},
	}}
	account := objects.UpstreamAccountCredentials{Ref: "wallet", Provider: objects.UpstreamProviderSub2API}
	ch := db.Channel.Create().SetName("balance-refresh-config").SetType("openai").SetBaseURL(provider.URL).
		SetCredentials(objects.ChannelCredentials{APIKeys: keys}).SetSupportedModels([]string{"model"}).SetDefaultTestModel("model").
		SetSettings(settings).SetUpstreamCredentials(&objects.ChannelUpstreamCredentials{Accounts: []objects.UpstreamAccountCredentials{account}}).SaveX(ctx)
	svc := biz.NewChannelServiceForTest(db)
	defer svc.Stop()
	h := NewGraphqlHandlers(Dependencies{Ent: db, ChannelService: svc})
	gql := client.New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.Graphql.ServeHTTP(w, r.WithContext(authz.WithTestBypass(r.Context())))
	}))
	id := fmt.Sprintf("gid://axonhub/Channel/%d", ch.ID)
	const query = `mutation Refresh($id: ID!, $key: String!, $assigned: Boolean!) {
		refreshChannelUpstreams(channelIds: [$id], keyRef: $key, force: true, includeDisabled: true, assignedOnly: $assigned) { refreshed skipped failed }
	}`
	check := func(key string, assignedOnly bool, refreshed, skipped int) {
		t.Helper()
		before := calls.Load()
		var response struct {
			RefreshChannelUpstreams struct{ Refreshed, Skipped, Failed int }
		}
		require.NoError(t, gql.Post(query, &response, client.Var("id", id), client.Var("key", key), client.Var("assigned", assignedOnly)))
		require.Equal(t, refreshed, response.RefreshChannelUpstreams.Refreshed)
		require.Equal(t, skipped, response.RefreshChannelUpstreams.Skipped)
		require.Zero(t, response.RefreshChannelUpstreams.Failed)
		if skipped > 0 {
			require.Equal(t, before, calls.Load(), "跳过的 Key 不能向上游发出请求")
		} else {
			require.Greater(t, calls.Load(), before)
		}
	}
	check(first, true, 1, 0)
	checkChannel := func(wantCalls int) {
		t.Helper()
		before := calls.Load()
		var response struct {
			RefreshAssignedChannelUpstreams struct {
				Refreshed, Skipped, Failed      int
				RemainingKeyRefs, FailedKeyRefs []string
				Channels                        []struct{ RefreshDue bool }
			}
		}
		require.NoError(t, gql.Post(`mutation($id: ID!) {
			refreshAssignedChannelUpstreams(channelId: $id, force: true, includeDisabled: true) {
				refreshed skipped failed remainingKeyRefs failedKeyRefs channels { refreshDue }
			}
		}`, &response, client.Var("id", id)))
		result := response.RefreshAssignedChannelUpstreams
		require.Empty(t, result.RemainingKeyRefs)
		require.Empty(t, result.FailedKeyRefs)
		require.Zero(t, result.Failed)
		require.False(t, result.Channels[0].RefreshDue)
		require.Equal(t, wantCalls, int(calls.Load()-before))
	}
	checkChannel(4)
	ch.Update().SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: keys[1], DisabledAt: time.Now()}}).ExecX(ctx)
	checkChannel(2)
	check(second, true, 0, 1)
	check(second, false, 1, 0)
	settings.KeySettings = settings.KeySettings[:1]
	ch.Update().ClearDisabledAPIKeys().SetSettings(settings).ExecX(ctx)
	checkChannel(2)
	check(second, true, 0, 1)
	ch.Update().SetCredentials(objects.ChannelCredentials{APIKeys: keys[:1]}).ExecX(ctx)
	check(second, true, 0, 1)
	settings.Upstream = &objects.ChannelUpstreamSettings{Enabled: true, RefreshIntervalMinutes: 10}
	ch.Update().SetSettings(settings).ExecX(ctx)
	unavailable.Store(true)
	checkChannel(2)
	unavailable.Store(false)
	before := calls.Load()
	page := func(force bool) int {
		t.Helper()
		var response struct{ RefreshAssignedChannelUpstreams struct{ Refreshed int } }
		require.NoError(t, gql.Post(`mutation($id: ID!, $force: Boolean!) {
			refreshAssignedChannelUpstreams(channelId: $id, force: $force) { refreshed }
		}`, &response, client.Var("id", id), client.Var("force", force)))
		return response.RefreshAssignedChannelUpstreams.Refreshed
	}
	require.Zero(t, page(false))
	require.Equal(t, before, calls.Load())
	require.Equal(t, 1, page(true), "手动整页刷新应重新查询已恢复的接口")
	require.Equal(t, before+2, calls.Load())
	settings.Upstream.Enabled = false
	ch.Update().SetSettings(settings).ExecX(ctx)
	require.Zero(t, page(true), "整页刷新仍然跳过已关闭同步的渠道")
	require.Equal(t, before+2, calls.Load())
}
