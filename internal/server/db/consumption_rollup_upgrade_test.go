package db

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql/schema"
	"entgo.io/ent/schema/field"
	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	stdsql "database/sql"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/migrate"
)

func TestConsumptionRollupUpgrade(t *testing.T) {
	for _, dbDialect := range []string{dialect.SQLite, dialect.Postgres, dialect.MySQL} {
		t.Run(dbDialect, func(t *testing.T) {
			raw := newConsumptionRollupUpgradeDatabase(t, dbDialect)
			client := ent.NewClient(ent.Driver(entsql.OpenDB(dbDialect, raw)))
			ctx := authz.WithTestBypass(t.Context())
			if dbDialect == dialect.MySQL {
				// Preserve the wall-clock values the existing application reads in
				// its configured session timezone, not a newly forced UTC session.
				_, err := raw.ExecContext(ctx, "SET time_zone = '+08:00'")
				require.NoError(t, err)
			}
			tables, err := schema.CopyTables(migrate.Tables)
			require.NoError(t, err)
			tables = slices.DeleteFunc(tables, func(table *schema.Table) bool {
				return table.Name != "statistics_revisions" && table.Name != "consumption_snapshots" && !strings.HasPrefix(table.Name, "consumption_rollup")
			})
			legacy, err := schema.CopyTables(tables)
			require.NoError(t, err)
			legacy = slices.DeleteFunc(legacy, func(table *schema.Table) bool { return strings.HasPrefix(table.Name, "consumption_rollup") })
			for _, table := range legacy {
				if table.Name == "statistics_revisions" {
					table.Columns = slices.DeleteFunc(table.Columns, func(column *schema.Column) bool { return column.Name == "metadata_versions" })
				}
				if dbDialect == dialect.MySQL {
					for _, column := range table.Columns {
						if column.Type == field.TypeTime {
							column.SchemaType = map[string]string{dialect.MySQL: "timestamp"}
						}
					}
				}
			}
			require.NoError(t, migrate.Create(ctx, client.Schema, legacy, migrate.WithForeignKeys(false)))
			now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
			query := "INSERT INTO statistics_revisions(project_id,occurred_at,version) VALUES(?,?,?)"
			if dbDialect == dialect.Postgres {
				query = "INSERT INTO statistics_revisions(project_id,occurred_at,version) VALUES($1,$2,$3)"
			}
			_, err = raw.ExecContext(ctx, query, 3, now, "old-generation")
			require.NoError(t, err)
			snapshot := client.ConsumptionSnapshot.Create().SetCacheKey("existing-day-v5").SetProjectID(3).
				SetRangeStart(now.Add(-time.Hour)).SetRangeEnd(now).SetGeneratedAt(now).
				SetRequestedAt(now).SetLeaseUntil(now.Add(time.Minute)).SetCheckedAt(now).
				SetSourceVersion("old-source").SetSnapshotVersion("old-ready").SetFingerprint("old-fingerprint").
				SetQuery([]byte(`{"Version":5,"Project":3}`)).SetPayload([]byte(`{"entries":[],"revision":"old-ready"}`)).SaveX(ctx)
			require.NoError(t, migrate.Create(ctx, client.Schema, tables, migrate.WithForeignKeys(false)))
			legacyRevision := client.StatisticsRevision.Query().OnlyX(ctx)
			epoch := time.Unix(0, 0).UTC()
			precise := now.Add(987654 * time.Microsecond)
			metadata := client.StatisticsRevision.Create().SetProjectID(3).SetOccurredAt(epoch).SetVersion("metadata-epoch").SaveX(ctx)
			pending := client.ConsumptionSnapshot.Create().SetCacheKey("unversioned-day").SetProjectID(3).
				SetRangeStart(precise).SetRangeEnd(precise.Add(time.Hour)).SetGeneratedAt(epoch).SetRequestedAt(precise).
				SetQuery([]byte(`{"Version":6}`)).SaveX(ctx)
			hour := client.ConsumptionSnapshot.Create().SetCacheKey("hour-markers").SetProjectID(3).
				SetRangeStart(epoch).SetRangeEnd(epoch.Add(time.Hour)).SetGeneratedAt(precise).
				SetRequestedAt(precise.Add(3 * time.Microsecond)).SetCheckedAt(precise.Add(time.Microsecond)).
				SetLeaseUntil(precise.Add(2 * time.Microsecond)).SaveX(ctx)
			initialScope := client.ConsumptionRollup.Create().SetKey("unpublished").SetProjectID(3).SetDimension("CHANNEL").SetMetric("COST").
				SetOmitPerformance(false).SetTimezone("UTC").SetCurrency("USD").SetLastRequestedAt(precise).SaveX(ctx)
			storedInitial := client.ConsumptionRollup.GetX(ctx, initialScope.ID)
			require.WithinDuration(t, time.Unix(1, 0).UTC(), storedInitial.ResolvedAt, 0)
			require.WithinDuration(t, time.Unix(1, 0).UTC(), storedInitial.NextCheck, 0)
			require.WithinDuration(t, time.Unix(1, 0).UTC(), storedInitial.LeaseUntil, 0)
			client.ConsumptionRollup.UpdateOneID(initialScope.ID).SetResolvedAt(epoch).SetNextCheck(epoch).SetLeaseUntil(epoch).ExecX(ctx)
			var scopes []*ent.ConsumptionRollup
			var days []*ent.ConsumptionRollupDay
			var rows []*ent.ConsumptionRollupRow
			for _, version := range []string{"old-formula", "current-formula"} {
				scope := client.ConsumptionRollup.Create().SetKey(version).SetProjectID(3).SetDimension("MODEL").SetMetric("COST").
					SetOmitPerformance(false).SetTimezone("UTC").SetCurrency("USD").SetRevision(version + "-stable").
					SetResolvedAt(precise).SetReadyDays(1).SetTotalDays(1).SetNextCheck(precise.Add(time.Minute)).SetLastRequestedAt(precise).
					SetLeaseUntil(precise.Add(time.Minute)).SetLeaseToken("published-lease").SaveX(ctx)
				day := client.ConsumptionRollupDay.Create().SetRollupID(scope.ID).SetStart(precise).SetRevision(version + "-day").
					SetPayload([]byte(`{"revision":"` + version + `","modelEntries":[]}`)).SaveX(ctx)
				row := client.ConsumptionRollupRow.Create().SetRollupID(scope.ID).SetEntityKey(strings.Repeat("a", 64)).SetEntityID(7).
					SetName("retained-model").SetSearchTerms([]string{"retained-model", "owner@example.test"}).SetGroupRef(9).SetSortCost(0).
					SetRankPosition(0).SetSummary([]byte(`{"model":"retained-model"}`)).SetPayload([]byte(`{"model":"retained-model","metrics":{}}`)).
					SetAccumulator([]byte(`{"Version":1,"source":"` + version + `"}`)).SaveX(ctx)
				scopes, days, rows = append(scopes, scope), append(days, day), append(rows, row)
			}
			sampleOnly := client.ConsumptionRollupRow.Create().SetRollupID(scopes[0].ID).SetEntityKey(strings.Repeat("b", 64)).
				SetRankPosition(-1).SetPayload([]byte("null")).SetAccumulator([]byte(`{"Version":1,"samples":true}`)).SaveX(ctx)
			if dbDialect == dialect.MySQL {
				_, err := raw.ExecContext(ctx, "SET time_zone = '-05:00'")
				require.NoError(t, err)
			}
			for range 3 {
				require.NoError(t, migrate.Create(ctx, client.Schema, tables, migrate.WithForeignKeys(false)))
				stats := client.StatisticsRevision.GetX(ctx, legacyRevision.ID)
				require.Equal(t, "old-generation", stats.Version)
				require.Nil(t, stats.MetadataVersions)
				require.WithinDuration(t, now, stats.OccurredAt, 0, "legacy metadata hour retains its application-visible time")
				require.WithinDuration(t, epoch, client.StatisticsRevision.GetX(ctx, metadata.ID).OccurredAt, 0, "epoch metadata marker")
				pendingDay := client.ConsumptionSnapshot.GetX(ctx, pending.ID)
				require.Empty(t, pendingDay.SourceVersion)
				require.Empty(t, pendingDay.SnapshotVersion)
				require.WithinDuration(t, precise, pendingDay.RangeStart, 0)
				require.WithinDuration(t, precise.Add(time.Hour), pendingDay.RangeEnd, 0)
				require.WithinDuration(t, epoch, pendingDay.GeneratedAt, 0)
				require.WithinDuration(t, epoch, pendingDay.LeaseUntil, 0)
				require.WithinDuration(t, epoch, pendingDay.CheckedAt, 0)
				require.WithinDuration(t, precise, pendingDay.RequestedAt, 0)
				storedHour := client.ConsumptionSnapshot.GetX(ctx, hour.ID)
				require.WithinDuration(t, epoch, storedHour.RangeStart, 0)
				require.WithinDuration(t, epoch.Add(time.Hour), storedHour.RangeEnd, 0)
				require.WithinDuration(t, precise, storedHour.GeneratedAt, 0)
				require.WithinDuration(t, precise.Add(time.Microsecond), storedHour.CheckedAt, 0)
				require.WithinDuration(t, precise.Add(2*time.Microsecond), storedHour.LeaseUntil, 0)
				require.WithinDuration(t, precise.Add(3*time.Microsecond), storedHour.RequestedAt, 0)
				storedPendingScope := client.ConsumptionRollup.GetX(ctx, initialScope.ID)
				require.WithinDuration(t, epoch, storedPendingScope.ResolvedAt, 0)
				require.WithinDuration(t, epoch, storedPendingScope.NextCheck, 0)
				require.WithinDuration(t, epoch, storedPendingScope.LeaseUntil, 0)
				require.WithinDuration(t, precise, storedPendingScope.LastRequestedAt, 0)
				retainedSnapshot := client.ConsumptionSnapshot.GetX(ctx, snapshot.ID)
				require.Equal(t, snapshot.CacheKey, retainedSnapshot.CacheKey)
				require.Equal(t, snapshot.SourceVersion, retainedSnapshot.SourceVersion)
				require.Equal(t, snapshot.SnapshotVersion, retainedSnapshot.SnapshotVersion)
				require.Equal(t, snapshot.Fingerprint, retainedSnapshot.Fingerprint)
				require.Equal(t, snapshot.Query, retainedSnapshot.Query)
				require.Equal(t, snapshot.Payload, retainedSnapshot.Payload)
				require.WithinDuration(t, snapshot.RangeStart, retainedSnapshot.RangeStart, 0)
				require.WithinDuration(t, snapshot.RangeEnd, retainedSnapshot.RangeEnd, 0)
				require.WithinDuration(t, snapshot.GeneratedAt, retainedSnapshot.GeneratedAt, 0)
				require.WithinDuration(t, snapshot.RequestedAt, retainedSnapshot.RequestedAt, 0)
				require.WithinDuration(t, snapshot.LeaseUntil, retainedSnapshot.LeaseUntil, 0)
				require.WithinDuration(t, snapshot.CheckedAt, retainedSnapshot.CheckedAt, 0)
				require.Equal(t, 3, client.ConsumptionRollup.Query().CountX(ctx))
				require.Equal(t, 2, client.ConsumptionRollupDay.Query().CountX(ctx))
				require.Equal(t, 3, client.ConsumptionRollupRow.Query().CountX(ctx))
				for i, scope := range scopes {
					retainedScope := client.ConsumptionRollup.GetX(ctx, scope.ID)
					require.Equal(t, scope.Key, retainedScope.Key)
					require.Equal(t, scope.Revision, retainedScope.Revision)
					require.Equal(t, 1, retainedScope.ReadyDays)
					require.Equal(t, 1, retainedScope.TotalDays)
					require.Equal(t, "published-lease", retainedScope.LeaseToken)
					require.True(t, scope.ResolvedAt.Equal(retainedScope.ResolvedAt))
					require.True(t, scope.LeaseUntil.Equal(retainedScope.LeaseUntil))
					require.WithinDuration(t, scope.NextCheck, retainedScope.NextCheck, 0)
					require.WithinDuration(t, scope.LastRequestedAt, retainedScope.LastRequestedAt, 0)
					retainedDay := client.ConsumptionRollupDay.GetX(ctx, days[i].ID)
					require.Equal(t, days[i].RollupID, retainedDay.RollupID)
					require.Equal(t, days[i].Revision, retainedDay.Revision)
					require.True(t, days[i].Start.Equal(retainedDay.Start))
					require.Equal(t, days[i].Payload, retainedDay.Payload)
					retainedRow := client.ConsumptionRollupRow.GetX(ctx, rows[i].ID)
					require.Equal(t, rows[i].RollupID, retainedRow.RollupID)
					require.Equal(t, rows[i].EntityKey, retainedRow.EntityKey)
					require.Equal(t, rows[i].EntityID, retainedRow.EntityID)
					require.Equal(t, rows[i].Name, retainedRow.Name)
					require.Equal(t, rows[i].SearchTerms, retainedRow.SearchTerms)
					require.Equal(t, rows[i].GroupRef, retainedRow.GroupRef)
					require.Equal(t, rows[i].SortCost, retainedRow.SortCost)
					require.Equal(t, rows[i].RankPosition, retainedRow.RankPosition)
					require.Equal(t, rows[i].Summary, retainedRow.Summary)
					require.Equal(t, rows[i].Payload, retainedRow.Payload)
					require.Equal(t, rows[i].Accumulator, retainedRow.Accumulator)
				}
				retainedSample := client.ConsumptionRollupRow.GetX(ctx, sampleOnly.ID)
				require.Equal(t, -1, retainedSample.RankPosition)
				require.Nil(t, retainedSample.SortCost)
				require.Nil(t, retainedSample.Summary)
				require.Nil(t, retainedSample.GroupRef)
				require.Equal(t, sampleOnly.Payload, retainedSample.Payload)
				require.Equal(t, sampleOnly.Accumulator, retainedSample.Accumulator)
			}
			_, err = client.ConsumptionRollupDay.Create().SetRollupID(scopes[0].ID).SetStart(precise).SetRevision("duplicate").SetPayload([]byte("{}")).Save(ctx)
			require.True(t, ent.IsConstraintError(err), "a published date must not be applied twice to the same scope")
			_, err = client.ConsumptionRollupRow.Create().SetRollupID(scopes[0].ID).SetEntityKey(rows[0].EntityKey).SetRankPosition(1).
				SetPayload([]byte("{}")).SetAccumulator([]byte("{}")).Save(ctx)
			require.True(t, ent.IsConstraintError(err), "one stable entity must have one cumulative row per scope")
		})
	}
}

