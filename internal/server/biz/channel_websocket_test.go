package biz

import (
	"context"
	"fmt"
	"testing"
	"time"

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
	k := WebSocketScope{9, "config", "model", "endpoint", "account"}
	at := time.Now()
	observe := func(start time.Time, reason string) {
		s.RecordWebSocketObservation(k, k.Model, "https://example.invalid/v1/responses", "••••1234", "traffic", start, httpclient.WebSocketObservation{Reason: reason, Handshake: 80 * time.Millisecond})
	}
	observe(at, "verified")
	for _, other := range []WebSocketScope{{9, "changed", "model", "endpoint", "account"}, {9, "config", "other", "endpoint", "account"}, {9, "config", "model", "other", "account"}, {9, "config", "model", "endpoint", "other"}} {
		reason, _ := s.WebSocketDecision(other)
		require.Equal(t, "websocket_unverified", reason)
	}
	observe(at.Add(-time.Second), "no_available_account")
	observe(at.Add(time.Second), "accepted")
	reason, timeout := s.WebSocketDecision(k)
	require.Empty(t, reason)
	require.Greater(t, timeout, time.Duration(0))
	observe(at.Add(2*time.Second), "no_available_account")
	reason, _ = s.WebSocketDecision(k)
	require.NotEmpty(t, reason)
	expired := s.wsEvidence.entries[k]
	past := at.Add(-time.Second)
	expired.ExpiresAt = &past
	s.wsEvidence.entries[k] = expired
	reason, _ = s.WebSocketDecision(k)
	require.Equal(t, "websocket_unverified", reason)
}

