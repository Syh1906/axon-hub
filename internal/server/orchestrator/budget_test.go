package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai"
	openairesponses "github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func setupBudgetRequest(t *testing.T) (context.Context, *ent.Client, *biz.Channel, *biz.RequestService, *biz.SystemService, *biz.UsageLogService, *ent.APIKey) {
	t.Helper()
	ctx, db := setupTest(t)
	project := createTestProject(t, ctx, db)
	ch := createTestChannel(t, ctx, db)
	key := db.APIKey.Create().SetProjectID(project.ID).SetUserID(1).SetName("budget").SetKey("fixture-budget").SaveX(ctx)
	ctx = contexts.WithAPIKey(contexts.WithProjectID(ctx, project.ID), key)
	fee := decimal.RequireFromString("0.6")
	price := objects.ModelPrice{Items: []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeFlatFee, FlatFee: &fee}}}}
	db.ChannelModelPrice.Create().SetChannelID(ch.ID).SetModelID("gpt-4").SetPrice(price).SetReferenceID("budget-price").SaveX(ctx)
	channels, requests, system, usage := setupTestServices(t, db)
	out, err := openai.NewOutboundTransformer(ch.BaseURL, ch.Credentials.APIKey)
	require.NoError(t, err)
	loaded := &biz.Channel{Channel: ch, Outbound: out}
	channels.PreloadModelPricesForTest(ctx, loaded)
	state := budget.NewState()
	state.Policy.StartedAt = time.Now().Add(-time.Second)
	state.Policy.Rules = []budget.Rule{{Period: budget.Total, Mode: budget.Fixed, Limit: 100000000}}
	db.BudgetAccount.Create().SetProjectID(project.ID).SetOwnerKind(budgetaccount.OwnerKindKey).SetOwnerID(key.ID).SetState(state).SaveX(ctx)
	return ctx, db, loaded, requests, system, usage, key
}

func TestBudgetPipelineRejectsBeforeTransportAndSettlesActualCost(t *testing.T) {
	ctx, db, ch, requests, system, usage, key := setupBudgetRequest(t)
	executor := &mockExecutor{response: &httpclient.Response{StatusCode: 200, Body: buildMockOpenAIResponse("budget-response", "gpt-4", "hello", 10, 20), Headers: http.Header{"Content-Type": []string{"application/json"}}}}
	processor := &ChatCompletionOrchestrator{channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{ch}, "gpt-4")}, Inbound: openai.NewInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService, PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage, PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager()}
	_, err := processor.Process(ctx, buildTestRequest("gpt-4", "hello", false))
	require.NoError(t, err)
	require.True(t, executor.requestCalled)
	charge := db.BudgetCharge.Query().OnlyX(ctx)
	require.Equal(t, budgetcharge.StatusSettled, charge.Status)
	require.Equal(t, int64(60000000), *charge.Actual)
	require.Equal(t, 1, db.UsageLog.Query().CountX(ctx))
	require.Equal(t, 1, db.BudgetPosting.Query().CountX(ctx))
	require.NoError(t, system.SaveReplyRules(ctx, 0, []byte(finalLimitRule)))
	executor.requestCalled = false
	_, err = processor.Process(ctx, buildTestRequest("gpt-4", "hello again", false))
	require.Error(t, err)
	require.False(t, executor.requestCalled)
	var rejection *httpclient.Error
	require.ErrorAs(t, err, &rejection)
	require.Equal(t, http.StatusTooManyRequests, rejection.StatusCode)
	require.Equal(t, "insufficient_budget", gjson.GetBytes(rejection.Body, "error.code").String())
	require.Contains(t, gjson.GetBytes(rejection.Body, "error.message").String(), "estimated cost 0.60000000 exceeds available budget 0.40000000")
	dispatched := db.RequestExecution.Query().Where(requestexecution.StatusEQ(requestexecution.StatusCompleted)).OnlyX(ctx)
	rejected := db.RequestExecution.Query().Where(requestexecution.StatusEQ(requestexecution.StatusFailed)).OnlyX(ctx)
	require.Equal(t, objects.RequestExecutionDispatchStarted, dispatched.Selection.Dispatch)
	require.Equal(t, objects.RequestExecutionDispatchPending, rejected.Selection.Dispatch)
	// 反例验证：预算拦截发生在写入 channel_id 之后，但请求级派发证据明确记为 false。
	dispatchedReq := db.Request.GetX(ctx, dispatched.RequestID)
	rejectedReq := db.Request.GetX(ctx, rejected.RequestID)
	require.NotNil(t, dispatchedReq.BillingDispatched)
	require.True(t, *dispatchedReq.BillingDispatched)
	require.Equal(t, ch.ID, rejectedReq.ChannelID)
	require.NotNil(t, rejectedReq.BillingDispatched)
	require.False(t, *rejectedReq.BillingDispatched)
	view, err := usage.BudgetService.View(ctx, key.ProjectID, "key", key.ID, "UTC")
	require.NoError(t, err)
	require.Equal(t, "0.60000000", view.Windows[0].Settled)
	require.Equal(t, "0.00000000", view.Windows[0].Reserved)

	// 端到端核对：已写渠道但被预算拦截的请求在摘要、月榜和归档后均不触发待核验，且不稀释已计价数。
	group := db.APIKeyGroup.Create().SetProjectID(key.ProjectID).SetName("budget-group").SaveX(ctx)
	key.Update().SetGroupRef(group.ID).ExecX(ctx)
	keySvc := biz.NewAPIKeyService(biz.APIKeyServiceParams{Ent: db})
	user := &ent.User{ID: 1, Scopes: []string{string(scopes.ScopeReadAPIKeys), string(scopes.ScopeReadLeaderboard)}}
	viewer := ent.NewContext(contexts.WithUser(contexts.WithProjectID(context.Background(), key.ProjectID), user), db)
	viewer, err = authz.WithPrincipal(viewer, authz.Principal{Type: authz.PrincipalTypeUser, UserID: &user.ID})
	require.NoError(t, err)
	checkStats := func(label string) {
		t.Helper()
		stats := biz.NewConsumptionService(db, system, xcache.Config{}, biz.ConsumptionConfig{})
		summary, err := keySvc.ManagedGroupMonth(viewer, stats, group.ID)
		require.NoError(t, err, label)
		require.Len(t, summary.Entries, 1, label)
		require.Equal(t, 1, summary.Entries[0].Metrics.PricedRequestCount, label)
		require.Zero(t, summary.Entries[0].Metrics.UnpricedRequestCount, label)

		board, err := stats.Leaderboard(viewer, biz.ConsumptionFilter{
			Dimension: biz.ConsumptionDimensionAPIKeyGroup, Metric: biz.ConsumptionMetricCost,
			Period: biz.ConsumptionPeriodMonth, OmitPerformance: true, Uncached: true,
		})
		require.NoError(t, err, label)
		require.Len(t, board.Entries, 1, label)
		require.Equal(t, 1, board.Entries[0].Metrics.PricedRequestCount, label)
		require.Zero(t, board.Entries[0].Metrics.UnpricedRequestCount, label)
	}
	checkStats("live")
	require.NoError(t, biz.ArchiveRequestStatistics(ctx, db, []int{dispatchedReq.ID, rejectedReq.ID}))
	db.UsageLog.Delete().ExecX(ctx)
	db.Request.Delete().ExecX(ctx)
	checkStats("archived")
}

