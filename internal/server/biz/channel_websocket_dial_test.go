package biz

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
)

func TestWebSocketDialFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		reason  string
		status  int
		counted bool
	}{
		{"network_error", 0, true},
		{"timeout", 0, true},
		{"other", 502, true},
		{"other", 503, true},
		{"other", 504, true},
		{"bad_request", 400, true},
		{"other", 500, false},
		{"other", 400, false},
		{"upgrade_rejected", 501, false},
		{"upgrade_rejected", 404, false},
		{"auth_error", 401, false},
		{"auth_error", 403, false},
		{"rate_limited", 429, false},
	} {
		t.Run(tc.reason+"/"+time.Duration(tc.status).String(), func(t *testing.T) {
			s := new(ChannelService)
			key := WebSocketScope{ChannelID: 1, Model: "m"}
			for range 3 {
				finish, err := s.BeginWebSocketDial(t.Context(), key, true)
				require.NoError(t, err)
				finish(httpclient.WebSocketObservation{Stage: "handshake", Reason: tc.reason, Status: tc.status})
				finish(httpclient.WebSocketObservation{Stage: "handshake", Reason: tc.reason, Status: tc.status})
			}
			_, err := s.BeginWebSocketDial(t.Context(), key, true)
			if tc.counted {
				require.ErrorIs(t, err, httpclient.ErrWebSocketDialProtected)
				var retry interface{ RetryAfter() time.Duration }
				require.ErrorAs(t, err, &retry)
				require.Positive(t, retry.RetryAfter())
				require.LessOrEqual(t, retry.RetryAfter(), 10*time.Second)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestWebSocketDialTrialHandshakeReleaseAndCancellationCAS(t *testing.T) {
	s := new(ChannelService)
	key := WebSocketScope{ChannelID: 1, Model: "m"}
	ctx, cancel := context.WithCancel(t.Context())
	old, err := s.BeginWebSocketDial(ctx, key, true)
	require.NoError(t, err)
	_, err = s.BeginWebSocketDial(t.Context(), key, true)
	require.ErrorIs(t, err, httpclient.ErrWebSocketDialProtected)
	cancel()
	old(httpclient.WebSocketObservation{Stage: "handshake", Reason: "timeout"})
	current, err := s.BeginWebSocketDial(t.Context(), key, true)
	require.NoError(t, err)
	old(httpclient.WebSocketObservation{Stage: "handshake", Reason: "accepted"})
	_, err = s.BeginWebSocketDial(t.Context(), key, true)
	require.ErrorIs(t, err, httpclient.ErrWebSocketDialProtected, "old completion/cancellation cannot release current token")
	current(httpclient.WebSocketObservation{Stage: "handshake", Reason: "accepted"})
	first, err := s.BeginWebSocketDial(t.Context(), key, true)
	require.NoError(t, err)
	second, err := s.BeginWebSocketDial(t.Context(), key, true)
	require.NoError(t, err, "accepted unlocks concurrent handshakes without waiting for a model result")
	first(httpclient.WebSocketObservation{Stage: "handshake", Reason: "other", Status: 500})
	second(httpclient.WebSocketObservation{Stage: "handshake", Reason: "other", Status: 500})
	reason, _ := s.WebSocketDecision(key, false)
	require.Equal(t, "websocket_unverified", reason)
	require.Zero(t, s.wsEvidence.entries[key].dial.count)
}

func TestWebSocketDialProtectionExpiryEscalatesSingleTrial(t *testing.T) {
	s := new(ChannelService)
	key := WebSocketScope{ChannelID: 1, Model: "m"}
	for range 3 {
		finish, err := s.BeginWebSocketDial(t.Context(), key, true)
		require.NoError(t, err)
		finish(httpclient.WebSocketObservation{Stage: "handshake", Reason: "timeout"})
	}
	for _, duration := range []time.Duration{30 * time.Second, 60 * time.Second, 60 * time.Second} {
		sample := s.wsEvidence.entries[key]
		sample.dial.until = time.Now().Add(-time.Second)
		// Recovery failure must escalate even after the old sliding window drains.
		for i := range sample.dial.count {
			sample.dial.failures[i] = time.Now().Add(-time.Minute)
		}
		s.wsEvidence.entries[key] = sample
		finish, err := s.BeginWebSocketDial(t.Context(), key, true)
		require.NoError(t, err)
		_, err = s.BeginWebSocketDial(t.Context(), key, true)
		require.ErrorIs(t, err, httpclient.ErrWebSocketDialProtected)
		at := time.Now()
		finish(httpclient.WebSocketObservation{Stage: "handshake", Reason: "other", Status: 503})
		until := s.wsEvidence.entries[key].dial.until
		require.WithinDuration(t, at.Add(duration), until, time.Second)
	}
	sample := s.wsEvidence.entries[key]
	sample.dial.until = time.Now().Add(-time.Second)
	s.wsEvidence.entries[key] = sample
	finish, err := s.BeginWebSocketDial(t.Context(), key, true)
	require.NoError(t, err)
	finish(httpclient.WebSocketObservation{Stage: "handshake", Reason: "accepted"})
	require.Zero(t, s.wsEvidence.entries[key].dial.level)
	require.Zero(t, s.wsEvidence.entries[key].dial.count)
}

func TestWebSocketDialCompletionOrderingAndSlidingWindow(t *testing.T) {
	at := time.Now()
	failure := httpclient.WebSocketObservation{Stage: "handshake", Reason: "timeout"}
	accepted := httpclient.WebSocketObservation{Stage: "handshake", Reason: "accepted"}
	dial := new(wsDialProtection)
	dial.complete(at, &wsDialToken{}, accepted)
	for range 3 {
		dial.complete(at, &wsDialToken{}, failure)
	}
	require.Equal(t, at.Add(10*time.Second), dial.until, "three later failures can share the success timestamp")
	dial.complete(at, &wsDialToken{}, accepted)
	require.Zero(t, dial.count)
	require.True(t, dial.until.IsZero(), "a success settled last on the same tick clears protection")

	dial = new(wsDialProtection)
	for i := range 2 {
		dial.complete(at.Add(time.Duration(i)*time.Second), &wsDialToken{}, failure)
	}
	dial.complete(at.Add(40*time.Second), &wsDialToken{}, failure)
	require.Equal(t, 1, dial.count, "failures outside 30 seconds do not accumulate")
	dial.complete(at.Add(50*time.Second), &wsDialToken{}, accepted)
	dial.complete(at.Add(49*time.Second), &wsDialToken{}, failure)
	require.Zero(t, dial.count, "late delivery of an older failed completion cannot overwrite success")
	dial.complete(at.Add(51*time.Second), &wsDialToken{}, failure)
	dial.complete(at.Add(48*time.Second), &wsDialToken{}, accepted)
	require.Equal(t, 1, dial.count, "an older success cannot erase newer failures")
	require.Equal(t, at.Add(50*time.Second), dial.lastSuccess)
	dial = new(wsDialProtection)
	dial.complete(at.Add(2*time.Second), &wsDialToken{}, failure)
	dial.complete(at.Add(time.Second), &wsDialToken{}, failure)
	dial.complete(at, &wsDialToken{}, failure)
	require.Equal(t, at.Add(12*time.Second), dial.until, "out-of-order receipt uses the newest physical completion for the protection window")
	dial.complete(at.Add(3*time.Second), &wsDialToken{}, failure)
	dial.complete(at.Add(1500*time.Millisecond), &wsDialToken{}, accepted)
	require.Equal(t, 2, dial.count)
	require.Zero(t, dial.level, "success resets the prior protection even when later individual failures remain")
	require.True(t, dial.until.IsZero())
	dial = new(wsDialProtection)
	dial.complete(at.Add(100*time.Second), &wsDialToken{}, failure)
	dial.complete(at.Add(101*time.Second), &wsDialToken{}, failure)
	dial.complete(at, &wsDialToken{}, failure)
	require.Equal(t, 2, dial.count, "late timestamps cannot assemble failures outside one 30-second window")
	require.True(t, dial.until.IsZero())
}

func TestWebSocketProtocolObservationsAndReuseIgnoreDialProtection(t *testing.T) {
	s := new(ChannelService)
	key := WebSocketScope{ChannelID: 1, Model: "m"}
	for range 5 {
		s.RecordWebSocketObservation(key, "m", "", "", "probe", time.Now(), 1, httpclient.WebSocketObservation{Stage: "handshake", Reason: "timeout"})
	}
	require.Zero(t, s.wsEvidence.entries[key].dial.count)
	s.RecordWebSocketObservation(key, "m", "", "", "traffic", time.Now(), 2, httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
	for range 3 {
		finish, err := s.BeginWebSocketDial(t.Context(), key, true)
		require.NoError(t, err)
		finish(httpclient.WebSocketObservation{Stage: "handshake", Reason: "timeout"})
	}
	reason, _ := s.WebSocketTrafficDecision(key, false)
	require.Empty(t, reason, "routing must allow a healthy pooled connection while new dials are protected")
	_, err := s.BeginWebSocketDial(t.Context(), key, true)
	require.ErrorIs(t, err, httpclient.ErrWebSocketDialProtected)
}
