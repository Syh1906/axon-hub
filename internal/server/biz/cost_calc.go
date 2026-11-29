package biz

import (
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
)

func unitsInMillionTokens(units int64) decimal.Decimal {
	if units <= 0 {
		return decimal.Zero
	}

	return decimal.NewFromInt(units).Div(decimal.NewFromInt(1_000_000))
}

func computeItemSubtotal(quantity int64, pricing objects.Pricing) (objects.CostItem, decimal.Decimal) {
	item := objects.CostItem{
		Quantity: quantity,
	}

	switch pricing.Mode {
	case objects.PricingModeFlatFee:
		item.Quantity = 1
		if pricing.FlatFee != nil {
			item.Subtotal = *pricing.FlatFee

			return item, *pricing.FlatFee
		}

		return item, decimal.Zero
	case objects.PricingModeUsagePerUnit:
		if pricing.UsagePerUnit != nil {
			sub := pricing.UsagePerUnit.Mul(unitsInMillionTokens(quantity))
			item.Subtotal = sub

			return item, sub
		}

		return item, decimal.Zero
	case objects.PricingModeTiered:
		if pricing.UsageTiered != nil {
			var (
				total    decimal.Decimal
				prevUpTo int64
			)

			for _, tier := range pricing.UsageTiered.Tiers {
				var tierUnits int64

				if tier.UpTo != nil {
					if quantity <= *tier.UpTo {
						tierUnits = max(quantity-prevUpTo, 0)
					} else {
						tierUnits = max(*tier.UpTo-prevUpTo, 0)
					}
				} else {
					tierUnits = max(quantity-prevUpTo, 0)
				}

				if tierUnits <= 0 {
					if tier.UpTo != nil && quantity <= *tier.UpTo {
						break
					}

					prevUpTo = getUpToOrZero(tier.UpTo)

					continue
				}

				sub := tier.PricePerUnit.Mul(unitsInMillionTokens(tierUnits))
				total = total.Add(sub)
				item.TierBreakdown = append(item.TierBreakdown, objects.TierCost{
					UpTo:     tier.UpTo,
					Units:    tierUnits,
					Subtotal: sub,
				})
				prevUpTo = getUpToOrZero(tier.UpTo)

				if tier.UpTo != nil && quantity <= *tier.UpTo {
					break
				}
			}

			item.Subtotal = total

			return item, total
		}

		return item, decimal.Zero
	case objects.PricingModeVolume:
		if pricing.UsageTiered != nil {
			matchedIdx := -1

			for i, tier := range pricing.UsageTiered.Tiers {
				if tier.UpTo != nil && quantity <= *tier.UpTo {
					matchedIdx = i
					break
				}

				if tier.UpTo == nil {
					matchedIdx = i
					break
				}
			}

			if matchedIdx >= 0 {
				matchedTier := pricing.UsageTiered.Tiers[matchedIdx]
				sub := matchedTier.PricePerUnit.Mul(unitsInMillionTokens(quantity))
				item.Subtotal = sub
				item.TierBreakdown = []objects.TierCost{
					{
						UpTo:     matchedTier.UpTo,
						Units:    quantity,
						Subtotal: sub,
					},
				}

				return item, sub
			}

			return item, decimal.Zero
		}

		return item, decimal.Zero
	default:
		return item, decimal.Zero
	}
}

func getUpToOrZero(v *int64) int64 {
	if v == nil {
		return 0
	}

	return *v
}

// ComputeUsageCost calculates total cost and cost items breakdown for the given usage and model price.
// The now parameter is used for time-based schedule matching.
func ComputeUsageCost(usage *llm.Usage, price objects.ModelPrice, now time.Time, images ...[]objects.ImageOutput) ([]objects.CostItem, decimal.Decimal) {
	items, total, _ := computeUsageCostAmounts(usage, price, now, images...)
	return items, total
}

// 保留应用渠道倍率前的合计，零倍率账单也能记录标准费用。
func computeUsageCostAmounts(usage *llm.Usage, price objects.ModelPrice, now time.Time, images ...[]objects.ImageOutput) ([]objects.CostItem, decimal.Decimal, decimal.Decimal) {
	effectiveItems := effectiveModelPriceItems(usage, price, now)
	items, total := computeUsageCostWithItems(usage, effectiveItems, images...)
	if price.Multiplier == nil || price.Multiplier.Equal(decimal.NewFromInt(1)) {
		return items, total, total
	}
	for idx := range items {
		items[idx].Subtotal = items[idx].Subtotal.Mul(*price.Multiplier)
		for tierIdx := range items[idx].TierBreakdown {
			tier := &items[idx].TierBreakdown[tierIdx]
			tier.Subtotal = tier.Subtotal.Mul(*price.Multiplier)
		}
	}
	return items, total.Mul(*price.Multiplier), total
}