func TestBudgetPipelineUnlimitedKeyStillRecordsUsage(t *testing.T) {
	ctx, db, ch, requests, system, usage, key := setupBudgetRequest(t)
	group := db.APIKeyGroup.Create().SetProjectID(key.ProjectID).SetName("shared").SaveX(ctx)
	key = key.Update().SetGroupRef(group.ID).SaveX(ctx)
	ctx = contexts.WithAPIKey(ctx, key)
	account := db.BudgetAccount.Query().OnlyX(ctx)
	account.State.Unlimited = true
	account.Update().SetState(account.State).ExecX(ctx)
	state := budget.NewState()
	state.Policy.StartedAt = time.Now().Add(-time.Second)
	state.Policy.FixedBalance = new(budget.Amount(100000000))
	state.Policy.Rules = []budget.Rule{{Period: budget.Total, Mode: budget.Fixed}}
	shared := db.BudgetAccount.Create().SetProjectID(key.ProjectID).SetOwnerKind(budgetaccount.OwnerKindGroup).SetOwnerID(group.ID).SetState(state).SaveX(ctx)
	executor := &mockExecutor{response: &httpclient.Response{StatusCode: 200, Body: buildMockOpenAIResponse("budget-response", "gpt-4", "hello", 10, 20), Headers: http.Header{"Content-Type": []string{"application/json"}}}}
	processor := &ChatCompletionOrchestrator{
		channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{ch}, "gpt-4")},
		Inbound:         openai.NewInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService,
		PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage,
		PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager(),
	}
	_, err := processor.Process(ctx, buildTestRequest("gpt-4", "hello", false))
	require.NoError(t, err)
	require.True(t, executor.requestCalled)
	log := db.UsageLog.Query().OnlyX(ctx)
	require.Equal(t, group.ID, *log.BillingGroupID)
	require.InDelta(t, 0.6, *log.TotalCost, 0.00000001)
	require.Zero(t, db.BudgetCharge.Query().CountX(ctx))
	require.Zero(t, db.BudgetPosting.Query().CountX(ctx))
	shared = db.BudgetAccount.GetX(ctx, shared.ID)
	require.Equal(t, budget.Amount(100000000), *shared.State.Policy.FixedBalance)
	require.Zero(t, shared.Reserved)
}

