package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent/apikeygroup"
	entplugin "github.com/looplj/axonhub/internal/ent/plugin"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

// Report rows follow the order of the already authorized native result. Only
// values projected for the requested surface leave the server.
type GroupReport struct {
	Revision    string       `json:"revision"`
	Blocks      []GroupBlock `json:"blocks"`
	Unavailable bool         `json:"unavailable,omitempty"`
	Month       string       `json:"month"`
	Currency    string       `json:"currency"`
	AsOf        time.Time    `json:"asOf"`
	ValidUntil  *time.Time   `json:"validUntil,omitempty"`
	Unpriced    int          `json:"unpriced,omitempty"`
}

type GroupBlock struct {
	PluginID    string                     `json:"pluginID"`
	Version     string                     `json:"version"`
	Title       objects.PluginTitle        `json:"title"`
	Fields      []objects.PluginGroupField `json:"fields"`
	Rows        [][]any                    `json:"rows"`
	Unavailable bool                       `json:"unavailable,omitempty"`
}

type groupInput struct {
	ProjectID int                    `json:"projectID"`
	GroupID   int                    `json:"groupID"`
	Cost      string                 `json:"cost,omitempty"`
	Priced    *int                   `json:"priced,omitempty"`
	Unpriced  *int                   `json:"unpriced,omitempty"`
	Config    objects.JSONRawMessage `json:"config"`
}

type GroupExport struct {
	Revision string
	Locale   string
}

type groupBatch struct {
	Slot         string       `json:"slot"`
	Month        string       `json:"month"`
	Currency     string       `json:"currency"`
	Timezone     string       `json:"timezone"`
	AsOf         time.Time    `json:"asOf"`
	Groups       []groupInput `json:"groups"`
	ExportLocale string       `json:"exportLocale,omitempty"`
}

func IsGroupMonth(input biz.ConsumptionFilter, result *biz.ConsumptionResult) bool {
	if input.Dimension != biz.ConsumptionDimensionAPIKeyGroup || input.Metric != biz.ConsumptionMetricCost || result.RangeStart == nil {
		return false
	}
	if input.Period == biz.ConsumptionPeriodMonth {
		return true
	}
	if input.Period != biz.ConsumptionPeriodCustom {
		return false
	}
	loc, err := time.LoadLocation(result.Timezone)
	if err != nil {
		return false
	}
	return biz.IsConsumptionMonth(*result.RangeStart, result.RangeEnd, loc)
}

func (m *Manager) GroupReportJSON(ctx context.Context, slot string, result *biz.ConsumptionResult) objects.JSONRawMessage {
	report, err := m.GroupReport(ctx, slot, result, nil)
	return encodeGroupReport(ctx, report, err)
}

// GroupListJSON 只传递已授权的当前页分组。费用统计由用量页和排行榜按需加载。
func (m *Manager) GroupListJSON(ctx context.Context, page *biz.ManagedKeyGroups, meta *biz.SelfUsageMeta) objects.JSONRawMessage {
	project, ok := contexts.GetProjectID(ctx)
	if !ok || project <= 0 {
		return nil
	}
	loc, err := time.LoadLocation(meta.Timezone)
	if err != nil {
		return encodeGroupReport(ctx, nil, err)
	}
	now := page.ServerTime.In(loc)
	end := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, loc)
	report := &GroupReport{Month: now.Format("2006-01"), AsOf: page.ServerTime, Currency: meta.CurrencyCode, ValidUntil: &end}
	load := func(_ context.Context, start, end int) ([]groupInput, error) {
		groups := make([]groupInput, end-start)
		for i, item := range page.Items[start:end] {
			groups[i] = groupInput{ProjectID: project, GroupID: item.ID}
		}
		return groups, nil
	}
	result, err := m.runGroupReport(ctx, objects.GroupListSlot, report, meta.Timezone, nil, len(page.Items), load)
	return encodeGroupReport(ctx, result, err)
}

func encodeGroupReport(ctx context.Context, report *GroupReport, err error) objects.JSONRawMessage {
	if err == nil && report == nil {
		return nil
	}
	if err == nil {
		var raw []byte
		raw, err = json.Marshal(report)
		if err == nil {
			return raw
		}
	}
	log.Warn(ctx, "plugin group report unavailable", log.Cause(err))
	return objects.JSONRawMessage(`{"revision":"","unavailable":true,"blocks":[]}`)
}

