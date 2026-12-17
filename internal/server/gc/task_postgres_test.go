package gc

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/server/biz"
)

type cleanupPlanDriver struct {
	dialect.Driver
	t *testing.T
}

type cleanupPlanNode struct {
	Relation string            `json:"Relation Name"`
	Rows     float64           `json:"Actual Rows"`
	Filtered float64           `json:"Rows Removed by Filter"`
	Loops    float64           `json:"Actual Loops"`
	Children []cleanupPlanNode `json:"Plans"`
}

func (n cleanupPlanNode) visits() float64 {
	var rows float64
	if n.Relation == request.Table || n.Relation == requestexecution.Table {
		rows = (n.Rows + n.Filtered) * n.Loops
	}
	for _, child := range n.Children {
		rows += child.visits()
	}
	return rows
}

// 在同一事务中检查实际批次发出的查询，避免用耗时阈值判断不同机器上的执行计划。
func (d cleanupPlanDriver) Query(ctx context.Context, query string, args, dest any) error {
	var rows sql.Rows
	if err := d.Driver.Query(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+query, args, &rows); err != nil {
		return err
	}
	defer rows.Close()
	require.True(d.t, rows.Next())
	var raw []byte
	require.NoError(d.t, rows.Scan(&raw))
	require.NoError(d.t, rows.Close())
	var plans []struct {
		Plan cleanupPlanNode
		Time float64 `json:"Execution Time"`
	}
	require.NoError(d.t, json.Unmarshal(raw, &plans))
	visits := plans[0].Plan.visits()
	d.t.Logf("request and execution rows visited %.0f, %.2f ms", visits, plans[0].Time)
	require.Less(d.t, visits, 2000.0, "a bounded batch should not revisit historical rows")
	return d.Driver.Query(ctx, query, args, dest)
}

func TestCleanupDeepPagesPostgres(t *testing.T) {
	dsn := os.Getenv("AXONHUB_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("AXONHUB_TEST_PG_DSN not set")
	}
	ctx := authz.WithTestBypass(context.Background())
	client := newPostgresEntClient(t, dsn)
	defer client.Close()
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer tx.Rollback()
	driver := tx.Client().Driver()
	for _, stmt := range []string{
		"SET LOCAL search_path = pg_temp",
		"CREATE TEMP TABLE requests (id bigint PRIMARY KEY, project_id bigint, created_at timestamptz, status text, trace_id bigint, data_storage_id bigint, request_body jsonb, request_headers jsonb, updated_at timestamptz)",
		"CREATE TEMP TABLE request_executions (LIKE requests INCLUDING ALL, request_id bigint)",
		"CREATE TEMP TABLE traces (id bigint PRIMARY KEY, thread_id bigint, status text)",
		"CREATE TEMP TABLE threads (id bigint PRIMARY KEY, status text)",
		"CREATE TEMP TABLE budget_charges (id bigint, project_id bigint, request_id bigint, status text)",
		"INSERT INTO requests SELECT i, 1, to_timestamp(i), 'completed', NULL, NULL, CASE WHEN i <= 10000 THEN '{}' ELSE '[1]' END::jsonb, NULL, NULL FROM generate_series(1,160000) i",
		"INSERT INTO request_executions SELECT r.*, id FROM requests r",
		"CREATE INDEX ON requests(created_at)",
		"CREATE INDEX ON request_executions(created_at)",
		"CREATE INDEX ON request_executions(request_id, status, created_at)",
		"ANALYZE requests", "ANALYZE request_executions", "ANALYZE budget_charges", "ANALYZE traces", "ANALYZE threads",
	} {
		require.NoError(t, driver.Exec(ctx, stmt, []any{}, nil))
	}
	for _, table := range []string{request.Table, requestexecution.Table} {
		t.Run(table, func(t *testing.T) {
			w := Worker{Ent: ent.NewClient(ent.Driver(cleanupPlanDriver{driver, t}))}
			stage := &CleanupStage{ResourceType: biz.CleanupResourceRequestBodies, Table: table,
				CutoffTime: time.Unix(160001, 0), CursorTime: time.Unix(150000, 0), CursorID: 150000}
			scanned, processed, done, err := w.processBodyBatch(ctx, stage, 25)
			require.NoError(t, err)
			require.False(t, done)
			require.Equal(t, 25, scanned)
			require.Equal(t, 25, processed)
			require.Equal(t, 150025, stage.CursorID)

			stage.ReadSize = 500
			scanned, processed, done, err = w.processBodyBatch(ctx, stage, 25)
			require.NoError(t, err)
			require.False(t, done)
			require.Equal(t, 25, processed)
			require.Equal(t, 25, scanned)
			require.Equal(t, 150050, stage.CursorID)
			require.Zero(t, stage.ReadSize)

			w.Ent = tx.Client()
			empty := &CleanupStage{ResourceType: biz.CleanupResourceRequestBodies, Table: table, CutoffTime: time.Unix(10001, 0)}
			var batches, total int
			for total < 10000 {
				scanned, processed, _, err := w.processBodyBatch(ctx, empty, 25)
				require.NoError(t, err)
				require.Zero(t, processed)
				require.Positive(t, scanned)
				require.LessOrEqual(t, scanned, 500)
				total += scanned
				batches++
			}
			t.Logf("scanned %d empty rows in %d batches", total, batches)
			require.Equal(t, 10000, total)
			require.Less(t, batches, 30)
		})
	}
}

func TestCleanupCheckpointPostgres(t *testing.T) {
	dsn := os.Getenv("AXONHUB_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("AXONHUB_TEST_PG_DSN not set")
	}
	ctx := authz.WithTestBypass(context.Background())
	client := newPostgresEntClient(t, dsn)
	defer client.Close()
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer tx.Rollback()
	c := tx.Client()
	require.NoError(t, c.Driver().Exec(ctx, "CREATE TEMP TABLE systems (id bigserial PRIMARY KEY, key text UNIQUE, value text, deleted_at bigint DEFAULT 0, created_at timestamptz, updated_at timestamptz)", []any{}, nil))
	w := Worker{Ent: c}
	ok, err := w.writeTask(ctx, c, "", &CleanupTask{ID: "task", Owner: "first", Status: TaskRunning})
	require.NoError(t, err)
	require.True(t, ok)
	task, raw, err := readCleanupTask(ctx, c, true)
	require.NoError(t, err)
	require.Equal(t, "first", task.Owner)
	task.Owner = "second"
	ok, err = w.writeTask(ctx, c, raw, task)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = w.writeTask(ctx, c, raw, task)
	require.NoError(t, err)
	require.False(t, ok)
}