func TestWebSocketTrafficAccountRefusalPreservesVerification(t *testing.T) {
	for _, tc := range []struct {
		status int
		reason string
	}{{401, "auth_error"}, {403, "auth_error"}, {429, "rate_limited"}} {
		s := new(ChannelService)
		key := WebSocketScope{ChannelID: 1, Model: "m", CredentialRef: "account"}
		at := time.Now()
		verified := s.RecordWebSocketObservation(key, key.Model, "", "", "traffic", at, httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
		event := httpclient.WebSocketObservation{Stage: "model", Reason: tc.reason, Status: tc.status}
		refusal := s.RecordWebSocketObservation(key, key.Model, "", "", "traffic", at.Add(time.Second), event)
		require.Equal(t, tc.status, refusal.StatusCode)
		require.Equal(t, tc.reason, refusal.Reason)
		require.Equal(t, verified, s.wsEvidence.entries[key].ChannelWebSocketEvidence)
		reason, _ := s.WebSocketTrafficDecision(t.Context(), key)
		require.Empty(t, reason)

		event.Stage = "handshake"
		s.RecordWebSocketObservation(key, key.Model, "", "", "traffic", at.Add(2*time.Second), event)
		reason, _ = s.WebSocketDecision(key)
		require.Equal(t, "websocket_temporarily_unavailable", reason)
		event.Stage = "model"
		s.RecordWebSocketObservation(key, key.Model, "", "", "traffic", at.Add(3*time.Second), httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
		s.RecordWebSocketObservation(key, key.Model, "", "", "probe", at.Add(4*time.Second), event)
		reason, _ = s.WebSocketDecision(key)
		require.Equal(t, "websocket_temporarily_unavailable", reason)
	}
}

func TestWebSocketTrafficEmptyOutputPreservesVerificationAndOrdering(t *testing.T) {
	s := new(ChannelService)
	key := WebSocketScope{ChannelID: 1, Model: "model", CredentialRef: "account"}
	at := time.Now()
	verified := s.RecordWebSocketObservation(key, key.Model, "", "", "traffic", at, httpclient.WebSocketObservation{Stage: "model", Reason: "verified", Handshake: 100 * time.Millisecond})
	s.RecordWebSocketObservation(key, key.Model, "", "", "traffic", at.Add(2*time.Second), httpclient.WebSocketObservation{Stage: "handshake", Reason: "accepted"})
	empty := s.RecordWebSocketObservation(key, key.Model, "", "", "traffic", at.Add(2*time.Second), httpclient.WebSocketObservation{Stage: "model", Reason: "empty_output"})
	require.Equal(t, "handshake_only", empty.State)
	require.Equal(t, "empty_output", empty.Reason)
	require.True(t, empty.ExpiresAt.Before(*verified.ExpiresAt))
	require.Equal(t, verified, s.wsEvidence.entries[key].ChannelWebSocketEvidence)
	s.RecordWebSocketObservation(key, key.Model, "", "", "traffic", at.Add(time.Second), httpclient.WebSocketObservation{Stage: "stream", Reason: "connection_closed"})
	reason, budget := s.WebSocketTrafficDecision(t.Context(), key)
	require.Empty(t, reason)
	require.Equal(t, 2*time.Second, budget)
	require.Equal(t, verified, s.LatestWebSocketEvidence(&Channel{Channel: &ent.Channel{ID: key.ChannelID}}, key.Model))

	other := key
	other.CredentialRef = "other"
	s.RecordWebSocketObservation(other, other.Model, "", "", "traffic", at.Add(3*time.Second), httpclient.WebSocketObservation{Stage: "model", Reason: "empty_output"})
	reason, _ = s.WebSocketDecision(other)
	require.Equal(t, "websocket_temporarily_unavailable", reason)
	reason, _ = s.WebSocketDecision(key)
	require.Empty(t, reason)

	s.RecordWebSocketObservation(key, key.Model, "", "", "traffic", at.Add(4*time.Second), httpclient.WebSocketObservation{Stage: "stream", Reason: "connection_closed"})
	reason, _ = s.WebSocketDecision(key)
	require.Equal(t, "websocket_temporarily_unavailable", reason)
}

func TestWebSocketProbeEmptyOutputAndExpiredVerificationAreNotPreserved(t *testing.T) {
	for _, probe := range []bool{false, true} {
		s := new(ChannelService)
		key := WebSocketScope{ChannelID: 1, Model: "model"}
		at := time.Now()
		s.RecordWebSocketObservation(key, key.Model, "", "", "traffic", at, httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
		source := "probe"
		if !probe {
			source = "traffic"
			sample := s.wsEvidence.entries[key]
			past := at.Add(-time.Second)
			sample.ExpiresAt = &past
			s.wsEvidence.entries[key] = sample
		}
		s.RecordWebSocketObservation(key, key.Model, "", "", source, at.Add(time.Second), httpclient.WebSocketObservation{Stage: "handshake", Reason: "accepted"})
		s.RecordWebSocketObservation(key, key.Model, "", "", source, at.Add(time.Second), httpclient.WebSocketObservation{Stage: "model", Reason: "empty_output"})
		reason, _ := s.WebSocketDecision(key)
		require.Equal(t, "websocket_temporarily_unavailable", reason)
		require.Equal(t, "empty_output", s.wsEvidence.entries[key].Reason)
	}
}

func TestWebSocketTrafficModelFailureReplacesVerification(t *testing.T) {
	s := new(ChannelService)
	key := WebSocketScope{ChannelID: 1, Model: "model"}
	at := time.Now()
	s.RecordWebSocketObservation(key, key.Model, "", "", "traffic", at, httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
	s.RecordWebSocketObservation(key, key.Model, "", "", "traffic", at.Add(time.Second), httpclient.WebSocketObservation{Stage: "handshake", Reason: "accepted"})
	evidence := s.RecordWebSocketObservation(key, key.Model, "", "", "traffic", at.Add(time.Second), httpclient.WebSocketObservation{Stage: "model", Reason: "model_failed"})
	require.Equal(t, "unavailable", evidence.State)
	reason, _ := s.WebSocketDecision(key)
	require.Equal(t, "websocket_temporarily_unavailable", reason)
	require.Equal(t, evidence, s.wsEvidence.entries[key].ChannelWebSocketEvidence)
}

func TestWebSocketEvidenceReloadSharesActualModelAndOrdering(t *testing.T) {
	type sample struct {
		alias, reason string
		actual        string
		offset        time.Duration
		profile       string
		endpoint      string
		credential    string
		missing       string
	}
	for _, tc := range []struct {
		name     string
		rows     []sample
		verified bool
	}{
		{"other alias failure before empty", []sample{{alias: "A", reason: "verified"}, {alias: "B", reason: "connection_closed", offset: time.Second}, {alias: "A", reason: "empty_output", offset: 2 * time.Second}}, false},
		{"other alias failure after last entry", []sample{{alias: "A", reason: "verified"}, {alias: "A", reason: "empty_output", offset: time.Second}, {alias: "B", reason: "connection_closed", offset: 2 * time.Second}}, false},
		{"same time newer failure", []sample{{alias: "A", reason: "verified"}, {alias: "B", reason: "connection_closed"}, {alias: "A", reason: "empty_output"}}, false},
		{"same time newer verification", []sample{{alias: "B", reason: "connection_closed"}, {alias: "A", reason: "verified"}, {alias: "A", reason: "empty_output"}}, true},
		{"different actual model", []sample{{alias: "A", reason: "verified"}, {alias: "B", reason: "connection_closed", actual: "D", offset: time.Second}, {alias: "A", reason: "empty_output", offset: 2 * time.Second}}, true},
		{"expired verification", []sample{{alias: "A", reason: "verified", missing: "deadline"}, {alias: "A", reason: "empty_output", offset: time.Second}}, false},
		{"different profile", []sample{{alias: "A", reason: "verified"}, {alias: "B", reason: "connection_closed", offset: time.Second, profile: "other"}, {alias: "A", reason: "empty_output", offset: 2 * time.Second}}, true},
		{"different endpoint", []sample{{alias: "A", reason: "verified"}, {alias: "B", reason: "connection_closed", offset: time.Second, endpoint: "other"}, {alias: "A", reason: "empty_output", offset: 2 * time.Second}}, true},
		{"different credential", []sample{{alias: "A", reason: "verified"}, {alias: "B", reason: "connection_closed", offset: time.Second, credential: "other"}, {alias: "A", reason: "empty_output", offset: 2 * time.Second}}, true},
		{"missing source barrier", []sample{{alias: "A", reason: "verified"}, {alias: "B", reason: "auth_error", offset: time.Second, missing: "source"}, {alias: "A", reason: "empty_output", offset: 2 * time.Second}}, false},
		{"missing stage barrier", []sample{{alias: "A", reason: "verified"}, {alias: "B", reason: "auth_error", offset: time.Second, missing: "stage"}, {alias: "A", reason: "empty_output", offset: 2 * time.Second}}, false},
		{"missing reason barrier", []sample{{alias: "A", reason: "verified"}, {alias: "B", offset: time.Second}, {alias: "A", reason: "empty_output", offset: 2 * time.Second}}, false},
		{"missing actual model barrier", []sample{{alias: "A", reason: "verified"}, {alias: "B", reason: "empty_output", offset: time.Second, missing: "model"}, {alias: "A", reason: "empty_output", offset: 2 * time.Second}}, false},
		{"protocol failure barrier", []sample{{alias: "A", reason: "verified"}, {alias: "B", reason: "model_failed", offset: time.Second}, {alias: "A", reason: "empty_output", offset: 2 * time.Second}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := enttest.NewEntClient(t, "sqlite3", "file:"+t.Name()+"?mode=memory&_fk=0")
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			req := db.Request.Create().SetModelID("A").SetRequestBody([]byte(`{}`)).SetStatus(request.StatusProcessing).SaveX(ctx)
			ch := &Channel{Channel: &ent.Channel{ID: 1}, wsProfile: "profile"}
			key := WebSocketScope{ChannelID: ch.ID, Profile: ch.wsProfile, Model: "C", EndpointRef: "endpoint", CredentialRef: "account"}
			warm := new(ChannelService)
			at := time.Now().UTC().Add(-time.Minute)
			var expiry *time.Time
			legacyModel := false
			for _, row := range tc.rows {
				scope := key
				if row.actual != "" {
					scope.Model = row.actual
				}
				if row.profile != "" {
					scope.Profile = row.profile
				}
				if row.endpoint != "" {
					scope.EndpointRef = row.endpoint
				}
				if row.credential != "" {
					scope.CredentialRef = row.credential
				}
				source, stage := "traffic", "model"
				if row.reason == "connection_closed" {
					stage = "stream"
				}
				if row.missing == "source" {
					source = ""
				}
				if row.missing == "stage" {
					stage = ""
				}
				evidence := warm.RecordWebSocketObservation(scope, row.alias, "", "", source, at.Add(row.offset), httpclient.WebSocketObservation{Stage: stage, Reason: row.reason})
				if row.missing == "deadline" {
					past := at.Add(-time.Second)
					evidence.ExpiresAt = &past
					cached := warm.wsEvidence.entries[scope]
					cached.ExpiresAt = &past
					warm.wsEvidence.entries[scope] = cached
				}
				if row.reason == "verified" {
					expiry = evidence.ExpiresAt
				}
				if row.missing == "model" {
					evidence.Model = ""
					legacyModel = true
				}
				selection := &objects.RequestExecutionSelection{WebSocketProfile: scope.Profile, WebSocketEndpoint: scope.EndpointRef, WebSocketIdentity: scope.CredentialRef, WebSocketEvidence: &evidence}
				db.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(req.ProjectID).SetChannelID(ch.ID).
					SetModelID(row.alias).SetRequestBody([]byte(`{}`)).SetStatus("completed").SetCreatedAt(at.Add(row.offset)).SetSelection(selection).SaveX(ctx)
			}
			// A missing actual model is a legacy persistence boundary; live
			// observations always carry that model in their routing scope.
			if !legacyModel {
				warmReason, _ := warm.WebSocketDecision(key)
				require.Equal(t, tc.verified, warmReason == "")
			}
			cold := new(ChannelService)
			evidence, err := cold.LoadWebSocketEvidence(ctx, ch, "A")
			require.NoError(t, err)
			require.Equal(t, tc.verified, evidence.State == "verified", "%+v", evidence)
			if tc.verified {
				require.NotNil(t, evidence.ExpiresAt)
				require.True(t, evidence.ExpiresAt.Equal(*expiry), "restoring capability must retain the original deadline")
			}
		})
	}
}

func TestWebSocketEvidenceSharedAliasesRetainVerificationAndFailTogether(t *testing.T) {
	s := new(ChannelService)
	ch := &Channel{Channel: &ent.Channel{ID: 1}, wsProfile: "profile"}
	key := WebSocketScope{ChannelID: ch.ID, Profile: ch.wsProfile, Model: "C", EndpointRef: "endpoint", CredentialRef: "account"}
	at := time.Now()
	verified := s.RecordWebSocketObservation(key, "A", "", "", "traffic", at, httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
	s.RecordWebSocketObservation(key, "B", "", "", "traffic", at.Add(time.Second), httpclient.WebSocketObservation{Stage: "handshake", Reason: "accepted"})
	s.RecordWebSocketObservation(key, "B", "", "", "traffic", at.Add(time.Second), httpclient.WebSocketObservation{Stage: "model", Reason: "empty_output"})
	for _, alias := range []string{"A", "B", "A", "B", "C"} {
		require.Equal(t, verified, s.LatestWebSocketEvidence(ch, alias))
		cached, err := s.LoadWebSocketEvidence(t.Context(), ch, alias)
		require.NoError(t, err)
		require.Equal(t, verified, cached)
	}
	failed := s.RecordWebSocketObservation(key, "B", "", "", "traffic", at.Add(2*time.Second), httpclient.WebSocketObservation{Stage: "stream", Reason: "connection_closed"})
	s.RecordWebSocketObservation(key, "A", "", "", "traffic", at, httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
	for _, alias := range []string{"A", "B", "C"} {
		require.Equal(t, failed, s.LatestWebSocketEvidence(ch, alias))
		cached, err := s.LoadWebSocketEvidence(t.Context(), ch, alias)
		require.NoError(t, err)
		require.Equal(t, failed, cached)
	}
	reason, _ := s.WebSocketDecision(key)
	require.Equal(t, "websocket_temporarily_unavailable", reason)
}

func TestWebSocketEvidenceSharedAliasesStayScopedAndBounded(t *testing.T) {
	s := new(ChannelService)
	ch := &Channel{Channel: &ent.Channel{ID: 1}, wsProfile: "profile"}
	key := WebSocketScope{ChannelID: ch.ID, Profile: ch.wsProfile, Model: "C", EndpointRef: "endpoint", CredentialRef: "account"}
	at := time.Now()
	verified := s.RecordWebSocketObservation(key, "A", "", "", "traffic", at, httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
	for _, other := range []WebSocketScope{
		{ChannelID: 2, Profile: key.Profile, Model: key.Model, EndpointRef: key.EndpointRef, CredentialRef: key.CredentialRef},
		{ChannelID: key.ChannelID, Profile: "other", Model: key.Model, EndpointRef: key.EndpointRef, CredentialRef: key.CredentialRef},
		{ChannelID: key.ChannelID, Profile: key.Profile, Model: "D", EndpointRef: key.EndpointRef, CredentialRef: key.CredentialRef},
		{ChannelID: key.ChannelID, Profile: key.Profile, Model: key.Model, EndpointRef: "other", CredentialRef: key.CredentialRef},
		{ChannelID: key.ChannelID, Profile: key.Profile, Model: key.Model, EndpointRef: key.EndpointRef, CredentialRef: "other"},
	} {
		s.RecordWebSocketObservation(other, "B", "", "", "traffic", at.Add(time.Second), httpclient.WebSocketObservation{Stage: "stream", Reason: "connection_closed"})
		require.Equal(t, verified, s.LatestWebSocketEvidence(ch, "A"))
	}
	for i := range 2 * maxWebSocketMappedModels {
		s.RecordWebSocketObservation(key, fmt.Sprintf("alias-%d", i), "", "", "traffic", at.Add(time.Duration(i+2)*time.Second), httpclient.WebSocketObservation{Stage: "model", Reason: "empty_output"})
	}
	require.Equal(t, "unknown", s.LatestWebSocketEvidence(ch, "A").State)
	require.Equal(t, verified, s.LatestWebSocketEvidence(ch, fmt.Sprintf("alias-%d", 2*maxWebSocketMappedModels-1)))
	failed := s.RecordWebSocketObservation(key, "B", "", "", "traffic", at.Add(time.Hour), httpclient.WebSocketObservation{Stage: "stream", Reason: "connection_closed"})
	require.Equal(t, failed, s.LatestWebSocketEvidence(ch, fmt.Sprintf("alias-%d", 2*maxWebSocketMappedModels-1)))
}

func TestWebSocketEvidenceReloadRegistersAlternatingAliases(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:"+t.Name()+"?mode=memory&_fk=0")
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	req := db.Request.Create().SetModelID("A").SetRequestBody([]byte(`{}`)).SetStatus(request.StatusProcessing).SaveX(ctx)
	ch := &Channel{Channel: &ent.Channel{ID: 1}, wsProfile: "profile"}
	key := WebSocketScope{ChannelID: ch.ID, Profile: ch.wsProfile, Model: "C", EndpointRef: "endpoint", CredentialRef: "account"}
	at := time.Now().UTC().Add(-time.Minute)
	live := new(ChannelService)
	record := func(alias, reason, stage string, offset time.Duration) ChannelWebSocketEvidence {
		evidence := live.RecordWebSocketObservation(key, alias, "", "", "traffic", at.Add(offset), httpclient.WebSocketObservation{Stage: stage, Reason: reason})
		selection := &objects.RequestExecutionSelection{WebSocketProfile: key.Profile, WebSocketEndpoint: key.EndpointRef, WebSocketIdentity: key.CredentialRef, WebSocketEvidence: &evidence}
		db.RequestExecution.Create().SetRequestID(req.ID).SetProjectID(req.ProjectID).SetChannelID(ch.ID).
			SetModelID(alias).SetRequestBody([]byte(`{}`)).SetStatus("completed").SetCreatedAt(at.Add(offset)).SetSelection(selection).SaveX(ctx)
		return evidence
	}
	verified := record("A", "verified", "model", 0)
	record("B", "empty_output", "model", time.Second)
	cold := new(ChannelService)
	for _, alias := range []string{"A", "B", "A", "B"} {
		evidence, err := cold.LoadWebSocketEvidence(ctx, ch, alias)
		require.NoError(t, err)
		require.Equal(t, "verified", evidence.State)
		require.True(t, evidence.ExpiresAt.Equal(*verified.ExpiresAt))
	}
	for _, alias := range []string{"A", "B"} {
		require.Equal(t, "verified", cold.LatestWebSocketEvidence(ch, alias).State)
		cached, err := cold.LoadWebSocketEvidence(t.Context(), ch, alias)
		require.NoError(t, err)
		require.Equal(t, "verified", cached.State)
	}
	failed := record("B", "connection_closed", "stream", 2*time.Second)
	cold.RecordWebSocketObservation(key, "B", "", "", "traffic", at.Add(2*time.Second), httpclient.WebSocketObservation{Stage: "stream", Reason: "connection_closed"})
	reloaded := new(ChannelService)
	for _, alias := range []string{"A", "B", "A", "B"} {
		require.Equal(t, "connection_closed", cold.LatestWebSocketEvidence(ch, alias).Reason)
		evidence, err := reloaded.LoadWebSocketEvidence(ctx, ch, alias)
		require.NoError(t, err)
		require.True(t, evidence.CheckedAt.Equal(*failed.CheckedAt))
		require.True(t, evidence.ExpiresAt.Equal(*failed.ExpiresAt))
		evidence.CheckedAt, evidence.ExpiresAt = failed.CheckedAt, failed.ExpiresAt
		require.Equal(t, failed, evidence)
	}
}

func TestWebSocketTrafficDiscoveryExpiryAndCancellation(t *testing.T) {
	s := new(ChannelService)
	key := WebSocketScope{ChannelID: 1, Model: "model"}
	s.RecordWebSocketObservation(key, key.Model, "", "", "probe", time.Now(), httpclient.WebSocketObservation{Reason: "connection_failed"})
	reason, _ := s.WebSocketTrafficDecision(t.Context(), key)
	require.Equal(t, "websocket_temporarily_unavailable", reason)
	old := s.wsEvidence.entries[key]
	past := time.Now().Add(-time.Minute)
	old.ExpiresAt = &past
	s.wsEvidence.entries[key] = old
	ctx, cancel := context.WithCancel(t.Context())
	reason, budget := s.WebSocketTrafficDecision(ctx, key)
	require.Empty(t, reason)
	require.Equal(t, 3*time.Second, budget)
	reason, _ = s.WebSocketTrafficDecision(t.Context(), key)
	require.Equal(t, "websocket_discovery_in_progress", reason)
	cancel()
	require.Eventually(t, func() bool {
		reason, _ := s.WebSocketTrafficDecision(t.Context(), key)
		return reason == ""
	}, time.Second, time.Millisecond)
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

func TestWebSocketEvidenceBounded(t *testing.T) {
	s := new(ChannelService)
	for i := range 1030 {
		s.RecordWebSocketObservation(WebSocketScope{ChannelID: i}, "", "", "", "probe", time.Now(), httpclient.WebSocketObservation{Reason: "verified"})
	}
	require.Len(t, s.wsEvidence.entries, 1024)
}