func TestBudgetTokenEstimateNeverTruncatesOutput(t *testing.T) {
	ctx, db, ch, requests, system, usage, key := setupBudgetRequest(t)
	price := objects.ModelPrice{Items: []objects.ModelPriceItem{
		{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: new(decimal.NewFromInt(10))}},
		{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: new(decimal.NewFromInt(40))}},
	}}
	db.ChannelModelPrice.Update().SetPrice(price).ExecX(ctx)
	db.Model.Create().SetDeveloper("test").SetModelID("gpt-4").SetName("Budget").SetIcon("test").SetGroup("test").SetStatus(model.StatusEnabled).
		SetModelCard(&objects.ModelCard{Limit: objects.ModelCardLimit{Output: 128000}}).SetSettings(&objects.ModelSettings{}).SaveX(ctx)
	usage.ChannelService.PreloadModelPricesForTest(ctx, ch)
	executor := &mockExecutor{response: &httpclient.Response{StatusCode: 200, Body: buildMockOpenAIResponse("budget-response", "gpt-4", "hello", 80000, 500)}}
	processor := &ChatCompletionOrchestrator{
		channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{ch}, "gpt-4")},
		Inbound:         openai.NewInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService,
		PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage,
		PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager(),
	}
	send := func(limit string) error {
		body := fmt.Appendf(nil, `{"model":"gpt-4",%s"messages":[{"role":"user","content":"%s"}]}`, limit, strings.Repeat("x", 239700))
		_, err := processor.Process(ctx, &httpclient.Request{Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: body})
		return err
	}
	require.NoError(t, send(""))
	require.True(t, executor.requestCalled)
	require.False(t, gjson.GetBytes(executor.lastRequest.Body, "max_completion_tokens").Exists())
	charge := db.BudgetCharge.Query().OnlyX(ctx)
	require.EqualValues(t, int64(len(executor.lastRequest.Body)/4)*1000+8192*4000, charge.Estimate)
	require.EqualValues(t, 82000000, *charge.Actual)
	view, err := usage.BudgetService.View(ctx, key.ProjectID, "key", key.ID, "UTC")
	require.NoError(t, err)
	require.Equal(t, "0.18000000", view.Windows[0].Available)
	require.Equal(t, "0.00000000", view.Windows[0].Reserved)
	require.NoError(t, send(`"max_tokens":8192,`))
	require.EqualValues(t, 8192, gjson.GetBytes(executor.lastRequest.Body, "max_tokens").Int())
	require.ErrorContains(t, send(""), "insufficient_budget")
	require.EqualValues(t, 2, executor.requestCalls.Load())
}

func TestBudgetResponsesLargeCapWithPositiveSharedBalance(t *testing.T) {
	ctx, db, ch, requests, system, usage, key := setupBudgetRequest(t)
	group := db.APIKeyGroup.Create().SetProjectID(key.ProjectID).SetName("shared").SaveX(ctx)
	key = key.Update().SetGroupRef(group.ID).SaveX(ctx)
	ctx = contexts.WithAPIKey(ctx, key)
	state := budget.NewState()
	state.Policy.StartedAt = time.Now().Add(-time.Second)
	state.Policy.Rules = []budget.Rule{{Period: budget.Daily, Mode: budget.Fixed, Limit: 78196503}}
	db.BudgetAccount.Create().SetProjectID(key.ProjectID).SetOwnerKind(budgetaccount.OwnerKindGroup).SetOwnerID(group.ID).SetState(state).SaveX(ctx)
	price := objects.ModelPrice{Multiplier: new(decimal.RequireFromString("0.18")), Items: []objects.ModelPriceItem{
		{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: new(decimal.NewFromInt(8))}},
		{ItemCode: objects.PriceItemCodeWriteCachedTokens, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: new(decimal.NewFromInt(10))}},
		{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: new(decimal.NewFromInt(40))}},
	}}
	db.ChannelModelPrice.Update().SetPrice(price).ExecX(ctx)
	usage.ChannelService.PreloadModelPricesForTest(ctx, ch)
	outbound, err := openairesponses.NewOutboundTransformer(ch.BaseURL, "fixture-key")
	require.NoError(t, err)
	ch.Outbound = outbound
	executor := &mockExecutor{
		response: &httpclient.Response{
			StatusCode: 200,
			Headers:    http.Header{"Content-Type": {"application/json"}},
			Body:       []byte(`{"id":"resp-cap","object":"response","model":"gpt-4","status":"completed","output":[],"usage":{"input_tokens":20000,"output_tokens":348,"total_tokens":20348}}`),
		},
	}
	processor := &ChatCompletionOrchestrator{channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{ch}, "gpt-4")}, Inbound: openairesponses.NewInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService, PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage, PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager()}
	processor.channelSelector.(*staticChannelSelector).candidates[0].ModelCard = &objects.ModelCard{Limit: objects.ModelCardLimit{Context: 872000, Output: 128000}}
	body := []byte(`{"model":"gpt-4","max_output_tokens":128000,"input":"` + strings.Repeat("x", 86745) + `"}`)
	_, err = processor.Process(ctx, &httpclient.Request{Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: body})
	require.NoError(t, err)
	require.EqualValues(t, 1, executor.requestCalls.Load())
	require.EqualValues(t, 128000, gjson.GetBytes(executor.lastRequest.Body, "max_output_tokens").Int())
	charge := db.BudgetCharge.Query().OnlyX(ctx)
	require.EqualValues(t, 720*128000+180*(len(executor.lastRequest.Body)/4), charge.Estimate)
	require.Greater(t, charge.Estimate, int64(88196503))
	require.EqualValues(t, 3130560, *charge.Actual)
	require.Equal(t, 2, db.BudgetPosting.Query().CountX(ctx))
	for _, account := range db.BudgetAccount.Query().AllX(ctx) {
		require.Zero(t, account.Reserved)
	}
}

func TestBudgetTransportRefusalAndUnknownDelivery(t *testing.T) {
	for _, tc := range []struct {
		code     int
		released bool
	}{{429, true}, {502, false}} {
		t.Run(http.StatusText(tc.code), func(t *testing.T) {
			ctx, db, ch, requests, system, usage, _ := setupBudgetRequest(t)
			price := objects.ModelPrice{Items: []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: new(decimal.NewFromInt(20))}}}}
			db.ChannelModelPrice.Update().SetPrice(price).ExecX(ctx)
			usage.ChannelService.PreloadModelPricesForTest(ctx, ch)
			candidates := channelsToTestCandidates([]*biz.Channel{ch}, "gpt-4")
			candidates[0].ModelCard = &objects.ModelCard{Limit: objects.ModelCardLimit{Output: 128000}}
			executor := &mockExecutor{err: &httpclient.Error{StatusCode: tc.code, Body: []byte(`{"error":{"message":"provider failed"}}`)}}
			processor := &ChatCompletionOrchestrator{channelSelector: &staticChannelSelector{candidates: candidates}, Inbound: openai.NewInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService, PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage, PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager()}
			_, err := processor.Process(ctx, buildTestRequest("gpt-4", "hello", false))
			require.Error(t, err)
			require.True(t, executor.requestCalled)
			charges := db.BudgetCharge.Query().AllX(ctx)
			require.Len(t, charges, int(executor.requestCalls.Load()))
			for _, charge := range charges {
				require.Equal(t, tc.released, charge.Status == budgetcharge.StatusReleased)
				require.NotNil(t, charge.ReservationReleasedAt)
			}
			require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
			require.Zero(t, db.BudgetPosting.Query().CountX(ctx))
		})
	}
}

