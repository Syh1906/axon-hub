package biz

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/hook"
	"github.com/looplj/axonhub/internal/pkg/xcache"
)

func TestResponsesWebSocketSettingsCommitAndRollback(t *testing.T) {
	service, db := setupTestSystemService(t, xcache.Config{Mode: xcache.ModeMemory})
	defer db.Close()
	base := ent.NewContext(t.Context(), db)
	caller := authz.NewAPIKeyContext(base, 1, 1)
	ctx := authz.WithTestBypass(base)

	got, err := service.ResponsesWebSocketSettings(caller)
	require.NoError(t, err)
	require.Equal(t, ResponsesWebSocketSettings{CacheEnabled: true, IdleMinutes: 30, CacheMiB: 512, PingSeconds: 30}, got)

	revision := service.ResponsesWebSocketRevision()
	tx, err := db.Tx(ctx)
	require.NoError(t, err)
	txCtx := ent.NewTxContext(ent.NewContext(ctx, tx.Client()), tx)
	settings := ResponsesWebSocketSettings{CacheEnabled: false, IdleMinutes: 0, CacheMiB: 128, PingSeconds: 15}
	require.NoError(t, service.UpdateResponsesWebSocketSettings(txCtx, UpdateResponsesWebSocketSettingsInput{
		CacheEnabled: new(false), IdleMinutes: new(0), CacheMiB: new(128), PingSeconds: new(15),
	}))
	got, err = service.ResponsesWebSocketSettings(txCtx)
	require.NoError(t, err)
	require.Equal(t, settings, got)
	require.Equal(t, revision, service.ResponsesWebSocketRevision())
	require.NoError(t, tx.Commit())
	require.Greater(t, service.ResponsesWebSocketRevision(), revision)
	got, err = service.ResponsesWebSocketSettings(caller)
	require.NoError(t, err)
	require.Equal(t, settings, got)

	revision = service.ResponsesWebSocketRevision()
	tx, err = db.Tx(ctx)
	require.NoError(t, err)
	txCtx = ent.NewTxContext(ent.NewContext(ctx, tx.Client()), tx)
	require.NoError(t, service.UpdateResponsesWebSocketSettings(txCtx, UpdateResponsesWebSocketSettingsInput{CacheEnabled: new(true)}))
	require.NoError(t, tx.Rollback())
	require.Equal(t, revision, service.ResponsesWebSocketRevision())
	got, err = service.ResponsesWebSocketSettings(caller)
	require.NoError(t, err)
	require.Equal(t, settings, got)
}

func TestResponsesWebSocketSettingsPrimaryRead(t *testing.T) {
	service, db := setupTestSystemService(t, xcache.Config{Mode: xcache.ModeMemory})
	defer db.Close()
	base := ent.NewContext(t.Context(), db)
	var reads []bool
	db.System.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, q ent.Query) (ent.Value, error) {
			reads = append(reads, contexts.IsPrimaryRead(ctx))
			return next.Query(ctx, q)
		})
	}))

	require.NoError(t, service.UpdateResponsesWebSocketSettings(authz.WithTestBypass(base), UpdateResponsesWebSocketSettingsInput{CacheEnabled: new(false)}))
	require.NotEmpty(t, reads)
	require.NotContains(t, reads, false)
	reads = nil
	got, err := service.ResponsesWebSocketSettings(authz.NewAPIKeyContext(base, 1, 1))
	require.NoError(t, err)
	require.False(t, got.CacheEnabled)
	require.Equal(t, []bool{true}, reads)
}

func TestResponsesWebSocketSettingsIgnoreLateCacheFill(t *testing.T) {
	config := xcache.Config{Mode: xcache.ModeMemory}
	service, db := setupTestSystemService(t, config)
	defer db.Close()
	peer := NewSystemService(SystemServiceParams{Ent: db, CacheConfig: config})
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	require.NoError(t, service.UpdateResponsesWebSocketSettings(ctx, UpdateResponsesWebSocketSettingsInput{IdleMinutes: new(0)}))
	old, err := service.querySystemRow(ctx, SystemKeyResponsesWebSocketSettings)
	require.NoError(t, err)
	require.NoError(t, service.UpdateResponsesWebSocketSettings(ctx, UpdateResponsesWebSocketSettingsInput{CacheEnabled: new(false)}))

	for _, reader := range []*SystemService{service, peer} {
		// A read started before the commit can finish populating a local cache afterward.
		require.NoError(t, reader.Cache.Set(ctx, "system:"+old.Key, *old))
		got, err := reader.ResponsesWebSocketSettings(ctx)
		require.NoError(t, err)
		require.Equal(t, ResponsesWebSocketSettings{CacheEnabled: false, IdleMinutes: 0, CacheMiB: 512, PingSeconds: 30}, got)
	}
}

func TestResponsesWebSocketSettingsConcurrentPatch(t *testing.T) {
	for _, initial := range []bool{false, true} {
		name := "create"
		if initial {
			name = "update"
		}
		t.Run(name, func(t *testing.T) {
			service, db := setupTestSystemService(t, xcache.Config{Mode: xcache.ModeMemory})
			defer db.Close()
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			want := DefaultResponsesWebSocketSettings()
			if initial {
				require.NoError(t, service.UpdateResponsesWebSocketSettings(ctx, UpdateResponsesWebSocketSettingsInput{CacheMiB: new(256)}))
				want.CacheMiB = 256
			}

			// A nested patch in the same transaction must survive the outer row claim.
			interleaved := false
			db.System.Use(func(next ent.Mutator) ent.Mutator {
				return hook.SystemFunc(func(ctx context.Context, m *ent.SystemMutation) (ent.Value, error) {
					if !interleaved {
						interleaved = true
						if err := service.UpdateResponsesWebSocketSettings(ctx, UpdateResponsesWebSocketSettingsInput{CacheEnabled: new(false)}); err != nil {
							return nil, err
						}
					}
					return next.Mutate(ctx, m)
				})
			})
			require.NoError(t, service.UpdateResponsesWebSocketSettings(ctx, UpdateResponsesWebSocketSettingsInput{PingSeconds: new(60)}))
			got, err := service.ResponsesWebSocketSettings(ctx)
			require.NoError(t, err)
			want.CacheEnabled = false
			want.PingSeconds = 60
			require.Equal(t, want, got)
		})
	}
}

func TestResponsesWebSocketSettingsRejectUnsupportedValues(t *testing.T) {
	service, db := setupTestSystemService(t, xcache.Config{Mode: xcache.ModeMemory})
	defer db.Close()
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	settings := ResponsesWebSocketSettings{CacheEnabled: true, IdleMinutes: 120, CacheMiB: 2048, PingSeconds: 120}
	require.NoError(t, service.UpdateResponsesWebSocketSettings(ctx, UpdateResponsesWebSocketSettingsInput{
		IdleMinutes: new(120), CacheMiB: new(2048), PingSeconds: new(120),
	}))
	revision := service.ResponsesWebSocketRevision()
	for field, invalid := range map[string]UpdateResponsesWebSocketSettingsInput{
		"at least one": {},
		"idleMinutes":  {IdleMinutes: new(10)},
		"cacheMiB":     {CacheMiB: new(768)},
		"pingSeconds":  {PingSeconds: new(0), CacheEnabled: new(false)},
	} {
		require.ErrorContains(t, service.UpdateResponsesWebSocketSettings(ctx, invalid), field)
	}
	require.Equal(t, revision, service.ResponsesWebSocketRevision())
	got, err := service.ResponsesWebSocketSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, settings, got)
}
