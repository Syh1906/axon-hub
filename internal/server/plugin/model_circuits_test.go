package plugin

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
)

const tidegateManifest = `{
  "schemaVersion": 1,
  "id": "syh1906.tidegate",
  "name": "潮闸 Tidegate",
  "description": "主模型连续限流或发生上游故障时切换到可用模型，冷却后自动尝试恢复。",
  "version": "1.0.0",
  "axonhubVersion": "^1.0.0",
  "pluginApiVersion": 1,
  "permissions": ["apply_model_circuit_breaker"],
  "configSchema": {
    "type": "object",
    "required": ["routes", "windowSeconds", "threshold", "cooldownMinutes"],
    "properties": {
      "routes": { "type": "string", "title": "模型规则" },
      "windowSeconds": { "type": "integer", "minimum": 1, "maximum": 86400, "default": 60, "title": "统计窗口（秒）" },
      "threshold": { "type": "integer", "minimum": 1, "maximum": 1000, "default": 3, "title": "连续失败（次）" },
      "cooldownMinutes": { "type": "integer", "minimum": 1, "maximum": 10080, "default": 75, "title": "冷却时间（分钟）" }
    }
  }
}`
const sampleRoutes = `[{"model":"chat","primary":["a","b"],"fallback":["c"],"lanes":[{"apiKeyId":12,"primaryChannelId":8,"fallbackChannelId":16}]}]`

func TestTidegateRequirementsDoNotFilterUpstream(t *testing.T) {
	version := marketVersionSpec("1.0.0", marketPackageURL("notes"), strings.Repeat("a", 64), "^1.0.0")
	version["requires"] = map[string]any{"editor": "1.0"}
	body := marketIndex(t, marketPlugin("acme.notes", "Notes", "", version))
	index, err := parseMarketIndex(MarketUpstream, body, "1.0.0")
	require.NoError(t, err)
	require.Len(t, index.offers, 1)
}

