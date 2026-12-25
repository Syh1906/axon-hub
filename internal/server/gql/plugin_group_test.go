package gql

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
	"github.com/zhenzou/executors"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/api"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/db"
	"github.com/looplj/axonhub/internal/server/plugin"
	"github.com/looplj/axonhub/internal/server/scheduler"
)

type groupFixture struct {
	db      *ent.Client
	system  *biz.SystemService
	stats   *biz.ConsumptionService
	manager *plugin.Manager
	handler *GraphqlHandler
	owner   *ent.User
	project int
	groups  []int
}

func newGroupFixture(t *testing.T) *groupFixture {
	t.Helper()
	db := enttest.NewEntClient(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=0")
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	setup := authz.WithTestBypass(context.Background())
	cache := xcache.Config{Mode: xcache.ModeMemory}
	system := biz.NewSystemService(biz.SystemServiceParams{CacheConfig: cache, Ent: db})
	require.NoError(t, system.SetGeneralSettings(setup, biz.SystemGeneralSettings{Timezone: "Asia/Shanghai", CurrencyCode: "USD"}))
	manager, err := plugin.NewManager(plugin.ManagerParams{Client: db, Cache: cache})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Stop(context.Background())) })
	pkg, _, err := plugin.PackDirectory("../../../plugins/examples/group-reference")
	require.NoError(t, err)
	installed, err := manager.Install(setup, pkg, nil, nil)
	require.NoError(t, err)
	require.NoError(t, manager.Enable(setup, installed.Plugin.ID, []string{plugin.GrantGroupSettings, plugin.GrantGroupList, plugin.GrantGroupSummary, plugin.GrantGroupColumns}, nil))
	apiKeys := biz.NewAPIKeyService(biz.APIKeyServiceParams{Ent: db, CacheConfig: cache, SystemService: system, KeyPrefix: "ah"})
	t.Cleanup(apiKeys.Stop)
	stats := biz.NewConsumptionService(db, system, cache, biz.ConsumptionConfig{})
	owner := db.User.Create().SetEmail("group@example.test").SetFirstName("示例").SetPassword("unused-test-hash").SetIsOwner(true).SaveX(setup)
	project := db.Project.Create().SetName("示例项目").SaveX(setup)
	ch := db.Channel.Create().SetName("示例渠道").SetType("openai").SetBaseURL("https://example.test").SetSupportedModels([]string{"demo"}).SetDefaultTestModel("demo").SetCredentials(objects.ChannelCredentials{}).SaveX(setup)
	var groups []int
	for i, name := range []string{"研发组", "设计组", "运营组", "测试组"} {
		group := db.APIKeyGroup.Create().SetProjectID(project.ID).SetName(name).SaveX(setup)
		groups = append(groups, group.ID)
		if i == 3 {
			continue
		}
		key := db.APIKey.Create().SetName(name).SetKey("fixture-not-a-credential-" + name).SetUserID(owner.ID).SetProjectID(project.ID).SetGroupRef(group.ID).SaveX(setup)
		req := db.Request.Create().SetProjectID(project.ID).SetAPIKeyID(key.ID).SetChannelID(ch.ID).SetModelID("demo").SetStatus("completed").SetRequestBody([]byte("{}")).SetCreatedAt(time.Now().UTC()).SaveX(setup)
		db.UsageLog.Create().SetRequestID(req.ID).SetProjectID(project.ID).SetChannelID(ch.ID).SetAPIKeyID(key.ID).SetModelID("demo").SetTotalTokens(1000).SetPromptTokens(1000).SetTotalCost([]float64{186.5, 92, 48}[i]).SaveX(setup)
	}
	executor := executors.NewPoolScheduleExecutor()
	tasks := scheduler.New(executor)
	require.NoError(t, stats.RegisterScheduledTasks(setup, tasks))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tasks.Shutdown(ctx)
		require.NoError(t, executor.Shutdown(ctx))
	})
	h := NewGraphqlHandlers(Dependencies{Ent: db, APIKeyService: apiKeys, SystemService: system, PluginManager: manager, ConsumptionService: stats})
	return &groupFixture{db: db, system: system, stats: stats, manager: manager, handler: h, owner: owner, project: project.ID, groups: groups}
}

