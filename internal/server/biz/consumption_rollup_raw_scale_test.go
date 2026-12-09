package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	stdsql "database/sql"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionrollup"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/scopes"
)

const consumptionRawEvidencePath = "../../../.agent/summary/consumption-alltime-ui/db-evidence/pg-raw-ledger.json"

const (
	consumptionRawRequests   = 690000
	consumptionRawExecutions = 700000
	consumptionRawUsage      = 675000
)

// This deliberately expensive acceptance is opt-in. It starts with raw facts,
// not prepared day payloads, and runs the same one-second maintenance entry as
// the scheduler without advancing next_check, leases, or source readiness.
func TestConsumptionRollupRawLedgerPostgres(t *testing.T) {
	if os.Getenv("AXONHUB_TEST_CONSUMPTION_RAW_LEDGER") != "1" {
		t.Skip("set AXONHUB_TEST_CONSUMPTION_RAW_LEDGER=1 only for the exclusive raw-ledger acceptance")
	}
	counts := consumptionRawCounts{Requests: consumptionRawRequests, Executions: consumptionRawExecutions, Usage: consumptionRawUsage}
	report := consumptionRawEvidence{
		StartedAt: time.Now().UTC(), RequestRows: consumptionRawRequests, ExecutionRows: consumptionRawExecutions, UsageRows: consumptionRawUsage,
		Days: 41, Channels: 32, Models: 8, Groups: 4, Keys: 8,
		Method: []string{
			"isolated random PostgreSQL schema on an explicitly selected loopback instance; owned schema dropped after acceptance",
			"SQL generate_series inserts raw ledger and one revision per affected UTC hour; no precomputed hourly/day/rollup values",
			"690000 completed streaming requests; 10000 additional failed attempts on another model, without extra usage",
			"675000 usage rows at cost 1 each, 100 prompt + 100 completion tokens; 15000 requests have unknown usage/cost",
			"no budget-charge execution/usage links: legacy matching assigns a retried request's usage to MAX(execution.id); the later failed attempt has no timing, so 665000 executions qualify for speed",
			"32 channels, 8 models, 8 keys in 4 current groups; one active project; no archives, cache windows, body blobs, price snapshots, concurrent traffic or metadata changes",
			"timestamps cover the preceding 40 reporting dates plus today; current-day rows precede the measurement start",
			"normal refreshConsumptionRollups once per one-second scheduler tick, retaining its 25-second task budget and natural retries",
			"cold read means fresh ConsumptionService and empty process caches, not flushed PostgreSQL or OS buffers; service call, not browser/GraphQL latency",
		},
	}
	f, pool := newConsumptionRawLedgerFixture(t, &report)
	ctx, cancel := context.WithTimeout(f.ctx, 30*time.Minute)
	defer cancel()
	now := time.Now().UTC()
	location := f.service.system.TimeLocation(ctx)
	today := consumptionDateStart(now.In(location), location)
	first := today.AddDate(0, 0, -40)
	currentSeconds := max(1, int(now.Sub(today)/time.Second)-60)
	ids, groups, keys := seedConsumptionRawIdentities(t, f)
	report.FirstDate, report.LastDate = first.Format("2006-01-02"), today.Format("2006-01-02")
	began := time.Now()
	seedConsumptionRawLedger(t, ctx, pool, f.project.ID, ids, keys, first.UTC(), currentSeconds, counts)
	report.RawInsertMS = float64(time.Since(began)) / float64(time.Millisecond)
	for _, table := range []string{"requests", "request_executions", "usage_logs"} {
		began := time.Now()
		_, err := pool.ExecContext(ctx, "ANALYZE "+table)
		require.NoError(t, err)
		report.AnalyzeMS += float64(time.Since(began)) / float64(time.Millisecond)
	}
	var rawCounts [3]int
	for i, table := range []string{"requests", "request_executions", "usage_logs"} {
		require.NoError(t, pool.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&rawCounts[i]))
	}
	require.Equal(t, [3]int{consumptionRawRequests, consumptionRawExecutions, consumptionRawUsage}, rawCounts)
	require.Zero(t, f.client.ConsumptionSnapshot.Query().CountX(ctx))
	require.Zero(t, f.client.ConsumptionRollup.Query().CountX(ctx))
	require.Zero(t, f.client.ConsumptionRollupDay.Query().CountX(ctx))
	require.Zero(t, f.client.ConsumptionRollupRow.Query().CountX(ctx))
	t.Logf("raw_ledger_rows=%v raw_insert_ms=%.3f analyze_ms=%.3f initial_hourly_daily_and_rollup_rows=0", rawCounts, report.RawInsertMS, report.AnalyzeMS)

	began = time.Now()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastProgress := ""
	for {
		callAt := time.Now()
		require.NoError(t, f.service.refreshConsumptionRollups(ctx))
		report.MaintenanceCalls++
		report.MaintenanceWorkMS += float64(time.Since(callAt)) / float64(time.Millisecond)
		published, err := f.client.ConsumptionRollup.Query().Order(ent.Asc(consumptionrollup.FieldID)).All(ctx)
		require.NoError(t, err)
		complete := len(published) == 2
		progress := ""
		for _, scope := range published {
			progress += fmt.Sprintf("%s:%d/%d:%t;", scope.Dimension, scope.ReadyDays, scope.TotalDays, scope.Revision != "")
			if scope.Revision == "" || scope.ReadyDays != 41 || scope.TotalDays != 41 {
				complete = false
			}
			if scope.Revision != "" {
				view := "site-channel"
				if scope.ProjectID != 0 {
					view = "project-key-group"
				}
				if _, recorded := report.ScopePublishedMS[view]; !recorded {
					report.ScopePublishedMS[view] = float64(time.Since(began)) / float64(time.Millisecond)
				}
			}
		}
		if progress != lastProgress {
			report.Progress = append(report.Progress, consumptionRawProgress{ElapsedMS: float64(time.Since(began)) / float64(time.Millisecond), State: progress})
			t.Logf("raw_backfill_elapsed=%s progress=%s", time.Since(began), progress)
			lastProgress = progress
		}
		if complete {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("normal raw-ledger maintenance did not publish both scopes: %v; last=%s", ctx.Err(), progress)
		case <-ticker.C:
		}
	}
	report.BothScopesPublishedMS = float64(time.Since(began)) / float64(time.Millisecond)
	report.Storage = collectConsumptionRawStorage(t, ctx, pool)
	for _, projectUsage := range []bool{false, true} {
		capture := &consumptionRollupSQLCapture{}
		client := ent.NewClient(ent.Driver(dialect.Debug(f.client.Driver(), capture.log)))
		reader := NewConsumptionService(client, NewSystemService(SystemServiceParams{Ent: client}), xcache.Config{}, ConsumptionConfig{AllTimeReads: ConsumptionAllTimeReadConfig{SiteChannels: true, ProjectUsage: true, OtherLeaderboards: true}})
		input := ConsumptionFilter{Period: ConsumptionPeriodAll, Metric: ConsumptionMetricCost, Dimension: ConsumptionDimensionChannel}
		view, grant, expectedIDs := "site-channel", scopes.ScopeReadLeaderboard, ids
		if projectUsage {
			input.Dimension, input.OmitPerformance = ConsumptionDimensionAPIKeyGroup, true
			view, grant, expectedIDs = "project-key-group", scopes.ScopeReadRequests, groups
		}
		viewer := f.viewer(t, f.project.ID, string(grant))
		callAt := time.Now()
		page, err := reader.RankedPage(viewer, input, projectUsage, 0, nil, nil, true, nil, nil)
		elapsed := time.Since(callAt)
		require.NoError(t, err)
		require.False(t, page.Pending)
		require.Equal(t, 41, page.ReadyDays)
		require.Equal(t, 41, page.TotalDays)
		require.Equal(t, len(expectedIDs), page.TotalCount)
		require.Nil(t, page.NextOffset)
		encoded, err := json.Marshal(page)
		require.NoError(t, err)
		report.ColdReads = append(report.ColdReads, consumptionRawColdRead{View: view, ElapsedMS: float64(elapsed) / float64(time.Millisecond), Rows: page.TotalCount, JSONBytes: len(encoded), SQLStatements: capture.statements, HistoryStatements: capture.historyReads, SQLWrites: capture.writes})
		checkConsumptionRawTotals(t, page.Result, expectedConsumptionRawTotals(ids, groups, projectUsage, counts), !projectUsage, counts)
		require.Zero(t, capture.historyReads, "a fully published cold service must not revisit the raw/history/day tables")
		t.Logf("raw_cold_view=%s elapsed=%s entries=%d bytes=%d sql=%d historical_sql=%d writes=%d cost=675000 requests=690000 reconciliation=passed", view, elapsed, page.TotalCount, len(encoded), capture.statements, capture.historyReads, capture.writes)
	}
	report.ReconciliationPassed = true
}

