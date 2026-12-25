package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
)

func TestMarket(t *testing.T) {
	ctx := pluginCtx()

	t.Run("sha256 mismatch does not insert", func(t *testing.T) {
		zip := marketZip(t, "1.2.0", nil)
		pkgURL := marketPackageURL("guard-1.2.0.axplugin")
		index := marketIndex(t, marketPlugin("acme.failover-guard", "Failover Guard", "Notify",
			marketVersionSpec("1.2.0", pkgURL, sha256Hex([]byte("not-the-package")), "^1.0.0"),
		))
		manager, db, hits := newMarket(t, map[string]marketRoute{
			marketIndexPath(t):                        {body: index},
			marketPackagePath("guard-1.2.0.axplugin"): {body: zip},
		})

		_, _, err := manager.InstallFromMarket(ctx, "acme.failover-guard", "9.9.9", nil, nil)
		require.ErrorContains(t, err, "not available")
		require.Zero(t, countPlugins(t, db))

		_, _, err = manager.InstallFromMarket(ctx, "acme.failover-guard", "1.2.0", nil, nil)
		require.ErrorContains(t, err, "sha256")
		require.Equal(t, 1, hits.get(marketPackagePath("guard-1.2.0.axplugin")))
		require.Zero(t, countPlugins(t, db))
	})

	t.Run("matching sha256 matches a direct install", func(t *testing.T) {
		zip := marketZip(t, "1.2.0", nil)
		pkgURL := marketPackageURL("guard-1.2.0.axplugin")
		index := marketIndex(t, marketPlugin("acme.failover-guard", "Failover Guard", "Notify",
			marketVersionSpec("1.2.0", pkgURL, sha256Hex(zip), "^1.0.0"),
		))
		manager, db, _ := newMarket(t, map[string]marketRoute{
			marketIndexPath(t):                        {body: index},
			marketPackagePath("guard-1.2.0.axplugin"): {body: zip},
		})
		result, body, err := manager.InstallFromMarket(ctx, "acme.failover-guard", "1.2.0", nil, nil)
		require.NoError(t, err)
		require.Nil(t, result.Preview)
		require.Equal(t, zip, body)

		directDB := newPluginDB(t)
		directManager := newTestManager(t, directDB)
		direct, err := directManager.Install(ctx, zip, nil, nil)
		require.NoError(t, err)
		require.Nil(t, direct.Preview)

		fromMarket := onlyPlugin(t, db)
		fromUpload := onlyPlugin(t, directDB)
		require.Equal(t, fromUpload.PluginID, fromMarket.PluginID)
		require.Equal(t, fromUpload.Version, fromMarket.Version)
		require.Equal(t, fromUpload.PackageSha256, fromMarket.PackageSha256)
		require.Equal(t, "acme.failover-guard", fromMarket.PluginID)
		require.Equal(t, "1.2.0", fromMarket.Version)
		require.False(t, fromMarket.Enabled)
		require.False(t, fromUpload.Enabled)
		require.Empty(t, fromMarket.GrantedPermissions)
		require.Empty(t, fromMarket.GrantedNetwork)
		require.Empty(t, fromUpload.GrantedPermissions)
		require.Empty(t, fromUpload.GrantedNetwork)
	})

	t.Run("offers the highest compatible version in index order", func(t *testing.T) {
		sha := sha256Hex([]byte("catalog"))
		compatible := func(version, name string) map[string]any {
			spec := marketVersionSpec(version, marketPackageURL(name), sha, "^1.0.0")
			spec["size"] = 12
			return spec
		}
		index := marketIndex(t,
			map[string]any{"name": "Missing id", "versions": []any{compatible("1.0.0", "missing-id.axplugin")}},
			map[string]any{
				"id":          "acme.failover-guard",
				"name":        "Failover Guard",
				"description": "Notify and disable channels",
				"homepage":    "https://example.com/ignored",
				"versions": []any{
					map[string]any{"version": "0.1.0", "url": marketPackageURL("missing-sha.axplugin")},
					compatible("1.2.0", "guard-1.2.0.axplugin"),
					compatible("1.9.0", "guard-1.9.0.axplugin"),
					compatible("1.10.0", "guard-1.10.0.axplugin"),
					marketVersionSpec("3.0.0", marketPackageURL("guard-3.0.0.axplugin"), sha, ">=9.0.0"),
					marketVersionSpec("1.5.0", "http://downloads.example.com/packages/guard-1.5.0.axplugin", sha, "^1.0.0"),
					marketVersionSpec("nope", marketPackageURL("guard-nope.axplugin"), "ZZ", "^1.0.0"),
				},
			},
			map[string]any{"id": "acme.bad-shape", "name": "Bad", "versions": map[string]any{"version": "1.0.0"}},
			marketPlugin("acme.future", "Future", "Later",
				marketVersionSpec("1.0.0", marketPackageURL("future.axplugin"), sha, ">=9.0.0"),
			),
			marketPlugin("acme.notes", "Notes", "Take notes",
				compatible("0.3.0", "notes.axplugin"),
			),
		)
		manager, _, hits := newMarket(t, map[string]marketRoute{
			marketIndexPath(t): {body: index},
		})
		entries, err := manager.MarketCatalog(ctx)
		require.NoError(t, err)
		require.Len(t, entries, 2)
		require.Equal(t, "acme.failover-guard", entries[0].ID)
		require.Equal(t, "Failover Guard", entries[0].Name)
		require.Equal(t, "Notify and disable channels", entries[0].Description)
		require.Equal(t, "1.10.0", entries[0].Version)
		require.Equal(t, "^1.0.0", entries[0].AxonhubVersion)
		require.Nil(t, entries[0].InstalledVersion)
		require.Nil(t, entries[0].UpdateFrom)
		require.Equal(t, "acme.notes", entries[1].ID)
		require.Equal(t, "0.3.0", entries[1].Version)
		require.Zero(t, hits.get("dial:http://downloads.example.com/packages/guard-1.5.0.axplugin"))
	})

	t.Run("installs an older compatible version", func(t *testing.T) {
		oldZip := marketZip(t, "1.0.0", nil)
		newZip := marketZip(t, "1.2.0", nil)
		index := marketIndex(t, marketPlugin("acme.failover-guard", "Failover Guard", "Notify",
			marketVersionSpec("1.0.0", marketPackageURL("old.axplugin"), sha256Hex(oldZip), "^1.0.0"),
			marketVersionSpec("1.2.0", marketPackageURL("new.axplugin"), sha256Hex(newZip), "^1.0.0"),
		))
		manager, db, hits := newMarket(t, map[string]marketRoute{
			marketIndexPath(t):                {body: index},
			marketPackagePath("old.axplugin"): {body: oldZip},
			marketPackagePath("new.axplugin"): {body: newZip},
		})
		entries, err := manager.MarketCatalog(ctx)
		require.NoError(t, err)
		require.Equal(t, "1.2.0", entries[0].Version)

		result, _, err := manager.InstallFromMarket(ctx, "acme.failover-guard", "1.0.0", nil, nil)
		require.NoError(t, err)
		require.Nil(t, result.Preview)
		require.Equal(t, "1.0.0", result.Plugin.Version)
		require.Equal(t, "1.0.0", onlyPlugin(t, db).Version)
		require.Equal(t, 1, hits.get(marketPackagePath("old.axplugin")))
		require.Zero(t, hits.get(marketPackagePath("new.axplugin")))
	})

	t.Run("updateFrom follows the installed version", func(t *testing.T) {
		index := marketIndex(t, marketPlugin("acme.failover-guard", "Failover Guard", "Notify",
			marketVersionSpec("1.2.0", marketPackageURL("guard.axplugin"), sha256Hex([]byte("unused")), "^1.0.0"),
		))
		manager, db, _ := newMarket(t, map[string]marketRoute{
			marketIndexPath(t): {body: index},
		})
		installed := installUI(t, manager, marketZip(t, "1.0.0", nil))

		entries, err := manager.MarketCatalog(ctx)
		require.NoError(t, err)
		require.Equal(t, "1.2.0", entries[0].Version)
		require.Equal(t, "1.0.0", *entries[0].InstalledVersion)
		require.Equal(t, "1.0.0", *entries[0].UpdateFrom)

		_, err = manager.Install(ctx, marketZip(t, "1.2.0", nil), nil, nil)
		require.NoError(t, err)
		entries, err = manager.MarketCatalog(ctx)
		require.NoError(t, err)
		require.Equal(t, "1.2.0", *entries[0].InstalledVersion)
		require.Nil(t, entries[0].UpdateFrom)

		_, err = manager.Install(ctx, marketZip(t, "2.0.0", nil), nil, nil)
		require.NoError(t, err)
		entries, err = manager.MarketCatalog(ctx)
		require.NoError(t, err)
		require.Equal(t, "2.0.0", *entries[0].InstalledVersion)
		require.Nil(t, entries[0].UpdateFrom)

		_, err = db.Plugin.UpdateOneID(installed.ID).SetVersion("not-semver").Save(ctx)
		require.NoError(t, err)
		entries, err = manager.MarketCatalog(ctx)
		require.NoError(t, err)
		require.Equal(t, "not-semver", *entries[0].InstalledVersion)
		require.Equal(t, "not-semver", *entries[0].UpdateFrom)

		require.NoError(t, manager.Delete(ctx, installed.ID))
		entries, err = manager.MarketCatalog(ctx)
		require.NoError(t, err)
		require.Nil(t, entries[0].InstalledVersion)
		require.Nil(t, entries[0].UpdateFrom)
	})

	t.Run("redirect and non-https do not write", func(t *testing.T) {
		t.Run("github release asset redirect", func(t *testing.T) {
			zip := marketZip(t, "1.2.0", nil)
			pkgURL := "https://github.com/looplj/axonhub-jev-guard/releases/download/v1.2.0/guard.axplugin"
			assetURL := "https://release-assets.githubusercontent.com/github-production-release-asset/guard.axplugin"
			index := marketIndex(t, marketPlugin("acme.failover-guard", "Failover Guard", "Notify",
				marketVersionSpec("1.2.0", pkgURL, sha256Hex(zip), "^1.0.0"),
			))
			manager, db, hits := newMarket(t, map[string]marketRoute{
				marketIndexPath(t): {body: index},
				"/looplj/axonhub-jev-guard/releases/download/v1.2.0/guard.axplugin": {
					redirect: assetURL,
				},
				"/github-production-release-asset/guard.axplugin": {body: zip},
			})
			_, _, err := manager.InstallFromMarket(ctx, "acme.failover-guard", "1.2.0", nil, nil)
			require.NoError(t, err)
			require.Equal(t, 1, hits.get("/looplj/axonhub-jev-guard/releases/download/v1.2.0/guard.axplugin"))
			require.Equal(t, 1, hits.get("/github-production-release-asset/guard.axplugin"))
			require.Equal(t, 1, countPlugins(t, db))
		})

		t.Run("github redirect off github", func(t *testing.T) {
			zip := marketZip(t, "1.2.0", nil)
			pkgURL := "https://github.com/looplj/axonhub-jev-guard/releases/download/v1.2.0/guard.axplugin"
			evilURL := marketPackageURL("evil.axplugin")
			index := marketIndex(t, marketPlugin("acme.failover-guard", "Failover Guard", "Notify",
				marketVersionSpec("1.2.0", pkgURL, sha256Hex(zip), "^1.0.0"),
			))
			manager, db, hits := newMarket(t, map[string]marketRoute{
				marketIndexPath(t): {body: index},
				"/looplj/axonhub-jev-guard/releases/download/v1.2.0/guard.axplugin": {
					redirect: evilURL,
				},
				marketPackagePath("evil.axplugin"): {body: zip},
			})
			_, _, err := manager.InstallFromMarket(ctx, "acme.failover-guard", "1.2.0", nil, nil)
			require.ErrorContains(t, err, "redirect")
			require.Equal(t, 1, hits.get("/looplj/axonhub-jev-guard/releases/download/v1.2.0/guard.axplugin"))
			require.Zero(t, hits.get(marketPackagePath("evil.axplugin")))
			require.Zero(t, countPlugins(t, db))
		})

		t.Run("redirect", func(t *testing.T) {
			zip := marketZip(t, "1.2.0", nil)
			pkgURL := marketPackageURL("guard.axplugin")
			evilURL := marketPackageURL("evil.axplugin")
			index := marketIndex(t, marketPlugin("acme.failover-guard", "Failover Guard", "Notify",
				marketVersionSpec("1.2.0", pkgURL, sha256Hex(zip), "^1.0.0"),
			))
			manager, db, hits := newMarket(t, map[string]marketRoute{
				marketIndexPath(t):                  {body: index},
				marketPackagePath("guard.axplugin"): {redirect: evilURL},
				marketPackagePath("evil.axplugin"):  {body: zip},
			})
			_, _, err := manager.InstallFromMarket(ctx, "acme.failover-guard", "1.2.0", nil, nil)
			require.ErrorContains(t, err, "redirect")
			require.Equal(t, 1, hits.get(marketPackagePath("guard.axplugin")))
			require.Zero(t, hits.get(marketPackagePath("evil.axplugin")))
			require.Zero(t, countPlugins(t, db))
		})

		t.Run("non-https", func(t *testing.T) {
			httpURL := "http://downloads.example.com/packages/guard.axplugin"
			sha := sha256Hex([]byte("unused"))
			index := marketIndex(t,
				marketPlugin("acme.failover-guard", "Failover Guard", "Notify",
					marketVersionSpec("1.2.0", httpURL, sha, "^1.0.0"),
				),
				marketPlugin("acme.notes", "Notes", "Take notes",
					marketVersionSpec("0.3.0", marketPackageURL("notes.axplugin"), sha, "^1.0.0"),
				),
			)
			manager, db, hits := newMarket(t, map[string]marketRoute{
				marketIndexPath(t): {body: index},
			})
			entries, err := manager.MarketCatalog(ctx)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Equal(t, "acme.notes", entries[0].ID)

			_, _, err = manager.InstallFromMarket(ctx, "acme.failover-guard", "1.2.0", nil, nil)
			require.ErrorContains(t, err, "not available")
			require.Zero(t, hits.get("dial:"+httpURL))
			require.Zero(t, countPlugins(t, db))
		})
	})

	t.Run("catalog fetch failure does not block local install", func(t *testing.T) {
		indexPath := marketIndexPath(t)
		good := marketIndex(t, marketPlugin("acme.notes", "Notes", "Take notes",
			marketVersionSpec("0.3.0", marketPackageURL("notes.axplugin"), sha256Hex([]byte("unused")), "^1.0.0"),
		))
		manager, db, state := newMarket(t, map[string]marketRoute{
			indexPath: {status: http.StatusInternalServerError, body: []byte("unavailable")},
		})
		_, err := manager.MarketCatalog(ctx)
		require.ErrorContains(t, err, "status 500")
		require.Equal(t, 1, state.get(indexPath))

		installed, err := manager.Install(ctx, marketZip(t, "1.0.0", nil), nil, nil)
		require.NoError(t, err)
		require.Nil(t, installed.Preview)
		require.Equal(t, "1.0.0", onlyPlugin(t, db).Version)

		state.set(indexPath, marketRoute{body: good})
		entries, err := manager.MarketCatalog(ctx)
		require.NoError(t, err)
		require.Equal(t, "acme.notes", entries[0].ID)
		require.Equal(t, 2, state.get(indexPath))
	})

	t.Run("caches a successful index for five minutes", func(t *testing.T) {
		indexPath := marketIndexPath(t)
		index := marketIndex(t, marketPlugin("acme.notes", "Notes", "Take notes",
			marketVersionSpec("0.3.0", marketPackageURL("notes.axplugin"), sha256Hex([]byte("unused")), "^1.0.0"),
		))
		manager, _, state := newMarket(t, map[string]marketRoute{
			indexPath: {body: index},
		})
		start := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
		now := start
		manager.SetMarketClock(func() time.Time { return now })

		entries, err := manager.MarketCatalog(ctx)
		require.NoError(t, err)
		require.Equal(t, "acme.notes", entries[0].ID)
		require.Equal(t, 1, state.get(indexPath))

		now = start.Add(marketIndexTTL - time.Second)
		state.set(indexPath, marketRoute{status: http.StatusInternalServerError})
		entries, err = manager.MarketCatalog(ctx)
		require.NoError(t, err)
		require.Equal(t, "acme.notes", entries[0].ID)
		require.Equal(t, 1, state.get(indexPath))

		now = start.Add(marketIndexTTL)
		_, err = manager.MarketCatalog(ctx)
		require.ErrorContains(t, err, "status 500")
		require.Equal(t, 2, state.get(indexPath))

		state.set(indexPath, marketRoute{body: index})
		entries, err = manager.MarketCatalog(ctx)
		require.NoError(t, err)
		require.Equal(t, "acme.notes", entries[0].ID)
		require.Equal(t, 3, state.get(indexPath))
	})

	t.Run("rejects a malformed index", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want string
		}{
			{name: "schema version", body: `{"schemaVersion":2,"plugins":[]}`, want: "schemaVersion"},
			{name: "plugins object", body: `{"schemaVersion":1,"plugins":{}}`, want: "plugins"},
			{name: "invalid json", body: `{`, want: "JSON"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				manager, _, _ := newMarket(t, map[string]marketRoute{
					marketIndexPath(t): {body: []byte(tc.body)},
				})
				_, err := manager.MarketCatalog(ctx)
				require.ErrorContains(t, err, tc.want)
			})
		}
	})

	t.Run("does not cache a malformed index", func(t *testing.T) {
		indexPath := marketIndexPath(t)
		good := marketIndex(t, marketPlugin("acme.notes", "Notes", "Take notes",
			marketVersionSpec("0.3.0", marketPackageURL("notes.axplugin"), sha256Hex([]byte("unused")), "^1.0.0"),
		))
		manager, _, state := newMarket(t, map[string]marketRoute{
			indexPath: {body: []byte(`{"schemaVersion":2,"plugins":[]}`)},
		})
		_, err := manager.MarketCatalog(ctx)
		require.ErrorContains(t, err, "schemaVersion")
		require.Equal(t, 1, state.get(indexPath))

		state.set(indexPath, marketRoute{body: good})
		entries, err := manager.MarketCatalog(ctx)
		require.NoError(t, err)
		require.Equal(t, "acme.notes", entries[0].ID)
		require.Equal(t, 2, state.get(indexPath))
	})

	t.Run("manifest identity mismatch does not write", func(t *testing.T) {
		zip := marketZip(t, "1.0.0", nil)
		sha := sha256Hex(zip)
		index := marketIndex(t,
			marketPlugin("acme.notes", "Notes", "Take notes",
				marketVersionSpec("1.0.0", marketPackageURL("notes.axplugin"), sha, "^1.0.0"),
			),
			marketPlugin("acme.failover-guard", "Failover Guard", "Notify",
				marketVersionSpec("1.2.0", marketPackageURL("guard.axplugin"), sha, "^1.0.0"),
			),
		)
		manager, db, _ := newMarket(t, map[string]marketRoute{
			marketIndexPath(t):                  {body: index},
			marketPackagePath("notes.axplugin"): {body: zip},
			marketPackagePath("guard.axplugin"): {body: zip},
		})

		_, _, err := manager.InstallFromMarket(ctx, "acme.notes", "1.0.0", nil, nil)
		require.ErrorContains(t, err, "manifest does not match")
		require.Zero(t, countPlugins(t, db))

		_, _, err = manager.InstallFromMarket(ctx, "acme.failover-guard", "1.2.0", nil, nil)
		require.ErrorContains(t, err, "manifest does not match")
		require.Zero(t, countPlugins(t, db))
	})

	t.Run("enabled upgrade asks before writing a new permission", func(t *testing.T) {
		oldZip := marketZip(t, "1.0.0", nil)
		newZip := marketZip(t, "1.1.0", []any{"read_channels", "webhook", "write_channels"})
		pkgPath := marketPackagePath("guard-1.1.0.axplugin")
		index := marketIndex(t, marketPlugin("acme.failover-guard", "Failover Guard", "Notify",
			marketVersionSpec("1.1.0", marketPackageURL("guard-1.1.0.axplugin"), sha256Hex(newZip), "^1.0.0"),
		))
		manager, db, hits := newMarket(t, map[string]marketRoute{
			marketIndexPath(t): {body: index},
			pkgPath:            {body: newZip},
		})
		installed := installUI(t, manager, oldZip)
		require.NoError(t, manager.Enable(ctx, installed.ID, []string{"read_channels", "webhook"}, nil))

		preview, _, err := manager.InstallFromMarket(ctx, "acme.failover-guard", "1.1.0", nil, nil)
		require.NoError(t, err)
		require.NotNil(t, preview.Preview)
		require.Equal(t, "1.0.0", preview.Preview.CurrentVersion)
		require.Equal(t, "1.1.0", preview.Preview.NewVersion)
		require.Equal(t, []string{"write_channels"}, preview.Preview.Permissions)
		require.Equal(t, "1.0.0", onlyPlugin(t, db).Version)
		require.NotContains(t, onlyPlugin(t, db).Manifest.Permissions, "write_channels")
		require.Equal(t, 1, hits.get(pkgPath))

		grant := []string{"read_channels", "webhook", "write_channels"}
		upgraded, _, err := manager.InstallFromMarket(ctx, "acme.failover-guard", "1.1.0", &grant, nil)
		require.NoError(t, err)
		require.Nil(t, upgraded.Preview)
		require.True(t, upgraded.Plugin.Enabled)
		require.Equal(t, "1.1.0", upgraded.Plugin.Version)
		require.Equal(t, grant, upgraded.Plugin.GrantedPermissions)
		require.Equal(t, "1.1.0", onlyPlugin(t, db).Version)
		require.Equal(t, 2, hits.get(pkgPath))
	})
}

