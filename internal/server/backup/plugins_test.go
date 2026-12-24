package backup

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	entplugin "github.com/looplj/axonhub/internal/ent/plugin"
	"github.com/looplj/axonhub/internal/ent/pluginstorage"
	runtimeplugin "github.com/looplj/axonhub/internal/server/plugin"
)

func TestPluginBackupRestore(t *testing.T) {
	source, svc, ctx := setupBackupTest(t)
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	manifest := `{"schemaVersion":1,"id":"fixture.backup","name":"Backup fixture","version":"1.0.0","axonhubVersion":"*","pluginApiVersion":1,"ui":{"pages":[{"key":"home","title":{"en":"Fixture","zh-CN":"验收"},"entry":"ui/index.html"}]}}`
	for name, body := range map[string]string{"manifest.json": manifest, "ui/index.html": "<html><body>fixture</body></html>"} {
		file, err := writer.Create(name)
		require.NoError(t, err)
		_, err = file.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	parsed, err := runtimeplugin.ParsePackage(archive.Bytes())
	require.NoError(t, err)
	row := source.Plugin.Create().SetPluginID(parsed.Manifest.ID).SetName("Backup fixture").SetVersion("1.0.0").SetManifest(parsed.Manifest).SetPackage(archive.Bytes()).SetPackageSha256(parsed.SHA256).SetEnabled(true).SetGrantedPermissions([]string{"read_requests"}).SetConfig(map[string]any{"note": "fixture"}).SaveX(ctx)
	source.PluginStorage.Create().SetInstallationID(row.ID).SetNamespace("notes").SetKey("entry").SetValue("retained").SaveX(ctx)
	data, err := svc.Backup(ctx, BackupOptions{IncludeSystemConfigs: true})
	require.NoError(t, err)
	var snapshot BackupData
	require.NoError(t, json.Unmarshal(data, &snapshot))
	require.Len(t, snapshot.Plugins, 1)
	require.Equal(t, archive.Bytes(), snapshot.Plugins[0].Package)
	require.NoError(t, source.Close())
	target, restore, targetCtx := setupBackupTest(t)
	defer target.Close()
	existingManifest := parsed.Manifest
	existingManifest.ID = "fixture.existing"
	target.Plugin.Create().SetPluginID(existingManifest.ID).SetManifest(existingManifest).SaveX(targetCtx)
	options := RestoreOptions{IncludeSystemConfigs: true}
	require.NoError(t, restore.Restore(targetCtx, bytes.NewReader(data), options))
	got := target.Plugin.Query().Where(entplugin.PluginIDEQ("fixture.backup")).OnlyX(targetCtx)
	require.NotEqual(t, row.ID, got.ID)
	require.False(t, got.Enabled)
	require.Empty(t, got.GrantedPermissions)
	require.Empty(t, got.GrantedNetwork)
	require.Equal(t, "fixture", got.Config["note"])
	stored := target.PluginStorage.Query().Where(pluginstorage.InstallationIDEQ(got.ID)).OnlyX(targetCtx)
	require.Equal(t, "retained", stored.Value)
	require.NoError(t, restore.Restore(targetCtx, bytes.NewReader(data), options))
	require.Equal(t, 1, target.PluginStorage.Query().CountX(targetCtx))
	// Previous-format backups remain readable and do not alter current plugins.
	snapshot.Version = BackupVersionV8
	snapshot.Plugins = nil
	snapshot.PluginStorage = nil
	old, err := json.Marshal(snapshot)
	require.NoError(t, err)
	require.NoError(t, restore.Restore(targetCtx, bytes.NewReader(old), options))
	require.Equal(t, 2, target.Plugin.Query().CountX(targetCtx))
}

func TestPluginGroupBackupRestore(t *testing.T) {
	source, svc, ctx := setupBackupTest(t)
	archive, _, err := runtimeplugin.PackDirectory("../../../plugins/examples/group-reference")
	require.NoError(t, err)
	pkg, err := runtimeplugin.ParsePackage(archive)
	require.NoError(t, err)
	row := source.Plugin.Create().SetPluginID(pkg.Manifest.ID).SetManifest(pkg.Manifest).SetPackage(archive).SaveX(ctx)
	p := source.Project.Create().SetName("project").SaveX(ctx)
	group := source.APIKeyGroup.Create().SetName("team").SetProjectID(p.ID).SaveX(ctx)
	key := runtimeplugin.GroupStorageKey(p.ID, group.ID)
	for _, k := range []string{key, "999:999"} {
		source.PluginStorage.Create().SetInstallationID(row.ID).SetNamespace(runtimeplugin.GroupStorageNamespace).
			SetKey(k).SetValue(`{"version":"1","value":{"reference":42.5}}`).ExecX(ctx)
	}
	data, err := svc.Backup(ctx, BackupOptions{IncludeSystemConfigs: true, IncludeAPIKeys: true})
	require.NoError(t, err)
	require.NoError(t, source.Close())

	target, restore, tc := setupBackupTest(t)
	defer target.Close()
	other := target.Project.Create().SetName("other").SaveX(tc)
	target.APIKeyGroup.Create().SetName(group.Name).SetProjectID(other.ID).ExecX(tc)
	dest := target.Project.Create().SetName(p.Name).SaveX(tc)
	require.NoError(t, restore.Restore(tc, bytes.NewReader(data), RestoreOptions{IncludeSystemConfigs: true, IncludeAPIKeys: true}))
	mapped := dest.QueryAPIKeyGroups().OnlyX(tc)
	newKey := runtimeplugin.GroupStorageKey(dest.ID, mapped.ID)
	require.NotEqual(t, key, newKey)
	active := target.PluginStorage.Query().Where(pluginstorage.NamespaceEQ(runtimeplugin.GroupStorageNamespace)).OnlyX(tc)
	require.Equal(t, newKey, active.Key)
	require.JSONEq(t, `{"version":"1","value":{"reference":42.5}}`, active.Value)
	inactive := target.PluginStorage.Query().Where(pluginstorage.NamespaceEQ("@unmapped-key-group")).OnlyX(tc)
	require.Equal(t, "999:999", inactive.Key)

	// A reused group ID can coexist with a record isolated by the first restore.
	target.PluginStorage.Create().SetInstallationID(active.InstallationID).SetNamespace(runtimeplugin.GroupStorageNamespace).
		SetKey(inactive.Key).SetValue(`{"version":"2","value":{"reference":12}}`).ExecX(tc)
	again, err := restore.Backup(tc, BackupOptions{IncludeSystemConfigs: true})
	require.NoError(t, err)
	final, last, fc := setupBackupTest(t)
	defer final.Close()
	require.NoError(t, last.Restore(fc, bytes.NewReader(again), RestoreOptions{IncludeSystemConfigs: true}))
	require.Empty(t, final.PluginStorage.Query().Where(pluginstorage.NamespaceEQ(runtimeplugin.GroupStorageNamespace)).AllX(fc))
	values, err := final.PluginStorage.Query().Where(pluginstorage.NamespaceEQ("@unmapped-key-group")).Select(pluginstorage.FieldValue).Strings(fc)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{active.Value, inactive.Value, `{"version":"2","value":{"reference":12}}`}, values)
}