type consumptionRawEvidence struct {
	StartedAt             time.Time                `json:"started_at"`
	FinishedAt            time.Time                `json:"finished_at"`
	Method                []string                 `json:"method"`
	RequestRows           int                      `json:"request_rows"`
	ExecutionRows         int                      `json:"execution_rows"`
	UsageRows             int                      `json:"usage_rows"`
	Days                  int                      `json:"reporting_dates"`
	Channels              int                      `json:"channels"`
	Models                int                      `json:"models"`
	Groups                int                      `json:"key_groups"`
	Keys                  int                      `json:"keys"`
	FirstDate             string                   `json:"first_date"`
	LastDate              string                   `json:"last_date"`
	RawInsertMS           float64                  `json:"raw_insert_ms"`
	AnalyzeMS             float64                  `json:"analyze_ms"`
	MaintenanceCalls      int                      `json:"maintenance_calls"`
	MaintenanceWorkMS     float64                  `json:"maintenance_work_ms"`
	BothScopesPublishedMS float64                  `json:"both_scopes_published_ms"`
	ScopePublishedMS      map[string]float64       `json:"scope_published_ms"`
	Progress              []consumptionRawProgress `json:"progress"`
	Storage               []consumptionRawStorage  `json:"storage"`
	ColdReads             []consumptionRawColdRead `json:"cold_reads"`
	ReconciliationPassed  bool                     `json:"reconciliation_passed"`
	OwnedSchemaDestroyed  bool                     `json:"owned_schema_destroyed"`
	Passed                bool                     `json:"passed"`
}

