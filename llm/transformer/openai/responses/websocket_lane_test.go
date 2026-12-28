package responses

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
	"github.com/stretchr/testify/require"
)

func TestNativeReplayOnlyReusesIndependentWebSocket(t *testing.T) {
	lease := &webSocketLease{native: true, reused: true, pooled: &pooledWebSocketConn{}}
	payload := webSocketCreatePayload{"input": json.RawMessage(`[{"role":"user","content":"history"}]`)}
	_, err := prepareWebSocketPayloadForLease(payload, lease, true)
	require.ErrorIs(t, err, errWebSocketReconnectRequired)
	lease.pooled.independentRequests = true
	_, err = prepareWebSocketPayloadForLease(payload, lease, true)
	require.NoError(t, err)
	require.NotContains(t, payload, "previous_response_id")
	require.JSONEq(t, `[{"role":"user","content":"history"}]`, string(payload["input"]))
}

func TestResponsesDisconnectReleasesOwnedLeases(t *testing.T) {
	// Given
	handshakes := make(chan http.Header, 2)
	closed := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		handshakes <- r.Header
		defer conn.Close()
		defer func() { closed <- struct{}{} }()
		for {
			var frame json.RawMessage
			if conn.ReadJSON(&frame) != nil {
				return
			}
			if conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"provider_id","status":"completed","output":[]}}`)) != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	executor := NewWebSocketExecutor(nil)
	t.Cleanup(func() { require.NoError(t, executor.Close()) })
	budget := shared.NewResponsesBudget(64 << 20)
	a, b := shared.NewResponsesLane("server_lane_a", budget), shared.NewResponsesLane("server_lane_b", budget)
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)
	clientHeaders := http.Header{
		"Session_id":        {"same_client_id"},
		"session_id":        {"other_id"},
		"Session-Id":        {"same_client_id"},
		"X-Session-Id":      {"same_client_id", "other_id"},
		"x-session-id":      {"other_id"},
		"X-Siwc-Session-Id": {"custom_id"},
		"Thread-Id":         {"thread"},
	}
	original := clientHeaders.Clone()
	turn := func(lane *shared.ResponsesLane, body string) {
		t.Helper()
		ctx := shared.WithResponsesAttempt(shared.WithResponsesLane(shared.WithResponsesWebSocket(webSocketTestContext()), lane), &shared.ResponsesAttempt{})
		stream, err := executor.DoStream(ctx, &httpclient.Request{URL: server.URL, Headers: clientHeaders, Body: []byte(body)})
		require.NoError(t, err)
		for stream.Next() {
		}
		require.NoError(t, stream.Err())
		require.NoError(t, stream.Close())
		require.Equal(t, original, clientHeaders)
	}
	for _, lane := range []*shared.ResponsesLane{a, b} {
		turn(lane, `{"input":[]}`)
		require.Len(t, handshakes, 1)
		headers := <-handshakes
		for _, key := range []string{"Session_id", "Session-Id", "X-Session-Id"} {
			require.Equal(t, []string{lane.ID()}, headers.Values(key), key)
		}
		require.Equal(t, "thread", headers.Get("Thread-Id"))
		require.Equal(t, "custom_id", headers.Get("X-Siwc-Session-Id"))
	}
	// When
	a.Close()
	<-closed
	turn(b, `{"previous_response_id":"provider_id","input":[{"role":"user","content":"survivor"}]}`)
	// Then
	require.Empty(t, handshakes)
	executor.mu.Lock()
	require.Len(t, executor.pool, 1)
	executor.mu.Unlock()
}
