package plugin

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestGroupSessionInstallation(t *testing.T) {
	m := newTestManager(t, newPluginDB(t))
	ctx := pluginCtx()
	pkg, _, err := PackDirectory("../../../plugins/examples/group-reference")
	require.NoError(t, err)
	install := func() int {
		row := installUI(t, m, pkg)
		require.NoError(t, m.Enable(ctx, row.ID, []string{GrantGroupSettings}, nil))
		return row.ID
	}
	id := install()
	a := m.UIEntries().Actions[0]
	group := GroupAction{a.PluginID, a.Key, a.Revision, 1}
	secret := rand.Text()
	open := func() (*UISession, error) {
		return m.NewUISession(ctx, secret, a.PluginID, a.Effect.Entry, 7, false, &group)
	}
	before := time.Now()
	session, err := open()
	require.NoError(t, err)
	require.False(t, session.ServerTime.Before(before))
	status := func() int {
		rec := httptest.NewRecorder()
		ServePluginUI(rec, httptest.NewRequest(http.MethodGet, "/", nil), PluginUIRequest{
			Manager: m, Secret: secret, Token: session.Token, Path: "/" + a.Effect.Entry,
		})
		return rec.Code
	}
	require.Equal(t, http.StatusOK, status())
	require.NoError(t, m.Enable(ctx, id, nil, nil))
	_, err = open()
	require.Error(t, err)
	require.Equal(t, http.StatusForbidden, status())
	require.NoError(t, m.Delete(ctx, id))
	require.NotEqual(t, id, install())
	_, err = open()
	require.Error(t, err)
	require.Equal(t, http.StatusForbidden, status())
}

