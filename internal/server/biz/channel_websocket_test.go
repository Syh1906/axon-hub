package biz

import (
	"context"
	"fmt"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestWebSocketEvidenceScopeExpiryAndLateResult(t *testing.T) {
	s := new(ChannelService)
	key := WebSocketScope{9, "config", "model", "endpoint", "account"}
	at := time.Now()
	s.RecordWebSocketObservation(key, "alias", "https://example.invalid/v1/responses?secret=hidden", "safe", "traffic", at, 1, httpclient.WebSocketObservation{Stage: "model", Reason: "verified", Handshake: 900 * time.Millisecond})
	for _, other := range []WebSocketScope{{9, "changed", "model", "endpoint", "account"}, {9, "config", "other", "endpoint", "account"}, {9, "config", "model", "other", "account"}, {9, "config", "model", "endpoint", "other"}} {
		reason, budget := s.WebSocketDecision(other, false)
		require.Equal(t, "websocket_unverified", reason)
		require.Equal(t, 8*time.Second, budget)
	}
	s.RecordWebSocketObservation(key, "alias", "", "", "traffic", at.Add(-time.Second), 2, httpclient.WebSocketObservation{Stage: "handshake", Reason: "upgrade_rejected"})
	reason, budget := s.WebSocketDecision(key, false)
	require.Empty(t, reason)
	require.Equal(t, 8*time.Second, budget)
	cached := s.wsEvidence.entries[key]
	require.Equal(t, "example.invalid/v1/responses", cached.Endpoint)
	past := at.Add(-time.Second)
	cached.ExpiresAt = &past
	s.wsEvidence.entries[key] = cached
	reason, budget = s.WebSocketDecision(key, false)
	require.Equal(t, "websocket_unverified", reason)
	require.Equal(t, 8*time.Second, budget)
}

func TestWebSocketTransientObservationsPreserveProtocolOnly(t *testing.T) {
	for _, initial := range []string{"", "verified", "upgrade_rejected"} {
		for _, rule := range webSocketVerificationPreservations {
			t.Run(initial+"/"+rule.stage+"/"+rule.reason, func(t *testing.T) {
				s := new(ChannelService)
				key := WebSocketScope{ChannelID: 1, Model: "m"}
				at := time.Now()
				if initial != "" {
					s.RecordWebSocketObservation(key, "alias", "", "", "traffic", at, 1, httpclient.WebSocketObservation{Stage: "model", Reason: initial})
				}
				before := s.wsEvidence.entries[key].ChannelWebSocketEvidence
				stage := rule.stage
				if stage == "" {
					stage = "handshake"
				}
				observed := s.RecordWebSocketObservation(key, "alias", "", "", "traffic", at.Add(time.Second), 3, httpclient.WebSocketObservation{Stage: stage, Reason: rule.reason, Status: 1011})
				require.Equal(t, rule.reason, observed.Reason)
				if initial != "" {
					require.Equal(t, before, s.wsEvidence.entries[key].ChannelWebSocketEvidence)
				} else {
					reason, _ := s.WebSocketDecision(key, false)
					require.Equal(t, "websocket_unverified", reason)
				}
				require.Zero(t, s.wsEvidence.entries[key].dial.count, "Observe must not count physical dials")
			})
		}
	}
}

func TestWebSocketEvidenceReloadPreservesLatestDecisiveBarrier(t *testing.T) {
	type event struct {
		reason, stage, missing, actual, endpoint, identity string
		expired                                            bool
	}
	for _, tc := range []struct {
		name   string
		events []event
		state  string
	}{
		{"no verification", []event{{reason: "connection_closed", stage: "stream"}}, "unknown"},
		{"verified then disconnect", []event{{reason: "verified", stage: "model"}, {reason: "connection_closed", stage: "stream"}}, "verified"},
		{"verified then business failure", []event{{reason: "verified", stage: "model"}, {reason: "model_failed", stage: "model"}}, "verified"},
		{"expired verified", []event{{reason: "verified", stage: "model", expired: true}, {reason: "empty_output", stage: "model"}}, "unknown"},
		{"current rejection", []event{{reason: "verified", stage: "model"}, {reason: "upgrade_rejected", stage: "handshake"}, {reason: "connection_closed", stage: "stream"}}, "unavailable"},
		{"expired rejection blocks old verified", []event{{reason: "verified", stage: "model"}, {reason: "upgrade_rejected", stage: "handshake", expired: true}, {reason: "connection_closed", stage: "stream"}}, "unknown"},
		{"missing source", []event{{reason: "verified", stage: "model"}, {reason: "auth_error", stage: "model", missing: "source"}, {reason: "empty_output", stage: "model"}}, "unknown"},
		{"missing stage", []event{{reason: "verified", stage: "model"}, {reason: "auth_error", missing: "stage"}, {reason: "empty_output", stage: "model"}}, "unknown"},
		{"missing reason", []event{{reason: "verified", stage: "model"}, {stage: "model"}, {reason: "empty_output", stage: "model"}}, "unknown"},
		{"missing model", []event{{reason: "verified", stage: "model"}, {reason: "empty_output", stage: "model", missing: "model"}, {reason: "empty_output", stage: "model"}}, "unknown"},
		{"other actual model", []event{{reason: "verified", stage: "model"}, {reason: "upgrade_rejected", stage: "handshake", actual: "other"}, {reason: "empty_output", stage: "model"}}, "verified"},
		{"other endpoint", []event{{reason: "verified", stage: "model"}, {reason: "upgrade_rejected", stage: "handshake", endpoint: "other"}, {reason: "empty_output", stage: "model"}}, "verified"},
		{"other credential", []event{{reason: "verified", stage: "model"}, {reason: "upgrade_rejected", stage: "handshake", identity: "other"}, {reason: "empty_output", stage: "model"}}, "verified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := enttest.NewEntClient(t, "sqlite3", "file:"+t.Name()+"?mode=memory&_fk=0")
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			req := db.Request.Create().SetModelID("A").SetRequestBody([]byte(`{}`)).SetStatus(request.StatusProcessing).SaveX(ctx)
			ch := &Channel{Channel: &ent.Channel{ID: 1}, wsProfile: "profile"}
			key := WebSocketScope{ChannelID: 1, Profile: "profile", Model: "actual", EndpointRef: "endpoint", CredentialRef: "identity"}
			warm := new(ChannelService)
			at := time.Now().UTC().Add(-time.Minute)
			legacy := false
			for i, row := range tc.events {
				scope := key
				if row.actual != "" {
					scope.Model = row.actual
				}
				if row.endpoint != "" {
					scope.EndpointRef = row.endpoint
				}
				if row.identity != "" {
					scope.CredentialRef = row.identity
				}
				source := "traffic"
				if row.missing == "source" {
					source = ""
				}
				evidence := warm.RecordWebSocketObservation(scope, "A", "", "", source, at.Add(time.Duration(i)*time.Second), i+1, httpclient.WebSocketObservation{Stage: row.stage, Reason: row.reason})
				if row.expired {
					past := at.Add(-time.Second)
					evidence.ExpiresAt = &past
					cached := warm.wsEvidence.entries[scope]
					cached.ExpiresAt = &past
					warm.wsEvidence.entries[scope] = cached
				}
				if row.missing == "model" {
					evidence.Model = ""
					legacy = true
				}
				alias := "B"
				if i == len(tc.events)-1 || i == 0 {
					alias = "A"
				}
				selection := &objects.RequestExecutionSelection{WebSocketProfile: scope.Profile, WebSocketEndpoint: scope.EndpointRef, WebSocketIdentity: scope.CredentialRef, WebSocketEvidence: &evidence}
				db.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(req.ProjectID).SetChannelID(ch.ID).SetModelID(alias).SetRequestBody([]byte(`{}`)).SetStatus("completed").SetCreatedAt(at.Add(time.Duration(i) * time.Second)).SetSelection(selection).SaveX(ctx)
			}
			cold := new(ChannelService)
			cold.RecordWebSocketObservation(key, "A", "", "", "traffic", time.Now(), 100, httpclient.WebSocketObservation{Stage: "stream", Reason: "connection_closed"})
			evidence, err := cold.LoadWebSocketEvidence(ctx, ch, "A")
			require.NoError(t, err)
			require.Equal(t, tc.state, evidence.State)
			if !legacy {
				require.Equal(t, tc.state, warm.LatestWebSocketEvidence(ch, "A").State)
			}
			if tc.state == "unavailable" {
				require.Equal(t, "upgrade_rejected", evidence.Reason)
			}
			for _, sample := range cold.wsEvidence.entries {
				require.Zero(t, sample.dial.count)
				require.Zero(t, sample.dial.level)
			}
			decisiveIndex := -1
			for i, row := range tc.events {
				source := "traffic"
				if row.missing == "source" {
					source = ""
				}
				if row.actual == "" && row.endpoint == "" && row.identity == "" &&
					(row.missing == "model" || !preservesWebSocketVerification(source, row.stage, row.reason)) {
					decisiveIndex = i
				}
			}
			if decisiveIndex >= 0 {
				require.True(t, cold.wsEvidence.entries[key].decisiveAt.Equal(at.Add(time.Duration(decisiveIndex)*time.Second)))
			}
		})
	}
}

