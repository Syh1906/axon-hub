package sqlite

import (
	"database/sql"
	"database/sql/driver"
	"fmt"

	"github.com/shopspring/decimal"
	"modernc.org/sqlite"
)

// https://github.com/ent/ent/discussions/1667
type sqliteDriver struct {
	*sqlite.Driver
}

func (d sqliteDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.Driver.Open(name)
	if err != nil {
		return conn, err
	}

	//nolint:forcetypeassert
	c := conn.(interface {
		Exec(stmt string, args []driver.Value) (driver.Result, error)
	})
	if _, err := c.Exec("PRAGMA foreign_keys = on;", nil); err != nil {
		if err := conn.Close(); err != nil {
			return nil, fmt.Errorf("failed to close connection: %w", err)
		}

		return nil, fmt.Errorf("failed to enable foreign keys: %w", err)
	}

	return conn, nil
}

func init() {
	d := &sqlite.Driver{}
	d.MustRegisterFunction("axon_decimal_sum", &sqlite.FunctionImpl{
		NArgs: 1,
		MakeAggregate: func(sqlite.FunctionContext) (sqlite.AggregateFunction, error) {
			return &decimalSum{}, nil
		},
	})
	sql.Register("sqlite3", sqliteDriver{Driver: d})
}

// SQLite 的 SUM 对 REAL 做浮点累加。返回十进制文本，外层汇总仍能读到未舍入的金额。
type decimalSum struct {
	total decimal.Decimal
}

func (s *decimalSum) Step(_ *sqlite.FunctionContext, args []driver.Value) error {
	if args[0] == nil {
		return nil
	}
	var amount decimal.Decimal
	if err := amount.Scan(args[0]); err != nil {
		return err
	}
	s.total = s.total.Add(amount)
	return nil
}

func (s *decimalSum) WindowValue(*sqlite.FunctionContext) (driver.Value, error) {
	return s.total.String(), nil
}

func (*decimalSum) WindowInverse(*sqlite.FunctionContext, []driver.Value) error {
	return fmt.Errorf("axon_decimal_sum does not support sliding windows")
}

func (*decimalSum) Final(*sqlite.FunctionContext) {}
