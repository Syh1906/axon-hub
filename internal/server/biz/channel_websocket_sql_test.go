package biz

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"

	_ "github.com/jackc/pgx/v5/stdlib"

	stdsql "database/sql"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestWebSocketEvidenceRealDialectColdReload(t *testing.T) {
	for _, db := range []struct{ dialect, driver, env string }{
		{dialect.SQLite, "sqlite3", ""}, {dialect.MySQL, "mysql", "AXONHUB_TEST_MYSQL_DSN"}, {dialect.Postgres, "pgx", "AXONHUB_TEST_PG_DSN"},
	} {
		t.Run(db.dialect, func(t *testing.T) {
			dsn := "file:" + t.Name() + "?mode=memory&cache=shared"
			if db.env != "" {
				dsn = os.Getenv(db.env)
				if dsn == "" {
					t.Skip(db.env + " is not configured")
				}
			}
			if db.dialect == dialect.MySQL {
				config, err := mysql.ParseDSN(dsn)
				require.NoError(t, err)
				config.ParseTime = true
				dsn = config.FormatDSN()
			}
			pool, err := stdsql.Open(db.driver, dsn)
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			pool.SetMaxIdleConns(1)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			conn, err := pool.Conn(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()); require.NoError(t, pool.Close()) })
			driver := sql.NewDriver(db.dialect, sql.Conn{ExecQuerier: conn})
			client := ent.NewClient(ent.Driver(driver))
			ctx = authz.WithTestBypass(ent.NewContext(ctx, client))
			createdType, selectionType := "DATETIME", "TEXT"
			switch db.dialect {
			case dialect.MySQL:
				createdType, selectionType = "DATETIME(6)", "JSON"
			case dialect.Postgres:
				createdType, selectionType = "TIMESTAMPTZ", "JSONB"
			}
			// A single pinned pool connection keeps the temporary table isolated
			// from real data and from concurrent tests using the same database.
			_, err = conn.ExecContext(ctx, "CREATE TEMPORARY TABLE request_executions (id INTEGER PRIMARY KEY, channel_id INTEGER NOT NULL, model_id VARCHAR(255) NOT NULL, created_at "+createdType+" NOT NULL, updated_at "+createdType+" NOT NULL, selection "+selectionType+")")
			require.NoError(t, err)
			for caseIndex, tc := range []struct {
				name                                                                                                              string
				negative, expired, missingSource, missingStage, missingModel, longRequest, staleNegative, rateLimited, sameMoment bool
				state                                                                                                             string
			}{
				{name: "verified preserved", state: "verified"},
				{name: "current negative barrier", negative: true, state: "unavailable"},
				{name: "same timestamp negative ordered by id", negative: true, sameMoment: true, state: "unavailable"},
				{name: "expired negative blocks older verification", negative: true, expired: true, state: "unknown"},
				{name: "expired positive", expired: true, state: "unknown"},
				{name: "missing source barrier", missingSource: true, state: "unknown"},
				{name: "missing stage barrier", missingStage: true, state: "unknown"},
				{name: "missing model barrier", missingModel: true, state: "unknown"},
				{name: "long completed request", longRequest: true, state: "verified"},
				{name: "rate limit does not replace verified", rateLimited: true, state: "verified"},
				{name: "old expired barrier after long request", longRequest: true, staleNegative: true, negative: true, expired: true, state: "unknown"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					channelID := caseIndex + 1
					at := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
					future, past := at.Add(time.Hour), at.Add(-time.Second)
					if tc.longRequest {
						at = at.Add(-8 * time.Hour)
					}
					positiveExpiry := future
					if tc.expired && !tc.negative {
						positiveExpiry = past
					}
					rows := []ChannelWebSocketEvidence{{State: "verified", Stage: "model", Reason: "verified", Source: "traffic", Model: "actual", CheckedAt: &at, ExpiresAt: &positiveExpiry}}
					if tc.negative {
						expiry := future
						if tc.expired {
							expiry = past
						}
						rows = append(rows, ChannelWebSocketEvidence{State: "unavailable", Stage: "handshake", Reason: "upgrade_rejected", Source: "traffic", Model: "actual", CheckedAt: &at, ExpiresAt: &expiry})
					}
					if tc.missingSource || tc.missingStage || tc.missingModel {
						barrier := ChannelWebSocketEvidence{State: "unknown", Stage: "model", Reason: "auth_error", Source: "traffic", Model: "actual", CheckedAt: &at, ExpiresAt: &future}
						if tc.missingSource {
							barrier.Source = ""
						}
						if tc.missingStage {
							barrier.Stage = ""
						}
						if tc.missingModel {
							barrier.Model = ""
						}
						rows = append(rows, barrier)
					}
					if tc.rateLimited {
						rows = append(rows, ChannelWebSocketEvidence{State: "unknown", Stage: "handshake", Reason: "rate_limited", Source: "traffic", Model: "actual", CheckedAt: &at, ExpiresAt: &future, StatusCode: 429})
					}
					rows = append(rows, ChannelWebSocketEvidence{State: "unknown", Stage: "stream", Reason: "connection_closed", Source: "traffic", Model: "actual", CheckedAt: &at, ExpiresAt: &future})
					for i, evidence := range rows {
						selection, err := json.Marshal(objects.RequestExecutionSelection{WebSocketProfile: "profile", WebSocketEndpoint: "endpoint", WebSocketIdentity: "identity", WebSocketEvidence: &evidence})
						require.NoError(t, err)
						if tc.missingModel && i == 1 {
							var raw map[string]any
							require.NoError(t, json.Unmarshal(selection, &raw))
							delete(raw["ws_evidence"].(map[string]any), "model")
							selection, err = json.Marshal(raw)
							require.NoError(t, err)
						}
						updated := time.Now().UTC().Truncate(time.Microsecond)
						if tc.staleNegative && i == 1 {
							updated = at.Add(time.Second)
						}
						alias := "other-alias"
						if i == 0 || i == len(rows)-1 {
							alias = "alias"
						}
						created := at.Add(time.Duration(i) * time.Second)
						if tc.sameMoment {
							created = at
						}
						query, args := sql.Dialect(db.dialect).Insert("request_executions").Columns("id", "channel_id", "model_id", "created_at", "updated_at", "selection").Values(10*caseIndex+i+1, channelID, alias, created, updated, string(selection)).Query()
						_, err = conn.ExecContext(ctx, query, args...)
						require.NoError(t, err)
					}
					ch := &Channel{Channel: &ent.Channel{ID: channelID}, wsProfile: "profile"}
					service := new(ChannelService)
					evidence, err := service.LoadWebSocketEvidence(ctx, ch, "alias")
					require.NoError(t, err)
					require.Equal(t, tc.state, evidence.State)
					if tc.state == "unavailable" {
						require.Equal(t, "upgrade_rejected", evidence.Reason)
					}
					if tc.rateLimited {
						limited, err := service.LoadWebSocketProbeRateLimit(ctx, ch, "actual")
						require.NoError(t, err)
						require.NotNil(t, limited)
						require.Equal(t, "rate_limited", limited.Reason)
					}
					key := WebSocketScope{ChannelID: channelID, Profile: "profile", Model: "actual", EndpointRef: "endpoint", CredentialRef: "identity"}
					if tc.state == "verified" {
						require.True(t, service.wsEvidence.entries[key].decisiveAt.Equal(at), "cold reads retain the decisive row's own creation time")
						service.RecordWebSocketObservation(key, "alias", "", "", "traffic", at.Add(500*time.Millisecond), 100, httpclient.WebSocketObservation{Stage: "handshake", Reason: "upgrade_rejected"})
						require.Equal(t, "unavailable", service.LatestWebSocketEvidence(ch, "alias").State, "a late conclusion newer than the decisive row is not blocked by the transient row")
					} else if tc.negative {
						decisiveTime := at.Add(time.Second)
						if tc.sameMoment {
							decisiveTime = at
							warm := new(ChannelService)
							warm.RecordWebSocketObservation(key, "alias", "", "", "traffic", at, 10*caseIndex+2, httpclient.WebSocketObservation{Stage: "handshake", Reason: "upgrade_rejected"})
							warm.RecordWebSocketObservation(key, "alias", "", "", "traffic", at, 10*caseIndex+1, httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
							require.Equal(t, evidence.State, warm.LatestWebSocketEvidence(ch, "alias").State)
						}
						require.True(t, service.wsEvidence.entries[key].decisiveAt.Equal(decisiveTime))
						service.RecordWebSocketObservation(key, "alias", "", "", "traffic", at.Add(1500*time.Millisecond), 101, httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
						require.Equal(t, "verified", service.LatestWebSocketEvidence(ch, "alias").State, "late success newer than the negative conclusion supersedes it without inheriting the newer transient timestamp")
					}
				})
			}
			t.Run("probe ignores GC updates and incomplete evidence", func(t *testing.T) {
				const channelID = 100
				now := time.Now().UTC().Truncate(time.Microsecond)
				checked, expires := now.Add(-time.Minute), now.Add(time.Minute)
				valid := ChannelWebSocketEvidence{State: "unknown", Stage: "handshake", Reason: "rate_limited", Source: "traffic", Model: "actual", CheckedAt: &checked, ExpiresAt: &expires, StatusCode: 429}
				insert := func(id int, ev ChannelWebSocketEvidence, endpoint, identity string, updated time.Time) {
					selection, err := json.Marshal(objects.RequestExecutionSelection{WebSocketProfile: "profile", WebSocketEndpoint: endpoint, WebSocketIdentity: identity, WebSocketEvidence: &ev})
					require.NoError(t, err)
					query, args := sql.Dialect(db.dialect).Insert("request_executions").Columns("id", "channel_id", "model_id", "created_at", "updated_at", "selection").Values(id, channelID, "alias", now.Add(-time.Hour), updated, string(selection)).Query()
					_, err = conn.ExecContext(ctx, query, args...)
					require.NoError(t, err)
				}
				insert(1000, valid, "endpoint", "identity", now.Add(-time.Minute))
				for i := range 40 {
					invalid := valid
					switch i % 8 {
					case 0:
						invalid.CheckedAt = nil
					case 1:
						invalid.Source = ""
					case 2:
						invalid.Stage = ""
					case 3:
						invalid.Model = ""
					case 4:
						invalid.ExpiresAt = nil
					case 5:
						old, expired := now.Add(-3*time.Hour), now.Add(-time.Hour)
						invalid.CheckedAt, invalid.ExpiresAt = &old, &expired
					case 6:
						insert(1001+i, invalid, "", "identity", now)
						continue
					case 7:
						insert(1001+i, invalid, "endpoint", "", now)
						continue
					}
					insert(1001+i, invalid, "endpoint", "identity", now)
				}
				oldChecked, expired := now.Add(-3*time.Hour), now.Add(-time.Hour)
				for i := range 40 {
					old := valid
					old.CheckedAt, old.ExpiresAt = &oldChecked, &expired
					insert(1100+i, old, "endpoint", "identity", now)
				}
				oldActive := valid
				oldActive.CheckedAt = &oldChecked
				insert(1200, oldActive, "endpoint", "identity", now)
				ch := &Channel{Channel: &ent.Channel{ID: channelID}, wsProfile: "profile"}
				service := new(ChannelService)
				limited, err := service.LoadWebSocketProbeRateLimit(ctx, ch, "alias")
				require.NoError(t, err)
				require.NotNil(t, limited)
				require.True(t, limited.CheckedAt.Equal(checked), "GC update time cannot promote an older or incomplete refusal")

				// A later, shorter refusal has expired, but the earlier
				// Retry-After still applies to this credential.
				key := WebSocketScope{ChannelID: channelID, Profile: "profile", Model: "actual", EndpointRef: "endpoint", CredentialRef: "identity"}
				short := valid
				shortStart, shortEnd := checked.Add(10*time.Second), checked.Add(40*time.Second)
				short.CheckedAt, short.ExpiresAt = &shortStart, &shortEnd
				insert(1201, short, "endpoint", "identity", shortStart)
				sample := service.wsEvidence.entries[key]
				sample.mergeRateLimit(short, 1201, shortStart)
				require.True(t, sample.rateLimited.CheckedAt.Equal(shortStart))
				service.wsEvidence.put(key, sample)
				limited, err = service.LoadWebSocketProbeRateLimit(ctx, ch, "actual")
				require.NoError(t, err)
				require.NotNil(t, limited)
				require.True(t, limited.CheckedAt.Equal(checked))

				concurrent := new(ChannelService)
				hook := &webSocketProbeReadHook{Driver: driver}
				hook.before = func() {
					concurrent.RecordWebSocketObservation(key, "alias", "", "", "traffic", now, 2000, httpclient.WebSocketObservation{Stage: "handshake", Reason: "rate_limited", Status: 429, RetryAfter: 2 * time.Minute})
				}
				reader := ent.NewClient(ent.Driver(hook))
				limited, err = concurrent.LoadWebSocketProbeRateLimit(ent.NewContext(ctx, reader), ch, "alias")
				require.NoError(t, err)
				require.NotNil(t, limited)
				require.True(t, limited.CheckedAt.After(checked), "database backfill must preserve a newer concurrent observation")
			})
		})
	}
}

type webSocketProbeReadHook struct {
	dialect.Driver

	before func()
}

func (d *webSocketProbeReadHook) Query(ctx context.Context, query string, args, result any) error {
	if before := d.before; before != nil {
		d.before = nil
		before()
	}
	return d.Driver.Query(ctx, query, args, result)
}
