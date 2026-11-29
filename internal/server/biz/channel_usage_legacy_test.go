package biz

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestChannelStandardCostBillWrites(t *testing.T) {
	f := newConsumptionFixture(t)
	r, _ := f.addRequest(t, time.Now(), "model", request.StatusCompleted, 0, 0, 0, 0, 0, nil)
	items := []objects.CostItem{{PricingEvidence: &objects.CostPricingEvidence{ModeSubtotal: lo.ToPtr(decimal.NewFromInt(3))}}}
	bill := f.client.UsageLog.Create().SetProjectID(f.project.ID).SetRequestID(r.ID).
		SetChannelID(f.channel.ID).SetModelID("model").SetTotalCost(0).SetCostItems(items).SaveX(f.ctx)
	require.True(t, bill.StatisticsStandardReady)
	require.Equal(t, 3., *bill.StatisticsStandardCost)
	bill = bill.Update().SetBilledCost(9).SaveX(f.ctx)
	require.True(t, bill.StatisticsStandardReady)
	require.Equal(t, 3., *bill.StatisticsStandardCost)
	bill = bill.Update().ClearTotalCost().SaveX(f.ctx)
	require.True(t, bill.StatisticsStandardReady)
	require.Nil(t, bill.StatisticsStandardCost)
	bill = bill.Update().SetTotalCost(0).SetCostItems(items).SaveX(f.ctx)
	require.Equal(t, 3., *bill.StatisticsStandardCost)
	bill = bill.Update().AppendCostItems(items).SaveX(f.ctx)
	require.False(t, bill.StatisticsStandardReady)
	require.Nil(t, bill.StatisticsStandardCost)
}

func TestChannelStandardCostBackfillResumes(t *testing.T) {
	f := newConsumptionFixture(t)
	start := time.Now().UTC().Truncate(24 * time.Hour)
	r, _ := f.addRequest(t, start, "model", request.StatusCompleted, 0, 0, 0, 0, 0, nil)
	builders := make([]*ent.UsageLogCreate, channelUsageBatchSize+1)
	for i := range builders {
		builders[i] = f.client.UsageLog.Create().SetProjectID(f.project.ID).SetRequestID(r.ID).
			SetChannelID(f.channel.ID).SetModelID("model").SetTotalCost(2)
	}
	f.client.UsageLog.CreateBulk(builders...).ExecX(f.ctx)
	// 旧版本可能留下带有过期金额的待算账单。
	require.NoError(t, f.client.Driver().Exec(f.ctx, "UPDATE usage_logs SET statistics_standard_ready=false, statistics_standard_cost=100", []any{}, nil))
	read := func() *objects.ChannelTodayModelUsage {
		rows, err := queryChannelTodayUsageModels(f.ctx, f.client, f.channel.ID, start, start.AddDate(0, 0, 1))
		require.NoError(t, err)
		return rows[0]
	}
	require.Nil(t, read().StandardCost)
	pending := func() int {
		return f.client.UsageLog.Query().Where(usagelog.StatisticsStandardReadyEQ(false)).CountX(f.ctx)
	}
	require.Equal(t, len(builders), pending())
	stop := errors.New("interrupted batch")
	writes := 0
	reader := ent.NewClient(ent.Driver(&statisticsPausedDriver{Driver: f.client.Driver(), beforeExec: func(_ context.Context, q string) error {
		if strings.HasPrefix(q, "UPDATE ") && strings.Contains(q, "statistics_standard_ready") {
			writes++
			if writes == 2 {
				return stop
			}
		}
		return nil
	}}))
	require.ErrorIs(t, backfillChannelStandardCosts(f.ctx, reader, start, start.AddDate(0, 0, 1)), stop)
	require.Equal(t, 1, pending())
	require.NoError(t, backfillChannelStandardCosts(f.ctx, f.client, start, start.AddDate(0, 0, 1)))
	require.Zero(t, pending())
	require.Nil(t, read().StandardCost)
}

