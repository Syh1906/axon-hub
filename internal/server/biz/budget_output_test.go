package biz

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

func outputBudgetFixture(format llm.APIFormat) *ent.RequestExecution {
	output := createPriceItem(objects.PricingModeUsagePerUnit, 10)
	output.ItemCode = objects.PriceItemCodeCompletion
	return &ent.RequestExecution{Format: string(format), CostSnapshot: &objects.RequestCostSnapshot{
		ModelOutputLimit: 128000,
		Applied:          objects.AppliedCostMultiplier{Value: decimal.NewFromInt(1)},
		ModelPrice:       &objects.ModelPrice{Items: []objects.ModelPriceItem{createPriceItem(objects.PricingModeUsagePerUnit, 2), output}},
	}}
}

func TestBudgetInflightEstimate(t *testing.T) {
	for _, tc := range []struct {
		format llm.APIFormat
		body   string
		output int64
	}{
		{llm.APIFormatOpenAIResponse, `{"input":"hello"}`, 8192},
		{llm.APIFormatOpenAIResponseWebSocket, `{"max_output_tokens":999999}`, 128000},
		{llm.APIFormatOpenAIChatCompletion, `{"max_completion_tokens":100,"n":2}`, 200},
		{llm.APIFormatOpenAICompletion, `{"prompt":[1,2,3],"max_tokens":100}`, 100},
		{llm.APIFormatOpenAICompletion, `{"prompt":["x","y"],"best_of":3,"n":2,"max_tokens":100}`, 600},
		{llm.APIFormatOpenAICompletion, `{"prompt":[[1,2],[3],[4]],"max_tokens":100}`, 300},
		{llm.APIFormatAnthropicMessage, `{"max_tokens":300}`, 300},
		{llm.APIFormatGeminiContents, `{"generationConfig":{"candidateCount":2,"maxOutputTokens":256}}`, 512},
		{llm.APIFormatGeminiContents, `{"request":{"generationConfig":{"candidateCount":3,"maxOutputTokens":256}}}`, 768},
	} {
		exec := outputBudgetFixture(tc.format)
		exec.CostSnapshot.ModelOutputLimit = 0
		raw := &httpclient.Request{Body: []byte(tc.body)}
		q, err := (&BudgetService{}).Quote(t.Context(), exec, &llm.Request{}, raw, 1)
		require.NoError(t, err, tc.body)
		require.True(t, q.inflight)
		require.EqualValues(t, int64(len(tc.body)/4)*200+tc.output*1000, q.estimate, tc.body)
		require.Equal(t, tc.body, string(raw.Body))
	}
	exec := outputBudgetFixture(llm.APIFormatOpenAICompletion)
	for _, body := range []string{
		`{"prompt":["x","y"],"n":9223372036854775807}`,
		`{"prompt":"x","n":9223372036854775807,"max_tokens":2}`,
		`{"prompt":["x",1]}`, `{"prompt":[]}`, `{"prompt":"x","best_of":0}`,
	} {
		_, err := (&BudgetService{}).Quote(t.Context(), exec, &llm.Request{}, &httpclient.Request{Body: []byte(body)}, 0)
		require.Error(t, err, body)
	}
	raw := &httpclient.Request{Body: []byte(`{"prompt":"` + strings.Repeat("x", 1000000) + `","max_tokens":1}`)}
	q, err := (&BudgetService{}).Quote(t.Context(), exec, &llm.Request{}, raw, math.MaxInt64)
	require.NoError(t, err)
	require.Equal(t, "0.40001000", q.estimate.String())
}