type consumptionRawProgress struct {
	ElapsedMS float64 `json:"elapsed_ms"`
	State     string  `json:"state"`
}

type consumptionRawStorage struct {
	Table         string `json:"table"`
	Rows          int64  `json:"rows"`
	PayloadBytes  int64  `json:"stored_payload_bytes"`
	RelationBytes int64  `json:"relation_bytes_including_indexes_and_toast"`
}

type consumptionRawColdRead struct {
	View              string  `json:"view"`
	ElapsedMS         float64 `json:"elapsed_ms"`
	Rows              int     `json:"rows"`
	JSONBytes         int     `json:"json_bytes"`
	SQLStatements     int     `json:"sql_statements"`
	HistoryStatements int     `json:"history_statements"`
	SQLWrites         int     `json:"sql_writes"`
}

func newConsumptionRawLedgerFixture(t *testing.T, report *consumptionRawEvidence) (*consumptionFixture, *stdsql.DB) {
	t.Helper()
	dsn := os.Getenv("AXONHUB_TEST_PG_DSN")
	require.NotEmpty(t, dsn)
	config, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	require.True(t, config.Host == "localhost" || net.ParseIP(config.Host) != nil && net.ParseIP(config.Host).IsLoopback(), "raw-ledger acceptance is loopback-only")
	admin := stdlib.OpenDB(*config.Copy())
	name := "rollup_raw_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.ExecContext(t.Context(), fmt.Sprintf("CREATE SCHEMA %q", name))
	require.NoError(t, err)
	config.RuntimeParams["search_path"] = name
	pool := stdlib.OpenDB(*config)
	pool.SetMaxOpenConns(4)
	pool.SetMaxIdleConns(4)
	report.ScopePublishedMS = map[string]float64{}
	t.Cleanup(func() {
		closeErr := pool.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := admin.ExecContext(ctx, fmt.Sprintf("DROP SCHEMA %q CASCADE", name))
		report.OwnedSchemaDestroyed = err == nil
		if err != nil {
			t.Errorf("drop owned raw-ledger schema: %v", err)
		}
		if err := admin.Close(); err != nil {
			t.Errorf("close raw-ledger fixture admin: %v", err)
		}
		if closeErr != nil {
			t.Errorf("close raw-ledger fixture pool: %v", closeErr)
		}
		report.FinishedAt, report.Passed = time.Now().UTC(), !t.Failed()
		encoded, err := json.MarshalIndent(report, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(consumptionRawEvidencePath), 0o755))
		require.NoError(t, os.WriteFile(consumptionRawEvidencePath, append(encoded, '\n'), 0o644))
	})
	client := enttest.NewClient(t, enttest.WithOptions(ent.Driver(entsql.OpenDB(dialect.Postgres, pool))))
	return newConsumptionFixtureWithClient(t, client), pool
}

