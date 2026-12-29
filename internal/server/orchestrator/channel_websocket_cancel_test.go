package orchestrator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestChannelWebSocketParentCancellationDoesNotCountRealHandshake(t *testing.T) {
	service := new(biz.ChannelService)
	for range 3 {
		ctx, cancel := context.WithCancel(shared.WithResponsesWebSocket(t.Context()))
		var gets atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gets.Add(1)
			cancel()
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		out, err := responses.NewOutboundTransformerWithConfig(&responses.Config{BaseURL: server.URL, Transport: responses.TransportWebSocket, APIKeyProvider: auth.NewStaticKeyProvider("fixture")})
		require.NoError(t, err)
		ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: &objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportWSOnly}}}
		p := &PersistentOutboundTransformer{state: &PersistenceState{ChannelService: service, CurrentCandidate: &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "m"}}}}}
		raw := &httpclient.Request{Method: http.MethodPost, URL: out.ResponsesURL(), APIFormat: "openai/responses-ws", Body: []byte(`{"model":"m","input":"hello"}`)}
		execution := &ent.RequestExecution{Selection: &objects.RequestExecutionSelection{}}
		require.NoError(t, p.configureWebSocket(ctx, raw, execution))
		_, err = out.CustomizeExecutor(httpclient.NewHttpClientWithClient(server.Client())).DoStream(ctx, raw)
		require.Error(t, err)
		require.EqualValues(t, 1, gets.Load())
		finish, err := raw.ResponsesWebSocket.BeginDial(t.Context())
		require.NoError(t, err, "canceled real dial must release its discovery token")
		finish(httpclient.WebSocketObservation{Stage: "handshake", Reason: "other", Status: 500})
		key := biz.WebSocketScope{ChannelID: 1, Profile: ch.WebSocketProfile(), Model: "m", EndpointRef: execution.Selection.WebSocketEndpoint, CredentialRef: execution.Selection.WebSocketIdentity}
		// Two real counted failures after the canceled dial must still be
		// insufficient for the three-failure protection threshold.
		for range 2 {
			complete, err := service.BeginWebSocketDial(t.Context(), key, true)
			require.NoError(t, err)
			complete(httpclient.WebSocketObservation{Stage: "handshake", Reason: "timeout"})
		}
		complete, err := service.BeginWebSocketDial(t.Context(), key, true)
		require.NoError(t, err)
		complete(httpclient.WebSocketObservation{Stage: "handshake", Reason: "accepted"})
		cancel()
		out.Stop()
		server.Close()
	}
}