func TestGroupConfigAndReports(t *testing.T) {
	db := newPluginDB(t)
	m := newTestManager(t, db)
	ctx := pluginCtx()
	zip, _, err := PackDirectory("../../../plugins/examples/group-reference")
	require.NoError(t, err)
	installed := installUI(t, m, zip)
	require.NoError(t, m.Enable(ctx, installed.ID, nil, nil))
	require.Empty(t, m.UIEntries().Actions)
	require.Empty(t, m.UIEntries().GroupLeaderboardRevision)
	require.NoError(t, m.Enable(ctx, installed.ID, []string{GrantGroupSettings, GrantGroupSummary, GrantGroupColumns}, nil))
	entries := m.UIEntries()
	require.Len(t, entries.Actions, 1)
	action := entries.Actions[0]
	require.True(t, action.SupportsBatch)
	require.NotEmpty(t, entries.GroupLeaderboardRevision)
	first := db.APIKeyGroup.Create().SetProjectID(1).SetName("A").SaveX(ctx)
	second := db.APIKeyGroup.Create().SetProjectID(1).SetName("B").SaveX(ctx)
	other := db.APIKeyGroup.Create().SetProjectID(2).SetName("A").SaveX(ctx)
	target := GroupAction{action.PluginID, action.Key, action.Revision, 1}
	read, err := m.GroupConfigs(ctx, target, []int{first.ID, second.ID, other.ID})
	require.NoError(t, err)
	require.Nil(t, read[0].Value)
	require.Equal(t, "missing", read[2].Status)
	require.Empty(t, read[2].Name)
	_, err = m.GroupConfigs(ctx, target, []int{first.ID, first.ID})
	require.Error(t, err)
	_, err = m.GroupConfigs(ctx, target, make([]int, 101))
	require.Error(t, err)
	_, err = m.KVGet(ctx, action.PluginID, installed.ID, GroupStorageNamespace, GroupStorageKey(1, first.ID))
	require.Error(t, err)
	payload := []*GroupChange{{GroupID: first.ID, Value: objects.JSONRawMessage(`{"reference":0}`)}, {GroupID: other.ID, Value: objects.JSONRawMessage(`{"reference":1}`)}}
	_, err = m.SaveGroupConfigs(ctx, target, payload, new(time.Now().Add(-time.Hour)))
	require.ErrorContains(t, err, "expired")
	saved, err := m.SaveGroupConfigs(ctx, target, payload, nil)
	require.NoError(t, err)
	require.Equal(t, "saved", saved[0].Status)
	require.Equal(t, "missing", saved[1].Status)
	payload[1].GroupID = second.ID
	saved, err = m.SaveGroupConfigs(ctx, target, payload, nil)
	require.NoError(t, err)
	require.Equal(t, "conflict", saved[0].Status)
	require.Equal(t, "saved", saved[1].Status)
	now := time.Now().UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	result := &biz.ConsumptionResult{CurrencyCode: "USD", Timezone: "UTC", RangeStart: &start, RangeEnd: start.AddDate(0, 1, 0), ResolvedAt: now}
	for _, id := range []int{first.ID, other.ID, second.ID} {
		result.Entries = append(result.Entries, &biz.ConsumptionEntry{ID: objects.GUID{ID: id}, Metrics: biz.ConsumptionMetrics{TotalCost: 10.25}})
	}
	summary, err := m.GroupReport(ctx, objects.GroupSummarySlot, result, nil)
	require.NoError(t, err)
	require.False(t, summary.Unavailable)
	require.Equal(t, [][]any{{10.25, 0.0}, {10.25, nil}, {10.25, 1.0}}, summary.Blocks[0].Rows)
	report, err := m.GroupReport(ctx, objects.GroupColumnsSlot, result, nil)
	require.NoError(t, err)
	require.Equal(t, [][]any{{0.0}, {nil}, {1.0}}, report.Blocks[0].Rows)
	require.Equal(t, "参考值", report.Blocks[0].Fields[0].Title.Localize("zh"))
	result.Entries[2].Metrics.UnpricedRequestCount = 2
	incomplete := *result
	incomplete.Entries = result.Entries[2:]
	summary, err = m.GroupReport(ctx, objects.GroupSummarySlot, &incomplete, nil)
	require.NoError(t, err)
	require.Equal(t, 2, summary.Unpriced)
	require.Equal(t, [][]any{{nil, 1.0}}, summary.Blocks[0].Rows)
	workbook, err := m.GroupReport(ctx, objects.GroupColumnsSlot, result, &GroupExport{Revision: report.Revision, Locale: "zh"})
	require.NoError(t, err)
	require.Equal(t, [][]any{{0.0, 0.0}, {nil, 0.0}, {1.0, 2.0}}, workbook.Blocks[0].Rows)
	payload[0].Version = saved[0].Version
	payload[0].Value = objects.JSONRawMessage(`{"reference":4}`)
	_, err = m.SaveGroupConfigs(ctx, target, payload[:1], nil)
	require.NoError(t, err)
	_, err = m.GroupReport(ctx, objects.GroupColumnsSlot, result, &GroupExport{Revision: report.Revision, Locale: "zh"})
	require.ErrorIs(t, err, biz.ErrRankingChanged)
	require.NoError(t, m.Disable(ctx, installed.ID))
	_, err = m.SaveGroupConfigs(ctx, target, payload[:1], nil)
	require.Error(t, err)
	require.Nil(t, m.GroupReportJSON(ctx, objects.GroupSummarySlot, result))
	require.ErrorIs(t, m.CheckGroupRevision(ctx, objects.GroupColumnsSlot, report.Revision), biz.ErrRankingChanged)
}