func TestTidegateLifecycle(t *testing.T) {
	ctx := contexts.WithUser(pluginCtx(), &ent.User{ID: 1, IsOwner: true})
	const path = "/Syh1906/axon-hub-plugins/releases/download/tidegate-v1.0.0/tidegate-1.0.0.axplugin"
	archive := mustZip(t, map[string]string{"manifest.json": tidegateManifest})
	version := marketVersionSpec("1.0.0", "https://github.com"+path, sha256Hex(archive), "^1.0.0")
	index := func() []byte { return marketIndex(t, marketPlugin(tidegateID, "Tidegate", "", version)) }
	rejected := func() {
		parsed, err := parseMarketIndex(MarketSyh1906, index(), "1.0.0")
		require.NoError(t, err)
		require.Empty(t, parsed.offers)
	}
	rejected()
	const capability = "model_circuit_breaker_v2"
	requirements := map[string]any{"axonhubVersion": "^1.0.0", "capabilities": []string{capability}}
	version["requires"] = requirements
	rejected()
	delete(version, "axonhubVersion")
	for _, invalid := range [][]string{{}, {"other"}, {GrantModelCircuit}, {GrantGroupList}, {capability, capability}} {
		requirements["capabilities"] = invalid
		rejected()
	}
	requirements["capabilities"] = []string{capability}
	m, _, _ := newMarket(t, map[string]marketRoute{
		"/Syh1906/axon-hub-plugins/main/registry.json": {body: index()},
		path: {body: archive},
	})
	hooks, err := m.Middleware(ctx)
	require.NoError(t, err)
	require.Nil(t, hooks.ModelCircuits)
	installed, _, err := m.InstallFromMarketSource(ctx, MarketSyh1906, tidegateID, "1.0.0", nil, nil)
	require.NoError(t, err)
	id := installed.Plugin.ID
	require.False(t, installed.Plugin.Enabled)
	require.Empty(t, m.ModelCircuitStatuses(id))
	grant := []string{GrantModelCircuit}
	require.Error(t, m.Enable(ctx, id, grant, nil))
	config := map[string]any{"routes": sampleRoutes, "threshold": 2, "windowSeconds": 5, "cooldownMinutes": 7}
	writer := contexts.WithUser(pluginCtx(), &ent.User{ID: 2, Scopes: []string{"write_plugins"}})
	require.ErrorContains(t, m.UpdateSettings(writer, id, 0, config), "owner")
	require.NoError(t, m.UpdateSettings(ctx, id, 0, config))
	require.ErrorContains(t, m.Enable(ctx, id, nil, nil), GrantModelCircuit)
	hooks, err = m.Middleware(ctx)
	require.NoError(t, err)
	require.Nil(t, hooks.ModelCircuits)
	require.NoError(t, m.Enable(ctx, id, grant, nil))
	hooks, err = m.Middleware(ctx)
	require.NoError(t, err)
	require.Nil(t, hooks.Request)
	require.Nil(t, hooks.Attempt)
	require.Len(t, hooks.ModelCircuits, 1)
	status := m.ModelCircuitStatuses(id)
	require.Len(t, status, 2)
	require.Equal(t, "a", status[0].PrimaryModel)
	require.Equal(t, "normal", status[0].Phase)
	require.Empty(t, m.ModelCircuitStatuses(id+1))
	for _, invalid := range []string{"", "[]", "[", strings.Replace(sampleRoutes, "16", "8", 1), strings.Replace(sampleRoutes, `"chat"`, `"chat","stateDir":"dir"`, 1)} {
		require.Error(t, m.UpdateSettings(ctx, id, 0, map[string]any{"routes": invalid}))
	}
	require.Error(t, m.UpdateSettings(ctx, id, 0, map[string]any{"routes": sampleRoutes, "threshold": 0}))
	require.NoError(t, m.ForceRefresh(ctx))
	next := strings.Replace(tidegateManifest, `"version": "1.0.0"`, `"version": "1.1.0"`, 1)
	next = strings.Replace(next, "统计窗口（秒）", "统计时间（秒）", 1)
	upgrade, err := m.Install(ctx, mustZip(t, map[string]string{"manifest.json": next}), nil, nil)
	require.NoError(t, err)
	require.True(t, upgrade.Plugin.Enabled)
	require.Equal(t, sampleRoutes, upgrade.Plugin.Config["routes"])
	same, err := m.Middleware(ctx)
	require.NoError(t, err)
	require.Same(t, hooks.ModelCircuits["chat"], same.ModelCircuits["chat"])
	config["routes"] = " " + sampleRoutes
	require.NoError(t, m.UpdateSettings(ctx, id, 0, config))
	same, err = m.Middleware(ctx)
	require.NoError(t, err)
	require.Same(t, hooks.ModelCircuits["chat"], same.ModelCircuits["chat"])
	config["threshold"] = 4
	require.NoError(t, m.UpdateSettings(ctx, id, 0, config))
	updated, err := m.Middleware(ctx)
	require.NoError(t, err)
	require.NotSame(t, hooks.ModelCircuits["chat"], updated.ModelCircuits["chat"])
	require.NoError(t, m.Disable(ctx, id))
	disabled, err := m.Middleware(ctx)
	require.NoError(t, err)
	require.Nil(t, disabled.ModelCircuits)
	require.Empty(t, m.ModelCircuitStatuses(id))
	require.Len(t, hooks.ModelCircuits.Snapshot(), 2)
}

func TestTidegateManifest(t *testing.T) {
	for key, value := range map[string]any{
		"id": "syh1906.other", "permissions": []string{"read_channels", GrantModelCircuit}, "configSchema": nil,
	} {
		t.Run(key, func(t *testing.T) {
			var manifest map[string]any
			require.NoError(t, json.Unmarshal([]byte(tidegateManifest), &manifest))
			manifest[key] = value
			raw, err := json.Marshal(manifest)
			require.NoError(t, err)
			_, err = ParseManifest(raw, "1.0.0")
			require.Error(t, err)
		})
	}
	for _, file := range []string{"plugin.js", "ui/index.html"} {
		_, err := ParsePackage(mustZip(t, map[string]string{"manifest.json": tidegateManifest, file: "export const a=1"}))
		require.ErrorContains(t, err, "declarative policy")
	}
}