func TestBudgetResponsesToolImagesReachTransport(t *testing.T) {
	ctx, db, ch, requests, system, usage, key := setupBudgetRequest(t)
	price := objects.ModelPrice{Items: []objects.ModelPriceItem{
		{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: lo.ToPtr(decimal.NewFromInt(2))}},
		{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: lo.ToPtr(decimal.NewFromInt(10))}},
	}}
	db.ChannelModelPrice.Update().SetPrice(price).ExecX(ctx)
	usage.ChannelService.PreloadModelPricesForTest(ctx, ch)
	outbound, err := openairesponses.NewOutboundTransformer(ch.BaseURL, "fixture-key")
	require.NoError(t, err)
	ch.Outbound = outbound
	executor := &mockExecutor{response: &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body: []byte(`{"id":"resp-images","object":"response","model":"gpt-4","status":"completed","output":[],"usage":{"input_tokens":2000,"output_tokens":20,"total_tokens":2020}}`)}}
	processor := &ChatCompletionOrchestrator{channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{ch}, "gpt-4")}, Inbound: openairesponses.NewInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService, PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage, PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager()}
	image := `{"type":"input_image","image_url":"data:image/jpeg;base64,` + strings.Repeat("A", 300000) + `"}`
	body := []byte(`{"model":"gpt-4","max_output_tokens":1000,"input":[{"type":"function_call","call_id":"call-shot","name":"screenshot","arguments":"{}"},{"type":"function_call_output","call_id":"call-shot","output":[` + strings.TrimSuffix(strings.Repeat(image+",", 10), ",") + `]}]}`)
	_, err = processor.Process(ctx, &httpclient.Request{Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: body})
	require.NoError(t, err)
	require.True(t, executor.requestCalled)
	charge := db.BudgetCharge.Query().OnlyX(ctx)
	require.Equal(t, budgetcharge.StatusSettled, charge.Status)
	require.EqualValues(t, 420000, *charge.Actual)
	require.Less(t, charge.Estimate, int64(10000000))
	view, err := usage.BudgetService.View(ctx, key.ProjectID, "key", key.ID, "UTC")
	require.NoError(t, err)
	require.Equal(t, "0.00420000", view.Windows[0].Settled)
	require.Equal(t, "0.00000000", view.Windows[0].Reserved)
}