func TestGroupReportBatchBoundaries(t *testing.T) {
	db := newPluginDB(t)
	m := newTestManager(t, db)
	ctx := pluginCtx()
	zip, _, err := PackDirectory("../../../plugins/examples/group-reference")
	require.NoError(t, err)
	installed := installUI(t, m, zip)
	require.NoError(t, m.Enable(ctx, installed.ID, []string{GrantGroupSettings, GrantGroupColumns}, nil))
	action := m.UIEntries().Actions[0]
	target := GroupAction{action.PluginID, action.Key, action.Revision, 1}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	result := &biz.ConsumptionResult{Timezone: "UTC", RangeStart: &start, RangeEnd: start.AddDate(0, 1, 0)}
	filter := biz.ConsumptionFilter{Dimension: biz.ConsumptionDimensionAPIKeyGroup, Metric: biz.ConsumptionMetricCost, Period: biz.ConsumptionPeriodCustom}
	require.True(t, IsGroupMonth(filter, result))
	october := time.Date(2023, 10, 1, 4, 0, 0, 0, time.UTC)
	require.True(t, IsGroupMonth(filter, &biz.ConsumptionResult{
		Timezone: "America/Asuncion", RangeStart: &october, RangeEnd: time.Date(2023, 11, 1, 3, 0, 0, 0, time.UTC),
	}))
	result.RangeEnd = start.AddDate(0, 0, 1)
	require.False(t, IsGroupMonth(filter, result))
	result.RangeEnd = start.AddDate(0, 1, 0)
	var changes []*GroupChange
	var ids []int
	for i := range 101 {
		g := db.APIKeyGroup.Create().SetName(fmt.Sprintf("group-%d", i)).SetProjectID(1).SaveX(ctx)
		ids = append(ids, g.ID)
		changes = append(changes, &GroupChange{GroupID: g.ID, Value: objects.JSONRawMessage(fmt.Sprintf(`{"reference":%d}`, i))})
	}
	_, err = m.SaveGroupConfigs(ctx, target, changes, nil)
	require.ErrorContains(t, err, "100")
	for _, batch := range [][]*GroupChange{changes[:100], changes[100:]} {
		rows, err := m.SaveGroupConfigs(ctx, target, batch, nil)
		require.NoError(t, err)
		require.Len(t, rows, len(batch))
		for _, row := range rows {
			require.Equal(t, "saved", row.Status)
		}
	}
	rows, err := m.GroupConfigs(ctx, target, ids[25:75])
	require.NoError(t, err)
	require.Len(t, rows, 50)
	require.Equal(t, ids[25], rows[0].GroupID)
	for i := len(ids) - 1; i >= 0; i-- {
		result.Entries = append(result.Entries, &biz.ConsumptionEntry{ID: objects.GUID{ID: ids[i]}})
	}
	page, err := m.GroupReport(ctx, objects.GroupColumnsSlot, result, nil)
	require.NoError(t, err)
	require.Len(t, page.Blocks[0].Rows, len(ids))
	export, err := m.GroupReport(ctx, objects.GroupColumnsSlot, result, &GroupExport{Revision: page.Revision, Locale: "en"})
	require.NoError(t, err)
	for i, row := range page.Blocks[0].Rows {
		require.Equal(t, float64(100-i), row[0])
		require.Equal(t, row[0], export.Blocks[0].Rows[i][0])
	}
}

func TestGroupReportIsolation(t *testing.T) {
	db := newPluginDB(t)
	m := newTestManager(t, db)
	ctx := pluginCtx()
	raw := `{"schemaVersion":1,"id":"fixture.timeout","name":"Timeout","version":"1.0.0",
		"axonhubVersion":"*","pluginApiVersion":1,"permissions":["show_group_columns"],
		"ui":{"groupReport":{"title":"Test","fields":[{"key":"value","title":"Value","type":"number",
		"slots":["leaderboard.key-group.columns"],"export":true}]}}}`
	zip := mustZip(t, map[string]string{"manifest.json": raw, "plugin.js": "export function groupReport() { while (true) {} }"})
	installed := installUI(t, m, zip)
	require.NoError(t, m.Enable(ctx, installed.ID, []string{GrantGroupColumns}, nil))
	group := db.APIKeyGroup.Create().SetProjectID(1).SetName("A").SaveX(ctx)
	start := time.Now().UTC()
	result := &biz.ConsumptionResult{Timezone: "UTC", RangeStart: &start, Entries: []*biz.ConsumptionEntry{
		{ID: objects.GUID{ID: group.ID}, Metrics: biz.ConsumptionMetrics{TotalCost: 9.5}},
	}}
	page, err := m.GroupReport(ctx, objects.GroupColumnsSlot, result, nil)
	require.NoError(t, err)
	require.True(t, page.Unavailable)
	require.True(t, page.Blocks[0].Unavailable)
	require.Empty(t, page.Blocks[0].Rows)
	require.Equal(t, 9.5, result.Entries[0].Metrics.TotalCost)
	_, err = m.GroupReport(ctx, objects.GroupColumnsSlot, result, &GroupExport{Revision: page.Revision, Locale: "zh"})
	require.ErrorContains(t, err, "fixture.timeout")
}