func effectiveModelPriceItems(usage *llm.Usage, price objects.ModelPrice, now time.Time) []objects.ModelPriceItem {
	items, _, _ := selectedModelPricing(usage, price, now)
	return items
}

func computeUsageCostWithItems(usage *llm.Usage, priceItems []objects.ModelPriceItem, images ...[]objects.ImageOutput) ([]objects.CostItem, decimal.Decimal) {
	var items []objects.CostItem

	total := decimal.Zero

	for _, it := range priceItems {
		if it.Pricing.Mode == objects.PricingModeImageFixed {
			if len(images) == 0 || len(images[0]) == 0 {
				items = append(items, objects.CostItem{ItemCode: it.ItemCode, Unpriced: true, UnpricedReason: "no_final_image"})
				continue
			}
			for _, output := range images[0] {
				item := objects.CostItem{ItemCode: it.ItemCode, Quantity: 1, Image: &output}
				if rule := it.Pricing.Image.MatchImage(output); rule != nil {
					item.ImageRule, item.Subtotal = rule.Name, rule.Fee
					total = total.Add(rule.Fee)
				} else {
					item.Unpriced = true
					item.UnpricedReason = "image_rule_unmatched"
					width, height := output.BillingDimensions()
					if output.Tier == "" && (width <= 0 || height <= 0) {
						item.UnpricedReason = "image_dimensions_missing"
					}
				}
				items = append(items, item)
			}
			continue
		}
		if usage == nil && it.Pricing.Mode == objects.PricingModeFlatFee {
			item, sub := computeItemSubtotal(1, it.Pricing)
			item.ItemCode = it.ItemCode
			items, total = append(items, item), total.Add(sub)
			continue
		}
		if usage == nil {
			items = append(items, objects.CostItem{ItemCode: it.ItemCode, Unpriced: true, UnpricedReason: "usage_missing"})
			continue
		}
		var quantity int64

		switch it.ItemCode {
		case objects.PriceItemCodePromptText, objects.PriceItemCodePromptImage, objects.PriceItemCodePromptTextCached, objects.PriceItemCodePromptImageCached:
			var reason string
			quantity, reason = modalityTokenQuantity(usage, it.ItemCode)
			if reason != "" {
				items = append(items, objects.CostItem{ItemCode: it.ItemCode, Unpriced: true, UnpricedReason: reason})
				continue
			}
		case objects.PriceItemCodeUsage:
			// Exclude cached tokens from input token cost calculation
			// PromptTokens includes all tokens, so we subtract:
			// - CachedTokens (read from cache)
			// - WriteCachedTokens (write to cache)
			// These are billed separately at different rates
			quantity = usage.PromptTokens
			if usage.PromptTokensDetails != nil {
				quantity -= usage.PromptTokensDetails.CachedTokens
				quantity -= usage.PromptTokensDetails.WriteCachedTokens
			}
			// Clamp to non-negative to handle provider bugs or partial data
			if quantity < 0 {
				quantity = 0
			}
		case objects.PriceItemCodeCompletion:
			quantity = usage.CompletionTokens
		case objects.PriceItemCodePromptCachedToken:
			if usage.PromptTokensDetails != nil {
				quantity = usage.PromptTokensDetails.CachedTokens
			}
		case objects.PriceItemCodeWriteCachedTokens:
			// Handle write cached tokens with variant support
			if usage.PromptTokensDetails != nil {
				// Check if we have 5m/1h cache variants to calculate separately
				if usage.PromptTokensDetails.WriteCached5MinTokens > 0 || usage.PromptTokensDetails.WriteCached1HourTokens > 0 {
					// Process 5m variant if present
					if usage.PromptTokensDetails.WriteCached5MinTokens > 0 {
						pricing := it.FindPromptWriteCacheVariantPricing(objects.PromptWriteCacheVariantCode5Min)
						item, sub := computeItemSubtotal(usage.PromptTokensDetails.WriteCached5MinTokens, pricing)
						item.ItemCode = it.ItemCode
						item.PromptWriteCacheVariantCode = objects.PromptWriteCacheVariantCode5Min
						items = append(items, item)
						total = total.Add(sub)
					}

					// Process 1h variant if present
					if usage.PromptTokensDetails.WriteCached1HourTokens > 0 {
						pricing := it.FindPromptWriteCacheVariantPricing(objects.PromptWriteCacheVariantCode1Hour)
						item, sub := computeItemSubtotal(usage.PromptTokensDetails.WriteCached1HourTokens, pricing)
						item.ItemCode = it.ItemCode
						item.PromptWriteCacheVariantCode = objects.PromptWriteCacheVariantCode1Hour
						items = append(items, item)
						total = total.Add(sub)
					}

					// Skip the shared pricing calculation
					continue
				}

				// Fallback to shared WriteCachedTokens if no variants present
				quantity = usage.PromptTokensDetails.WriteCachedTokens
			}
		default:
			quantity = 0
		}

		item, sub := computeItemSubtotal(quantity, it.Pricing)
		item.ItemCode = it.ItemCode
		items = append(items, item)
		total = total.Add(sub)
	}

	if usage != nil && slices.ContainsFunc(priceItems, func(item objects.ModelPriceItem) bool { return item.ItemCode.IsModalityToken() }) {
		// Only require an omitted input/cache rate when its bucket is used (or
		// unknown). An explicit zero rate remains different from a missing rate.
		for _, group := range [][3]objects.PriceItemCode{
			{objects.PriceItemCodeUsage, objects.PriceItemCodePromptText, objects.PriceItemCodePromptImage},
			{objects.PriceItemCodePromptCachedToken, objects.PriceItemCodePromptTextCached, objects.PriceItemCodePromptImageCached},
		} {
			if slices.ContainsFunc(priceItems, func(item objects.ModelPriceItem) bool { return item.ItemCode == group[0] }) {
				continue
			}
			for _, code := range group[1:] {
				if slices.ContainsFunc(priceItems, func(item objects.ModelPriceItem) bool { return item.ItemCode == code }) {
					continue
				}
				quantity, reason := modalityTokenQuantity(usage, code)
				if quantity == 0 && reason == "" {
					continue
				}
				if reason == "" {
					reason = "input_modality_price_missing"
				}
				items = append(items, objects.CostItem{ItemCode: code, Quantity: quantity, Unpriced: true, UnpricedReason: reason})
			}
		}
	}

	return items, total
}

