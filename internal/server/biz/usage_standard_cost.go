package biz

import (
	"context"
	"slices"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channelmodelpriceversion"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/shopspring/decimal"
)

// 在账单原有的写入中保存明细能确定的标准费用。部分更正只带变动字段，
// 缺少当时的价格依据时，由统计读取同一版本的完整账单。
func updateWrittenStandardCost(m *ent.UsageLogMutation) {
	create := m.Op().Is(ent.OpCreate)
	if !create && !m.Op().Is(ent.OpUpdate|ent.OpUpdateOne) {
		return
	}
	items, setItems := m.CostItems()
	_, appended := m.AppendedCostItems()
	if !create && !appended {
		changed := append(m.Fields(), m.ClearedFields()...)
		changed = append(changed, m.AddedFields()...)
		if !slices.ContainsFunc(changed, func(field string) bool {
			return field == usagelog.FieldCostSnapshot || slices.Contains(channelUsageFields, field)
		}) {
			return
		}
	}
	_, hasTotal := m.TotalCost()
	if hasTotal && setItems && !appended {
		ready, _ := m.StatisticsStandardReady()
		if _, supplied := m.StatisticsStandardCost(); supplied && ready {
			return
		}
		if cost, known := standardCostFromItems(items); known {
			m.SetStatisticsStandardCost(cost.InexactFloat64())
			m.SetStatisticsStandardReady(true)
			return
		}
	}
	m.ClearStatisticsStandardCost()
	_, snapshot := m.CostSnapshot()
	reference, _ := m.CostPriceReferenceID()
	m.SetStatisticsStandardReady(m.TotalCostCleared() || create && (!hasTotal || !snapshot && reference == ""))
}

// ModeSubtotal is the historical amount after mode/context pricing but before
// the channel/key multiplier. It remains usable even when the multiplier is zero.
func standardCostFromItems(items []objects.CostItem) (decimal.Decimal, bool) {
	total := decimal.Zero
	if len(items) == 0 {
		return total, false
	}
	for _, item := range items {
		if item.Unpriced {
			return decimal.Zero, false
		}
		if evidence := item.PricingEvidence; evidence != nil {
			if evidence.ModeSubtotal != nil {
				total = total.Add(*evidence.ModeSubtotal)
				continue
			}
			if evidence.ModeMultiplier != nil {
				total = total.Add(evidence.BaseSubtotal.Mul(*evidence.ModeMultiplier))
				continue
			}
			if evidence.CostMultiplier.IsPositive() {
				total = total.Add(item.Subtotal.Div(evidence.CostMultiplier))
				continue
			}
		}
		if item.Multiplier != nil && item.Multiplier.IsPositive() {
			total = total.Add(item.Subtotal.Div(*item.Multiplier))
			continue
		}
		return decimal.Zero, false
	}
	return total, true
}

// Callers have already authorized and bounded these usage records. Only legacy
// records without item evidence need their immutable historical price versions.
func (v historicalPriceVersions) load(ctx context.Context, client *ent.Client, missing map[int]*ent.UsageLog) error {
	keys := make([]int, 0, len(missing))
	for id := range missing {
		keys = append(keys, id)
	}
	snapshots, err := client.UsageLog.Query().Where(usagelog.IDIn(keys...)).Select(usagelog.FieldID, usagelog.FieldCostSnapshot).All(ctx)
	if err != nil {
		return err
	}
	for _, row := range snapshots {
		missing[row.ID].CostSnapshot = row.CostSnapshot
	}
	refs := map[string]struct{}{}
	for _, row := range missing {
		if row.CostSnapshot.CurrentPrice() != nil {
			continue
		}
		if row.CostPriceReferenceID != "" && !v.loaded[row.CostPriceReferenceID] {
			refs[row.CostPriceReferenceID] = struct{}{}
		}
	}
	if len(refs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	versions, err := client.ChannelModelPriceVersion.Query().Where(channelmodelpriceversion.ReferenceIDIn(ids...)).
		Select(channelmodelpriceversion.FieldReferenceID, channelmodelpriceversion.FieldPrice).All(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		v.loaded[id] = true
	}
	for _, version := range versions {
		v.prices[version.ReferenceID] = version.Price
	}
	return nil
}

func usageStandardCost(row *ent.UsageLog, versions map[string]objects.ModelPrice) (decimal.Decimal, bool) {
	if row.TotalCost == nil {
		return decimal.Zero, false
	}
	if total, ok := standardCostFromItems(row.CostItems); ok {
		return total, true
	}
	var price objects.ModelPrice
	if saved := row.CostSnapshot.CurrentPrice(); saved != nil {
		price = *saved
	} else {
		var ok bool
		price, ok = versions[row.CostPriceReferenceID]
		if !ok {
			return decimal.Zero, false
		}
	}
	usage := &llm.Usage{PromptTokens: row.PromptTokens, CompletionTokens: row.CompletionTokens, TotalTokens: row.TotalTokens,
		PromptTokensDetails: promptTokenDetailsFromLog(row)}
	var items []objects.CostItem
	var total decimal.Decimal
	if row.CostSnapshot != nil {
		snapshot := *row.CostSnapshot
		snapshot.Applied.Value, snapshot.ManualMultiplier = decimal.NewFromInt(1), decimal.NewFromInt(1)
		items, total = computeCostFromSnapshot(usage, price, &snapshot)
	} else {
		price.Multiplier = nil
		var images []objects.ImageOutput
		for _, item := range row.CostItems {
			if item.Image != nil {
				images = append(images, *item.Image)
			}
		}
		items, total = ComputeUsageCost(usage, price, row.CreatedAt, images)
	}
	for _, item := range items {
		if item.Unpriced {
			return decimal.Zero, false
		}
	}
	return total, true
}
