package conf

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zhenzou/executors"
	"go.uber.org/fx"

	"github.com/looplj/axonhub/internal/server/scheduler"
)

func TestHandoffSchedulerStartup(t *testing.T) {
	t.Setenv("AXONHUB_HANDOFF_SLOT", "")
	exec := executors.NewPoolScheduleExecutor()
	defer func() { require.NoError(t, exec.Shutdown(t.Context())) }()
	var tasks *scheduler.Scheduler
	start := func() *fx.App {
		return fx.New(fx.NopLogger, Module, scheduler.Module,
			fx.Provide(func() executors.ScheduledExecutor { return exec }), fx.Populate(&tasks))
	}
	app := start()
	require.NoError(t, app.Start(t.Context()))
	require.True(t, tasks.OwnsStartupCleanup(t.Context()))
	require.NoError(t, app.Stop(t.Context()))

	t.Setenv("AXONHUB_HANDOFF_SLOT", "green")
	t.Setenv("AXONHUB_DB_DISABLE_AUTO_MIGRATION", "false")
	require.ErrorContains(t, start().Err(), "db.disable_auto_migration")
}

func TestHandoffRequiresPreparedDatabase(t *testing.T) {
	t.Setenv("AXONHUB_HANDOFF_SLOT", "green")
	t.Setenv("AXONHUB_DB_DIALECT", "postgres")
	t.Setenv("AXONHUB_DB_DISABLE_AUTO_MIGRATION", "false")
	_, _, err := NewLoader()
	require.ErrorContains(t, err, "db.disable_auto_migration")
	t.Setenv("AXONHUB_DB_DISABLE_AUTO_MIGRATION", "true")
	for _, name := range []string{"postgres", "pgx", "postgresdb", "pg", "postgresql"} {
		t.Setenv("AXONHUB_DB_DIALECT", name)
		cfg, _, err := NewLoader()
		require.NoError(t, err, name)
		require.EqualValues(t, "green", cfg.HandoffSlot)
	}
	t.Setenv("AXONHUB_DB_DIALECT", "sqlite3")
	_, _, err = NewLoader()
	require.ErrorContains(t, err, "PostgreSQL")
	for _, name := range []string{"false", " ", "blew"} {
		t.Setenv("AXONHUB_HANDOFF_SLOT", name)
		_, _, err = NewLoader()
		require.ErrorContains(t, err, "AXONHUB_HANDOFF_SLOT")
	}
	t.Setenv("AXONHUB_HANDOFF_SLOT", "")
	t.Setenv("AXONHUB_DB_DISABLE_AUTO_MIGRATION", "false")
	cfg, _, err := NewLoader()
	require.NoError(t, err)
	require.NoError(t, cfg.HandoffSlot.CheckOwner())
}