func seedConsumptionRawIdentities(t *testing.T, f *consumptionFixture) ([]int, []int, []int) {
	t.Helper()
	channels := []int{f.channel.ID}
	for i := 1; i < 32; i++ {
		channel := f.client.Channel.Create().SetName(fmt.Sprintf("raw-channel-%02d", i)).SetType("openai").SetBaseURL("https://example.test").
			SetSupportedModels([]string{"raw-model-0", "raw-model-1", "raw-model-2", "raw-model-3", "raw-model-4", "raw-model-5", "raw-model-6", "raw-model-7"}).
			SetDefaultTestModel("raw-model-0").SetCredentials(objects.ChannelCredentials{}).SaveX(f.ctx)
		channels = append(channels, channel.ID)
	}
	groups := make([]int, 4)
	for i := range groups {
		groups[i] = f.client.APIKeyGroup.Create().SetProjectID(f.project.ID).SetName(fmt.Sprintf("raw-group-%d", i)).SaveX(f.ctx).ID
	}
	keys := make([]int, 8)
	for i := range keys {
		key := f.client.APIKey.Create().SetName(fmt.Sprintf("raw-key-%d", i)).SetKey(fmt.Sprintf("raw-ledger-test-not-a-credential-%d", i)).
			SetProjectID(f.project.ID).SetUserID(f.user.ID).SetGroupRef(groups[i%4]).SaveX(f.ctx)
		keys[i] = key.ID
	}
	return channels, groups, keys
}