func TestMarketSources(t *testing.T) {
	ctx := pluginCtx()
	const id = "syh1906.demo"
	const ownPath = "/Syh1906/axon-hub-plugins/main/registry.json"
	const release = "/Syh1906/axon-hub-plugins/releases/download/demo-v"
	const nextPath = release + "1.1.0/demo-1.1.0.axplugin"
	pack := func(version string, permissions ...string) []byte {
		return uiZip(t, func(_ *testing.T, manifest map[string]any) {
			manifest["id"] = id
			manifest["version"] = version
			manifest["permissions"] = permissions
		}, nil)
	}
	old := pack("1.0.0", "read_channels", "webhook")
	next := pack("1.1.0", "read_channels", "webhook", "write_channels")
	previous := marketVersionSpec("1.0.0", "https://github.com"+release+"1.0.0/demo-1.0.0.axplugin", sha256Hex(old), "^1.0.0")
	upgrade := marketVersionSpec("1.1.0", "https://github.com"+nextPath, sha256Hex(next), "^1.0.0")
	own := marketPlugin(id, "Demo", "", previous, upgrade)
	upstream := marketPlugin("acme.notes", "Notes", "", marketVersionSpec("1.0.0", marketPackageURL("notes"), sha256Hex(old), "^1.0.0"))
	upPath := marketIndexPath(t)

	t.Run("group list requires a compatible host and keeps earlier releases", func(t *testing.T) {
		item := maps.Clone(upgrade)
		required := map[string]any{"axonhubVersion": "^1.0.0", "capabilities": []string{GrantGroupList}}
		item["requires"] = required
		check := func(want string) {
			t.Helper()
			body := marketIndex(t, marketPlugin(id, "Demo", "", item, previous))
			index, err := parseMarketIndex(MarketSyh1906, body, "1.0.0")
			require.NoError(t, err)
			require.Len(t, index.offers, 1)
			require.Equal(t, want, index.offers[0].Best.Version)
			require.Equal(t, sha256Hex(old), index.published[id]["1.0.0"])
			_, ok := index.find(id, "1.1.0")
			require.Equal(t, want == "1.1.0", ok)
		}
		check("1.0.0")
		delete(item, "axonhubVersion")
		check("1.1.0")
		for _, capabilities := range [][]string{{}, {"unknown"}, {GrantGroupList, "unknown"}, {GrantModelCircuit}, {"model_circuit_breaker_v2"}} {
			required["capabilities"] = capabilities
			check("1.0.0")
		}
	})

	t.Run("source ownership applies to legacy, combined and direct installation", func(t *testing.T) {
		wrongRepo := marketVersionSpec("2.0.0", "https://github.com/other/repo/releases/download/demo-v2.0.0/demo-2.0.0.axplugin", sha256Hex(next), "^1.0.0")
		manager, db, hits := newMarket(t, map[string]marketRoute{
			upPath:   {body: marketIndex(t, own, upstream)},
			ownPath:  {body: marketIndex(t, upstream, marketPlugin(id, "Demo", "", previous, upgrade, wrongRepo))},
			nextPath: {body: next},
		})
		legacy, err := manager.MarketCatalog(ctx)
		require.NoError(t, err)
		require.Len(t, legacy, 1)
		require.Equal(t, "acme.notes", legacy[0].ID)
		require.Zero(t, hits.get(ownPath))
		list, err := manager.CombinedMarketCatalog(ctx)
		require.NoError(t, err)
		require.Empty(t, list.FailedSources)
		require.Len(t, list.Entries, 2)
		require.Equal(t, MarketUpstream, list.Entries[0].Source)
		require.Equal(t, MarketSyh1906, list.Entries[1].Source)
		require.Equal(t, "1.1.0", list.Entries[1].Version)
		_, _, err = manager.InstallFromMarket(ctx, id, "1.1.0", nil, nil)
		require.ErrorContains(t, err, "not available")
		_, _, err = manager.InstallFromMarketSource(ctx, MarketSyh1906, id, "2.0.0", nil, nil)
		require.ErrorContains(t, err, "not available")
		_, _, err = manager.InstallFromMarketSource(ctx, "other", id, "1.1.0", nil, nil)
		require.ErrorContains(t, err, "unknown")
		require.Zero(t, countPlugins(t, db))
		require.Zero(t, hits.get(nextPath))
	})

	t.Run("partial failure and empty success recover independently", func(t *testing.T) {
		manager, _, hits := newMarket(t, map[string]marketRoute{
			upPath: {status: http.StatusBadGateway}, ownPath: {body: []byte(`{"schemaVersion":1,"plugins":[]}`)},
		})
		list, err := manager.CombinedMarketCatalog(ctx)
		require.NoError(t, err)
		require.Empty(t, list.Entries)
		require.Equal(t, []MarketSource{MarketUpstream}, list.FailedSources)
		hits.set(upPath, marketRoute{body: marketIndex(t, upstream)})
		list, err = manager.CombinedMarketCatalog(ctx)
		require.NoError(t, err)
		require.Empty(t, list.FailedSources)
		require.Len(t, list.Entries, 1)
		require.Equal(t, 2, hits.get(upPath))
		require.Equal(t, 1, hits.get(ownPath))
	})

	t.Run("duplicate release isolates its source and both failures are visible", func(t *testing.T) {
		manager, _, hits := newMarket(t, map[string]marketRoute{
			upPath: {status: http.StatusServiceUnavailable}, ownPath: {body: marketIndex(t, marketPlugin(id, "Demo", "", previous, previous))},
		})
		_, err := manager.CombinedMarketCatalog(ctx)
		require.ErrorContains(t, err, "UPSTREAM: market fetch returned status 503")
		require.ErrorContains(t, err, "SYH1906: duplicate market version")
		hits.set(upPath, marketRoute{body: marketIndex(t, upstream)})
		list, err := manager.CombinedMarketCatalog(ctx)
		require.NoError(t, err)
		require.Equal(t, []MarketSource{MarketSyh1906}, list.FailedSources)
		require.Len(t, list.Entries, 1)
		require.Equal(t, MarketUpstream, list.Entries[0].Source)
	})

	t.Run("a local package with the same id and version cannot be overwritten", func(t *testing.T) {
		manager, db, _ := newMarket(t, map[string]marketRoute{
			upPath: {body: marketIndex(t, upstream)}, ownPath: {body: marketIndex(t, own)}, nextPath: {body: next},
		})
		other := pack("1.0.0", "read_channels", "webhook", "write_channels")
		installUI(t, manager, other)
		list, err := manager.CombinedMarketCatalog(ctx)
		require.NoError(t, err)
		require.Len(t, list.Entries, 2)
		require.Nil(t, list.Entries[1].UpdateFrom)
		_, _, err = manager.InstallFromMarketSource(ctx, MarketSyh1906, id, "1.1.0", nil, nil)
		require.ErrorContains(t, err, "does not match a published package")
		require.Equal(t, sha256Hex(other), onlyPlugin(t, db).PackageSha256)
	})

	t.Run("independent release verifies digest, grants and local availability", func(t *testing.T) {
		manager, db, hits := newMarket(t, map[string]marketRoute{
			upPath: {status: http.StatusBadGateway}, ownPath: {body: marketIndex(t, own)}, nextPath: {body: old},
			release + "1.0.0/demo-1.0.0.axplugin": {body: old},
		})
		install := func(version string, grant *[]string) (*InstallResult, error) {
			result, _, err := manager.InstallFromMarketSource(ctx, MarketSyh1906, id, version, grant, nil)
			return result, err
		}
		_, err := install("1.1.0", nil)
		require.ErrorContains(t, err, "sha256")
		require.Zero(t, countPlugins(t, db))
		first, err := install("1.0.0", nil)
		require.NoError(t, err)
		require.NoError(t, manager.Enable(ctx, first.Plugin.ID, []string{"read_channels", "webhook"}, nil))
		require.Zero(t, hits.get(upPath))
		list, err := manager.CombinedMarketCatalog(ctx)
		require.NoError(t, err)
		require.Len(t, list.Entries, 1)
		require.Equal(t, "1.0.0", *list.Entries[0].UpdateFrom)
		hits.set(nextPath, marketRoute{body: next})
		preview, err := install("1.1.0", nil)
		require.NoError(t, err)
		require.NotNil(t, preview.Preview)
		require.Equal(t, []string{"write_channels"}, preview.Preview.Permissions)
		require.Equal(t, "1.0.0", onlyPlugin(t, db).Version)
		applied, err := install("1.1.0", &[]string{"read_channels", "webhook", "write_channels"})
		require.NoError(t, err)
		require.True(t, applied.Plugin.Enabled)
		require.Equal(t, sha256Hex(next), onlyPlugin(t, db).PackageSha256)
		hits.set(ownPath, marketRoute{status: http.StatusBadGateway})
		manager.SetMarketClock(func() time.Time { return time.Date(2026, 11, 7, 1, 0, 0, 0, time.UTC) })
		_, err = manager.CombinedMarketCatalog(ctx)
		require.Error(t, err)
		record, err := manager.Get(ctx, first.Plugin.ID)
		require.NoError(t, err)
		require.True(t, record.Enabled)
		require.NoError(t, manager.Disable(ctx, first.Plugin.ID))
	})

	t.Run("a canceled caller does not cancel a shared fetch", func(t *testing.T) {
		manager, _, hits := newMarket(t, map[string]marketRoute{upPath: {body: marketIndex(t, upstream)}})
		transport := manager.marketClient().Transport
		releaseFetch := make(chan struct{})
		manager.SetMarketClient(&http.Client{Transport: marketRoundTrip(func(req *http.Request) (*http.Response, error) {
			<-releaseFetch
			return transport.RoundTrip(req)
		})})
		canceled, cancel := context.WithCancel(ctx)
		first := manager.loadMarketIndex(canceled, MarketUpstream)
		other := manager.loadMarketIndex(ctx, MarketUpstream)
		cancel()
		_, err := awaitMarketIndex(canceled, first)
		close(releaseFetch)
		require.ErrorIs(t, err, context.Canceled)
		index, err := awaitMarketIndex(ctx, other)
		require.NoError(t, err)
		require.Len(t, index.offers, 1)
		require.Equal(t, 1, hits.get(upPath))
	})

	t.Run("an older release can prove origin even when no longer installable", func(t *testing.T) {
		legacy := maps.Clone(previous)
		legacy["axonhubVersion"] = "<1.0.0"
		index, err := parseMarketIndex(MarketSyh1906, marketIndex(t, marketPlugin(id, "Demo", "", legacy, upgrade)), "1.0.0")
		require.NoError(t, err)
		_, installable := index.find(id, "1.0.0")
		require.False(t, installable)
		require.True(t, index.canUpgrade(id, "1.0.0", sha256Hex(old)))
		require.False(t, index.canUpgrade(id, "1.0.0", sha256Hex(next)))
	})
}