func TestChannelTodayUsagePostgresBusyDay(t *testing.T) {
	// CI 提供消耗统计专用的 PostgreSQL 实例，本用例在其中使用独立的 schema。
	if os.Getenv("AXONHUB_TEST_PG_DSN") == "" {
		t.Setenv("AXONHUB_TEST_PG_DSN", os.Getenv("AXONHUB_TEST_CONSUMPTION_PG_DSN"))
	}
	f := newStatisticsPostgresFixture(t)
	start := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	ids := []int{f.channel.ID}
	for i := 1; i < 8; i++ {
		ch := f.client.Channel.Create().SetName(fmt.Sprintf("scope-%d", i)).SetType("openai").SetBaseURL("https://example.test").
			SetSupportedModels([]string{"model"}).SetDefaultTestModel("model").SetCredentials(objects.ChannelCredentials{}).SaveX(f.ctx)
		ids = append(ids, ch.ID)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		require.NoError(t, f.client.Driver().Exec(f.ctx, q, args, nil))
	}
	exec(`INSERT INTO requests (created_at,updated_at,project_id,channel_id,api_key_id,model_id,status,request_body)
	SELECT $1::timestamptz + (n % 57600) * interval '1 second',$1,$2,$3,$4,'model','completed','{}' FROM generate_series(1,160000) n`, start.AddDate(0, 0, -1), f.project.ID, f.channel.ID, f.key.ID)
	exec(`INSERT INTO requests (created_at,updated_at,project_id,channel_id,api_key_id,model_id,status,request_body)
	SELECT $1::timestamptz + n * interval '1 second',$1,$2,$3,$4,'model','completed','{}' FROM generate_series(1,30000) n`, start, f.project.ID, f.channel.ID, f.key.ID)
	exec(`INSERT INTO usage_logs (created_at,updated_at,request_id,project_id,channel_id,model_id,prompt_tokens,completion_tokens,total_tokens,total_cost,cost_items,statistics_standard_ready,statistics_standard_cost)
	SELECT created_at,created_at,id,project_id,channel_id,model_id,100,10,110,0.25,'[{"pricingEvidence":{"modeSubtotal":"0.5"}}]',id>187500,CASE WHEN id>187500 THEN 0.5 END FROM requests`)
	exec(`INSERT INTO request_executions (created_at,updated_at,request_id,project_id,channel_id,model_id,status,request_body,stream,metrics_latency_ms,metrics_first_token_latency_ms)
	SELECT created_at,created_at,id,project_id,channel_id,model_id,'completed','{}',true,1200,200 FROM requests WHERE created_at >= $1`, start)
	for _, table := range []string{"requests", "request_executions", "usage_logs", "usage_archives"} {
		exec("ANALYZE " + table)
	}
	read := func(svc *ChannelService, label string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
		began := time.Now()
		rows, err := svc.channelUsageWithModels(ctx, f.client, ids, start, start.AddDate(0, 0, 1))
		cancel()
		t.Logf("%s elapsed=%v", label, time.Since(began))
		require.NoError(t, err)
		require.Len(t, rows, len(ids))
		require.Equal(t, 30000, rows[0].RequestCount)
		require.Equal(t, 7500., rows[0].TotalCost)
		require.Len(t, rows[0].Models, 1)
		require.Equal(t, 15000., *rows[0].Models[0].StandardCost)
		require.EqualValues(t, 3300000, rows[0].Models[0].TotalTokens)
		require.Zero(t, rows[0].Models[0].StandardUnpricedCount)
	}
	svc := &ChannelService{AbstractService: &AbstractService{db: f.client}}
	read(svc, "cold")
	read(svc, "cached")
	pending := f.client.UsageLog.Query().Where(usagelog.CreatedAtGTE(start), usagelog.StatisticsStandardReadyEQ(false))
	require.Equal(t, 27500, pending.Clone().CountX(f.ctx), "页面读取只计算结果")
	require.NoError(t, backfillChannelStandardCosts(f.ctx, f.client, start, start.AddDate(0, 0, 1)))
	require.Zero(t, pending.CountX(f.ctx))
	require.Equal(t, 160000, f.client.UsageLog.Query().Where(usagelog.StatisticsStandardReadyEQ(false)).CountX(f.ctx), "之前日期的账单不参与本次补算")
	read(&ChannelService{AbstractService: &AbstractService{db: f.client}}, "cold after backfill")
}
