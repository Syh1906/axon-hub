package biz

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
)

func TestWebSocketHandshakeBudgetUsesSuccessfulPhysicalDials(t *testing.T) {
	service := new(ChannelService)
	key := WebSocketScope{ChannelID: 1, Model: "m"}
	_, budget := service.WebSocketDecision(key, false)
	require.Equal(t, 8*time.Second, budget)
	_, budget = service.WebSocketDecision(key, true)
	require.Equal(t, 3*time.Second, budget)
	for _, source := range []string{"traffic", "probe"} {
		for _, reason := range []string{"accepted", "verified"} {
			service.RecordWebSocketObservation(key, "m", "", "", source, time.Now(), 1, httpclient.WebSocketObservation{Stage: "model", Reason: reason, Handshake: 10 * time.Second})
		}
	}
	_, budget = service.WebSocketDecision(key, false)
	require.Equal(t, 8*time.Second, budget, "protocol observations cannot produce physical handshake samples")
	complete, err := service.BeginWebSocketDial(t.Context(), key, true)
	require.NoError(t, err)
	complete(httpclient.WebSocketObservation{Stage: "handshake", Reason: "accepted", Handshake: 2 * time.Second})
	complete(httpclient.WebSocketObservation{Stage: "handshake", Reason: "accepted", Handshake: 10 * time.Second})
	_, budget = service.WebSocketDecision(key, false)
	require.Equal(t, 8*time.Second, budget)
	require.Equal(t, 1, service.wsEvidence.entries[key].dial.countHandshake, "one receipt contributes at most one sample")
	_, budget = service.WebSocketDecision(key, true)
	require.Equal(t, 5*time.Second, budget)
	for _, reason := range []string{"upgrade_rejected", "verified"} {
		service.RecordWebSocketObservation(key, "m", "", "", "traffic", time.Now(), 2, httpclient.WebSocketObservation{Stage: "model", Reason: reason})
		_, budget = service.WebSocketDecision(key, false)
		require.Equal(t, 8*time.Second, budget)
	}
	sample := service.wsEvidence.entries[key]
	past := time.Now().Add(-time.Second)
	sample.ExpiresAt = &past
	service.wsEvidence.entries[key] = sample
	reason, budget := service.WebSocketDecision(key, true)
	require.Equal(t, "websocket_unverified", reason)
	require.Equal(t, 5*time.Second, budget, "expiry of protocol proof does not discard the learned handshake window")
}

func TestWebSocketHandshakeTimeoutAdaptationUsesDialPolicy(t *testing.T) {
	for _, adaptive := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy or native", true: "adaptive"}[adaptive], func(t *testing.T) {
			service := new(ChannelService)
			key := WebSocketScope{ChannelID: 1, Model: "m"}
			for range 3 {
				complete, err := service.BeginWebSocketDial(t.Context(), key, adaptive)
				require.NoError(t, err)
				complete(httpclient.WebSocketObservation{Stage: "handshake", Reason: "timeout", Handshake: time.Second})
			}
			_, budget := service.WebSocketDecision(key, false)
			want := 8 * time.Second
			if adaptive {
				want = 12 * time.Second
			}
			require.Equal(t, want, budget)
			_, err := service.BeginWebSocketDial(t.Context(), key, adaptive)
			require.ErrorIs(t, err, httpclient.ErrWebSocketDialProtected, "failure protection is independent of timeout calibration")
		})
	}
	service := new(ChannelService)
	key := WebSocketScope{ChannelID: 2, Model: "shared success"}
	complete, err := service.BeginWebSocketDial(t.Context(), key, false)
	require.NoError(t, err)
	complete(httpclient.WebSocketObservation{Stage: "handshake", Reason: "accepted", Handshake: time.Second})
	_, modern := service.WebSocketDecision(key, false)
	_, legacy := service.WebSocketDecision(key, true)
	require.Equal(t, 5*time.Second, modern, "legacy and native successful dials share the p95 window")
	require.Equal(t, 4*time.Second, legacy)
	ctx, cancel := context.WithCancel(t.Context())
	complete, err = service.BeginWebSocketDial(ctx, key, true)
	require.NoError(t, err)
	cancel()
	complete(httpclient.WebSocketObservation{Stage: "handshake", Reason: "timeout"})
	_, modern = service.WebSocketDecision(key, false)
	require.Equal(t, 5*time.Second, modern)
}

