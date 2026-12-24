package biz

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/pkg/requestpayload"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestBudgetQuoteReservesOutputButOnlySettlesUsage(t *testing.T) {
	f := newBudgetFixture(t)
	f.applyCreditRow(t, f.creditRow(t, nil, &BudgetRuleInput{Period: budget.Daily, Mode: budget.Fixed, Limit: "1"}))
	input := createPriceItem(objects.PricingModeUsagePerUnit, 10)
	output := createPriceItem(objects.PricingModeUsagePerUnit, 40)
	output.ItemCode = objects.PriceItemCodeCompletion
	snap := &objects.RequestCostSnapshot{
		ModelPrice:       &objects.ModelPrice{Items: []objects.ModelPriceItem{input, output}},
		ModelOutputLimit: 128000, Applied: objects.AppliedCostMultiplier{Value: decimal.NewFromInt(1)},
	}
	exec := &ent.RequestExecution{CostSnapshot: snap}
	quote, err := f.service.Quote(f.ctx, exec, &llm.Request{}, nil, 80000)
	require.NoError(t, err)
	require.Equal(t, "1.12768000", quote.estimate.String())
	require.Equal(t, "0.96384000", quote.minimum.String())
	explicit, err := f.service.Quote(f.ctx, exec, &llm.Request{MaxTokens: new(int64(8192))}, nil, 80000)
	require.NoError(t, err)
	_, err = f.service.ReserveQuotedAttempt(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, explicit, nil)
	require.ErrorContains(t, err, "exceeds available budget 1.00000000")
	require.Zero(t, f.db.BudgetCharge.Query().CountX(f.ctx))
	short, err := f.service.Estimate(f.ctx, exec, &llm.Request{MaxTokens: new(int64(1000))}, nil, 80000)
	require.NoError(t, err)
	require.Equal(t, "0.84000000", short.String())
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 3, 3, short, nil))
	require.NoError(t, f.service.EndAttempt(f.ctx, 3))
	held, err := f.service.ReserveQuotedAttempt(f.ctx, f.key.ProjectID, f.key.ID, 4, 4, quote, nil)
	require.NoError(t, err)
	require.True(t, held)
	require.Equal(t, "1.00000000", f.creditView(t).Windows[1].Reserved)
	require.NoError(t, f.service.EndAttempt(f.ctx, 4))

	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("1"), ExpectedAvailable: "0"}))
	_, err = f.service.ReserveQuotedAttempt(f.ctx, f.key.ProjectID, f.key.ID, 2, 2, quote, nil)
	require.NoError(t, err)
	require.Equal(t, "0.12768000", *f.creditView(t).FixedReserved)
	actual, err := (&UsageLogService{}).actualBudgetCost(f.ctx, &llm.Usage{PromptTokens: 80000, CompletionTokens: 500, TotalTokens: 80500}, snap)
	require.NoError(t, err)
	require.NotNil(t, actual)
	require.Equal(t, "0.82000000", actual.String())
	_, _, err = f.service.Settle(f.ctx, 2, actual, nil)
	require.NoError(t, err)
	view := f.creditView(t)
	require.Equal(t, "0.18000000", view.Windows[1].Available)
	require.Equal(t, "1.00000000", *view.FixedAvailable)
	require.Equal(t, "0.00000000", *view.FixedReserved)
}