type marketRoute struct {
	status   int
	body     []byte
	redirect string
}

type marketHTTP struct {
	mu     sync.Mutex
	routes map[string]marketRoute
	hits   map[string]int
}

func (m *marketHTTP) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.hits[r.URL.Path]++
	route, ok := m.routes[r.URL.Path]
	m.mu.Unlock()
	if !ok {
		http.Error(w, "no market route for "+r.URL.Path, http.StatusNotFound)
		return
	}
	if route.redirect != "" {
		http.Redirect(w, r, route.redirect, http.StatusFound)
		return
	}
	status := route.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(route.body)
}

func (m *marketHTTP) get(path string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hits[path]
}

func (m *marketHTTP) set(path string, route marketRoute) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.routes[path] = route
}

type marketRoundTrip func(*http.Request) (*http.Response, error)

func (f marketRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newMarket(t *testing.T, routes map[string]marketRoute) (*Manager, *ent.Client, *marketHTTP) {
	t.Helper()
	state := &marketHTTP{
		routes: map[string]marketRoute{},
		hits:   map[string]int{},
	}
	maps.Copy(state.routes, routes)
	server := httptest.NewTLSServer(http.HandlerFunc(state.serve))
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	require.NoError(t, err)
	base := server.Client().Transport
	client := &http.Client{
		Transport: marketRoundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Scheme != "https" {
				state.mu.Lock()
				state.hits["dial:"+req.URL.String()]++
				state.mu.Unlock()
				return nil, fmt.Errorf("dialed non-https url %s", req.URL)
			}
			clone := req.Clone(req.Context())
			clone.URL.Scheme = target.Scheme
			clone.URL.Host = target.Host
			clone.Host = target.Host
			return base.RoundTrip(clone)
		}),
	}

	db := newPluginDB(t)
	manager := newTestManager(t, db)
	manager.SetMarketClient(client)
	frozen := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
	manager.SetMarketClock(func() time.Time { return frozen })
	return manager, db, state
}

