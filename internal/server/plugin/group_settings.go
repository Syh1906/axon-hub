package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikeygroup"
	entplugin "github.com/looplj/axonhub/internal/ent/plugin"
	"github.com/looplj/axonhub/internal/ent/pluginstorage"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
)

// The ordinary KV namespace grammar excludes '@', including for list and delete.
const GroupStorageNamespace = "@key-group"
const groupRevisionKey = "revision"
const maxGroupSettings = 16 << 10

type storedGroupConfig struct {
	Version string                 `json:"version"`
	Value   objects.JSONRawMessage `json:"value"`
}

func GroupStorageKey(project, group int) string { return fmt.Sprintf("%d:%d", project, group) }

type GroupAction struct {
	PluginID, Key, Revision string
	ProjectID               int
}

func groupActionChanged() error {
	return xerrors.NewCodedError("GROUP_ACTION_CHANGED", "group action unavailable or changed")
}

func declaredGroupAction(p *LoadedPlugin, target GroupAction) (*objects.PluginUIAction, error) {
	if target.ProjectID <= 0 || p == nil || p.Manifest.UI == nil || !p.Enabled || p.Status != RuntimeStatusActive ||
		groupActionRevision(p) != target.Revision {
		return nil, groupActionChanged()
	}
	if !slices.Contains(p.GrantedPermissions, GrantGroupSettings) {
		return nil, xerrors.ForbiddenError("group action permission revoked")
	}
	for i, a := range p.Manifest.UI.Actions {
		if a.Key == target.Key && a.Slot == objects.GroupActionSlot {
			return &p.Manifest.UI.Actions[i], nil
		}
	}
	return nil, groupActionChanged()
}

func (m *Manager) groupAction(target GroupAction, ids []int) (*LoadedPlugin, error) {
	p := m.Current().ByPluginID(target.PluginID)
	action, err := declaredGroupAction(p, target)
	if err != nil {
		return nil, err
	}
	if len(ids) < 1 || len(ids) > 100 {
		return nil, errors.New("expected 1 to 100 groups")
	}
	seen := make(map[int]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			return nil, errors.New("invalid or duplicate group")
		}
		seen[id] = true
	}
	if len(ids) > 1 && !action.SupportsBatch {
		return nil, errors.New("group action not declared for this selection")
	}
	return p, nil
}

func (m *Manager) groupStorage(ctx context.Context, installation int, write bool) *ent.PluginStorageQuery {
	db := m.client(ctx)
	q := db.PluginStorage.Query().Where(pluginstorage.InstallationIDEQ(installation), pluginstorage.NamespaceEQ(GroupStorageNamespace))
	// An outer transaction may have taken its snapshot before the installation
	// lock. Locking reads also see the latest committed versions on MySQL.
	if write && db.Driver().Dialect() != dialect.SQLite {
		q.Unique(false).Modify(func(s *sql.Selector) { s.ForUpdate() })
	}
	return q
}

func (m *Manager) readGroupRows(ctx context.Context, installation int, keys []string, write bool) (map[string]storedGroupConfig, error) {
	rows, err := m.groupStorage(ctx, installation, write).Where(pluginstorage.KeyIn(keys...)).
		Select(pluginstorage.FieldKey, pluginstorage.FieldValue).All(ctx)
	if err != nil {
		return nil, err
	}
	result := make(map[string]storedGroupConfig, len(rows))
	for _, row := range rows {
		var stored storedGroupConfig
		if err := json.Unmarshal([]byte(row.Value), &stored); err != nil {
			return nil, fmt.Errorf("read group config %s: %w", row.Key, err)
		}
		if stored.Version == "" || len(stored.Value) == 0 {
			return nil, fmt.Errorf("incomplete group config %s", row.Key)
		}
		result[row.Key] = stored
	}
	return result, nil
}

func (m *Manager) checkGroupInstallation(ctx context.Context, p *LoadedPlugin, write bool) error {
	db := m.client(ctx)
	installation := db.Plugin.Query().Where(entplugin.IDEQ(p.ID), entplugin.EnabledEQ(true), entplugin.PackageSha256EQ(p.PackageSHA256)).Select(entplugin.FieldGrantedPermissions)
	// Serialize revision increments across instances before reading any group versions.
	if write && db.Driver().Dialect() != dialect.SQLite {
		installation.Unique(false).Modify(func(q *sql.Selector) { q.ForUpdate() })
	}
	active, err := installation.Only(ctx)
	if ent.IsNotFound(err) {
		return groupActionChanged()
	}
	if err != nil {
		return fmt.Errorf("group action installation: %w", err)
	}
	if !slices.Contains(active.GrantedPermissions, GrantGroupSettings) {
		return xerrors.ForbiddenError("group action permission revoked")
	}
	return nil
}