func TestBudgetAdaptiveHoldUsesTightestBalance(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "key", f.key.ID, "1.05")
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("0.4"), ExpectedAvailable: "0"},
		&BudgetRuleInput{Period: budget.Daily, Mode: budget.Fixed, Limit: "0.6"}))
	quote := BudgetQuote{estimate: budgetAmount(t, "1.12768"), minimum: budgetAmount(t, "0.96384")}
	reserve := func(id int) error {
		_, err := f.service.ReserveQuotedAttempt(f.ctx, f.key.ProjectID, f.key.ID, id, id, quote, nil)
		return err
	}
	require.NoError(t, reserve(1))
	require.NoError(t, reserve(1))
	require.ErrorContains(t, reserve(2), "no budget currently available")
	require.Equal(t, "0.40000000", *f.creditView(t).FixedReserved)
	for _, account := range f.db.BudgetAccount.Query().AllX(f.ctx) {
		require.EqualValues(t, budgetAmount(t, "1"), account.Reserved)
	}
	require.NoError(t, f.service.MarkSent(f.ctx, 1))
	require.Error(t, f.service.ResizeUnwrittenAttempt(f.ctx, 1, quote.estimate, nil))
	require.Equal(t, "0.40000000", *f.creditView(t).FixedReserved)
	require.NoError(t, f.service.ResizeUnwrittenAttempt(f.ctx, 1, budgetAmount(t, "0.2"), nil))
	require.NoError(t, f.service.ResizeQuotedAttempt(f.ctx, 1, quote, nil))
	require.Equal(t, "0.40000000", *f.creditView(t).FixedReserved)
	require.NoError(t, f.service.ReleaseUnwrittenAttempt(f.ctx, 1))

	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Balance: new("0.36383999"), ExpectedAvailable: "0.4"}))
	err := reserve(3)
	require.ErrorContains(t, err, "minimum required 0.96384000")
	var denied *BudgetDenied
	require.ErrorAs(t, err, &denied)
	require.True(t, denied.CandidateOnly)
	require.Equal(t, "group", denied.Scope)
	require.Equal(t, "0.00000000", *f.creditView(t).FixedReserved)
	f.applyCreditRow(t, f.creditRow(t, &FixedCreditInput{Delta: new("0.00000001"), ExpectedAvailable: "0.36383999"}))
	require.NoError(t, reserve(4))
	require.Equal(t, "0.36384000", *f.creditView(t).FixedReserved)
	actual := budgetAmount(t, "1.1")
	_, _, err = f.service.Settle(f.ctx, 4, &actual, nil)
	require.NoError(t, err)
	view := f.creditView(t)
	require.Equal(t, "1.10000000", view.Windows[4].Settled)
	require.Equal(t, "0.00000000", *view.FixedAvailable)
	require.Equal(t, "0.00000000", *view.FixedReserved)
	require.ErrorContains(t, reserve(5), "insufficient_budget")
}

func TestBudgetQuoteUsesFinalImageCount(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "key", f.key.ID, "5")
	price := objects.ModelPrice{Items: []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeImageFixed, Image: &objects.ImagePricing{Automatic: true, Rules: []objects.ImagePriceRule{{Name: "1K", Fee: decimal.NewFromInt(1)}}}}}}}
	snap := &objects.RequestCostSnapshot{Price: &price, PriceReferenceID: "fixture", PricedAt: time.Now(), ManualMultiplier: decimal.NewFromInt(1)}
	req := &llm.Request{Image: &llm.ImageRequest{}}
	exec := &ent.RequestExecution{CostSnapshot: snap}
	quote, err := f.service.Estimate(f.ctx, exec, req, &httpclient.Request{Body: []byte(`{"n":10}`)}, 1)
	require.NoError(t, err)
	require.Equal(t, "10.00000000", quote.String())
	err = f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, quote, nil)
	require.True(t, IsBudgetDenied(err))
	require.Zero(t, f.db.BudgetCharge.Query().CountX(f.ctx))
}
func TestBudgetZeroOutputPriceDoesNotRequireOutputLimit(t *testing.T) {
	f := newBudgetFixture(t)
	for _, input := range []int64{0, 1} {
		price := objects.ModelPrice{Items: []objects.ModelPriceItem{
			{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: new(decimal.NewFromInt(input))}},
			{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: new(decimal.Zero)}},
		}}
		snap := &objects.RequestCostSnapshot{Price: &price, PriceReferenceID: "fixture", PricedAt: time.Now(), ManualMultiplier: decimal.NewFromInt(1), Applied: objects.AppliedCostMultiplier{Value: decimal.NewFromInt(1)}}
		quote, err := f.service.Estimate(f.ctx, &ent.RequestExecution{CostSnapshot: snap}, &llm.Request{}, nil, 1000000)
		require.NoError(t, err)
		require.True(t, decimal.NewFromInt(input).Equal(quote.Decimal()))
	}
}
func TestBudgetExpiryAppliesToAuthenticationWithoutBlockingExhaustedReads(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "key", f.key.ID, "1")
	service := &AuthService{APIKeyService: f.admin}
	account := f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindKey)).OnlyX(f.ctx)
	state := account.State
	future := time.Now().Add(time.Hour)
	state.Policy.ExpiresAt = &future
	account.Update().SetState(state).SaveX(f.ctx)
	_, err := service.AuthenticateAPIKey(f.ctx, f.key.Key)
	require.NoError(t, err)
	past := time.Now().Add(-time.Second)
	state.Policy.ExpiresAt = &past
	account.Update().SetState(state).SaveX(f.ctx)
	_, err = service.AuthenticateAPIKey(f.ctx, f.key.Key)
	require.ErrorIs(t, err, ErrInvalidAPIKey)
}

