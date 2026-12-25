package plugin

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/looplj/axonhub/internal/objects"
)

// UIPage is one sidebar page. Title keeps the manifest JSON form:
// a string or a language map.
type UIPage struct {
	PluginID string
	Key      string
	Entry    string
	Title    objects.JSONRawMessage
}

type UIAction struct {
	SupportsBatch bool
	PluginID      string
	Key           string
	Slot          string
	Title         objects.JSONRawMessage
	Icon          string
	Effect        objects.PluginUIActionEffect
	Revision      string
}

// UIEntries lists UI contributions for any logged-in user.
// It carries no package bytes, grants, or config.
type UIEntries struct {
	GroupLeaderboardRevision string
	Pages                    []*UIPage
	Actions                  []*UIAction
}

// UISession is the iframe credential and the masked config for one entry.
type UISession struct {
	Token      string
	ServerTime time.Time
	Config     map[string]any
	CanWriteKV bool
}

// UIEntries lists contributions declared by active plugins in the current generation.
// The generation is loaded under the manager's system bypass. Disabled plugins
// are omitted. Title bytes are the original string or object JSON.
func (m *Manager) UIEntries() *UIEntries {
	pages := make([]*UIPage, 0)
	actions := make([]*UIAction, 0)
	if m == nil {
		return &UIEntries{Pages: pages, Actions: actions}
	}
	for _, row := range m.Current().Plugins() {
		if row == nil || !row.Enabled || row.Status != RuntimeStatusActive || row.Manifest.UI == nil {
			continue
		}
		for _, action := range row.Manifest.UI.Actions {
			revision := row.PackageSHA256
			if action.Slot == objects.GroupActionSlot {
				if !slices.Contains(row.GrantedPermissions, GrantGroupSettings) {
					continue
				}
				revision = groupActionRevision(row)
			}
			raw, err := json.Marshal(action.Title)
			if err != nil {
				continue
			}
			icon := action.Icon
			if icon == "" {
				icon = "puzzle"
			}
			actions = append(actions, &UIAction{
				PluginID:      row.PluginID,
				Key:           action.Key,
				Slot:          action.Slot,
				Title:         objects.JSONRawMessage(raw),
				Icon:          icon,
				Effect:        action.Effect,
				SupportsBatch: action.SupportsBatch,
				Revision:      revision,
			})
		}
		for _, page := range row.Manifest.UI.Pages {
			raw, err := json.Marshal(page.Title)
			if err != nil {
				continue
			}
			pages = append(pages, &UIPage{
				PluginID: row.PluginID,
				Key:      page.Key,
				Entry:    page.Entry,
				Title:    objects.JSONRawMessage(raw),
			})
		}
	}
	sort.SliceStable(actions, func(i, j int) bool { return actions[i].PluginID < actions[j].PluginID })
	return &UIEntries{Pages: pages, Actions: actions, GroupLeaderboardRevision: m.GroupCatalogRevision(objects.GroupColumnsSlot)}
}

const (
	GrantGroupSettings = "write_group_settings"
	GrantGroupList     = "show_group_list"
	GrantGroupSummary  = "show_group_summary"
	GrantGroupColumns  = "show_group_columns"
)

func groupActionRevision(p *LoadedPlugin) string { return fmt.Sprintf("%d:%s", p.ID, p.PackageSHA256) }

func reportGrant(slot string) string {
	switch slot {
	case objects.GroupListSlot:
		return GrantGroupList
	case objects.GroupSummarySlot:
		return GrantGroupSummary
	case objects.GroupColumnsSlot:
		return GrantGroupColumns
	}
	return ""
}

func (g *Generation) groupPlugins(slot string) []*LoadedPlugin {
	var plugins []*LoadedPlugin
	for _, p := range g.Plugins() {
		if p.Enabled && p.Status == RuntimeStatusActive && p.Manifest.UI != nil && p.Manifest.UI.GroupReport.HasSlot(slot) && slices.Contains(p.GrantedPermissions, reportGrant(slot)) {
			plugins = append(plugins, p)
		}
	}
	return plugins
}

func (m *Manager) GroupCatalogRevision(slot string) string {
	var versions []string
	for _, p := range m.Current().groupPlugins(slot) {
		versions = append(versions, groupActionRevision(p))
	}
	if len(versions) == 0 {
		return ""
	}
	return sha256Hex([]byte(fmt.Sprint(versions)))
}