// findMatchingOverride finds the highest priority override that matches the current time.
// Returns nil if no override matches.
func findMatchingOverride(now time.Time, schedule *objects.PriceSchedule) *objects.PriceOverride {
	if schedule == nil || len(schedule.Overrides) == 0 {
		return nil
	}

	loc, err := time.LoadLocation(schedule.Timezone)
	if err != nil {
		loc = time.UTC
	}

	localNow := now.In(loc)

	var matched *objects.PriceOverride

	for i := range schedule.Overrides {
		override := &schedule.Overrides[i]
		if matchesOverride(localNow, &override.When) {
			if matched == nil || override.Priority < matched.Priority {
				matched = override
			}
		}
	}

	return matched
}

// matchesOverride checks if the given time matches all conditions in the override.
func matchesOverride(now time.Time, when *objects.OverrideWhen) bool {
	if when == nil {
		return false
	}

	// Check daily time range if specified
	if when.DailyTime != nil {
		if !matchesDailyTime(now, when.DailyTime) {
			return false
		}
	}

	// Check weekdays if specified
	if len(when.Weekdays) > 0 {
		weekday := int(now.Weekday())
		if weekday == 0 {
			weekday = 7 // Sunday = 7
		}

		if !slices.Contains(when.Weekdays, weekday) {
			return false
		}
	}

	// Check date range if specified
	if when.DateRange != nil {
		today := now.Format("2006-01-02")
		if today < when.DateRange.Start || today > when.DateRange.End {
			return false
		}
	}

	return true
}

// matchesDailyTime checks if the current time falls within a daily time range.
// Supports cross-midnight ranges (e.g., "22:00"-"06:00").
// Start and End are in "HH:mm" format.
func matchesDailyTime(now time.Time, dt *objects.DailyTimeRange) bool {
	if dt == nil {
		return false
	}

	current := now.Hour()*60 + now.Minute()
	start := parseHHMM(dt.Start)
	end := parseHHMM(dt.End)

	if start > end {
		// Cross-midnight range: e.g., 22:00-06:00
		return current >= start || current < end
	}

	return current >= start && current < end
}

// parseHHMM parses a "HH:mm" string into minutes since midnight.
func parseHHMM(s string) int {
	if len(s) != 5 || s[2] != ':' {
		return 0
	}

	hour := int(s[0]-'0')*10 + int(s[1]-'0')
	minute := int(s[3]-'0')*10 + int(s[4]-'0')

	return hour*60 + minute
}
