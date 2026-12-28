package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/system"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/scopes"
)

const SystemKeyResponsesWebSocketSettings = "responses_websocket_settings"

type ResponsesWebSocketSettings struct {
	CacheEnabled bool `json:"cacheEnabled"`
	IdleMinutes  int  `json:"idleMinutes"`
	CacheMiB     int  `json:"cacheMiB"`
	PingSeconds  int  `json:"pingSeconds"`
}

type UpdateResponsesWebSocketSettingsInput struct {
	CacheEnabled *bool `json:"cacheEnabled"`
	IdleMinutes  *int  `json:"idleMinutes"`
	CacheMiB     *int  `json:"cacheMiB"`
	PingSeconds  *int  `json:"pingSeconds"`
}

// RequireResponsesWebSocketScope excludes project ownership and project grants from settings access.
func RequireResponsesWebSocketScope(ctx context.Context, scope scopes.ScopeSlug) error {
	principal, _ := authz.GetPrincipal(ctx)
	switch principal.Type {
	case authz.PrincipalTypeUser, authz.PrincipalTypePlugin:
		if !scopes.UserHasScope(ctx, scope) {
			return fmt.Errorf("Responses WebSocket settings require system-level %s permission", scope)
		}
		return nil
	default:
		return authz.RequireScope(ctx, scope)
	}
}

func DefaultResponsesWebSocketSettings() ResponsesWebSocketSettings {
	return ResponsesWebSocketSettings{CacheEnabled: true, IdleMinutes: 30, CacheMiB: 512, PingSeconds: 30}
}

func (settings ResponsesWebSocketSettings) validate() error {
	if !slices.Contains([]int{0, 5, 15, 30, 60, 120}, settings.IdleMinutes) {
		return xerrors.ValidationError("Responses WebSocket idleMinutes must be 0, 5, 15, 30, 60 or 120")
	}
	if !slices.Contains([]int{128, 256, 512, 1024, 2048, 4096}, settings.CacheMiB) {
		return xerrors.ValidationError("Responses WebSocket cacheMiB must be 128, 256, 512, 1024, 2048 or 4096")
	}
	if !slices.Contains([]int{15, 30, 60, 120, 150}, settings.PingSeconds) {
		return xerrors.ValidationError("Responses WebSocket pingSeconds must be 15, 30, 60, 120 or 150")
	}
	return nil
}

// ResponsesWebSocketRevision tracks local cache invalidations after commit, including restores.
func (s *SystemService) ResponsesWebSocketRevision() uint64 {
	return s.responsesWebSocketRevision.Load()
}

func (s *SystemService) responsesWebSocketRow(ctx context.Context, forUpdate bool) (*ent.System, error) {
	client := s.entFromContext(ctx)
	return authz.RunAsHost(ctx, client, "system-settings-read", func(hostCtx context.Context) (*ent.System, error) {
		query := client.System.Query().Where(system.KeyEQ(SystemKeyResponsesWebSocketSettings))
		if forUpdate && client.Driver().Dialect() != dialect.SQLite {
			// A previous read in the outer mutation may have established an older MySQL snapshot.
			query.Unique(false).Modify(func(q *sql.Selector) { q.ForUpdate() })
		}
		return query.Only(contexts.WithPrimaryRead(hostCtx))
	})
}

func (s *SystemService) ResponsesWebSocketSettings(ctx context.Context) (ResponsesWebSocketSettings, error) {
	row, err := s.responsesWebSocketRow(ctx, false)
	if ent.IsNotFound(err) {
		return DefaultResponsesWebSocketSettings(), nil
	}
	if err != nil {
		return ResponsesWebSocketSettings{}, fmt.Errorf("read Responses WebSocket settings: %w", err)
	}
	return ParseResponsesWebSocketSettings(row.Value)
}

func ParseResponsesWebSocketSettings(value string) (ResponsesWebSocketSettings, error) {
	// Both false and zero are explicit choices, not defaults for omitted backup fields.
	var stored UpdateResponsesWebSocketSettingsInput
	if err := json.Unmarshal([]byte(value), &stored); err != nil {
		return ResponsesWebSocketSettings{}, fmt.Errorf("decode Responses WebSocket settings: %w", err)
	}
	if stored.CacheEnabled == nil || stored.IdleMinutes == nil || stored.CacheMiB == nil || stored.PingSeconds == nil {
		return ResponsesWebSocketSettings{}, xerrors.ValidationError("Responses WebSocket cacheEnabled, idleMinutes, cacheMiB and pingSeconds are required")
	}
	settings := stored.apply(ResponsesWebSocketSettings{})
	if err := settings.validate(); err != nil {
		return ResponsesWebSocketSettings{}, err
	}
	return settings, nil
}

func (input UpdateResponsesWebSocketSettingsInput) apply(settings ResponsesWebSocketSettings) ResponsesWebSocketSettings {
	if input.CacheEnabled != nil {
		settings.CacheEnabled = *input.CacheEnabled
	}
	if input.IdleMinutes != nil {
		settings.IdleMinutes = *input.IdleMinutes
	}
	if input.CacheMiB != nil {
		settings.CacheMiB = *input.CacheMiB
	}
	if input.PingSeconds != nil {
		settings.PingSeconds = *input.PingSeconds
	}
	return settings
}

func (s *SystemService) UpdateResponsesWebSocketSettings(ctx context.Context, input UpdateResponsesWebSocketSettingsInput) error {
	if input == (UpdateResponsesWebSocketSettingsInput{}) {
		return xerrors.ValidationError("provide at least one Responses WebSocket setting")
	}

	initial := input.apply(DefaultResponsesWebSocketSettings())
	if err := initial.validate(); err != nil {
		return err
	}
	value, err := json.Marshal(initial)
	if err != nil {
		return fmt.Errorf("encode Responses WebSocket settings: %w", err)
	}

	return s.RunInTransaction(ctx, func(ctx context.Context) error {
		client := s.entFromContext(ctx)
		// Claim before reading: SQLite cannot upgrade a stale snapshot to a writer,
		// and a duplicate-key error would abort the enclosing PostgreSQL transaction.
		if err := client.System.Create().
			SetKey(SystemKeyResponsesWebSocketSettings).
			SetValue(string(value)).
			OnConflict(sql.ConflictColumns(system.FieldKey), sql.ResolveWithIgnore()).
			Exec(ctx); err != nil {
			return fmt.Errorf("claim Responses WebSocket settings: %w", err)
		}

		row, err := s.responsesWebSocketRow(ctx, true)
		if err != nil {
			return fmt.Errorf("read Responses WebSocket settings for update: %w", err)
		}
		current, err := ParseResponsesWebSocketSettings(row.Value)
		if err != nil {
			return err
		}
		if updated := input.apply(current); updated != current {
			encoded, err := json.Marshal(updated)
			if err != nil {
				return fmt.Errorf("encode Responses WebSocket settings: %w", err)
			}
			if err := client.System.Update().Where(system.IDEQ(row.ID)).SetValue(string(encoded)).Exec(ctx); err != nil {
				return fmt.Errorf("save Responses WebSocket settings: %w", err)
			}
		}
		s.invalidateSystemValueCache(ctx, SystemKeyResponsesWebSocketSettings)
		return nil
	})
}