// Check persisted grants as well as the generation. Another node can change
// the installation or its group settings while an export is streaming.
func (m *Manager) reportVersion(ctx context.Context, slot string, plugins []*LoadedPlugin) (string, []string, error) {
	versions := make([]string, 0, len(plugins))
	for _, p := range plugins {
		current, err := m.client(ctx).Plugin.Query().Where(entplugin.IDEQ(p.ID)).Select(entplugin.FieldEnabled, entplugin.FieldPackageSha256, entplugin.FieldGrantedPermissions).Only(ctx)
		if err != nil {
			return "", nil, err
		}
		if !current.Enabled || current.PackageSha256 != p.PackageSHA256 || !slices.Contains(current.GrantedPermissions, reportGrant(slot)) {
			return "", nil, biz.ErrRankingChanged
		}
		rev, err := m.groupRevision(ctx, p.ID, false)
		if err != nil {
			return "", nil, err
		}
		versions = append(versions, fmt.Sprintf("%s:%d", groupActionRevision(p), rev))
	}
	if len(versions) == 0 {
		return "", nil, nil
	}
	return sha256Hex([]byte(fmt.Sprint(versions))), versions, nil
}

func (m *Manager) CheckGroupRevision(ctx context.Context, slot, expected string) error {
	plugins := m.Current().groupPlugins(slot)
	if len(plugins) == 0 && expected == "" {
		return nil
	}
	actual, err := authz.RunAsHost(ctx, m.client(ctx), "plugin-group-report-version", func(host context.Context) (string, error) {
		version, _, err := m.reportVersion(contexts.WithPrimaryRead(host), slot, plugins)
		return version, err
	})
	if err != nil {
		return err
	}
	if actual != expected {
		return biz.ErrRankingChanged
	}
	return nil
}

func (m *Manager) GroupReport(ctx context.Context, slot string, result *biz.ConsumptionResult, export *GroupExport) (*GroupReport, error) {
	loc, err := time.LoadLocation(result.Timezone)
	if err != nil {
		return nil, err
	}
	report := &GroupReport{Month: result.RangeStart.In(loc).Format("2006-01"), Currency: result.CurrencyCode, AsOf: result.ResolvedAt}
	if slot == objects.GroupSummarySlot && len(result.Entries) == 1 {
		report.Unpriced = result.Entries[0].Metrics.UnpricedRequestCount
	}
	load := func(host context.Context, start, end int) ([]groupInput, error) {
		return m.reportGroups(host, result.Entries[start:end])
	}
	return m.runGroupReport(ctx, slot, report, result.Timezone, export, len(result.Entries), load)
}

func (m *Manager) runGroupReport(ctx context.Context, slot string, report *GroupReport, timezone string, export *GroupExport,
	count int, load func(context.Context, int, int) ([]groupInput, error),
) (*GroupReport, error) {
	gen := m.Current()
	plugins := gen.groupPlugins(slot)
	if len(plugins) == 0 {
		if export != nil && export.Revision != "" {
			return nil, biz.ErrRankingChanged
		}
		return nil, nil
	}
	if err := gen.Acquire(); err != nil {
		return nil, err
	}
	defer gen.Release()
	_, err := authz.RunAsHost(ctx, m.client(ctx), "plugin-group-report", func(host context.Context) (struct{}, error) {
		host = contexts.WithPrimaryRead(host)
		revision, versions, err := m.reportVersion(host, slot, plugins)
		if err != nil {
			return struct{}{}, err
		}
		if export != nil && export.Revision != revision {
			return struct{}{}, biz.ErrRankingChanged
		}
		report.Revision = revision
		for i, p := range plugins {
			spec := p.Manifest.UI.GroupReport
			b := GroupBlock{PluginID: p.PluginID, Version: p.Version + " / " + versions[i], Title: spec.Title}
			for _, f := range spec.Fields {
				if export != nil && f.Export || export == nil && slices.Contains(f.Slots, slot) {
					b.Fields = append(b.Fields, f)
				}
			}
			report.Blocks = append(report.Blocks, b)
		}
		for offset := 0; offset < count; offset += 64 {
			if err := host.Err(); err != nil {
				return struct{}{}, err
			}
			groups, err := load(host, offset, min(offset+64, count))
			if err != nil {
				return struct{}{}, err
			}
			keys := make([]string, len(groups))
			for i, g := range groups {
				keys[i] = GroupStorageKey(g.ProjectID, g.GroupID)
			}
			for i, p := range plugins {
				b := &report.Blocks[i]
				if b.Unavailable || len(b.Fields) == 0 {
					continue
				}
				configs, err := m.readGroupRows(host, p.ID, keys, false)
				if err == nil {
					for j, key := range keys {
						groups[j].Config = configs[key].Value
					}
					input := groupBatch{Slot: slot, Month: report.Month, Currency: report.Currency, AsOf: report.AsOf, Timezone: timezone, Groups: groups}
					if export != nil {
						input.ExportLocale = export.Locale
					}
					var rows [][]any
					rows, err = evaluateGroupBatch(host, p, input, b.Fields)
					if err == nil {
						b.Rows = append(b.Rows, rows...)
						continue
					}
				}
				if export != nil {
					return struct{}{}, fmt.Errorf("plugin %s group report: %w", p.PluginID, err)
				}
				log.Warn(ctx, "plugin group report failed", log.String("plugin_id", p.PluginID), log.Cause(err))
				b.Rows = nil
				b.Unavailable = true
				report.Unavailable = true
			}
		}
		return struct{}{}, nil
	})
	if err != nil {
		return nil, err
	}
	if err := m.CheckGroupRevision(ctx, slot, report.Revision); err != nil {
		return nil, err
	}
	return report, nil
}