func TestBudgetInflightFirstRequestAndLateSettlement(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "group", f.group.ID, "0.1")
	f.configure(t, "key", f.key.ID, "0.2")
	exec := outputBudgetFixture(llm.APIFormatOpenAIResponse)
	q, err := f.service.Quote(f.ctx, exec, &llm.Request{}, &httpclient.Request{Body: []byte(`{"input":"hi","max_output_tokens":128000}`)}, 0)
	require.NoError(t, err)
	require.Greater(t, q.estimate, budgetAmount(t, "1"))
	reserve := func(id int) error {
		_, err := f.service.reserveQuotedAttempt(f.ctx, f.key.ProjectID, f.key.ID, id, id, q, nil)
		return err
	}
	require.NoError(t, reserve(1))
	require.NoError(t, reserve(1))
	require.ErrorContains(t, reserve(2), "budget_in_use")
	require.NoError(t, f.service.MarkSent(f.ctx, 1))
	require.NoError(t, f.service.ResizeQuotedAttempt(f.ctx, 1, q, nil))
	require.NoError(t, f.service.EndAttempt(f.ctx, 1))
	unknown := f.db.BudgetCharge.Query().OnlyX(f.ctx)
	require.Equal(t, budgetcharge.StatusUnknown, unknown.Status)
	require.NotNil(t, unknown.ReservationReleasedAt)
	require.NoError(t, reserve(3))
	actual := budgetAmount(t, "0.4")
	for range 2 {
		_, _, err = f.service.Settle(f.ctx, 1, &actual, nil)
		require.NoError(t, err)
	}
	require.Equal(t, 2, f.db.BudgetPosting.Query().CountX(f.ctx))
	for _, account := range f.db.BudgetAccount.Query().AllX(f.ctx) {
		require.EqualValues(t, q.estimate, account.Reserved)
	}
	require.NoError(t, f.service.EndAttempt(f.ctx, 3))
	require.ErrorContains(t, reserve(4), "insufficient_budget")
}

func TestBudgetBusyRechecksAndCancels(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "group", f.group.ID, "0.1")
	exec := outputBudgetFixture(llm.APIFormatOpenAIResponse)
	q, err := f.service.Quote(f.ctx, exec, &llm.Request{}, &httpclient.Request{Body: []byte(`{"max_output_tokens":128000}`)}, 0)
	require.NoError(t, err)
	reserve := func(ctx context.Context, id int) error {
		_, err := f.service.ReserveQuotedAttempt(ctx, f.key.ProjectID, f.key.ID, id, id, q, nil)
		return err
	}
	require.NoError(t, reserve(f.ctx, 1))
	_, err = f.service.reserveQuotedAttempt(f.ctx, f.key.ProjectID, f.key.ID, 2, 2, q, nil)
	require.ErrorContains(t, err, "budget_in_use")
	ctx, cancel := context.WithTimeout(f.ctx, 100*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, reserve(ctx, 2), context.DeadlineExceeded)
	require.Equal(t, 1, f.db.BudgetCharge.Query().CountX(f.ctx))
	require.NoError(t, f.service.MarkSent(f.ctx, 1))
	result := make(chan error, 1)
	actual := budgetAmount(t, "0.03")
	timer := time.AfterFunc(100*time.Millisecond, func() {
		_, _, err := f.service.Settle(f.ctx, 1, &actual, nil)
		result <- err
	})
	defer timer.Stop()
	err = reserve(f.ctx, 2)
	require.NoError(t, <-result)
	require.NoError(t, err)
	require.EqualValues(t, q.estimate, f.db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(2)).OnlyX(f.ctx).Estimate)
	require.NoError(t, f.service.EndAttempt(f.ctx, 2))
}