func seedConsumptionRawLedger(t *testing.T, ctx context.Context, pool *stdsql.DB, project int, channels, keys []int, first time.Time, currentSeconds int, counts consumptionRawCounts) {
	t.Helper()
	array := func(ids []int) string {
		values := make([]string, len(ids))
		for i, id := range ids {
			values[i] = fmt.Sprint(id)
		}
		return "ARRAY[" + strings.Join(values, ",") + "]"
	}
	tx, err := pool.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	queries := []string{
		fmt.Sprintf(`INSERT INTO requests(id,created_at,updated_at,project_id,api_key_id,channel_id,model_id,status,request_body,result_execution_id,stream)
SELECT n, $1::timestamptz + (((n-1) %% 41) * interval '1 day') + (((n-1)/41 * 97) %% CASE WHEN (n-1) %% 41 = 40 THEN $2::integer ELSE 86400 END) * interval '1 second',
$1, %d, (%s)[1+((n-1)/256) %% 8], (%s)[1+(n-1) %% 32], 'raw-model-' || (((n-1)/32) %% 8), 'completed', '{}', n, true
FROM generate_series(1,%d) n`, project, array(keys), array(channels), counts.Requests),
		`INSERT INTO request_executions(id,created_at,updated_at,request_id,project_id,channel_id,model_id,status,request_body,stream,metrics_latency_ms,metrics_first_token_latency_ms,metrics_first_byte_latency_ms,response_status_code)
SELECT id,created_at,updated_at,id,project_id,channel_id,model_id,'completed','{}',true,1200,700,200,200 FROM requests`,
		fmt.Sprintf(`INSERT INTO request_executions(id,created_at,updated_at,request_id,project_id,channel_id,model_id,status,request_body,stream,response_status_code,error_message)
SELECT id+%d,created_at,updated_at,id,project_id,channel_id,'raw-model-' || ((((id-1)/32)+1) %% 8),'failed','{}',true,500,'synthetic upstream failure'
FROM requests WHERE id <= %d`, counts.Requests, counts.Executions-counts.Requests),
		fmt.Sprintf(`INSERT INTO usage_logs(id,created_at,updated_at,request_id,project_id,api_key_id,channel_id,model_id,prompt_tokens,completion_tokens,total_tokens,total_cost)
SELECT id,created_at,updated_at,id,project_id,api_key_id,channel_id,model_id,100,100,200,1 FROM requests WHERE id <= %d`, counts.Usage),
		fmt.Sprintf(`INSERT INTO statistics_revisions(project_id,occurred_at,version)
SELECT project,date_trunc('hour',created_at),'raw-ledger-fixture' FROM requests CROSS JOIN (VALUES(0),(%d)) projects(project)
GROUP BY project,date_trunc('hour',created_at)
ON CONFLICT(project_id,occurred_at) DO UPDATE SET version=EXCLUDED.version`, project),
	}
	for i, query := range queries {
		var args []any
		if i == 0 {
			args = []any{first, currentSeconds}
		}
		_, err := tx.ExecContext(ctx, query, args...)
		require.NoError(t, err, "raw-ledger insert step %d", i)
	}
	require.NoError(t, tx.Commit())
}

type consumptionRawCounts struct {
	Requests   int
	Executions int
	Usage      int
}

type consumptionRawExpected struct {
	Requests     int
	Usage        int
	Failures     int
	SpeedSamples int
	Models       map[string]*consumptionRawExpected
}

func expectedConsumptionRawTotals(channels, groups []int, projectUsage bool, counts consumptionRawCounts) map[int]*consumptionRawExpected {
	result := map[int]*consumptionRawExpected{}
	for n := 1; n <= counts.Requests; n++ {
		id := channels[(n-1)%32]
		if projectUsage {
			id = groups[((n-1)/256)%8%4]
		}
		entity := rangeGroup(result, id)
		if entity.Models == nil {
			entity.Models = map[string]*consumptionRawExpected{}
		}
		model := rangeGroup(entity.Models, fmt.Sprintf("raw-model-%d", ((n-1)/32)%8))
		entity.Requests++
		model.Requests++
		if n <= counts.Usage {
			entity.Usage++
			model.Usage++
			if n > counts.Executions-counts.Requests {
				entity.SpeedSamples++
				model.SpeedSamples++
			}
		}
		if !projectUsage && n <= counts.Executions-counts.Requests {
			entity.Failures++
			rangeGroup(entity.Models, fmt.Sprintf("raw-model-%d", (((n-1)/32)+1)%8)).Failures++
		}
	}
	return result
}