func (f *groupFixture) as(ctx context.Context, user *ent.User) context.Context {
	ctx = contexts.WithUser(authz.NewUserContext(ent.NewContext(ctx, f.db), user.ID), user)
	return contexts.WithProjectID(ctx, f.project)
}

func TestPluginGroupReadAfterWrite(t *testing.T) {
	f := newGroupFixture(t)
	setup := authz.WithTestBypass(t.Context())
	// The replica knows the installation and group but has not received the write.
	lag := "file:" + t.Name() + "-replica?mode=memory&cache=shared&_fk=0"
	replica := enttest.NewEntClient(t, "sqlite3", lag)
	defer replica.Close()
	row := f.db.Plugin.Query().OnlyX(setup)
	replica.Plugin.Create().SetPluginID(row.PluginID).SetManifest(row.Manifest).SetName(row.Name).SetVersion(row.Version).
		SetPackageSha256(row.PackageSha256).SetGrantedPermissions(row.GrantedPermissions).SetEnabled(true).ExecX(setup)
	g := replica.APIKeyGroup.Create().SetProjectID(f.project).SetName("研发组").SaveX(setup)
	require.Equal(t, f.groups[0], g.ID)
	router := db.NewEntClient(db.Config{
		Dialect: "sqlite3", DSN: "file:" + t.Name() + "?mode=memory&cache=shared&_fk=0",
		ReadReplica: db.ReadReplicaConfig{DSN: lag}, DisableAutoMigration: true, DisableSQLiteAutoWAL: true,
	})
	defer router.Close()
	ctx := ent.NewContext(f.as(t.Context(), f.owner), router)
	a := f.manager.UIEntries().Actions[0]
	action := plugin.GroupAction{PluginID: a.PluginID, Key: a.Key, Revision: a.Revision, ProjectID: f.project}
	start := time.Now().UTC()
	monthly := &biz.ConsumptionResult{Timezone: "UTC", RangeStart: &start, Entries: []*biz.ConsumptionEntry{{ID: objects.GUID{ID: g.ID}}}}
	before, err := f.manager.GroupReport(ctx, objects.GroupColumnsSlot, monthly, nil)
	require.NoError(t, err)
	change := &plugin.GroupChange{GroupID: g.ID, Value: objects.JSONRawMessage(`{"reference":20}`)}
	_, err = f.manager.SaveGroupConfigs(ctx, action, []*plugin.GroupChange{change}, nil)
	require.NoError(t, err)
	read, err := f.manager.GroupConfigs(ctx, action, []int{g.ID})
	require.NoError(t, err)
	require.JSONEq(t, string(change.Value), string(read[0].Value))
	require.ErrorIs(t, f.manager.CheckGroupRevision(ctx, objects.GroupColumnsSlot, before.Revision), biz.ErrRankingChanged)
	_, err = f.manager.GroupReport(ctx, objects.GroupColumnsSlot, monthly, &plugin.GroupExport{Revision: before.Revision, Locale: "zh"})
	require.ErrorIs(t, err, biz.ErrRankingChanged)

	// 从库滞后且移组前后的更新时间相同时，两个组的月度摘要都应反映主库的归属。
	cache := xcache.Config{Mode: xcache.ModeMemory}
	stats := biz.NewConsumptionService(router, f.system, cache, biz.ConsumptionConfig{})
	keys := biz.NewAPIKeyService(biz.APIKeyServiceParams{Ent: router, SystemService: f.system, CacheConfig: cache, KeyPrefix: "ah"})
	defer keys.Stop()
	month := func(group int, cost float64) time.Time {
		t.Helper()
		result, err := keys.ManagedGroupMonth(ctx, stats, group)
		require.NoError(t, err)
		require.Len(t, result.Entries, 1)
		require.Equal(t, group, result.Entries[0].ID.ID)
		require.Equal(t, cost, result.Entries[0].Metrics.TotalCost)
		return result.ResolvedAt
	}
	stamp := time.Now().UTC()
	f.db.APIKey.Update().SetUpdatedAt(stamp).ExecX(setup)
	first := month(g.ID, 186.5)
	require.True(t, first.Equal(month(f.groups[1], 92)))
	f.db.APIKey.Update().Where(apikey.GroupRefEQ(g.ID)).SetGroupRef(f.groups[1]).SetUpdatedAt(stamp).ExecX(setup)
	updated := month(g.ID, 0)
	require.True(t, updated.Equal(month(f.groups[1], 278.5)))
}

