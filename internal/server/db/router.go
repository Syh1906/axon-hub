package db

import (
	"context"
	"database/sql"
	"fmt"

	"entgo.io/ent"
	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/looplj/axonhub/internal/contexts"
)

// routerDriver wraps two dialect.Driver instances (master and replica).
// See: https://entgo.io/docs/faq/#how-to-configure-two-or-more-db-to-separate-read-and-write
type routerDriver struct {
	master  dialect.Driver
	replica dialect.Driver
}

func newRouterDriver(master, replica dialect.Driver) *routerDriver {
	return &routerDriver{master: master, replica: replica}
}

func (d *routerDriver) Dialect() string { return d.master.Dialect() }

// PrimaryStats lets maintenance yield to write traffic when a replica is used.
func (d *routerDriver) PrimaryStats() sql.DBStats {
	return d.master.(*entsql.Driver).DB().Stats()
}

func (d *routerDriver) Exec(ctx context.Context, query string, args, v any) error {
	return d.master.Exec(ctx, query, args, v)
}

func (d *routerDriver) Query(ctx context.Context, query string, args, v any) error {
	// Non-Ent queries (raw SQL) or mutations with RETURNING: fall back to master.
	if ent.QueryFromContext(ctx) == nil {
		return d.master.Query(ctx, query, args, v)
	}
	return d.ReadDriver(ctx).Query(ctx, query, args, v)
}

// ReadDriver preserves the normal Ent read route for scoped read-only queries.
func (d *routerDriver) ReadDriver(ctx context.Context) dialect.Driver {
	if contexts.IsPrimaryRead(ctx) {
		return d.master
	}
	return d.replica
}

func (d *routerDriver) Tx(ctx context.Context) (dialect.Tx, error) {
	return d.master.Tx(ctx)
}

// Budget transactions need a current committed snapshot after acquiring their
// account locks. Preserve those options when read replicas are configured.
func (d *routerDriver) BeginTx(ctx context.Context, opts *sql.TxOptions) (dialect.Tx, error) {
	driver, ok := d.master.(interface {
		BeginTx(context.Context, *sql.TxOptions) (dialect.Tx, error)
	})
	if !ok {
		return nil, fmt.Errorf("master driver does not support transaction options")
	}
	return driver.BeginTx(ctx, opts)
}

func (d *routerDriver) Close() error {
	err1 := d.master.Close()
	var err2 error
	if d.replica != nil {
		err2 = d.replica.Close()
	}
	if err1 != nil {
		return err1
	}
	return err2
}

var _ dialect.Driver = (*routerDriver)(nil)
