package orchestrator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestWebSocketDialAdmissionDistinguishesLocalAndPhysicalFailures(t *testing.T) {
	var gets, posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		posts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"fallback"}`))
	}))
	defer server.Close()
	client := httpclient.NewHttpClientWithClient(server.Client())
	defer client.CloseIdleConnections()
	ws := responses.NewWebSocketExecutor(client)
	defer ws.Close()
	transport := responses.NewTransportExecutor(client, ws, false)
	service := new(biz.ChannelService)
	key := biz.WebSocketScope{ChannelID: 1, Model: "m"}
	policy := &httpclient.ResponsesWebSocketPolicy{HTTPURL: server.URL, BeginDial: func(ctx context.Context) (func(httpclient.WebSocketObservation), error) {
		return service.BeginWebSocketDial(ctx, key, true)
	}}
	ctx, cancel := context.WithTimeout(shared.WithResponsesWebSocket(t.Context()), 5*time.Second)
	defer cancel()
	var fallback string
	req := &httpclient.Request{URL: server.URL, Method: http.MethodPost, ResponsesWebSocket: policy, Body: []byte(`{"input":"test"}`), OnTransportSelected: func(protocol, reason string) {
		if protocol == responses.TransportHTTP {
			fallback = reason
		}
	}}
	// Gorilla validates its own headers before any TCP attempt. This must
	// settle the trial even on requests with no trace sink.
	req.Headers = http.Header{"Sec-Websocket-Key": {"duplicate"}}
	for range 3 {
		_, err := transport.Do(ctx, req)
		require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
		require.NotErrorIs(t, err, httpclient.ErrWebSocketDialProtected)
		require.ErrorContains(t, err, "duplicate header")
	}
	require.Zero(t, gets.Load())
	require.Zero(t, posts.Load())
	req.Headers = nil
	for range 3 {
		fallback = ""
		req.TransportTrace = new(httpclient.TransportTrace)
		_, err := transport.Do(ctx, req)
		require.NoError(t, err)
		require.Equal(t, "websocket_handshake_failed", fallback)
		require.Equal(t, http.StatusServiceUnavailable, req.TransportTrace.Snapshot().WebSocket.Dial.Status)
	}
	fallback = ""
	req.TransportTrace = new(httpclient.TransportTrace)
	_, err := transport.Do(ctx, req)
	require.NoError(t, err)
	require.Equal(t, "websocket_dial_protected", fallback)
	dial := req.TransportTrace.Snapshot().WebSocket.Dial
	require.Positive(t, dial.ProtectedMs)
	require.Nil(t, dial.TCPUs)
	require.EqualValues(t, 3, gets.Load())
	require.EqualValues(t, 4, posts.Load())
}