func marketIndexPath(t *testing.T) string {
	t.Helper()
	parsed, err := url.Parse(MarketIndexURL)
	require.NoError(t, err)
	return parsed.Path
}

func marketPackageURL(name string) string {
	return "https://downloads.example.com" + marketPackagePath(name)
}

func marketPackagePath(name string) string {
	return "/packages/" + name
}

func marketIndex(t *testing.T, plugins ...any) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"generatedAt":   "ignored-by-this-hub",
		"plugins":       plugins,
	})
	require.NoError(t, err)
	return body
}

func marketPlugin(id, name, description string, versions ...any) map[string]any {
	return map[string]any{
		"id":          id,
		"name":        name,
		"description": description,
		"versions":    versions,
	}
}

func marketVersionSpec(version, rawURL, sha, axon string) map[string]any {
	return map[string]any{
		"version":        version,
		"url":            rawURL,
		"sha256":         sha,
		"axonhubVersion": axon,
	}
}

func marketZip(t *testing.T, version string, permissions []any) []byte {
	t.Helper()
	return uiZip(t, func(_ *testing.T, manifest map[string]any) {
		manifest["version"] = version
		if permissions != nil {
			manifest["permissions"] = permissions
		}
	}, map[string]string{"ui/page.html": "<html>" + version + "</html>"})
}

func countPlugins(t *testing.T, client *ent.Client) int {
	t.Helper()
	n, err := client.Plugin.Query().Count(pluginCtx())
	require.NoError(t, err)
	return n
}

func onlyPlugin(t *testing.T, client *ent.Client) *ent.Plugin {
	t.Helper()
	rows, err := client.Plugin.Query().All(pluginCtx())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	return rows[0]
}