func TestWebSocketHandshakeBudgetSlidingP95AndTimeoutRecovery(t *testing.T) {
	dial := new(wsDialProtection)
	require.Equal(t, 8*time.Second, dial.handshakeBudget(false))
	dial.observeHandshake(true, httpclient.WebSocketObservation{Reason: "timeout"})
	require.Equal(t, 10*time.Second, dial.handshakeBudget(false))
	dial.observeHandshake(true, httpclient.WebSocketObservation{Reason: "timeout"})
	require.Equal(t, 12*time.Second, dial.handshakeBudget(false))
	dial.observeHandshake(true, httpclient.WebSocketObservation{Reason: "timeout"})
	require.Equal(t, 12*time.Second, dial.handshakeBudget(false))
	require.Equal(t, 3*time.Second, dial.handshakeBudget(true), "legacy rollback does not inherit modern timeout increases")
	dial.observeHandshake(true, httpclient.WebSocketObservation{Reason: "accepted", Handshake: time.Second})
	require.Equal(t, 5*time.Second, dial.handshakeBudget(false), "one success returns to the clamped successful p95")
	require.Equal(t, 4*time.Second, dial.handshakeBudget(true))
	for range 2 {
		dial.observeHandshake(true, httpclient.WebSocketObservation{Reason: "accepted", Handshake: 4 * time.Second})
	}
	for range 30 {
		dial.observeHandshake(true, httpclient.WebSocketObservation{Reason: "accepted", Handshake: 100 * time.Millisecond})
	}
	require.Equal(t, 32, dial.countHandshake)
	require.Equal(t, 12*time.Second, dial.handshakeBudget(false), "two slow samples still occupy the 32-sample p95")
	dial.observeHandshake(true, httpclient.WebSocketObservation{Reason: "accepted", Handshake: 100 * time.Millisecond})
	require.Equal(t, 5*time.Second, dial.handshakeBudget(false), "one remaining slow sample lies above the nearest-rank p95")
	require.Equal(t, 2*time.Second, dial.handshakeBudget(true))
}

func TestWebSocketHandshakeBudgetIgnoresRefusalsAndParentCancellation(t *testing.T) {
	service := new(ChannelService)
	for _, reason := range []string{"network_error", "upgrade_rejected", "bad_request", "other", "canceled"} {
		key := WebSocketScope{ChannelID: 1, Model: reason}
		complete, err := service.BeginWebSocketDial(t.Context(), key, true)
		require.NoError(t, err)
		complete(httpclient.WebSocketObservation{Stage: "handshake", Reason: reason, Status: 500, Handshake: 10 * time.Second})
		_, budget := service.WebSocketDecision(key, false)
		require.Equal(t, 8*time.Second, budget)
		require.Zero(t, service.wsEvidence.entries[key].dial.countHandshake)
	}
	for _, timedOut := range []bool{false, true} {
		key := WebSocketScope{ChannelID: 2, Model: "canceled"}
		ctx, cancel := context.WithCancel(t.Context())
		complete, err := service.BeginWebSocketDial(ctx, key, true)
		require.NoError(t, err)
		cancel()
		reason := "accepted"
		if timedOut {
			reason = "timeout"
		}
		complete(httpclient.WebSocketObservation{Stage: "handshake", Reason: reason, Handshake: 10 * time.Second})
		_, budget := service.WebSocketDecision(key, false)
		require.Equal(t, 8*time.Second, budget)
		require.Zero(t, service.wsEvidence.entries[key].dial.countHandshake)
	}
}