func screenshotBudgetSnapshot() *objects.RequestCostSnapshot {
	price := serviceTierTestPrice()
	price.VolumeTiers = nil
	price.Items = append(price.Items, objects.ModelPriceItem{ItemCode: objects.PriceItemCodeWriteCachedTokens,
		Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: lo.ToPtr(decimal.RequireFromString("2.5"))}})
	return &objects.RequestCostSnapshot{ModelPrice: &price, ModelOutputLimit: 128000,
		Applied: objects.AppliedCostMultiplier{Value: decimal.RequireFromString("0.18")}, ManualMultiplier: decimal.NewFromInt(1)}
}

func screenshotBudgetBody() []byte {
	image := `{"type":"input_image","image_url":"data:image/png;base64,` + strings.Repeat("A", 3100000) + `"}`
	return []byte(`{"input":[{"type":"function_call_output","output":[` + strings.TrimSuffix(strings.Repeat(image+",", 10), ",") + `]}]}`)
}

func TestBudgetQuoteIgnoresImageEncodingSize(t *testing.T) {
	for name, template := range map[string]string{
		"responses tool output": `{"input":[{"type":"function_call_output","output":[{"type":"input_image","image_url":"data:image/png;base64,%s"}]}]}`,
		"chat completion":       `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]}]}`,
		"anthropic tool result": `{"messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"%s"}}]}]}]}`,
		"gemini":                `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			service := &BudgetService{}
			execution := &ent.RequestExecution{CostSnapshot: screenshotBudgetSnapshot()}
			execution.CostSnapshot.ModelPrice.VolumeTiers = serviceTierTestPrice().VolumeTiers
			quote := func(data string) string {
				amount, err := service.Estimate(t.Context(), execution, &llm.Request{}, &httpclient.Request{Body: fmt.Appendf(nil, template, data)}, 0)
				require.NoError(t, err)
				return amount.String()
			}
			require.Equal(t, quote("AAAA"), quote(strings.Repeat("A", 1000000)), "image transfer encoding must not count as text tokens or select long-context prices")
		})
	}
}

func TestBudgetQuoteScreenshotHistoryFitsRemainingDailyBudget(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "group", f.group.ID, "35")
	spent := budgetAmount(t, "26.38029424")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, spent, nil))
	_, _, err := f.service.Settle(f.ctx, 1, &spent, nil)
	require.NoError(t, err)

	quote, err := f.service.Estimate(f.ctx, &ent.RequestExecution{CostSnapshot: screenshotBudgetSnapshot()}, &llm.Request{}, &httpclient.Request{Body: screenshotBudgetBody()}, 2000)
	require.NoError(t, err)
	require.Less(t, quote, budgetAmount(t, "1"), "ten encoded screenshots must not reserve millions of text tokens")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 2, 2, quote, nil))
	actual := budgetAmount(t, "0.005247")
	_, _, err = f.service.Settle(f.ctx, 2, &actual, nil)
	require.NoError(t, err)
	account := f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindGroup)).OnlyX(f.ctx)
	require.Zero(t, account.Reserved)
	view, err := f.service.View(f.ctx, f.key.ProjectID, "group", f.group.ID, "Asia/Shanghai")
	require.NoError(t, err)
	for _, window := range view.Windows {
		require.Equal(t, "26.38554124", window.Settled)
	}
}

func TestBudgetQuoteWithImplicitOutputFitsRemainingGroupBudget(t *testing.T) {
	f := newBudgetFixture(t)
	var rules []*BudgetRuleInput
	for _, rule := range initialBudgetRules() {
		limit := "0"
		if rule.Period == budget.Daily {
			limit = "35"
		}
		rules = append(rules, &BudgetRuleInput{Period: rule.Period, Mode: rule.Mode, Limit: limit})
	}
	_, err := f.admin.SaveBudget(f.ctx, "group", f.group.ID, BudgetSettingsInput{Rules: rules, Timezone: "UTC", OperationID: "daily"})
	require.NoError(t, err)
	spent := budgetAmount(t, "28.04257024")
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 1, 1, spent, nil))
	_, _, err = f.service.Settle(f.ctx, 1, &spent, nil)
	require.NoError(t, err)

	input := createPriceItem(objects.PricingModeUsagePerUnit, 8)
	write := createPriceItem(objects.PricingModeUsagePerUnit, 10)
	write.ItemCode = objects.PriceItemCodeWriteCachedTokens
	output := createPriceItem(objects.PricingModeUsagePerUnit, 40)
	output.ItemCode = objects.PriceItemCodeCompletion
	snap := &objects.RequestCostSnapshot{
		ModelPrice:       &objects.ModelPrice{Items: []objects.ModelPriceItem{input, write, output}},
		ModelOutputLimit: 128000, Applied: objects.AppliedCostMultiplier{Value: decimal.NewFromInt(1)},
	}
	exec := &ent.RequestExecution{CostSnapshot: snap}
	req := &llm.Request{}
	body := `{"input":"` + strings.Repeat("x", 564640) + `"}`
	raw := &httpclient.Request{Body: []byte(body)}
	quote, err := f.service.Estimate(f.ctx, exec, req, raw, 0)
	require.NoError(t, err)
	require.NoError(t, f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 2, 2, quote, nil))
	// 输入按 188218 个 Token 的最高候选单价预留，输出按 8192 个预留。
	require.Equal(t, "2.20986000", quote.String())
	require.Equal(t, body, string(raw.Body))
	require.Nil(t, req.MaxTokens)
	require.Nil(t, req.MaxCompletionTokens)
	require.EqualValues(t, 128000, snap.ModelOutputLimit)

	// 实际费用超过预留时仍须全额结算，达到日限额后阻止后续请求。
	actual := budgetAmount(t, "7.1")
	_, _, err = f.service.Settle(f.ctx, 2, &actual, nil)
	require.NoError(t, err)
	account := f.db.BudgetAccount.Query().Where(budgetaccount.OwnerKindEQ(budgetaccount.OwnerKindGroup)).OnlyX(f.ctx)
	require.Zero(t, account.Reserved)
	require.Equal(t, "35.14257024", account.State.Counters[budget.Daily].Amount.String())
	err = f.service.Reserve(f.ctx, f.key.ProjectID, f.key.ID, 3, 3, quote, nil)
	var denied *BudgetDenied
	require.ErrorAs(t, err, &denied)
	require.False(t, denied.CandidateOnly)
	require.Equal(t, budget.Daily, denied.Period)
	require.EqualError(t, err, "group budget: insufficient_budget (daily)")
}

func TestBudgetQuoteOutputLimitSources(t *testing.T) {
	output := createPriceItem(objects.PricingModeUsagePerUnit, 1)
	output.ItemCode = objects.PriceItemCodeCompletion
	for _, tc := range []struct {
		name       string
		modelLimit int64
		req        llm.Request
		body       string
		want       string
		minimum    string
	}{
		{"small model", 2048, llm.Request{}, "{}", "0.00204800", "0.00204800"},
		{"medium model", 6000, llm.Request{}, "{}", "0.00600000", "0.00409600"},
		{"large model", 128000, llm.Request{}, "{}", "0.00819200", "0.00409600"},
		{"explicit completion limit", 128000, llm.Request{MaxCompletionTokens: lo.ToPtr(int64(64000))}, "{}", "0.06400000", "0.06400000"},
		{"final output override", 128000, llm.Request{MaxTokens: lo.ToPtr(int64(4096))}, `{"max_output_tokens":32000}`, "0.03200000", "0.03200000"},
		{"final output matches default", 128000, llm.Request{}, `{"max_output_tokens":8192}`, "0.00819200", "0.00819200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := &objects.RequestCostSnapshot{
				ModelPrice:       &objects.ModelPrice{Items: []objects.ModelPriceItem{output}},
				ModelOutputLimit: tc.modelLimit,
				Applied:          objects.AppliedCostMultiplier{Value: decimal.NewFromInt(1)},
			}
			quote, err := (&BudgetService{}).Quote(t.Context(), &ent.RequestExecution{CostSnapshot: snap}, &tc.req, &httpclient.Request{Body: []byte(tc.body)}, 0)
			require.NoError(t, err)
			require.Equal(t, tc.want, quote.estimate.String())
			require.Equal(t, tc.minimum, quote.minimum.String())
		})
	}
}

func TestBudgetAdaptiveHoldPreservesInputFeesAndTierPrices(t *testing.T) {
	input := createPriceItem(objects.PricingModeUsagePerUnit, 8)
	write := createPriceItem(objects.PricingModeUsagePerUnit, 10)
	write.ItemCode = objects.PriceItemCodeWriteCachedTokens
	fee := createPriceItem(objects.PricingModeFlatFee, 1)
	fee.ItemCode = objects.PriceItemCodePromptCachedToken
	output := objects.ModelPriceItem{
		ItemCode: objects.PriceItemCodeCompletion,
		Pricing: objects.Pricing{Mode: objects.PricingModeTiered, UsageTiered: &objects.TieredPricing{Tiers: []objects.PriceTier{
			{UpTo: new(int64(4096)), PricePerUnit: decimal.NewFromInt(40)},
			{PricePerUnit: decimal.NewFromInt(10)},
		}}},
	}
	snapshot := &objects.RequestCostSnapshot{
		ModelPrice:       &objects.ModelPrice{Items: []objects.ModelPriceItem{input, write, fee, output}},
		ModelOutputLimit: 128000, Applied: objects.AppliedCostMultiplier{Value: decimal.RequireFromString("0.5")},
		ManualMultiplier: decimal.NewFromInt(1),
	}
	quote, err := (&BudgetService{}).Quote(t.Context(), &ent.RequestExecution{CostSnapshot: snapshot}, &llm.Request{}, nil, 80000)
	require.NoError(t, err)
	// 固定费 1，输入预留 0.4，首档输出预留 0.08192，次档输出预留 0.02048。
	require.Equal(t, "1.50240000", quote.estimate.String())
	require.Equal(t, "1.48192000", quote.minimum.String())
	output.Pricing.UsageTiered.Tiers[1].PricePerUnit = decimal.NewFromInt(80)
	quote, err = (&BudgetService{}).Quote(t.Context(), &ent.RequestExecution{CostSnapshot: snapshot}, &llm.Request{}, nil, 80000)
	require.NoError(t, err)
	require.Equal(t, "1.64576000", quote.estimate.String())
	require.Equal(t, "1.52288000", quote.minimum.String())
}

func TestBudgetQuoteGeminiOutputOverride(t *testing.T) {
	output := createPriceItem(objects.PricingModeUsagePerUnit, 1)
	output.ItemCode = objects.PriceItemCodeCompletion
	exec := &ent.RequestExecution{
		Format: string(llm.APIFormatGeminiContents),
		CostSnapshot: &objects.RequestCostSnapshot{
			ModelPrice:       &objects.ModelPrice{Items: []objects.ModelPriceItem{output}},
			ModelOutputLimit: 128000, Applied: objects.AppliedCostMultiplier{Value: decimal.NewFromInt(1)},
		},
	}
	service := &BudgetService{}
	raw := &httpclient.Request{Body: []byte(`{"generationConfig":{"maxOutputTokens":32000}}`)}
	quote, err := service.Estimate(t.Context(), exec, &llm.Request{}, raw, 0)
	require.NoError(t, err)
	require.Equal(t, "0.03200000", quote.String())

	req := &llm.Request{MaxTokens: lo.ToPtr(int64(4096))}
	raw.Body = []byte(`{"request":{"generationConfig":{"maxOutputTokens":16000}}}`)
	quote, err = service.Estimate(t.Context(), exec, req, raw, 0)
	require.NoError(t, err)
	require.Equal(t, "0.01600000", quote.String())
}

func TestBudgetQuoteKeepsFinalTextAndOutputLimits(t *testing.T) {
	service := &BudgetService{}
	snapshot := screenshotBudgetSnapshot()
	snapshot.ModelPrice.Items = snapshot.ModelPrice.Items[:2]
	snapshot.ModelPrice.VolumeTiers = nil
	execution := &ent.RequestExecution{CostSnapshot: snapshot}
	request := &llm.Request{MaxTokens: lo.ToPtr(int64(1))}
	// The final raw body wins over the earlier normalized text and output cap.
	body := []byte(`{"input":"` + strings.Repeat("x", 30000) + `","max_output_tokens":1000}`)
	quote, err := service.Estimate(t.Context(), execution, request, &httpclient.Request{Body: []byte(`{"max_output_tokens":1}`), JSONBody: body}, 0)
	require.NoError(t, err)
	require.Greater(t, quote, budgetAmount(t, "0.0054"))
	_, err = service.Estimate(t.Context(), execution, request, &httpclient.Request{Body: []byte(`{"max_output_tokens":0}`)}, 0)
	require.ErrorContains(t, err, "invalid output limit")
	// JSON-looking text remains billable text, not a protocol image part.
	body = []byte(`{"input":"data:image/png;base64,` + strings.Repeat("A", 30000) + `"}`)
	quote, err = service.Estimate(t.Context(), execution, request, &httpclient.Request{Body: body}, 0)
	require.NoError(t, err)
	require.Greater(t, quote, budgetAmount(t, "0.0036"))
}

func TestBudgetQuoteInputCacheAlternativesAreExclusive(t *testing.T) {
	snapshot := screenshotBudgetSnapshot()
	quote, err := (&BudgetService{}).Estimate(t.Context(), &ent.RequestExecution{CostSnapshot: snapshot}, &llm.Request{MaxTokens: lo.ToPtr(int64(1000))}, nil, 100000)
	require.NoError(t, err)
	// 100k input at max(2, 0.1, 2.5), plus 1k output at 10; apply 0.18 once.
	require.Equal(t, "0.04680000", quote.String())
	// A separate fixed charge is additive, not another token-rate alternative.
	snapshot.ModelPrice.Items[2].Pricing = objects.Pricing{Mode: objects.PricingModeFlatFee, FlatFee: lo.ToPtr(decimal.NewFromInt(1))}
	quote, err = (&BudgetService{}).Estimate(t.Context(), &ent.RequestExecution{CostSnapshot: snapshot}, &llm.Request{MaxTokens: lo.ToPtr(int64(1000))}, nil, 100000)
	require.NoError(t, err)
	require.Equal(t, "1.04680000", quote.String())
	// Fixed cache-write variants remain additive to ordinary token input.
	snapshot.ModelPrice.Items = append(snapshot.ModelPrice.Items[:2], snapshot.ModelPrice.Items[3])
	snapshot.ModelPrice.Items[2].PromptWriteCacheVariants = []objects.PromptWriteCacheVariant{{VariantCode: objects.PromptWriteCacheVariantCode1Hour,
		Pricing: objects.Pricing{Mode: objects.PricingModeFlatFee, FlatFee: lo.ToPtr(decimal.NewFromInt(1))}}}
	quote, err = (&BudgetService{}).Estimate(t.Context(), &ent.RequestExecution{CostSnapshot: snapshot}, &llm.Request{MaxTokens: lo.ToPtr(int64(1000))}, nil, 100000)
	require.NoError(t, err)
	require.Equal(t, "1.03780000", quote.String())
}

func TestBudgetQuoteSingleInputKeepsTieredPrice(t *testing.T) {
	for _, mode := range []objects.PricingMode{objects.PricingModeTiered, objects.PricingModeVolume} {
		t.Run(string(mode), func(t *testing.T) {
			price := objects.ModelPrice{Items: []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeUsage,
				Pricing: objects.Pricing{Mode: mode, UsageTiered: &objects.TieredPricing{Tiers: []objects.PriceTier{
					{UpTo: lo.ToPtr(int64(500)), PricePerUnit: decimal.NewFromInt(10)},
					{PricePerUnit: decimal.Zero},
				}}}}}}
			snapshot := &objects.RequestCostSnapshot{ModelPrice: &price, Applied: objects.AppliedCostMultiplier{Value: decimal.NewFromInt(1)}}
			quote, err := (&BudgetService{}).Estimate(t.Context(), &ent.RequestExecution{CostSnapshot: snapshot}, &llm.Request{}, nil, 1000)
			require.NoError(t, err)
			want := "0.00500000"
			if mode == objects.PricingModeVolume {
				want = "0.00000000"
			}
			require.Equal(t, want, quote.String(), "without an input split, preserve the configured tier calculation")
			// Cached and uncached subsets may both hit the first, dearer tier.
			cache := price.Items[0]
			cache.ItemCode = objects.PriceItemCodePromptCachedToken
			price.Items = append(price.Items, cache)
			quote, err = (&BudgetService{}).Estimate(t.Context(), &ent.RequestExecution{CostSnapshot: snapshot}, &llm.Request{}, nil, 1000)
			require.NoError(t, err)
			require.Equal(t, "0.01000000", quote.String(), "split input reserves the maximum reachable rate once")
		})
	}
}

func BenchmarkBudgetQuoteScreenshotHistory(b *testing.B) {
	execution := &ent.RequestExecution{CostSnapshot: screenshotBudgetSnapshot()}
	raw := &httpclient.Request{Body: screenshotBudgetBody()}
	service := &BudgetService{}
	for _, inspect := range []bool{false, true} {
		b.Run(fmt.Sprintf("inspect=%t", inspect), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(raw.Body)))
			for b.Loop() {
				// Execution persistence already inspects this same final body.
				if inspect {
					requestpayload.Inspect(raw.Body)
				}
				if _, err := service.Estimate(context.Background(), execution, &llm.Request{}, raw, 2000); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
