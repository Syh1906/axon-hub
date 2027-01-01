package ent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"entgo.io/ent/dialect"
)

// ReadWithoutJIT limits PostgreSQL's setting to this request query and its
// pagination clones. Bind by context so returned entities retain their normal
// driver for lazy GraphQL fields after the read transaction ends.
func (q *RequestQuery) ReadWithoutJIT(ctx context.Context, read func(context.Context) error) (err error) {
	if q.driver.Dialect() != dialect.Postgres {
		return read(ctx)
	}
	driver, ok := statisticsDriver(q.driver).(*mutationDriver)
	if !ok {
		// A transaction client already owns its connection and settings.
		return read(ctx)
	}
	source := driver.selected(ctx)
	if _, transactional := source.(dialect.Tx); transactional {
		return read(ctx)
	}
	if router, ok := statisticsDriver(source).(interface {
		ReadDriver(context.Context) dialect.Driver
	}); ok {
		source = router.ReadDriver(ctx)
	}
	opener, ok := source.(interface {
		BeginTx(context.Context, *sql.TxOptions) (dialect.Tx, error)
	})
	if !ok {
		return fmt.Errorf("request log driver does not support read-only transactions")
	}
	tx, err := opener.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin request log read: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				err = errors.Join(err, fmt.Errorf("rollback request log read: %w", rollbackErr))
			}
		}
	}()
	if err := tx.Exec(ctx, "SET LOCAL jit = off", []any{}, nil); err != nil {
		return fmt.Errorf("disable JIT for request log read: %w", err)
	}
	readCtx := context.WithValue(ctx, mutationTransactionKey{driver}, &txDriver{tx: tx, drv: source})
	if err := read(readCtx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit request log read: %w", err)
	}
	committed = true
	return nil
}