func newConsumptionRollupUpgradeDatabase(t *testing.T, dbDialect string) *stdsql.DB {
	t.Helper()
	if dbDialect == dialect.SQLite {
		_, raw, err := openDB("sqlite3", "file:rollup_upgrade_"+uuid.NewString()+"?mode=memory&cache=shared", 1, 1, 0, 0)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, raw.Close()) })
		return raw
	}
	envVar := "AXONHUB_TEST_PG_DSN"
	if dbDialect == dialect.MySQL {
		envVar = "AXONHUB_TEST_MYSQL_DSN"
	}
	dsn := os.Getenv(envVar)
	if dsn == "" {
		t.Skip(envVar + " not set")
	}
	name := "rollup_upgrade_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	var admin, raw *stdsql.DB
	var drop string
	if dbDialect == dialect.Postgres {
		config, err := pgx.ParseConfig(dsn)
		require.NoError(t, err)
		admin = stdlib.OpenDB(*config.Copy())
		t.Cleanup(func() { require.NoError(t, admin.Close()) })
		_, err = admin.ExecContext(t.Context(), fmt.Sprintf("CREATE SCHEMA %q", name))
		require.NoError(t, err)
		drop = fmt.Sprintf("DROP SCHEMA %q CASCADE", name)
		config.RuntimeParams["search_path"] = name
		raw = stdlib.OpenDB(*config)
	} else {
		config, err := mysql.ParseDSN(dsn)
		require.NoError(t, err)
		admin, err = stdsql.Open("mysql", config.FormatDSN())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, admin.Close()) })
		_, err = admin.ExecContext(t.Context(), "CREATE DATABASE `"+name+"` CHARACTER SET utf8mb4")
		require.NoError(t, err)
		drop = "DROP DATABASE `" + name + "`"
		config.DBName, config.ParseTime = name, true
		raw, err = stdsql.Open("mysql", config.FormatDSN())
		require.NoError(t, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := admin.ExecContext(ctx, drop)
		require.NoError(t, err)
	})
	raw.SetMaxOpenConns(1)
	raw.SetMaxIdleConns(1)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	return raw
}
