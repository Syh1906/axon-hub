package biz

import "github.com/looplj/axonhub/internal/objects"

func hasImagePricingSnapshot(snapshot *objects.RequestCostSnapshot) bool {
	price := snapshot.CurrentPrice()
	if price == nil {
		return false
	}
	for _, item := range effectiveModelPriceItems(nil, *price, snapshot.PricedAt) {
		if item.Pricing.Mode == objects.PricingModeImageFixed {
			return true
		}
	}
	return false
}

// NeedsImageCostEvidence gates image inspection to requests with an image price.
func NeedsImageCostEvidence(snapshot *objects.RequestCostSnapshot) bool {
	return hasImagePricingSnapshot(snapshot)
}

func HasTokenOnlyPrice(snapshot *objects.RequestCostSnapshot) bool {
	price := snapshot.CurrentPrice()
	if price == nil {
		return false
	}
	items := effectiveModelPriceItems(nil, *price, snapshot.PricedAt)
	isTokenPrice := func(p objects.Pricing) bool {
		return p.Mode == objects.PricingModeUsagePerUnit || p.Mode == objects.PricingModeTiered || p.Mode == objects.PricingModeVolume
	}
	for _, item := range items {
		if !isTokenPrice(item.Pricing) {
			return false
		}
		for _, variant := range item.PromptWriteCacheVariants {
			if !isTokenPrice(variant.Pricing) {
				return false
			}
		}
	}
	return len(items) > 0
}

// NeedsUsageLogWithoutTokens reports whether image or flat fees remain chargeable without usage.
func NeedsUsageLogWithoutTokens(snapshot *objects.RequestCostSnapshot) bool {
	price := snapshot.CurrentPrice()
	if price == nil {
		return false
	}
	for _, item := range effectiveModelPriceItems(nil, *price, snapshot.PricedAt) {
		if item.Pricing.Mode == objects.PricingModeFlatFee || item.Pricing.Mode == objects.PricingModeImageFixed {
			return true
		}
	}
	return false
}
