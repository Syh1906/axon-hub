package api

import (
	"testing"
	"time"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

func TestLeaderboardWorkbookPreservesValuesAndModelScope(t *testing.T) {
	in := leaderboardExportInput{Dimension: biz.ConsumptionDimensionAPIKey, Metric: biz.ConsumptionMetricCache, Details: true,
		Workbook: workbookLayout{Locale: "zh-CN", Entity: "密钥", Scope: "测试项目", Columns: []workbookColumn{{"cacheRequests", "缓存请求"}, {"cacheHitRate", "命中率"}, {"totalCost", "成本"}}}}
	m := biz.ConsumptionMetrics{CacheRequests: 3, CacheHitRate: new(0.875), TotalCost: 0, UnpricedRequestCount: 1}
	entry := &biz.ConsumptionEntry{ID: objects.GUID{ID: 23}, Name: "=display-name", Metrics: m, Models: []*biz.ConsumptionModel{{Model: "test-model", Metrics: m}}}
	result := &biz.ConsumptionResult{Timezone: "Asia/Shanghai", CurrencyCode: "USD", ResolvedAt: time.Now(), Entries: []*biz.ConsumptionEntry{entry, {ID: objects.GUID{ID: 24}, Name: "Free", Metrics: biz.ConsumptionMetrics{PricedRequestCount: 1}}}}
	buf, err := createRankingWorkbook(t.Context(), result, in)
	require.NoError(t, err)
	book, err := excelize.OpenReader(buf)
	require.NoError(t, err)
	defer book.Close()
	require.Equal(t, []string{"排行榜", "模型明细"}, book.GetSheetList())
	cell := func(sheet, addr string) string {
		v, e := book.GetCellValue(sheet, addr, excelize.Options{RawCellValue: true})
		require.NoError(t, e)
		return v
	}
	require.Equal(t, "=display-name", cell("排行榜", "C5"))
	formula, err := book.GetCellFormula("排行榜", "C5")
	require.NoError(t, err)
	require.Empty(t, formula)
	require.Equal(t, "0.875", cell("排行榜", "E5"))
	require.Empty(t, cell("排行榜", "F5"))
	require.Equal(t, "0", cell("排行榜", "F6"))
	require.Equal(t, "23", cell("模型明细", "B5"))
	require.Equal(t, "test-model", cell("模型明细", "D5"))
	require.Empty(t, cell("模型明细", "G5"))
}
