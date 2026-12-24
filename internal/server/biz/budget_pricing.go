package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/shopspring/decimal"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channelmodelpriceversion"
	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// 仅用于未指定输出上限时的临时预留，不限制实际生成长度。
const (
	defaultBudgetOutputTokens int64 = 8192
	minimumBudgetOutputTokens int64 = 4096
)

// 只解析计费所需的标量，避免复制正文中的大图。
type budgetRequestControls struct {
	N                   json.RawMessage `json:"n"`
	MaxTokens           json.RawMessage `json:"max_tokens"`
	MaxOutputTokens     json.RawMessage `json:"max_output_tokens"`
	MaxCompletionTokens json.RawMessage `json:"max_completion_tokens"`
}

func (c *budgetRequestControls) decode(body []byte, format string) error {
	if format != string(llm.APIFormatGeminiContents) {
		return json.Unmarshal(body, c)
	}
	// Antigravity 将 Gemini 请求放在 request 字段内。
	type geminiRequest struct {
		GenerationConfig struct {
			MaxOutputTokens json.RawMessage `json:"maxOutputTokens"`
		} `json:"generationConfig"`
	}
	var payload struct {
		geminiRequest

		Request *geminiRequest `json:"request"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return err
	}
	c.MaxOutputTokens = payload.GenerationConfig.MaxOutputTokens
	if payload.Request != nil {
		c.MaxOutputTokens = payload.Request.GenerationConfig.MaxOutputTokens
	}
	return nil
}

// BudgetQuote 同时保留常规预估和最低预占。实际占用由密钥与分组加锁后的可用余额决定。
type BudgetQuote struct {
	estimate budget.Amount
	minimum  budget.Amount
}

// Estimate 返回常规预估，供只需要金额的调用方使用。
func (s *BudgetService) Estimate(ctx context.Context, execution *ent.RequestExecution, req *llm.Request, raw *httpclient.Request, promptTokens int64) (budget.Amount, error) {
	quote, err := s.Quote(ctx, execution, req, raw, promptTokens)
	return quote.estimate, err
}

type budgetQuantities struct {
	promptTokens int64
	outputTokens int64
	imageCount   int64
}

func quoteQuantities(ctx context.Context, req *llm.Request, raw *httpclient.Request, format string, promptTokens int64) (budgetQuantities, error) {
	output := int64(0)
	imageCount := int64(1)
	if req.Image != nil && req.Image.N != nil {
		imageCount = *req.Image.N
	}
	if req.MaxCompletionTokens != nil {
		output = *req.MaxCompletionTokens
	} else if req.MaxTokens != nil {
		output = *req.MaxTokens
	}
	// 渠道改写或透传可能改变输出上限，以实际发送的请求为准。
	if raw != nil {
		body := raw.Body
		if len(raw.JSONBody) > 0 {
			body = raw.JSONBody
		}
		var fields budgetRequestControls
		if fields.decode(body, format) == nil {
			if len(fields.N) > 0 && req.Image != nil {
				if json.Unmarshal(fields.N, &imageCount) != nil || imageCount <= 0 {
					return budgetQuantities{}, fmt.Errorf("invalid image output count")
				}
			}
			for _, value := range []json.RawMessage{fields.MaxTokens, fields.MaxOutputTokens, fields.MaxCompletionTokens} {
				if len(value) > 0 {
					var limit int64
					if json.Unmarshal(value, &limit) != nil || limit <= 0 {
						return budgetQuantities{}, fmt.Errorf("invalid output limit")
					}
					output = limit
				}
			}
			textBytes := len(body)
			imageTokens := int64(0)
			if images, content := inspectRequestBody(ctx, body); images != nil {
				textBytes -= content.ImageBytes
				// 仅按图片数量估算图片用量，避免把编码长度算成文本。
				imageTokens = int64(images.Count) * 128
			}
			promptTokens = max(promptTokens, int64((textBytes+2)/3)+imageTokens)
		}
	}
	if output < 0 {
		return budgetQuantities{}, fmt.Errorf("invalid output limit")
	}
	return budgetQuantities{promptTokens: promptTokens, outputTokens: output, imageCount: imageCount}, nil
}

func (s *BudgetService) budgetOutputLimit(ctx context.Context, execution *ent.RequestExecution) (int64, error) {
	card, err := authz.RunAsHost(ctx, s.db, "budget-output-limit", func(ctx context.Context) (*ent.Model, error) {
		if execution.Selection != nil && execution.Selection.UseActualModelPrice {
			matches, err := matchModelStandardPrices(ctx, s.db, []string{execution.ModelID}, model.StatusEnabled)
			if err != nil || len(matches) == 0 {
				return nil, err
			}
			return matches[0].Model, nil
		}
		return s.db.Model.Query().Where(model.ModelIDEQ(execution.ModelID)).Only(ctx)
	})
	if err != nil && !ent.IsNotFound(err) {
		return 0, err
	}
	if card == nil || card.ModelCard == nil || card.ModelCard.Limit.Output <= 0 {
		return 0, fmt.Errorf("an output limit is required for budget estimation")
	}
	return int64(card.ModelCard.Limit.Output), nil
}

func estimateBudgetItem(snap *objects.RequestCostSnapshot, pricing objects.Pricing, quantity int64, splitInput bool) decimal.Decimal {
	multiplier := snap.Applied.Value
	if pricing.Mode == objects.PricingModeFlatFee {
		multiplier = snap.ManualMultiplier
	}
	if splitInput &&
		(pricing.Mode == objects.PricingModeTiered || pricing.Mode == objects.PricingModeVolume) && pricing.UsageTiered != nil {
		// 各类输入的占比尚不明确，按可达档位中的最高单价预留一次。
		maximum := decimal.Zero
		var previous int64
		for _, tier := range pricing.UsageTiered.Tiers {
			if quantity <= previous {
				break
			}
			maximum = decimal.Max(maximum, tier.PricePerUnit)
			if tier.UpTo == nil {
				break
			}
			previous = *tier.UpTo
		}
		return maximum.Mul(unitsInMillionTokens(quantity)).Mul(multiplier)
	}
	_, subtotal := computeItemSubtotal(quantity, pricing)
	return subtotal.Mul(multiplier)
}

// Quote 使用同一份最终请求和计费快照计算两档金额，不改写上游请求。
func (s *BudgetService) Quote(ctx context.Context, execution *ent.RequestExecution, req *llm.Request, raw *httpclient.Request, promptTokens int64) (BudgetQuote, error) {
	snap := execution.CostSnapshot.BilledPrice()
	currentPrice := snap.CurrentPrice()
	if currentPrice == nil {
		return BudgetQuote{}, fmt.Errorf("the selected model has no price")
	}
	if req == nil {
		return BudgetQuote{}, fmt.Errorf("missing request")
	}
	quantities, err := quoteQuantities(ctx, req, raw, execution.Format, promptTokens)
	if err != nil {
		return BudgetQuote{}, err
	}
	promptTokens, output := quantities.promptTokens, quantities.outputTokens
	price := *currentPrice
	estimatedUsage := &llm.Usage{PromptTokens: promptTokens, CompletionTokens: output, TotalTokens: promptTokens + output}
	effective, overrides, contextPrice := selectedModelPricing(estimatedUsage, price, snap.PricedAt)
	decision := snap.ServiceTier.RequestDecision()
	resolve := func(item objects.ModelPriceItem, variant objects.PromptWriteCacheVariantCode) (objects.Pricing, bool) {
		variant = snap.CacheWriteBilling.PricingVariant(variant)
		base := item.Pricing
		if variant != "" {
			base = item.FindPromptWriteCacheVariantPricing(variant)
		}
		rule := objects.ResolveServiceTierItem(decision.Mode, contextPrice.InputTokens, price.ServiceTiers, overrides, item.ItemCode, variant)
		return rule.Apply(base)
	}
	if len(effective) == 0 {
		return BudgetQuote{}, fmt.Errorf("the selected model has no price items")
	}
	needsOutput := false
	for _, item := range effective {
		if item.ItemCode == objects.PriceItemCodeCompletion && item.Pricing.Mode != objects.PricingModeFlatFee && item.Pricing.Mode != objects.PricingModeImageFixed {
			resolved, priced := resolve(item, "")
			if !priced {
				return BudgetQuote{}, fmt.Errorf("the requested output service tier has no configured price")
			}
			needsOutput = needsOutput || (!snap.Applied.Value.IsZero() && budgetPricingPositive(resolved))
		}
	}
	modelLimit := snap.ModelOutputLimit
	if needsOutput && output == 0 && modelLimit == 0 {
		modelLimit, err = s.budgetOutputLimit(ctx, execution)
		if err != nil {
			return BudgetQuote{}, err
		}
	}
	implicitOutput := needsOutput && output == 0
	if implicitOutput {
		output = min(modelLimit, defaultBudgetOutputTokens)
	}
	outputReduction := decimal.Zero
	total := decimal.Zero
	splitInput := slices.ContainsFunc(effective, func(item objects.ModelPriceItem) bool {
		return item.ItemCode.IsModalityToken() || item.ItemCode == objects.PriceItemCodePromptCachedToken || item.ItemCode == objects.PriceItemCodeWriteCachedTokens
	})
	inputEstimate := decimal.Zero
	for _, item := range effective {
		if req.Video != nil && item.Pricing.Mode != objects.PricingModeFlatFee {
			return BudgetQuote{}, fmt.Errorf("video pricing cannot be estimated")
		}
		if item.Pricing.Mode == objects.PricingModeImageFixed {
			if req.Image == nil || item.Pricing.Image == nil {
				return BudgetQuote{}, fmt.Errorf("image output count is unknown")
			}
			n := quantities.imageCount
			if n <= 0 {
				return BudgetQuote{}, fmt.Errorf("invalid image output count")
			}
			highest := decimal.Zero
			for _, rule := range item.Pricing.Image.Rules {
				if rule.Fee.GreaterThan(highest) {
					highest = rule.Fee
				}
			}
			total = total.Add(highest.Mul(decimal.NewFromInt(n)).Mul(snap.ManualMultiplier))
			continue
		}
		quantity := promptTokens
		if item.ItemCode == objects.PriceItemCodeCompletion {
			quantity = output
		}
		// Reserve input/cache-write alternatives conservatively; actual settlement
		// uses the provider's mutually exclusive token counts.
		resolved, priced := resolve(item, "")
		if !priced && quantity > 0 {
			return BudgetQuote{}, fmt.Errorf("the requested service tier item has no configured price")
		}
		splitItem := splitInput && item.ItemCode != objects.PriceItemCodeCompletion
		subtotal := estimateBudgetItem(snap, resolved, quantity, splitItem)
		if implicitOutput && output > minimumBudgetOutputTokens && item.ItemCode == objects.PriceItemCodeCompletion && resolved.Mode != objects.PricingModeFlatFee {
			// 阶梯价按较短输出重新计价。优惠跨档时，预留降幅最多为该项费用的一半。
			_, shorter := computeItemSubtotal(minimumBudgetOutputTokens, resolved)
			floor := decimal.Max(shorter.Mul(snap.Applied.Value), subtotal.Mul(decimal.New(5, -1)))
			if floor.LessThan(subtotal) {
				outputReduction = outputReduction.Add(subtotal.Sub(floor))
			}
		}
		inputAlternative := item.ItemCode != objects.PriceItemCodeCompletion && resolved.Mode != objects.PricingModeFlatFee
		if item.ItemCode == objects.PriceItemCodeWriteCachedTokens {
			for _, variant := range []objects.PromptWriteCacheVariantCode{objects.PromptWriteCacheVariantCode5Min, objects.PromptWriteCacheVariantCode1Hour} {
				variantPrice, priced := resolve(item, variant)
				if !priced && quantity > 0 {
					return BudgetQuote{}, fmt.Errorf("the requested cache variant has no configured price")
				}
				// A fixed variant may be charged alongside uncached input.
				inputAlternative = inputAlternative && variantPrice.Mode != objects.PricingModeFlatFee
				value := estimateBudgetItem(snap, variantPrice, quantity, splitItem)
				if value.GreaterThan(subtotal) {
					subtotal = value
				}
			}
		}
		if inputAlternative {
			// Only the total input estimate is known before dispatch. Its modality
			// and cache alternatives are exclusive, so reserve the largest cost.
			inputEstimate = decimal.Max(inputEstimate, subtotal)
		} else {
			total = total.Add(subtotal)
		}
	}
	total = total.Add(inputEstimate)
	estimate, err := budget.ReserveAmount(total)
	if err != nil {
		return BudgetQuote{}, err
	}
	minimum := estimate
	if outputReduction.IsPositive() {
		minimum, err = budget.ReserveAmount(total.Sub(outputReduction))
		if err != nil {
			return BudgetQuote{}, err
		}
	}
	return BudgetQuote{estimate: estimate, minimum: minimum}, nil
}

func (s *UsageLogService) actualBudgetCost(ctx context.Context, usage *llm.Usage, snapshot *objects.RequestCostSnapshot) (*budget.Amount, error) {
	if snapshot == nil {
		return nil, nil
	}
	price, err := s.budgetSnapshotPrice(ctx, snapshot)
	if err != nil || price == nil {
		return nil, err
	}
	if len(effectiveModelPriceItems(usage, *price, snapshot.PricedAt)) == 0 {
		return nil, nil
	}
	items, total := computeCostFromSnapshot(usage, *price, snapshot.BilledPrice())
	for _, item := range items {
		if item.Unpriced {
			return nil, nil
		}
	}
	value, err := budget.ParseAmount(total.Round(8).StringFixed(8))
	if err != nil {
		return nil, err
	}
	return &value, nil
}

func budgetPricingPositive(pricing objects.Pricing) bool {
	if pricing.UsagePerUnit != nil {
		return pricing.UsagePerUnit.IsPositive()
	}
	if pricing.UsageTiered != nil {
		for _, tier := range pricing.UsageTiered.Tiers {
			if tier.PricePerUnit.IsPositive() {
				return true
			}
		}
	}
	return false
}

func (s *UsageLogService) budgetSnapshotPrice(ctx context.Context, snapshot *objects.RequestCostSnapshot) (*objects.ModelPrice, error) {
	if snapshot == nil {
		return nil, nil
	}
	price := snapshot.CurrentPrice()
	if price == nil {
		if snapshot.PriceReferenceID == "" {
			return nil, nil
		}
		version, err := authz.RunWithSystemBypass(ctx, "budget-settlement-price", func(ctx context.Context) (*ent.ChannelModelPriceVersion, error) {
			return s.db.ChannelModelPriceVersion.Query().Where(channelmodelpriceversion.ReferenceID(snapshot.PriceReferenceID)).Only(ctx)
		})
		if ent.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		price = &version.Price
	}

	return price, nil
}