func checkConsumptionRawTotals(t *testing.T, result *ConsumptionResult, expected map[int]*consumptionRawExpected, performance bool, counts consumptionRawCounts) {
	t.Helper()
	require.Equal(t, len(expected), len(result.Entries))
	check := func(metrics ConsumptionMetrics, want *consumptionRawExpected) {
		t.Helper()
		require.Equal(t, want.Requests, metrics.RequestCount)
		require.Equal(t, int64(200*want.Usage), metrics.TotalTokens)
		require.Equal(t, float64(want.Usage), metrics.TotalCost)
		require.NotNil(t, metrics.BilledCost)
		require.InDelta(t, float64(want.Usage), *metrics.BilledCost, 1e-8)
		require.Equal(t, want.Usage, metrics.PricedRequestCount)
		require.Equal(t, want.Requests-want.Usage, metrics.UnpricedRequestCount)
		require.Equal(t, want.Usage, metrics.TokenPricedRequestCount)
		require.Equal(t, int64(200*want.Usage), metrics.PricedTokens)
		require.Equal(t, float64(want.Usage), metrics.PricedCost)
		require.Equal(t, float64(want.Usage), metrics.TokenPricedCost)
		require.NotNil(t, metrics.ChannelCost)
		require.Equal(t, float64(want.Usage), *metrics.ChannelCost)
		require.Equal(t, int64(100*want.Usage), metrics.CacheInputTokens)
		require.Zero(t, metrics.CacheRequests)
		require.Zero(t, metrics.CacheReadTokens)
		require.Zero(t, metrics.CacheCreationCost)
		require.Nil(t, metrics.CacheCoefficient)
		require.Zero(t, metrics.CoefficientSamples)
		require.Zero(t, metrics.CoefficientEligible)
		require.Zero(t, metrics.CoefficientTheoretical)
		require.Zero(t, metrics.CoefficientObserved)
		require.NotNil(t, metrics.AvgCostPerRequest)
		require.InDelta(t, 1, *metrics.AvgCostPerRequest, 1e-12)
		require.NotNil(t, metrics.AvgCostPerMillionTokens)
		require.InDelta(t, 5000, *metrics.AvgCostPerMillionTokens, 1e-8)
		require.NotNil(t, metrics.CacheHitRate)
		require.Zero(t, *metrics.CacheHitRate)
		if performance {
			require.Equal(t, int64(want.Requests), metrics.SuccessCount)
			require.Equal(t, int64(want.Requests+want.Failures), metrics.OutcomeCount)
			require.NotNil(t, metrics.SuccessRate)
			require.InDelta(t, float64(want.Requests)/float64(want.Requests+want.Failures), *metrics.SuccessRate, 1e-12)
			require.Equal(t, int64(want.Requests), metrics.FirstTokenCount)
			require.NotNil(t, metrics.AvgFirstTokenMs)
			require.Equal(t, float64(700*want.Requests), metrics.FirstTokenSum)
			require.InDelta(t, 700, *metrics.AvgFirstTokenMs, 1e-9)
			require.Equal(t, int64(want.SpeedSamples), metrics.SpeedSampleCount)
			require.Equal(t, float64(100*want.SpeedSamples), metrics.SpeedSum)
			require.NotNil(t, metrics.AvgTokensPerSecond)
			require.InDelta(t, 100, *metrics.AvgTokensPerSecond, 1e-9)
		} else {
			require.Zero(t, metrics.SuccessCount)
			require.Zero(t, metrics.OutcomeCount)
			require.Zero(t, metrics.FirstTokenCount)
			require.Zero(t, metrics.FirstTokenSum)
			require.Zero(t, metrics.SpeedSampleCount)
			require.Zero(t, metrics.SpeedSum)
			require.Nil(t, metrics.SuccessRate)
			require.Nil(t, metrics.AvgFirstTokenMs)
			require.Nil(t, metrics.AvgTokensPerSecond)
		}
	}
	require.Len(t, result.Entries, len(expected))
	cost, requests := 0.0, 0
	for _, entry := range result.Entries {
		want := expected[entry.ID.ID]
		require.NotNil(t, want)
		check(entry.Metrics, want)
		require.Len(t, entry.Models, len(want.Models))
		for _, model := range entry.Models {
			wantModel := want.Models[model.Model]
			require.NotNil(t, wantModel)
			check(model.Metrics, wantModel)
		}
		cost, requests = cost+entry.Metrics.TotalCost, requests+entry.Metrics.RequestCount
	}
	require.Equal(t, float64(counts.Usage), cost)
	require.Equal(t, counts.Requests, requests)
}