func TestBudgetMissingOutputLimitUsesDefaultEstimate(t *testing.T) {
	ctx, db, ch, requests, system, usage, _ := setupBudgetRequest(t)
	price := objects.ModelPrice{Items: []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: lo.ToPtr(decimal.NewFromInt(1))}}}}
	db.ChannelModelPrice.Update().SetPrice(price).ExecX(ctx)
	usage.ChannelService.PreloadModelPricesForTest(ctx, ch)
	executor := &mockExecutor{response: &httpclient.Response{StatusCode: 200, Body: buildMockOpenAIResponse("default-budget", "gpt-4", "hello", 10, 20)}}
	processor := &ChatCompletionOrchestrator{channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{ch}, "gpt-4")}, Inbound: openai.NewInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService, PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage, PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager()}
	_, err := processor.Process(ctx, &httpclient.Request{Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"hello"}]}`)})
	require.NoError(t, err)
	require.True(t, executor.requestCalled)
	require.EqualValues(t, 819200, db.BudgetCharge.Query().OnlyX(ctx).Estimate)
	require.False(t, gjson.GetBytes(executor.lastRequest.Body, "max_completion_tokens").Exists())
}

func TestBudgetRegexModelLimitWithExplicitChannelPrice(t *testing.T) {
	ctx, db, ch, requests, system, usage, _ := setupBudgetRequest(t)
	price := objects.ModelPrice{Items: []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeCompletion, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: lo.ToPtr(decimal.NewFromInt(1))}}}}
	db.ChannelModelPrice.Update().SetPrice(price).ExecX(ctx)
	usage.ChannelService.PreloadModelPricesForTest(ctx, ch)
	usage.ChannelService.SetEnabledChannelsForTest([]*biz.Channel{ch})
	db.Model.Create().SetDeveloper("test").SetModelID(`^gpt-.*-sol$`).SetMatchType(objects.ModelMatchRegex).
		SetName("Sol rule").SetIcon("test").SetGroup("test").SetStatus(model.StatusEnabled).
		SetModelCard(&objects.ModelCard{Limit: objects.ModelCardLimit{Output: 128000}}).
		SetSettings(&objects.ModelSettings{Associations: []*objects.ModelAssociation{{Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: ch.ID, ModelID: "gpt-4"}}}}).SaveX(ctx)
	executor := &mockExecutor{response: &httpclient.Response{StatusCode: 200, Body: buildMockOpenAIResponse("regex-budget", "gpt-4", "hello", 10, 20)}}
	selector := NewDefaultSelector(usage.ChannelService, biz.NewModelService(biz.ModelServiceParams{Ent: db}), system)
	processor := &ChatCompletionOrchestrator{channelSelector: selector, Inbound: openai.NewInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService, PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage, PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager()}
	_, err := processor.Process(ctx, &httpclient.Request{Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: []byte(`{"model":"gpt-6.1-sol","messages":[{"role":"user","content":"hello"}]}`)})
	require.NoError(t, err)
	require.True(t, executor.requestCalled)
	execution := db.RequestExecution.Query().OnlyX(ctx)
	require.EqualValues(t, 128000, execution.CostSnapshot.ModelOutputLimit)
	require.NotEmpty(t, execution.CostSnapshot.PriceReferenceID)
	require.Nil(t, execution.CostSnapshot.ModelPrice, "explicit channel price stays selected")
	charge := db.BudgetCharge.Query().OnlyX(ctx)
	require.EqualValues(t, 819200, charge.Estimate)
	require.Equal(t, budgetcharge.StatusSettled, charge.Status)
	require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
}

func TestBudgetFailedStreamSettlesKnownUsageAndKeepsFailure(t *testing.T) {
	ctx, db, ch, requests, _, usage, key := setupBudgetRequest(t)
	req := db.Request.Create().SetProjectID(key.ProjectID).SetAPIKeyID(key.ID).SetChannelID(ch.ID).SetModelID("gpt-4").SetStatus(request.StatusPending).SetRequestBody([]byte("{}")).SaveX(ctx)
	fee := decimal.RequireFromString("0.6")
	price := objects.ModelPrice{Items: []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeFlatFee, FlatFee: &fee}}}}
	snap := &objects.RequestCostSnapshot{Price: &price, PriceReferenceID: "budget-price", PricedAt: time.Now(), ManualMultiplier: decimal.NewFromInt(1), Applied: objects.AppliedCostMultiplier{Value: decimal.NewFromInt(1)}}
	exec := db.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(key.ProjectID).SetChannelID(ch.ID).SetModelID("gpt-4").SetRequestBody([]byte("{}")).SetFormat(string(llm.APIFormatOpenAIChatCompletion)).SetCostSnapshot(snap).SetStatus(requestexecution.StatusPending).SetStream(true).SaveX(ctx)
	require.NoError(t, usage.BudgetService.Reserve(ctx, key.ProjectID, key.ID, req.ID, exec.ID, 70000000, nil))
	require.NoError(t, usage.BudgetService.MarkSent(ctx, exec.ID))
	source := &sliceEventStream{events: []*httpclient.StreamEvent{{Data: []byte(`{"id":"partial","choices":[{"index":0,"delta":{"content":"hello"}}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`)}}, err: io.ErrUnexpectedEOF}
	state := &PersistenceState{APIKey: key, Request: req, RequestExec: exec, UsageLogService: usage}
	stream := NewOutboundPersistentStream(ctx, source, req, exec, requests, usage, ch.Outbound, &biz.PerformanceRecord{StartTime: time.Now(), Stream: true}, state)
	for stream.Next() {
		stream.Current()
	}
	require.NoError(t, stream.Close())
	require.NoError(t, stream.Close())
	require.Equal(t, requestexecution.StatusFailed, db.RequestExecution.GetX(ctx, exec.ID).Status)
	require.Equal(t, budgetcharge.StatusSettled, db.BudgetCharge.Query().OnlyX(ctx).Status)
	require.Equal(t, 1, db.UsageLog.Query().CountX(ctx))
	require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
}

type budgetCountingExecutor struct {
	*mockExecutor
	calls int
}

func (e *budgetCountingExecutor) Do(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error) {
	e.calls++
	e.response.Request = req
	return e.mockExecutor.Do(ctx, req)
}

func TestBudgetVideo503RetainsUnconfirmedTask(t *testing.T) {
	ctx, db, ch, requests, system, usage, _ := setupBudgetRequest(t)
	executor := &mockExecutor{err: &httpclient.Error{StatusCode: http.StatusServiceUnavailable, Body: []byte(`{"error":{"message":"unavailable"}}`)}}
	processor := &ChatCompletionOrchestrator{channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{ch}, "gpt-4")}, Inbound: openai.NewVideoInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService, PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage, PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager()}
	_, err := processor.Process(ctx, &httpclient.Request{Method: http.MethodPost, Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: []byte(`{"model":"gpt-4","prompt":"fixture video"}`)})
	require.Error(t, err)
	require.EqualValues(t, 1, executor.requestCalls.Load())
	charge := db.BudgetCharge.Query().OnlyX(ctx)
	require.Equal(t, budgetcharge.StatusUnknown, charge.Status)
	require.Nil(t, charge.ReservationReleasedAt)
	require.Equal(t, charge.Estimate, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
}

func TestBudgetAcceptedVideoPersistenceFailureDoesNotRetry(t *testing.T) {
	ctx, db, ch, requests, system, usage, _ := setupBudgetRequest(t)
	failOnce := true
	db.BudgetCharge.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			change, ok := m.(*ent.BudgetChargeMutation)
			if ok && failOnce {
				if _, set := change.AsyncTask(); set {
					failOnce = false
					return nil, errors.New("injected task persistence failure")
				}
			}
			return next.Mutate(ctx, m)
		})
	})
	executor := &budgetCountingExecutor{mockExecutor: &mockExecutor{response: &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: []byte(`{"id":"task-accepted","object":"video","status":"queued","model":"gpt-4"}`)}}}
	processor := &ChatCompletionOrchestrator{channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{ch, ch}, "gpt-4")}, Inbound: openai.NewVideoInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService, PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage, PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager()}
	_, err := processor.Process(ctx, &httpclient.Request{Method: http.MethodPost, Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: []byte(`{"model":"gpt-4","prompt":"fixture video"}`)})
	require.Error(t, err)
	require.True(t, biz.IsBudgetDenied(err))
	require.False(t, failOnce)
	require.Equal(t, 1, executor.calls)
	charge := db.BudgetCharge.Query().OnlyX(ctx)
	require.Equal(t, budgetcharge.StatusUnknown, charge.Status)
	require.Positive(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
}

func TestBudgetRepeatedUpstreamFailuresDoNotAccumulateReservations(t *testing.T) {
	ctx, db, ch, requests, system, usage, _ := setupBudgetRequest(t)
	executor := &mockExecutor{err: &httpclient.Error{StatusCode: 502, Body: []byte(`{"error":{"message":"synthetic upstream failure"}}`)}}
	processor := &ChatCompletionOrchestrator{channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{ch}, "gpt-4")}, Inbound: openai.NewInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService, PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage, PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager()}
	for range 2 {
		before := executor.requestCalls.Load()
		_, err := processor.Process(ctx, buildTestRequest("gpt-4", "hello", false))
		require.Error(t, err)
		require.Greater(t, executor.requestCalls.Load(), before, "a previous failed attempt cannot exhaust the next request's budget")
		require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
	}
	for _, charge := range db.BudgetCharge.Query().AllX(ctx) {
		require.Equal(t, budgetcharge.StatusUnknown, charge.Status)
		require.Nil(t, charge.Actual)
		require.NotNil(t, charge.ReservationReleasedAt)
	}
}

func TestBudgetNonStreamingResponsesOutcomeAndBilling(t *testing.T) {
	for _, status := range []string{"completed", "failed", "incomplete", "canceled", responseStatusCanceledAlternate} {
		for _, withUsage := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/usage=%t", status, withUsage), func(t *testing.T) {
				ctx, db, ch, requests, system, usage, _ := setupBudgetRequest(t)
				outbound, err := openairesponses.NewOutboundTransformer(ch.BaseURL, "fixture-key")
				require.NoError(t, err)
				ch.Outbound = outbound
				usageJSON := "null"
				if withUsage {
					usageJSON = `{"input_tokens":10,"output_tokens":20,"total_tokens":30}`
				}
				body := []byte(fmt.Sprintf(`{"id":"resp-outcome","object":"response","model":"gpt-4","status":%q,"output":[],"usage":%s}`, status, usageJSON))
				executor := &mockExecutor{response: &httpclient.Response{StatusCode: 200, Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: body}}
				processor := &ChatCompletionOrchestrator{channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{ch}, "gpt-4")}, Inbound: openairesponses.NewInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService, PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage, PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager()}
				result, err := processor.Process(ctx, &httpclient.Request{Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: []byte(`{"model":"gpt-4","input":"hello","stream":false}`)})
				require.NoError(t, err, "provider response remains available to the client")
				require.EqualValues(t, 1, executor.requestCalls.Load(), "provider outcome does not introduce a transport retry")
				actualStatus := gjson.GetBytes(result.ChatCompletion.Body, "status").String()
				if status == "canceled" || status == responseStatusCanceledAlternate {
					require.Contains(t, []string{"canceled", responseStatusCanceledAlternate}, actualStatus)
				} else {
					require.Equal(t, status, actualStatus)
				}
				charge := db.BudgetCharge.Query().OnlyX(ctx)
				require.NotNil(t, charge.ReservationReleasedAt)
				require.Zero(t, db.BudgetAccount.Query().OnlyX(ctx).Reserved)
				if withUsage || status == "completed" {
					require.Equal(t, budgetcharge.StatusSettled, charge.Status)
					require.EqualValues(t, 60000000, *charge.Actual)
					require.Equal(t, 1, db.BudgetPosting.Query().CountX(ctx))
					require.Equal(t, 1, db.UsageLog.Query().CountX(ctx))
				} else {
					require.Equal(t, budgetcharge.StatusUnknown, charge.Status, "failure without usage must not be charged as a successful fixed-fee call")
					require.Nil(t, charge.Actual)
					require.Zero(t, db.BudgetPosting.Query().CountX(ctx))
					require.Zero(t, db.UsageLog.Query().CountX(ctx))
				}
				storedRequest := db.Request.Query().OnlyX(ctx)
				storedExecution := db.RequestExecution.Query().OnlyX(ctx)
				expectedStatus := "failed"
				if status == "completed" {
					expectedStatus = "completed"
				} else if status == "canceled" || status == responseStatusCanceledAlternate {
					expectedStatus = "canceled"
				}
				require.Equal(t, request.Status(expectedStatus), storedRequest.Status)
				require.Equal(t, requestexecution.Status(expectedStatus), storedExecution.Status)
				require.Equal(t, "resp-outcome", storedExecution.ExternalID)
				storedBody, err := requests.LoadRequestExecutionResponseBody(ctx, storedExecution)
				require.NoError(t, err)
				require.JSONEq(t, string(body), string(storedBody), "failure evidence still follows bounded payload storage")
			})
		}
	}
}

func TestTokenCountBudgetClosesAtZero(t *testing.T) {
	ctx, db, ch, requests, system, usage, key := setupBudgetRequest(t)
	out, err := anthropic.NewOutboundTransformer(ch.BaseURL, ch.Credentials.APIKey)
	require.NoError(t, err)
	ch.Outbound = out
	executor := &mockExecutor{response: &httpclient.Response{StatusCode: 200, Body: []byte(`{"input_tokens":27}`), Headers: http.Header{"Content-Type": {"application/json"}}, Request: &httpclient.Request{RequestType: string(llm.RequestTypeTokenCount)}}}
	processor := &ChatCompletionOrchestrator{channelSelector: &staticChannelSelector{candidates: channelsToTestCandidates([]*biz.Channel{ch}, "gpt-4")}, Inbound: anthropic.NewTokenCountInboundTransformer(), RequestService: requests, ChannelService: usage.ChannelService, PromptProvider: &stubPromptProvider{}, SystemService: system, UsageLogService: usage, PipelineFactory: pipeline.NewFactory(executor), ModelMapper: NewModelMapper(), channelLimiterManager: NewChannelLimiterManager()}
	for range 2 {
		_, err = processor.Process(ctx, &httpclient.Request{Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"hello"}]}`)})
		require.NoError(t, err)
	}
	require.Equal(t, int64(2), executor.requestCalls.Load())
	require.Equal(t, 0, db.UsageLog.Query().CountX(ctx))
	executor.response.Body = []byte(`{"input_tokens":null}`)
	_, err = processor.Process(ctx, &httpclient.Request{Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"hello"}]}`)})
	require.Error(t, err)
	charges := db.BudgetCharge.Query().AllX(ctx)
	require.Len(t, charges, 3)
	for _, charge := range charges {
		require.Equal(t, budgetcharge.StatusSettled, charge.Status)
		require.Zero(t, charge.Estimate)
		require.NotNil(t, charge.Actual)
		require.Zero(t, *charge.Actual)
	}
	view, err := usage.BudgetService.View(ctx, key.ProjectID, "key", key.ID, "UTC")
	require.NoError(t, err)
	require.Equal(t, "0.00000000", view.Windows[0].Settled)
	require.Equal(t, "0.00000000", view.Windows[0].Reserved)
}

func TestBudgetAdmissionPricesHistoryBehindShortHTTPFrame(t *testing.T) {
	ctx, db, _, _, _, usage, key := setupBudgetRequest(t)
	rate := decimal.NewFromInt(1000)
	price := objects.ModelPrice{Items: []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: &rate}}}}
	snap := &objects.RequestCostSnapshot{Price: &price, PricedAt: time.Now(), ManualMultiplier: decimal.NewFromInt(1), Applied: objects.AppliedCostMultiplier{Value: decimal.NewFromInt(1)}}
	raw := &httpclient.Request{Body: []byte(`{"model":"gpt-4","previous_response_id":"prior","input":"next"}`)}
	owner := &shared.ResponsesRecord{ID: "prior", Origin: shared.ResponsesOrigin{Generation: 1}, Snapshot: shared.NewResponsesSnapshot(nil, []json.RawMessage{json.RawMessage(`{"role":"user","content":"` + strings.Repeat("a", 12000) + `"}`)}, nil)}
	state := &PersistenceState{APIKey: key, Request: &ent.Request{ID: 1}, RequestExec: &ent.RequestExecution{ID: 2, CostSnapshot: snap}, LlmRequest: &llm.Request{}, UsageLogService: usage, ResponsesContinuation: &responsesContinuation{owner: owner}}
	small, err := usage.BudgetService.Estimate(ctx, state.RequestExec, state.LlmRequest, raw, 0)
	require.NoError(t, err)
	require.Less(t, small.Decimal().InexactFloat64(), 1.0)
	require.NoError(t, usage.BudgetService.Reserve(ctx, key.ProjectID, key.ID, 10, 10, 100000000, nil))
	waitCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, err = state.reservePricedAttempt(waitCtx, raw)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, usage.BudgetService.EndAttempt(ctx, 10))
	got, err := withBudgetAdmission(&PersistentOutboundTransformer{state: state}).OnOutboundRawRequest(ctx, raw)
	require.NoError(t, err)
	require.Same(t, raw, got)
	state.BudgetAttempt.Stop()
	require.Greater(t, db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(state.RequestExec.ID)).OnlyX(ctx).Estimate, int64(100000000))
	require.True(t, gjson.GetBytes(raw.Body, "previous_response_id").Exists())
	require.Less(t, len(raw.Body), 100)
	require.NoError(t, usage.BudgetService.EndAttempt(ctx, state.RequestExec.ID))
	owner.Snapshot = nil
	state.RequestExec.ID++
	got, err = withBudgetAdmission(&PersistentOutboundTransformer{state: state}).OnOutboundRawRequest(ctx, raw)
	require.NoError(t, err)
	require.Same(t, raw, got)
	state.BudgetAttempt.Stop()
	require.EqualValues(t, small, db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(state.RequestExec.ID)).OnlyX(ctx).Estimate)
	require.NoError(t, usage.BudgetService.EndAttempt(ctx, state.RequestExec.ID))
}

func TestContinuationPreflightReleasesBilling(t *testing.T) {
	for _, stream := range []bool{false, true} {
		ctx, db, ch, _, _, usage, key := setupBudgetRequest(t)
		req := db.Request.Create().SetProjectID(key.ProjectID).SetAPIKeyID(key.ID).SetModelID("m").SetStatus("processing").SetRequestBody([]byte("{}")).SaveX(ctx)
		snap := &objects.RequestCostSnapshot{Billing: &objects.ExecutionBilling{}}
		execution := db.RequestExecution.Create().SetProjectID(key.ProjectID).SetRequestID(req.ID).SetModelID("m").SetChannelID(ch.ID).SetStatus("processing").SetRequestBody([]byte("{}")).SetCostSnapshot(snap).SaveX(ctx)
		held, err := usage.BudgetService.ReserveAttempt(ctx, key.ProjectID, key.ID, req.ID, execution.ID, 1, nil, snap)
		require.NoError(t, err)
		require.True(t, held)
		cause := httpclient.ErrContinuationUnavailable
		if stream {
			cause = fmt.Errorf("%w: fixture", httpclient.ErrContinuationRestoreFailed)
		}
		exec := budgetExecutor{Executor: &mockExecutor{err: cause}, request: req, execution: execution, service: usage.BudgetService, held: held}
		if stream {
			_, err = exec.DoStream(ctx, &httpclient.Request{})
		} else {
			_, err = exec.Do(ctx, &httpclient.Request{})
		}
		require.ErrorIs(t, err, cause)
		require.Nil(t, db.Request.GetX(ctx, req.ID).BillingGroupRef)
		require.False(t, db.RequestExecution.GetX(ctx, execution.ID).BillingDispatched)
		require.Equal(t, budgetcharge.StatusReleased, db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(execution.ID)).OnlyX(ctx).Status)
	}
}

func TestHTTPPreConnectFailureRetractsBillingDispatch(t *testing.T) {
	closedListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closedAddr := closedListener.Addr().String()
	require.NoError(t, closedListener.Close())

	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+closedAddr+"/target", http.StatusTemporaryRedirect)
	}))
	defer redirectServer.Close()

	rejectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
	}))
	defer rejectServer.Close()

	httpClient := httpclient.NewHttpClient()

	for _, tc := range []struct {
		name           string
		url            string
		requestType    string
		stream         bool
		held           bool
		wantDispatched bool
		wantCharge     budgetcharge.Status
		wantCanRetry   bool
	}{
		{name: "non_stream_held_preconnect_fail", url: "http://" + closedAddr + "/v1/chat", stream: false, held: true, wantDispatched: false, wantCharge: budgetcharge.StatusReleased, wantCanRetry: true},
		{name: "stream_held_preconnect_fail", url: "http://" + closedAddr + "/v1/chat", stream: true, held: true, wantDispatched: false, wantCharge: budgetcharge.StatusReleased, wantCanRetry: true},
		{name: "non_stream_unheld_preconnect_fail", url: "http://" + closedAddr + "/v1/chat", stream: false, held: false, wantDispatched: false, wantCanRetry: true},
		{name: "redirect_then_preconnect_fail_stays_dispatched", url: redirectServer.URL + "/v1/chat", stream: false, held: true, wantDispatched: true, wantCharge: budgetcharge.StatusSent, wantCanRetry: false},
		{name: "video_create_preconnect_fail_stays_dispatched", url: "http://" + closedAddr + "/v1/videos", requestType: string(llm.RequestTypeVideo), stream: false, held: true, wantDispatched: true, wantCharge: budgetcharge.StatusSent, wantCanRetry: true},
		{name: "upstream_http_400_stays_dispatched", url: rejectServer.URL + "/v1/chat", stream: false, held: true, wantDispatched: true, wantCharge: budgetcharge.StatusReleased, wantCanRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db, ch, _, _, usage, key := setupBudgetRequest(t)
			req := db.Request.Create().SetProjectID(key.ProjectID).SetAPIKeyID(key.ID).SetModelID("m").SetStatus("processing").SetRequestBody([]byte("{}")).SaveX(ctx)
			snap := &objects.RequestCostSnapshot{Billing: &objects.ExecutionBilling{}}
			execution := db.RequestExecution.Create().SetProjectID(key.ProjectID).SetRequestID(req.ID).SetModelID("m").SetChannelID(ch.ID).SetStatus("processing").SetRequestBody([]byte("{}")).SetCostSnapshot(snap).SaveX(ctx)
			if tc.held {
				held, err := usage.BudgetService.ReserveAttempt(ctx, key.ProjectID, key.ID, req.ID, execution.ID, 1, nil, snap)
				require.NoError(t, err)
				require.True(t, held)
			}
			exec := budgetExecutor{Executor: httpClient, request: req, execution: execution, service: usage.BudgetService, held: tc.held}
			httpReq := &httpclient.Request{Method: http.MethodPost, URL: tc.url, RequestType: tc.requestType, Body: []byte(`{}`)}
			if tc.stream {
				_, err = exec.DoStream(ctx, httpReq)
			} else {
				_, err = exec.Do(ctx, httpReq)
			}
			require.Error(t, err)
			require.Equal(t, tc.wantCanRetry, canRetryBillingDispatch(httpReq, err))
			savedReq := db.Request.GetX(ctx, req.ID)
			require.NotNil(t, savedReq.BillingDispatched)
			require.Equal(t, tc.wantDispatched, *savedReq.BillingDispatched)
			require.Equal(t, tc.wantDispatched, db.RequestExecution.GetX(ctx, execution.ID).BillingDispatched)
			if tc.held {
				require.Equal(t, tc.wantCharge, db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(execution.ID)).OnlyX(ctx).Status)
			}
		})
	}
}