func TestPluginGroupGraphQL(t *testing.T) {
	f := newGroupFixture(t)
	viewer := f.db.User.Create().SetEmail("viewer@example.test").SetPassword("unused-test-hash").SetFirstName("Viewer").SaveX(authz.WithTestBypass(t.Context()))
	run := func(user *ent.User, query string, variables map[string]any) map[string]any {
		body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(body)).WithContext(f.as(t.Context(), user))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		f.handler.Graphql.ServeHTTP(rec, req)
		require.Equal(t, 200, rec.Code, rec.Body.String())
		var response map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		return response
	}
	action := f.manager.UIEntries().Actions[0]
	require.NoError(t, f.system.SetSecretKey(authz.WithTestBypass(t.Context()), rand.Text()))
	grant := run(f.owner, `query{plugins{pluginID manifestGroupAccess}}`, nil)
	require.NotContains(t, grant, "errors")
	access := grant["data"].(map[string]any)["plugins"].([]any)[0].(map[string]any)["manifestGroupAccess"].(map[string]any)
	require.Equal(t, true, access["actions"].([]any)[0].(map[string]any)["supportsBatch"])
	fields := access["fields"].([]any)
	require.Len(t, fields, 3)
	require.Equal(t, "unpriced", fields[2].(map[string]any)["key"])
	require.Equal(t, true, fields[2].(map[string]any)["export"])
	require.Empty(t, fields[2].(map[string]any)["slots"])
	session := `mutation($group:PluginGroupActionInput!){createPluginUISession(pluginID:"example.group-reference",entry:"ui/index.html",groupAction:$group){serverTime}}`
	group := map[string]any{"group": map[string]any{"key": action.Key, "revision": action.Revision}}
	require.Contains(t, run(viewer, session, group), "errors")
	require.NotContains(t, run(f.owner, session, group), "errors")
	require.Contains(t, run(f.owner, session, map[string]any{"group": map[string]any{"key": action.Key, "revision": "old"}}), "errors")
	args := map[string]any{"revision": action.Revision, "changes": []any{map[string]any{"groupID": f.groups[0], "version": "", "value": map[string]any{"reference": 42.5}}}}
	save := `mutation($revision:String!,$changes:[PluginGroupChangeInput!]!){savePluginGroupConfigs(pluginID:"example.group-reference",action:"reference",revision:$revision,changes:$changes){status value version}}`
	code := func(response map[string]any) any {
		require.Contains(t, response, "errors")
		return response["errors"].([]any)[0].(map[string]any)["extensions"].(map[string]any)["code"]
	}
	require.Equal(t, "GROUP_ACCESS_UNAVAILABLE", code(run(viewer, save, args)))
	expired := strings.Replace(save, "changes:$changes", `changes:$changes,validUntil:"2000-01-01T00:00:00Z"`, 1)
	require.Equal(t, "GROUP_PREVIEW_EXPIRED", code(run(f.owner, expired, args)))
	require.Equal(t, "GROUP_ACTION_CHANGED", code(run(f.owner, save, map[string]any{"revision": "old", "changes": args["changes"]})))
	saved := run(f.owner, save, args)
	require.NotContains(t, saved, "errors")
	require.Equal(t, "saved", saved["data"].(map[string]any)["savePluginGroupConfigs"].([]any)[0].(map[string]any)["status"])
	list := `query{managedKeyGroups(search:"研发组",limit:1){items{id} pluginColumns}}`
	reader := f.db.User.Create().SetEmail("reader@example.test").SetPassword("unused-test-hash").SetFirstName("Reader").
		SetScopes([]string{"read_api_keys"}).SaveX(authz.WithTestBypass(t.Context()))
	require.Equal(t, "GROUP_ACCESS_UNAVAILABLE", code(run(reader, save, args)))
	listing := run(reader, list, nil)
	require.NotContains(t, listing, "errors")
	page := listing["data"].(map[string]any)["managedKeyGroups"].(map[string]any)
	columns := page["pluginColumns"].(map[string]any)
	require.NotEmpty(t, columns["validUntil"])
	block := columns["blocks"].([]any)[0].(map[string]any)
	require.Len(t, block["fields"], 1)
	require.Equal(t, []any{[]any{42.5}}, block["rows"])
	require.NotContains(t, block, "config")
	require.Contains(t, run(viewer, list, nil), "errors")
	query := `query($id:Int!){pluginGroupSummary(groupRef:$id) managedGroupUsageMeta(groupRef:$id){hasPluginSummary}}`
	vars := map[string]any{"id": f.groups[0]}
	require.Contains(t, run(viewer, query, vars), "errors")
	data := run(f.owner, query, vars)
	require.NotContains(t, data, "errors")
	summary := data["data"].(map[string]any)["pluginGroupSummary"].(map[string]any)
	require.Equal(t, []any{186.5, 42.5}, summary["blocks"].([]any)[0].(map[string]any)["rows"].([]any)[0])
	second := run(f.owner, query, map[string]any{"id": f.groups[1]})
	require.NotContains(t, second, "errors")
	other := second["data"].(map[string]any)["pluginGroupSummary"].(map[string]any)
	require.Equal(t, summary["asOf"], other["asOf"])
	require.Equal(t, []any{[]any{92.0, nil}}, other["blocks"].([]any)[0].(map[string]any)["rows"])
	empty := run(f.owner, query, map[string]any{"id": f.groups[3]})
	require.NotContains(t, empty, "errors")
	emptySummary := empty["data"].(map[string]any)["pluginGroupSummary"].(map[string]any)
	require.Equal(t, []any{0.0, nil}, emptySummary["blocks"].([]any)[0].(map[string]any)["rows"].([]any)[0])
	rank := `query($asOf:Time){consumptionRankedPage(input:{dimension:API_KEY_GROUP,metric:COST,period:MONTH},projectUsage:false,offset:0,descending:true,asOf:$asOf){pending resolvedAt groupReport result{revision entries{name metrics{totalCost}}}}}`
	cursor := map[string]any{}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		result := run(f.owner, rank, cursor)
		require.NotContains(t, result, "errors")
		page := result["data"].(map[string]any)["consumptionRankedPage"].(map[string]any)
		if page["pending"] == true {
			cursor["asOf"] = page["resolvedAt"]
			time.Sleep(100 * time.Millisecond)
			continue
		}
		block := page["groupReport"].(map[string]any)["blocks"].([]any)[0].(map[string]any)
		require.Equal(t, []any{42.5}, block["rows"].([]any)[0])
		revision := page["groupReport"].(map[string]any)["revision"]
		download := func() *httptest.ResponseRecorder {
			body := fmt.Sprintf(`{"dimension":"API_KEY_GROUP","metric":"COST","period":"MONTH","details":true,"descending":true,"groupRevision":"%s","snapshot":{"asOf":"%s","revision":"%s","currency":"USD","timezone":"Asia/Shanghai"},"workbook":{"locale":"zh","entity":"分组","columns":[{"key":"totalCost","title":"成本"}]}}`, revision, page["resolvedAt"], page["result"].(map[string]any)["revision"])
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/admin/leaderboard/export", bytes.NewBufferString(body)).WithContext(f.as(t.Context(), f.owner))
			api.NewLeaderboardExportHandler(f.stats, f.manager).Download(c)
			return rec
		}
		rec := download()
		require.Equal(t, http.StatusOK, rec.Code)
		book, err := excelize.OpenReader(rec.Body)
		require.NoError(t, err)
		defer book.Close()
		cell := func(sheet, addr string) string {
			value, err := book.GetCellValue(sheet, addr, excelize.Options{RawCellValue: true})
			require.NoError(t, err)
			return value
		}
		require.Equal(t, "参考值", cell("排行榜", "E5"))
		require.Equal(t, "未计价请求数", cell("排行榜", "F5"))
		require.Equal(t, "42.5", cell("排行榜", "E6"))
		require.Equal(t, "186.5", cell("排行榜", "D6"))
		require.Empty(t, cell("模型明细", "F5"))
		revision = ""
		require.Equal(t, http.StatusConflict, download().Code)
		require.NoError(t, f.manager.Disable(authz.WithTestBypass(t.Context()), f.manager.Current().ByPluginID(action.PluginID).ID))
		require.Equal(t, http.StatusOK, download().Code)
		revision = page["groupReport"].(map[string]any)["revision"]
		require.Equal(t, http.StatusConflict, download().Code)
		return
	}
	t.Fatal("monthly ranking stayed pending")
}