func collectConsumptionRawStorage(t *testing.T, ctx context.Context, pool *stdsql.DB) []consumptionRawStorage {
	t.Helper()
	var result []consumptionRawStorage
	for _, table := range []string{"requests", "request_executions", "usage_logs", "statistics_revisions", "consumption_snapshots", "consumption_rollups", "consumption_rollup_days", "consumption_rollup_rows"} {
		row := consumptionRawStorage{Table: table}
		require.NoError(t, pool.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&row.Rows))
		require.NoError(t, pool.QueryRowContext(ctx, "SELECT pg_total_relation_size($1::regclass)", table).Scan(&row.RelationBytes))
		if slices.Contains([]string{"consumption_snapshots", "consumption_rollup_days", "consumption_rollup_rows"}, table) {
			expression := "COALESCE(SUM(OCTET_LENGTH(payload)),0)"
			if table == "consumption_rollup_rows" {
				expression = "COALESCE(SUM(OCTET_LENGTH(payload)+COALESCE(OCTET_LENGTH(summary),0)+OCTET_LENGTH(accumulator)),0)"
			}
			require.NoError(t, pool.QueryRowContext(ctx, "SELECT "+expression+" FROM "+table).Scan(&row.PayloadBytes))
		}
		result = append(result, row)
	}
	for _, hour := range []bool{true, false} {
		where, label := "query IS NULL", "consumption_snapshots.hourly"
		if !hour {
			where, label = "query IS NOT NULL", "consumption_snapshots.daily"
		}
		row := consumptionRawStorage{Table: label}
		require.NoError(t, pool.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(SUM(OCTET_LENGTH(payload)),0) FROM consumption_snapshots WHERE "+where).Scan(&row.Rows, &row.PayloadBytes))
		result = append(result, row)
	}
	return result
}

func TestConsumptionRollupRawLedgerOraclePostgres(t *testing.T) {
	if os.Getenv("AXONHUB_TEST_CONSUMPTION_RAW_LEDGER") != "1" {
		t.Skip("enable the exclusive raw-ledger acceptance to validate its small oracle fixture")
	}
	f := newStatisticsPostgresFixture(t)
	ctx, cancel := context.WithTimeout(f.ctx, time.Minute)
	defer cancel()
	pool := f.client.Driver().(*entsql.Driver).DB()
	channels, groups, keys := seedConsumptionRawIdentities(t, f)
	first := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -41)
	counts := consumptionRawCounts{Requests: 8192, Executions: 8320, Usage: 8000}
	seedConsumptionRawLedger(t, ctx, pool, f.project.ID, channels, keys, first, 3600, counts)
	for _, projectUsage := range []bool{false, true} {
		input := ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost, DailySnapshot: true}
		project := 0
		if projectUsage {
			project, input.Dimension, input.OmitPerformance = f.project.ID, ConsumptionDimensionAPIKeyGroup, true
		}
		facts, err := f.service.queryGroupsFacts(ctx, project, input, &first, time.Now().UTC())
		require.NoError(t, err)
		result := &ConsumptionResult{Entries: consumptionEntries(facts.rows, input)}
		checkConsumptionRawTotals(t, result, expectedConsumptionRawTotals(channels, groups, projectUsage, counts), !projectUsage, counts)
	}
	t.Log("small_raw_oracle=passed requests=8192 executions=8320 usage=8000 parent_and_model_counters=all default_scopes=both speed_samples=7872")
}
