package gql

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
)

// Exercise the real resolvers with PostgreSQL SQL generation. Use the fixture
// only for returning rows, so this check also runs without a Postgres service.
type logReadDriver struct {
	dialect.Driver
	events      []string
	fail        string
	rollbackErr error
}

func (*logReadDriver) Dialect() string { return dialect.Postgres }

func (d *logReadDriver) BeginTx(_ context.Context, opts *sql.TxOptions) (dialect.Tx, error) {
	if !opts.ReadOnly {
		return nil, errors.New("expected read-only transaction")
	}
	d.events = append(d.events, "begin")
	return &logReadTx{d: d}, nil
}

func (d *logReadDriver) Query(ctx context.Context, query string, args, rows any) error {
	if strings.Contains(query, "continuation_next") || strings.Contains(query, continuationChainTable) {
		d.events = append(d.events, "unprotected")
	}
	return d.rows(ctx, query, args, rows)
}

func (d *logReadDriver) rows(ctx context.Context, query string, args, rows any) error {
	switch {
	case strings.Contains(query, continuationChainTable) && strings.Contains(query, "GROUP BY"):
		query = "SELECT id, 0 AS count FROM requests"
	case strings.Contains(query, "GROUP BY"):
		query = "SELECT status, count(*) AS count FROM requests GROUP BY status"
	case strings.Contains(query, "COUNT("):
		query = "SELECT COUNT(*) FROM requests"
	default:
		query = "SELECT id FROM requests LIMIT 1"
	}
	return d.Driver.Query(ctx, query, []any{}, rows)
}

type logReadTx struct {
	d *logReadDriver
}

func (tx *logReadTx) Exec(_ context.Context, query string, _, _ any) error {
	tx.d.events = append(tx.d.events, query)
	if tx.d.fail == "setting" {
		return errors.New("setting failed")
	}
	return nil
}

func (tx *logReadTx) Query(ctx context.Context, query string, args, rows any) error {
	tx.d.events = append(tx.d.events, "query")
	if tx.d.fail == "query" {
		return errors.New("query failed")
	}
	return tx.d.rows(ctx, query, args, rows)
}

func (tx *logReadTx) Commit() error {
	tx.d.events = append(tx.d.events, "commit")
	if tx.d.fail == "commit" {
		return errors.New("commit failed")
	}
	return nil
}

func (tx *logReadTx) Rollback() error {
	tx.d.events = append(tx.d.events, "rollback")
	return tx.d.rollbackErr
}

func TestRequestLogPostgresReadScope(t *testing.T) {
	f := newContinuationFixture(t)
	root := f.add(f.at, "completed", "turn")
	driver := &logReadDriver{Driver: f.db.Driver()}
	db := ent.NewClient(ent.Driver(driver))
	r := &queryResolver{&Resolver{client: db}}
	filter := &RequestLogFilterInput{CollapseContinuations: lo.ToPtr(true)}
	const setting = "SET LOCAL jit = off"
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"list and total", func() error {
			_, err := r.RequestLogs(f.ctx, nil, lo.ToPtr(50), nil, nil, nil, nil, filter)
			return err
		}},
		{"offset", func() error {
			paged := *filter
			paged.Offset = lo.ToPtr(1)
			_, err := r.RequestLogs(f.ctx, nil, lo.ToPtr(50), nil, nil, nil, nil, &paged)
			return err
		}},
		{"status counts", func() error {
			_, err := r.RequestLogStatusCounts(f.ctx, nil, filter)
			return err
		}},
		{"continuation counts", func() error {
			_, err := queryRequestContinuationCounts(f.ctx, db, []int{root.ID})
			return err
		}},
		{"history", func() error {
			_, err := r.RequestContinuations(f.ctx, objects.GUID{Type: ent.TypeRequest, ID: root.ID}, lo.ToPtr(1), nil)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver.events = nil
			require.NoError(t, tc.run())
			require.GreaterOrEqual(t, len(driver.events), 4, driver.events)
			require.Equal(t, []string{"begin", setting}, driver.events[:2])
			for _, event := range driver.events[2 : len(driver.events)-1] {
				require.Equal(t, "query", event)
			}
			require.Equal(t, "commit", driver.events[len(driver.events)-1])
		})
	}
	driver.events = nil
	_, err := r.RequestLogStatusCounts(f.ctx, nil, nil)
	require.NoError(t, err)
	require.Empty(t, driver.events)
	for _, step := range []string{"setting", "query", "commit"} {
		driver.events, driver.fail = nil, step
		_, err := r.RequestLogStatusCounts(f.ctx, nil, filter)
		require.ErrorContains(t, err, step+" failed")
		require.NotEmpty(t, driver.events)
		require.Equal(t, "rollback", driver.events[len(driver.events)-1])
		if step != "commit" {
			require.NotContains(t, driver.events, "commit")
		}
	}
	driver.fail = "query"
	driver.rollbackErr = errors.New("rollback failed")
	_, err = r.RequestLogStatusCounts(f.ctx, nil, filter)
	require.ErrorContains(t, err, "query failed")
	require.ErrorIs(t, err, driver.rollbackErr)
}

// Use one real pooled connection. The temporary view exposes only its current
// execution settings and disappears when the test connection closes.
func TestRequestLogPostgresConnectionReuse(t *testing.T) {
	dsn := os.Getenv("AXONHUB_TEST_CONSUMPTION_PG_DSN")
	if dsn == "" {
		t.Skip("requires the PostgreSQL test instance")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.RuntimeParams["jit"] = "on"
	pool := stdlib.OpenDB(*cfg)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	ctx, cancel := context.WithTimeout(authz.WithTestBypass(t.Context()), 10*time.Second)
	defer cancel()
	_, err = pool.ExecContext(ctx, `CREATE TEMP VIEW requests AS SELECT CASE
		WHEN current_setting('jit') = 'off' AND current_setting('transaction_read_only') = 'on' THEN 1
		WHEN current_setting('jit') = 'on' THEN 2 ELSE 3 END AS id`)
	require.NoError(t, err)
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, pool)))
	for _, outcome := range []error{nil, context.Canceled} {
		query := db.Request.Query()
		err := query.ReadWithoutJIT(ctx, func(readCtx context.Context) error {
			id, err := query.Clone().OnlyID(readCtx)
			require.NoError(t, err)
			require.Equal(t, 1, id)
			return outcome
		})
		require.ErrorIs(t, err, outcome)
		id, err := db.Request.Query().OnlyID(ctx)
		require.NoError(t, err)
		require.Equal(t, 2, id, "a pooled connection must retain the original setting")
	}
	cancelCtx, stop := context.WithCancel(ctx)
	defer stop()
	err = db.Request.Query().ReadWithoutJIT(cancelCtx, func(readCtx context.Context) error {
		stop()
		return readCtx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	// Cancellation may discard the original connection and its temporary view.
	var setting string
	require.NoError(t, pool.QueryRowContext(ctx, "SELECT current_setting('jit')").Scan(&setting))
	require.Equal(t, "on", setting)
}