func TestWebSocketVerificationBarrierDialects(t *testing.T) {
	for _, db := range []string{dialect.SQLite, dialect.MySQL, dialect.Postgres} {
		t.Run(db, func(t *testing.T) {
			builder := sql.Dialect(db)
			table := builder.Table("request_executions")
			query, args := builder.Select("id").From(table).Where(webSocketVerificationBarrier(table.C("selection"))).Query()
			require.Contains(t, query, "NOT COALESCE(")
			require.Contains(t, query, ", FALSE)")
			if db == dialect.Postgres {
				require.NotContains(t, query, "`")
				require.Contains(t, query, "$1")
			}
			for _, rule := range webSocketVerificationPreservations {
				require.Contains(t, args, rule.reason)
			}
			require.NotContains(t, args, "upgrade_rejected", "negative capability must stop history traversal")
			require.False(t, preservesWebSocketVerification("", "model", "empty_output"))
			require.False(t, preservesWebSocketVerification("traffic", "", "empty_output"))
			require.False(t, preservesWebSocketVerification("traffic", "model", ""))
		})
	}
}

func TestWebSocketProtocolConclusionRequiresCompleteEvidence(t *testing.T) {
	for _, reason := range []string{"verified", "upgrade_rejected"} {
		for _, missing := range []string{"source", "stage", "expires_at"} {
			t.Run(reason+"/"+missing, func(t *testing.T) {
				expiry := time.Now().Add(time.Hour)
				evidence := ChannelWebSocketEvidence{State: "verified", Reason: reason, Stage: "model", Source: "traffic", ExpiresAt: &expiry}
				switch missing {
				case "source":
					evidence.Source = ""
				case "stage":
					evidence.Stage = ""
				case "expires_at":
					evidence.ExpiresAt = nil
				}
				protocol := protocolEvidence(evidence)
				require.Equal(t, "unknown", protocol.protocol)
				require.Equal(t, "unknown", protocol.publicEvidence(time.Now()).State)
			})
		}
	}
}