func (m *Manager) loadGroupSettings(ctx context.Context, p *LoadedPlugin, project int, ids []int, write bool) ([]*GroupConfig, error) {
	if err := m.checkGroupInstallation(ctx, p, write); err != nil {
		return nil, err
	}
	db := m.client(ctx)
	groups := db.APIKeyGroup.Query().Where(apikeygroup.ProjectIDEQ(project), apikeygroup.IDIn(ids...)).Select(apikeygroup.FieldID, apikeygroup.FieldName)
	if write && db.Driver().Dialect() != dialect.SQLite {
		groups.Unique(false).Modify(func(q *sql.Selector) { q.ForUpdate() })
	}
	selected, err := groups.All(ctx)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(selected))
	names := make(map[int]string, len(selected))
	for _, g := range selected {
		keys = append(keys, GroupStorageKey(project, g.ID))
		names[g.ID] = g.Name
	}
	values, err := m.readGroupRows(ctx, p.ID, keys, write)
	if err != nil {
		return nil, err
	}
	out := make([]*GroupConfig, 0, len(ids))
	for _, id := range ids {
		name, ok := names[id]
		item := &GroupConfig{GroupID: id, Name: name, Status: "ok"}
		if !ok {
			item.Status = "missing"
		} else {
			saved := values[GroupStorageKey(project, id)]
			item.Version, item.Value = saved.Version, saved.Value
		}
		out = append(out, item)
	}
	return out, nil
}

func (m *Manager) GroupConfigs(ctx context.Context, target GroupAction, ids []int) ([]*GroupConfig, error) {
	p, err := m.groupAction(target, ids)
	if err != nil {
		return nil, err
	}
	return authz.RunAsHost(ctx, m.client(ctx), "plugin-group-settings", func(host context.Context) ([]*GroupConfig, error) {
		return m.loadGroupSettings(contexts.WithPrimaryRead(host), p, target.ProjectID, ids, false)
	})
}

func (m *Manager) groupRevision(ctx context.Context, id int, write bool) (uint64, error) {
	row, err := m.groupStorage(ctx, id, write).Where(pluginstorage.KeyEQ(groupRevisionKey)).Select(pluginstorage.FieldValue).Only(ctx)
	if ent.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(row.Value, 10, 64)
}

func (m *Manager) SaveGroupConfigs(ctx context.Context, target GroupAction, changes []*GroupChange, validUntil *time.Time) ([]*GroupConfig, error) {
	ids := make([]int, len(changes))
	for i, c := range changes {
		if c == nil {
			return nil, errors.New("missing group change")
		}
		ids[i] = c.GroupID
	}
	p, err := m.groupAction(target, ids)
	if err != nil {
		return nil, err
	}
	var out []*GroupConfig
	err = m.runInTx(ctx, func(tx context.Context) error {
		rows, err := m.loadGroupSettings(tx, p, target.ProjectID, ids, true)
		if err != nil {
			return err
		}
		rev, err := m.groupRevision(tx, p.ID, true)
		if err != nil {
			return err
		}
		version := strconv.FormatUint(rev+1, 10)
		db := m.client(tx)
		create := func(key, value string) *ent.PluginStorageCreate {
			return db.PluginStorage.Create().SetInstallationID(p.ID).SetNamespace(GroupStorageNamespace).SetKey(key).SetValue(value)
		}
		writes := make([]*ent.PluginStorageCreate, 0, len(rows)+1)
		for i, row := range rows {
			if row.Status != "ok" {
				continue
			}
			change := changes[i]
			value := bytes.TrimSpace(change.Value)
			switch {
			case row.Version != change.Version:
				row.Status = "conflict"
			case len(value) == 0 || len(value) > maxGroupSettings || value[0] != '{' || !json.Valid(value):
				row.Status = "invalid"
			case bytes.Equal(row.Value, value):
				row.Status = "unchanged"
			default:
				encoded, err := json.Marshal(storedGroupConfig{Version: version, Value: value})
				if err != nil {
					return err
				}
				writes = append(writes, create(GroupStorageKey(target.ProjectID, row.GroupID), string(encoded)))
				row.Version, row.Value, row.Status = version, value, "saved"
			}
		}
		if len(writes) > 0 {
			if validUntil != nil && !m.now().Before(*validUntil) {
				return xerrors.NewCodedError("GROUP_PREVIEW_EXPIRED", "group preview expired")
			}
			writes = append(writes, create(groupRevisionKey, version))
			err = db.PluginStorage.CreateBulk(writes...).OnConflictColumns(pluginstorage.FieldInstallationID, pluginstorage.FieldNamespace, pluginstorage.FieldKey).Update(func(u *ent.PluginStorageUpsert) { u.UpdateValue().UpdateUpdatedAt() }).Exec(tx)
			if err != nil {
				return err
			}
		}
		out = rows
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

type GroupConfig struct {
	GroupID int
	Name    string
	Version string
	Value   objects.JSONRawMessage
	Status  string
}

type GroupChange struct {
	GroupID int
	Version string
	Value   objects.JSONRawMessage
}