func (m *Manager) reportGroups(ctx context.Context, entries []*biz.ConsumptionEntry) ([]groupInput, error) {
	ids := make([]int, len(entries))
	for i, e := range entries {
		ids[i] = e.ID.ID
	}
	rows, err := m.client(ctx).APIKeyGroup.Query().Where(apikeygroup.IDIn(ids...)).Select(apikeygroup.FieldID, apikeygroup.FieldProjectID).All(ctx)
	if err != nil {
		return nil, err
	}
	projects := make(map[int]int, len(rows))
	for _, g := range rows {
		projects[g.ID] = g.ProjectID
	}
	groups := make([]groupInput, len(ids))
	for i, id := range ids {
		if projects[id] == 0 {
			return nil, biz.ErrRankingChanged
		}
		metrics := &entries[i].Metrics
		groups[i] = groupInput{
			ProjectID: projects[id], GroupID: id,
			Cost:     strconv.FormatFloat(metrics.TotalCost, 'f', -1, 64),
			Priced:   &metrics.PricedRequestCount,
			Unpriced: &metrics.UnpricedRequestCount,
		}
	}
	return groups, nil
}

// Reuse compiled code only. A request-hook VM may hold references to an
// earlier request or host APIs. A fresh realm also isolates consecutive batches.
func evaluateGroupBatch(ctx context.Context, p *LoadedPlugin, batch groupBatch, fields []objects.PluginGroupField) ([][]any, error) {
	raw, err := json.Marshal(batch)
	if err != nil {
		return nil, err
	}
	module := p.resource.compiledModule()
	if module == nil {
		return nil, errors.New("group report module unavailable")
	}
	vm := newPluginVM(module)
	budget, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	_, disarm := armPluginInterrupt(vm, budget, 0)
	defer disarm()
	if err := vm.ensureLoaded(); err != nil {
		return nil, err
	}
	fn, ok := vm.rt.Export("groupReport")
	if !ok {
		return nil, errors.New("group report export missing")
	}
	input, err := vm.rt.ParseJSON(raw)
	if err != nil {
		return nil, err
	}
	returned, err := vm.rt.CallFunction(fn, moejs.Undefined(), input)
	if err != nil {
		return nil, errors.New("group report execution failed")
	}
	data, err := vm.rt.AppendJSONWith(nil, returned, moejs.JSONOptions{Strict: true})
	if err != nil || len(data) > 512<<10 {
		return nil, errors.New("invalid or oversized group report result")
	}
	if err := budget.Err(); err != nil {
		return nil, err
	}
	var values []struct {
		GroupID     int            `json:"groupID"`
		Values      map[string]any `json:"values"`
		Unavailable bool           `json:"unavailable"`
	}
	if err := json.Unmarshal(data, &values); err != nil || len(values) != len(batch.Groups) {
		return nil, errors.New("group report row count or format mismatch")
	}
	rows := make([][]any, len(values))
	for i, r := range values {
		if r.GroupID != batch.Groups[i].GroupID {
			return nil, errors.New("group report order mismatch")
		}
		if r.Unavailable {
			if batch.Slot != objects.GroupListSlot || r.Values != nil {
				return nil, errors.New("invalid unavailable group row")
			}
			// 空行表示此分组不可用。含 null 的完整行仍表示字段未设置。
			rows[i] = []any{}
			continue
		}
		row := make([]any, len(fields))
		for j, field := range fields {
			v, ok := r.Values[field.Key]
			if !ok {
				return nil, fmt.Errorf("missing group field %s", field.Key)
			}
			if v != nil {
				if field.Type == "text" {
					if s, ok := v.(string); !ok || len(s) > 512 {
						return nil, fmt.Errorf("invalid group text %s", field.Key)
					}
				} else if _, ok := v.(float64); !ok {
					return nil, fmt.Errorf("invalid group number %s", field.Key)
				}
			}
			row[j] = v
		}
		rows[i] = row
	}
	return rows, nil
}