func TestBudgetOnlyOneLargeRequestPerSharedBalance(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "group", f.group.ID, "0.1")
	other := f.db.APIKey.Create().SetProjectID(f.key.ProjectID).SetUserID(f.key.UserID).SetName("another").SetKey("fixture-two").SetGroupRef(f.group.ID).SaveX(f.ctx)
	keys := []int{f.key.ID, other.ID}
	results := make(chan error, 8)
	var workers sync.WaitGroup
	for i := range cap(results) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer func() {
				if value := recover(); value != nil {
					results <- fmt.Errorf("admission worker panic: %v", value)
				}
			}()
			q, err := f.service.Quote(f.ctx, outputBudgetFixture(llm.APIFormatOpenAIResponse), &llm.Request{}, &httpclient.Request{Body: []byte(`{"max_output_tokens":128000}`)}, 1)
			if err == nil {
				_, err = f.service.reserveQuotedAttempt(f.ctx, f.key.ProjectID, keys[i%2], i+1, i+1, q, nil)
			}
			results <- err
		}()
	}
	workers.Wait()
	close(results)
	accepted := 0
	for err := range results {
		if err == nil {
			accepted++
		} else {
			require.ErrorContains(t, err, "budget_in_use")
		}
	}
	require.Equal(t, 1, accepted)
	charge := f.db.BudgetCharge.Query().OnlyX(f.ctx)
	require.EqualValues(t, 128000000+int64(len(`{"max_output_tokens":128000}`)/4)*200, charge.Estimate)
	require.NoError(t, f.service.MarkSent(f.ctx, charge.ExecutionID))
	require.NoError(t, f.service.ReleaseUnwrittenAttempt(f.ctx, charge.ExecutionID))
	require.Zero(t, f.db.BudgetPosting.Query().CountX(f.ctx))
}

func TestBudgetInflightFitsAlongsideSmallerAttempts(t *testing.T) {
	f := newBudgetFixture(t)
	f.configure(t, "group", f.group.ID, "0.10")
	q, err := f.service.Quote(f.ctx, outputBudgetFixture(llm.APIFormatOpenAIResponse), &llm.Request{}, &httpclient.Request{Body: []byte(`{"max_output_tokens":4000}`)}, 0)
	require.NoError(t, err)
	reserve := func(id int) error {
		_, err := f.service.reserveQuotedAttempt(f.ctx, f.key.ProjectID, f.key.ID, id, id, q, nil)
		return err
	}
	require.NoError(t, reserve(1))
	require.NoError(t, reserve(2))
	require.ErrorContains(t, reserve(3), "budget_in_use")
	require.NoError(t, f.service.EndAttempt(f.ctx, 2))
	require.NoError(t, reserve(4))
}

func TestBudgetMeteredCacheWriteVariant(t *testing.T) {
	exec := outputBudgetFixture(llm.APIFormatOpenAIResponse)
	cache := createPriceItem(objects.PricingModeFlatFee, 0.01)
	cache.ItemCode = objects.PriceItemCodeWriteCachedTokens
	cache.PromptWriteCacheVariants = []objects.PromptWriteCacheVariant{{VariantCode: objects.PromptWriteCacheVariantCode5Min, Pricing: createPriceItem(objects.PricingModeUsagePerUnit, 10).Pricing}}
	exec.CostSnapshot.ModelPrice.Items = []objects.ModelPriceItem{cache}
	exec.CostSnapshot.ManualMultiplier = decimal.NewFromInt(1)
	require.NoError(t, exec.CostSnapshot.ModelPrice.Validate())
	q, err := (&BudgetService{}).Quote(t.Context(), exec, &llm.Request{}, nil, 50000)
	require.NoError(t, err)
	require.True(t, q.inflight)
	require.Equal(t, "0.50000000", q.estimate.String())
	require.Zero(t, q.minimum)
	cache.PromptWriteCacheVariants[0].Pricing = createPriceItem(objects.PricingModeFlatFee, 0.008).Pricing
	exec.CostSnapshot.ModelPrice.Items = append(exec.CostSnapshot.ModelPrice.Items, outputBudgetFixture(llm.APIFormatOpenAIResponse).CostSnapshot.ModelPrice.Items[1])
	q, err = (&BudgetService{}).Quote(t.Context(), exec, &llm.Request{}, nil, 50000)
	require.NoError(t, err)
	require.Equal(t, "0.00800000", q.minimum.String())
}