func TestGroupSummaryPresentation(t *testing.T) {
	const raw = `{"schemaVersion":1,"id":"fixture.summary","name":"Summary","version":"1.0.0",
		"axonhubVersion":"*","pluginApiVersion":1,"permissions":["show_group_summary","show_group_columns"],
		"ui":{"groupReport":{"title":"Test","fields":[
			{"key":"value","title":"Value","type":"number","slots":["key-group.usage.summary"],"highlightPositive":true},
			{"key":"unit","title":"Unit","type":"text","slots":["key-group.usage.summary"],"summaryDetailOf":"value"},
			{"key":"label","title":"Label","type":"text","slots":["leaderboard.key-group.columns"],"export":true}
		]}}}`
	manifest, err := ParseManifest([]byte(raw), "v1.0.0")
	require.NoError(t, err)
	fields := manifest.UI.GroupReport.Fields
	require.True(t, fields[0].HighlightPositive)
	require.Equal(t, "value", fields[1].SummaryDetailOf)
	for _, invalid := range []struct{ from, to string }{
		{`"summaryDetailOf":"value"`, `"summaryDetailOf":"unit"`},
		{`"summaryDetailOf":"value"`, `"summaryDetailOf":"label"`},
		{`"summaryDetailOf":"value"`, `"summaryDetailOf":"missing"`},
		{`"type":"number"`, `"type":"text"`},
		{`"export":true`, `"export":true,"highlightPositive":true`},
	} {
		_, err = ParseManifest([]byte(strings.Replace(raw, invalid.from, invalid.to, 1)), "v1.0.0")
		require.Error(t, err, invalid.to)
	}
}

func TestGroupActionManifest(t *testing.T) {
	raw := actionManifest(t, func(m map[string]any) {
		a := m["ui"].(map[string]any)["actions"].([]any)[0].(map[string]any)
		a["slot"] = objects.GroupActionSlot
	})
	_, err := ParseManifest(raw, "v1.0.0")
	require.ErrorContains(t, err, GrantGroupSettings)
	var a objects.PluginUIAction
	require.NoError(t, json.Unmarshal([]byte(`{"key":"sample","slot":"app.header.actions","title":"Test","supportsBatch":true,"effect":{"type":"dialog","entry":"ui/index.html"}}`), &a))
	require.ErrorContains(t, a.Validate(), "supportsBatch")
	a.Slot = objects.GroupActionSlot
	next := &objects.PluginUI{Actions: []objects.PluginUIAction{a}}
	a.SupportsBatch = false
	require.NotEmpty(t, addedActions(&objects.PluginUI{Actions: []objects.PluginUIAction{a}}, next))
}

func TestGroupColumnPermissions(t *testing.T) {
	const raw = `{"schemaVersion":1,"id":"fixture.columns","version":"1.0.0","name":"Columns",
		"axonhubVersion":"*","pluginApiVersion":1,"permissions":["write_group_settings","show_group_list"],
		"ui":{"actions":[{"key":"reference","slot":"key-group.actions","title":"Edit","effect":{"type":"popover","entry":"ui/index.html"}}],
		"groupReport":{"title":"List","fields":[{"key":"reference","title":"Value","type":"money","slots":["key-group.columns"]}]}}}`
	_, err := ParseManifest([]byte(strings.Replace(raw, `,"show_group_list"`, "", 1)), "v1.0.0")
	require.ErrorContains(t, err, GrantGroupList)
	_, err = ParseManifest([]byte(strings.Replace(raw, `"reference"`, `"different"`, 1)), "v1.0.0")
	require.ErrorContains(t, err, "matching")
	ctx := pluginCtx()
	m := newTestManager(t, newPluginDB(t))
	zip := mustZip(t, map[string]string{
		"manifest.json": raw,
		"ui/index.html": "<html></html>",
		"plugin.js": `export function groupReport({groups}) {
			return groups.map(({groupID}) => groupID === 2
				? {groupID, unavailable: true}
				: {groupID, values: {reference: groupID === 3 ? null : groupID === 4 ? 0 : 130}});
		}`,
	})
	installed := installUI(t, m, zip)
	require.NoError(t, m.Enable(ctx, installed.ID, []string{GrantGroupList}, nil))
	require.Empty(t, m.UIEntries().Actions)
	require.NotEmpty(t, m.GroupCatalogRevision(objects.GroupListSlot))
	page := &biz.ManagedKeyGroups{ServerTime: time.Now(), Items: []*biz.ManagedKeyGroup{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}}}
	data := m.GroupListJSON(contexts.WithProjectID(ctx, 1), page, &biz.SelfUsageMeta{Timezone: "UTC"})
	var report GroupReport
	require.NoError(t, json.Unmarshal(data, &report))
	require.False(t, report.Unavailable)
	require.Len(t, report.Blocks, 1)
	require.Equal(t, [][]any{{float64(130)}, {}, {nil}, {float64(0)}}, report.Blocks[0].Rows)
	require.NoError(t, m.Enable(ctx, installed.ID, []string{GrantGroupSettings}, nil))
	require.Empty(t, m.GroupCatalogRevision(objects.GroupListSlot))
	require.Equal(t, "popover", m.UIEntries().Actions[0].Effect.Type)
	require.NoError(t, m.Disable(ctx, installed.ID))
	require.Empty(t, m.UIEntries().Actions)
	require.Empty(t, m.GroupCatalogRevision(objects.GroupListSlot))
}

