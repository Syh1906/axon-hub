package biz

import (
	"strconv"
	"strings"

	"entgo.io/ent/dialect/sql"
	"github.com/looplj/axonhub/internal/pkg/usageanalytics"
	"github.com/looplj/axonhub/llm"
)

type consumptionPerformanceSQL struct {
	outcome, firstToken, speed string
}

func consumptionPerformanceExpressions(_ *sql.Selector, execution *sql.SelectTable) consumptionPerformanceSQL {
	return consumptionPerformanceSQL{outcome: execution.C("statistics_outcome"), firstToken: execution.C("statistics_first_token_ms"), speed: execution.C("statistics_output_speed")}
}

// Keep archival and live success/latency calculations identical.
func consumptionOutcomeAndSpeed(u *sql.Selector, execution *sql.SelectTable) (string, string) {
	matched := sql.Table("usage_logs").As("execution_usage")
	matched.SetDialect(u.Dialect())
	tokens := usageanalytics.TextTokensSQL(matched.C("completion_tokens"), matched.C("cost_snapshot"), matched.C("completion_audio_tokens"), u.Dialect())
	speed := usageanalytics.OutputSpeedSQL(tokens, execution.C("metrics_latency_ms"), execution.C("metrics_first_byte_latency_ms"), execution.C("stream"), execution.C("format"), execution.C("content_batches"))
	return consumptionOutcome(execution), speed
}

func consumptionOutcome(execution *sql.SelectTable) string {
	status, message, code := execution.C("status"), "LOWER(COALESCE("+execution.C("error_message")+", ''))", execution.C("response_status_code")
	byteLatency := execution.C("metrics_first_byte_latency_ms")
	// CCH excludes client aborts after a first byte, 404s, and quota/rate limits.
	exclusions := []string{code + " = 404", message + " LIKE '%no available provider%'", "((" + status + " = 'canceled' OR " + code + " = 499) AND (" + byteLatency + " IS NOT NULL OR " + execution.C("metrics_first_byte_recorded") + " IS NULL))"}
	for _, pattern := range []string{"insufficient quota", "quota exceeded", "rate limit", "rate_limit", "concurrency limit", "concurrent limit", "limit exceeded"} {
		exclusions = append(exclusions, message+" LIKE '%"+strings.ReplaceAll(pattern, "_", "!_")+"%' ESCAPE '!'")
	}
	// AxonHub's local admission errors are synthetic 429s raised before dispatch.
	// Match their persisted messages without excluding unrelated upstream 429s.
	localAdmission := []string{
		"channel % is at capacity (queue!_full); please retry shortly",
		"channel % is at capacity (queue!_timeout); please retry shortly",
		"channel % exhausted local rpm limit %; please retry shortly",
	}
	for _, pattern := range localAdmission {
		exclusions = append(exclusions, "("+code+" = 429 AND "+message+" LIKE '"+pattern+"' ESCAPE '!')")
	}
	return "CASE WHEN " + strings.Join(exclusions, " OR ") + " THEN NULL WHEN " + status + " = 'completed' THEN 1 WHEN " + status + " IN ('failed', 'canceled') THEN 0 ELSE NULL END"
}

func consumptionPriced(u *sql.Selector) string {
	return "(" + u.C("usage_count") + " IS NOT NULL AND " + u.C("priced_count") + " = " + u.C("usage_count") + ")"
}

// 仅当请求满足可证实的免计费条件且无账单时豁免未计价告警：
// 1. alpha_search 响应不含 token 用量（若生成按次账单会进入有账单分支正常核验）；
// 2. 终态为 failed/canceled 且由派发链明确记录 billing_dispatched = FALSE。
// billing_dispatched 为 NULL（历史/未知）或 TRUE（含竞速全失败已派发）时仍保留待核验。
func consumptionNonBillable(r sql.TableView) string {
	return "(" + r.C("format") + " = '" + string(llm.APIFormatOpenAIAlphaSearch) +
		"' OR (" + r.C("billing_dispatched") + " = FALSE AND " + r.C("status") + " IN ('failed', 'canceled')))"
}

func consumptionUnpricedRequest(r, u sql.TableView) string {
	return "CASE WHEN " + u.C("usage_count") + " IS NOT NULL THEN " +
		"CASE WHEN " + u.C("priced_count") + " < " + u.C("usage_count") + " THEN 1 ELSE 0 END " +
		"WHEN " + consumptionNonBillable(r) + " THEN 0 ELSE 1 END"
}

// consumptionUnpricedUsage 仅用于已存在账单行的补充计费聚合，不可用于请求维查询。
func consumptionUnpricedUsage(u *sql.Selector) string {
	return "CASE WHEN " + u.C("usage_count") + " IS NULL OR " + u.C("priced_count") + " < " + u.C("usage_count") + " THEN 1 ELSE 0 END"
}

func archivedRequestPriced(a sql.TableView) string {
	return "(" + a.C("billing_version") + " >= 1 AND COALESCE(" + a.C("pricing_complete") + ", FALSE))"
}

func archivedRequestNonBillable(a sql.TableView) string {
	return "(" + a.C("billing_version") + " >= " + strconv.Itoa(requestNonBillableBillingVersion) + " AND " + a.C("pricing_complete") + " IS NULL)"
}