func TestWebSocketEvidenceAliasBoundAndIsolation(t *testing.T) {
	s := new(ChannelService)
	ch := &Channel{Channel: &ent.Channel{ID: 1}, wsProfile: "p"}
	key := WebSocketScope{ChannelID: 1, Profile: "p", Model: "actual"}
	at := time.Now()
	s.RecordWebSocketObservation(key, "old-alias", "", "", "traffic", at, 1, httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
	for i := range 2 * maxWebSocketMappedModels {
		s.RecordWebSocketObservation(key, fmt.Sprintf("alias-%d", i), "", "", "traffic", at.Add(time.Duration(i+1)*time.Second), i+2, httpclient.WebSocketObservation{Stage: "model", Reason: "empty_output"})
	}
	require.Equal(t, "unknown", s.LatestWebSocketEvidence(ch, "old-alias").State)
	require.Equal(t, "verified", s.LatestWebSocketEvidence(ch, "alias-63").State)
	key.CredentialRef = "other"
	s.RecordWebSocketObservation(key, "other", "", "", "traffic", at.Add(time.Hour), 100, httpclient.WebSocketObservation{Stage: "handshake", Reason: "upgrade_rejected"})
	require.Equal(t, "verified", s.LatestWebSocketEvidence(ch, "alias-63").State)
}

func TestWebSocketProbeSerializesFinalDestination(t *testing.T) {
	s := new(ChannelService)
	release, err := s.AcquireWebSocketProbe(t.Context(), "https://fixture.test/first")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.AcquireWebSocketProbe(ctx, "wss://fixture.test/second")
	require.ErrorIs(t, err, context.Canceled)
	other, err := s.AcquireWebSocketProbe(t.Context(), "https://other.test/first")
	require.NoError(t, err)
	other()
	release()
	require.Empty(t, s.wsEvidence.gates)
}

func TestWebSocketDecisiveEvidenceOrdersIndependentlyOfTransientSamples(t *testing.T) {
	for _, reason := range []string{"verified", "upgrade_rejected"} {
		t.Run(reason, func(t *testing.T) {
			s := new(ChannelService)
			key := WebSocketScope{ChannelID: 1, Model: "m"}
			at := time.Now()
			s.RecordWebSocketObservation(key, "alias", "", "", "traffic", at.Add(time.Second), 3, httpclient.WebSocketObservation{Stage: "stream", Reason: "connection_closed"})
			s.RecordWebSocketObservation(key, "alias", "", "", "traffic", at, 1, httpclient.WebSocketObservation{Stage: "model", Reason: reason})
			sample := s.wsEvidence.entries[key]
			require.Equal(t, reason, sample.Reason)
			require.Equal(t, at.Add(time.Second), sample.started)
			require.Equal(t, at, sample.decisiveAt)
			other := "upgrade_rejected"
			if reason == "upgrade_rejected" {
				other = "verified"
			}
			s.RecordWebSocketObservation(key, "alias", "", "", "traffic", at.Add(-time.Second), 2, httpclient.WebSocketObservation{Stage: "model", Reason: other})
			require.Equal(t, reason, s.wsEvidence.entries[key].Reason)
		})
	}
}

func TestWebSocketHandshakeOnlyDisplayDoesNotVerifyRouting(t *testing.T) {
	s := new(ChannelService)
	key := WebSocketScope{ChannelID: 1, Model: "m"}
	ch := &Channel{Channel: &ent.Channel{ID: 1}}
	at := time.Now()
	s.RecordWebSocketObservation(key, "m", "", "", "probe", at, 1, httpclient.WebSocketObservation{Stage: "model", Reason: "empty_output"})
	require.Equal(t, "handshake_only", s.LatestWebSocketEvidence(ch, "m").State)
	reason, _ := s.WebSocketDecision(key, false)
	require.Equal(t, "websocket_unverified", reason)
	sample := s.wsEvidence.entries[key]
	past := at.Add(-time.Second)
	sample.ExpiresAt = &past
	s.wsEvidence.entries[key] = sample
	require.Equal(t, "unknown", s.LatestWebSocketEvidence(ch, "m").State)
}

func TestWebSocketExecutionIdentityOrdersReverseConfiguration(t *testing.T) {
	for _, sameTime := range []bool{false, true} {
		t.Run(fmt.Sprint(sameTime), func(t *testing.T) {
			service := new(ChannelService)
			key := WebSocketScope{ChannelID: 1, Model: "m"}
			at := time.Now().UTC().Truncate(time.Microsecond)
			newer := at.Add(time.Second)
			if sameTime {
				newer = at
			}
			service.RecordWebSocketObservation(key, "alias", "", "", "traffic", newer, 20, httpclient.WebSocketObservation{Stage: "handshake", Reason: "upgrade_rejected"})
			service.RecordWebSocketObservation(key, "alias", "", "", "traffic", at, 10, httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
			require.Equal(t, "upgrade_rejected", service.wsEvidence.entries[key].Reason)
			require.Equal(t, 20, service.wsEvidence.entries[key].decisiveID)
			other := key
			other.EndpointRef = "old-configuration"
			service.RecordWebSocketObservation(other, "alias", "", "", "traffic", at, 10, httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
			require.Equal(t, "unavailable", service.LatestWebSocketEvidence(&Channel{Channel: &ent.Channel{ID: 1}}, "alias").State)
		})
	}
}

func TestWebSocketSameExecutionSurvivesDatabaseTimestampPrecision(t *testing.T) {
	service := new(ChannelService)
	key := WebSocketScope{ChannelID: 1, Model: "m"}
	at := time.Now().UTC().Truncate(time.Microsecond)
	expires := at.Add(time.Hour)
	loaded := protocolEvidence(ChannelWebSocketEvidence{State: "verified", Reason: "verified", Stage: "model", Source: "traffic", Model: "m", CheckedAt: &at, ExpiresAt: &expires})
	service.wsEvidence.put(key, wsSample{wsProtocolEvidence: loaded, started: at.Add(400 * time.Nanosecond), executionID: 10, decisiveAt: at.Add(400 * time.Nanosecond), decisiveID: 10})
	service.RecordWebSocketObservation(key, "m", "", "", "traffic", at, 10, httpclient.WebSocketObservation{Stage: "handshake", Reason: "upgrade_rejected"})
	require.Equal(t, "upgrade_rejected", service.wsEvidence.entries[key].Reason)
	require.True(t, evidenceAtLeast(at.Add(200*time.Nanosecond), 1, at.Add(100*time.Nanosecond), 2), "unrelated executions retain legitimate sub-microsecond precision")
}

func TestWebSocketEvidenceBounded(t *testing.T) {
	s := new(ChannelService)
	for i := range 1030 {
		s.RecordWebSocketObservation(WebSocketScope{ChannelID: i}, "", "", "", "probe", time.Now(), i+1, httpclient.WebSocketObservation{Reason: "verified"})
	}
	require.Len(t, s.wsEvidence.entries, 1024)
}