func TestGroupReportPassesPricedCount(t *testing.T) {
	const raw = `{"schemaVersion":1,"id":"fixture.priced","version":"1.0.0","name":"Priced",
		"axonhubVersion":"*","pluginApiVersion":1,"permissions":["show_group_list","show_group_summary","show_group_columns"],
		"ui":{"groupReport":{"title":"Priced","fields":[
			{"key":"list","title":"List","type":"number","slots":["key-group.columns"]},
			{"key":"priced","title":"Priced","type":"number","slots":["key-group.usage.summary","leaderboard.key-group.columns"]},
			{"key":"unpriced","title":"Unpriced","type":"number","slots":["key-group.usage.summary"]}
		]}}}`
	db := newPluginDB(t)
	m := newTestManager(t, db)
	ctx := pluginCtx()
	zip := mustZip(t, map[string]string{
		"manifest.json": raw,
		"plugin.js": `export function groupReport({slot, groups}) {
			return groups.map(g => slot === 'key-group.columns'
				? {groupID: g.groupID, values: {list: 'priced' in g ? 1 : 0}}
				: {groupID: g.groupID, values: {priced: g.priced, unpriced: g.unpriced}});
		}`,
	})
	installed := installUI(t, m, zip)
	require.NoError(t, m.Enable(ctx, installed.ID, []string{GrantGroupList, GrantGroupSummary, GrantGroupColumns}, nil))
	group := db.APIKeyGroup.Create().SetProjectID(1).SetName("G").SaveX(ctx)
	now := time.Now().UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	result := &biz.ConsumptionResult{
		CurrencyCode: "USD", Timezone: "UTC", RangeStart: &start, RangeEnd: start.AddDate(0, 1, 0), ResolvedAt: now,
		Entries: []*biz.ConsumptionEntry{{ID: objects.GUID{ID: group.ID}, Metrics: biz.ConsumptionMetrics{TotalCost: 12.5, PricedRequestCount: 42, UnpricedRequestCount: 3}}},
	}
	summary, err := m.GroupReport(ctx, objects.GroupSummarySlot, result, nil)
	require.NoError(t, err)
	require.Equal(t, [][]any{{float64(42), float64(3)}}, summary.Blocks[0].Rows)

	columns, err := m.GroupReport(ctx, objects.GroupColumnsSlot, result, nil)
	require.NoError(t, err)
	require.Equal(t, [][]any{{float64(42)}}, columns.Blocks[0].Rows)

	listRaw := m.GroupListJSON(contexts.WithProjectID(ctx, 1), &biz.ManagedKeyGroups{ServerTime: now, Items: []*biz.ManagedKeyGroup{{ID: group.ID}}}, &biz.SelfUsageMeta{Timezone: "UTC"})
	var list GroupReport
	require.NoError(t, json.Unmarshal(listRaw, &list))
	require.Equal(t, [][]any{{float64(0)}}, list.Blocks[0].Rows)
}
