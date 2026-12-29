package orchestrator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestChannelWebSocketRealHandshakeBudgetLearnsBeforeModelCompletion(t *testing.T) {
	for _, probe := range []bool{false, true} {
		t.Run(map[bool]string{false: "traffic", true: "probe"}[probe], func(t *testing.T) {
			var gets atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gets.Add(1)
				select {
				case <-time.After(20 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				for {
					if _, _, err = conn.ReadMessage(); err != nil {
						return
					}
				}
			}))
			t.Cleanup(server.Close)
			out, err := responses.NewOutboundTransformerWithConfig(&responses.Config{BaseURL: server.URL, Transport: responses.TransportWebSocket, APIKeyProvider: auth.NewStaticKeyProvider("fixture")})
			require.NoError(t, err)
			t.Cleanup(out.Stop)
			settings := &objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportPreferWS, ModelProtocols: []objects.ModelProtocol{{Model: "m", APIFormats: []string{"openai/responses-ws", "openai/responses"}}}}
			ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: settings}}
			service := new(biz.ChannelService)
			p := &PersistentOutboundTransformer{state: &PersistenceState{ChannelService: service, CurrentCandidate: &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "m"}}}}}
			ctx := shared.WithResponsesWebSocket(t.Context())
			if probe {
				ctx = context.WithValue(ctx, wsProbeKey{}, new(wsProbe))
			}
			configure := func() *httpclient.Request {
				raw := &httpclient.Request{Method: http.MethodPost, URL: out.ResponsesURL(), APIFormat: "openai/responses-ws", Body: []byte(`{"model":"m","input":"hello"}`)}
				require.NoError(t, p.configureWebSocket(ctx, raw, &ent.RequestExecution{ID: 1, CreatedAt: time.Now(), Selection: &objects.RequestExecutionSelection{}}))
				return raw
			}
			first := configure()
			require.Equal(t, 8*time.Second, first.ResponsesWebSocket.HandshakeTimeout)
			client := httpclient.NewHttpClientWithClient(server.Client())
			t.Cleanup(client.CloseIdleConnections)
			stream, err := out.CustomizeExecutor(client).DoStream(ctx, first)
			require.NoError(t, err)
			t.Cleanup(func() { _ = stream.Close() })
			second := configure()
			modern, legacy := 5*time.Second, 2*time.Second
			if probe {
				modern, legacy = 8*time.Second, 3*time.Second
			}
			require.Equal(t, modern, second.ResponsesWebSocket.HandshakeTimeout)
			require.Equal(t, "handshake_only", service.LatestWebSocketEvidence(ch, "m").State, "handshake statistics do not certify a completed model response")
			settings.ResponsesHandshakeLegacy = new(true)
			rolledBack := configure()
			require.Equal(t, legacy, rolledBack.ResponsesWebSocket.HandshakeTimeout)
			require.Equal(t, 8*time.Second, first.ResponsesWebSocket.HandshakeTimeout, "in-flight policy keeps its original budget")
			settings.ResponsesHandshakeLegacy = new(false)
			require.Equal(t, modern, configure().ResponsesWebSocket.HandshakeTimeout)
			require.EqualValues(t, 1, gets.Load(), "configuration and rollback do not initiate extra handshakes")
		})
	}
}

func TestChannelWebSocketRealHandshakeTimeoutRaisesBudgetButParentDoesNot(t *testing.T) {
	var gets atomic.Int32
	var accept atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		if !accept.Load() {
			select {
			case <-r.Context().Done():
			case <-time.After(200 * time.Millisecond):
			}
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err = conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	out, err := responses.NewOutboundTransformerWithConfig(&responses.Config{BaseURL: server.URL, Transport: responses.TransportWebSocket, APIKeyProvider: auth.NewStaticKeyProvider("fixture")})
	require.NoError(t, err)
	t.Cleanup(out.Stop)
	ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: &objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportPreferWS, ModelProtocols: []objects.ModelProtocol{{Model: "m", APIFormats: []string{"openai/responses-ws", "openai/responses"}}}}}}
	service := new(biz.ChannelService)
	p := &PersistentOutboundTransformer{state: &PersistenceState{ChannelService: service, CurrentCandidate: &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "m"}}}}}
	ctx := shared.WithResponsesWebSocket(t.Context())
	configure := func(requestCtx context.Context) *httpclient.Request {
		raw := &httpclient.Request{Method: http.MethodPost, URL: out.ResponsesURL(), APIFormat: "openai/responses-ws", Body: []byte(`{"model":"m","input":"hello"}`)}
		require.NoError(t, p.configureWebSocket(requestCtx, raw, &ent.RequestExecution{ID: 1, CreatedAt: time.Now(), Selection: &objects.RequestExecutionSelection{}}))
		raw.ResponsesWebSocket.NativeOnly = true
		return raw
	}
	client := httpclient.NewHttpClientWithClient(server.Client())
	t.Cleanup(client.CloseIdleConnections)
	executor := out.CustomizeExecutor(client)
	parent, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	raw := configure(parent)
	_, err = executor.DoStream(parent, raw)
	cancel()
	require.Error(t, err)
	require.NotErrorIs(t, err, httpclient.ErrWebSocketDialProtected)
	require.Equal(t, 8*time.Second, configure(ctx).ResponsesWebSocket.HandshakeTimeout)
	for _, expected := range []time.Duration{10 * time.Second, 12 * time.Second} {
		raw = configure(ctx)
		// Scale the real timeout only; adaptation still uses the production
		// budget state rather than pretending this 15ms fixture is a sample.
		raw.ResponsesWebSocket.HandshakeTimeout = 15 * time.Millisecond
		_, err = executor.DoStream(ctx, raw)
		require.Error(t, err)
		require.Equal(t, expected, configure(ctx).ResponsesWebSocket.HandshakeTimeout)
	}
	accept.Store(true)
	raw = configure(ctx)
	stream, err := executor.DoStream(ctx, raw)
	require.NoError(t, err)
	t.Cleanup(func() { _ = stream.Close() })
	require.Equal(t, 5*time.Second, configure(ctx).ResponsesWebSocket.HandshakeTimeout)
	require.Equal(t, "handshake_only", service.LatestWebSocketEvidence(ch, "m").State)
	require.EqualValues(t, 4, gets.Load())
}

func TestChannelWebSocketRealLegacyTimeoutDoesNotRaiseModernBudget(t *testing.T) {
	settings := &objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportPreferWS, ResponsesHandshakeLegacy: new(true), ModelProtocols: []objects.ModelProtocol{{Model: "m", APIFormats: []string{"openai/responses-ws", "openai/responses"}}}}
	var gets atomic.Int32
	updated := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		// BeginDial has already captured the policy used for this handshake.
		settings.ResponsesHandshakeLegacy = new(false)
		close(updated)
		select {
		case <-r.Context().Done():
		case <-time.After(200 * time.Millisecond):
		}
	}))
	t.Cleanup(server.Close)
	out, err := responses.NewOutboundTransformerWithConfig(&responses.Config{BaseURL: server.URL, Transport: responses.TransportWebSocket, APIKeyProvider: auth.NewStaticKeyProvider("fixture")})
	require.NoError(t, err)
	t.Cleanup(out.Stop)
	ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: settings}}
	service := new(biz.ChannelService)
	p := &PersistentOutboundTransformer{state: &PersistenceState{ChannelService: service, CurrentCandidate: &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "m"}}}}}
	ctx := shared.WithResponsesAPI(t.Context())
	configure := func() *httpclient.Request {
		raw := &httpclient.Request{Method: http.MethodPost, URL: out.ResponsesURL(), APIFormat: "openai/responses-ws", Body: []byte(`{"model":"m","input":"hello"}`)}
		require.NoError(t, p.configureWebSocket(ctx, raw, &ent.RequestExecution{ID: 1, CreatedAt: time.Now(), Selection: &objects.RequestExecutionSelection{}}))
		return raw
	}
	raw := configure()
	require.Equal(t, 3*time.Second, raw.ResponsesWebSocket.HandshakeTimeout)
	raw.ResponsesWebSocket.HandshakeTimeout = 15 * time.Millisecond
	raw.ResponsesWebSocket.NativeOnly = true
	client := httpclient.NewHttpClientWithClient(server.Client())
	t.Cleanup(client.CloseIdleConnections)
	_, err = out.CustomizeExecutor(client).DoStream(ctx, raw)
	require.Error(t, err)
	require.EqualValues(t, 1, gets.Load())
	select {
	case <-updated:
	case <-time.After(time.Second):
		t.Fatal("handshake did not apply the channel update")
	}
	require.Equal(t, 8*time.Second, configure().ResponsesWebSocket.HandshakeTimeout, "a legacy handshake finishing after rollout does not inflate modern budget")
	settings.ResponsesHandshakeLegacy = new(true)
	require.Equal(t, 3*time.Second, configure().ResponsesWebSocket.HandshakeTimeout)
}

func TestChannelWebSocketTimeoutCalibrationRespectsRequestSource(t *testing.T) {
	for _, tc := range []struct {
		name               string
		httpSource, legacy bool
		mode               objects.ResponsesTransportMode
		wantBudget         time.Duration
		adaptive           bool
	}{
		{"HTTP bridge WS only", true, false, objects.ResponsesTransportWSOnly, 8 * time.Second, true},
		{"native WS only", false, false, objects.ResponsesTransportWSOnly, 0, false},
		{"HTTP bridge legacy WS only", true, true, objects.ResponsesTransportWSOnly, 3 * time.Second, false},
		{"native legacy WS only", false, true, objects.ResponsesTransportWSOnly, 0, false},
		{"native prefer WS", false, false, objects.ResponsesTransportPreferWS, 8 * time.Second, true},
		{"HTTP prefer WS", true, false, objects.ResponsesTransportPreferWS, 8 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := &objects.ChannelSettings{ResponsesTransportMode: tc.mode, ResponsesHandshakeLegacy: new(tc.legacy), ModelProtocols: []objects.ModelProtocol{{Model: "m", APIFormats: []string{"openai/responses-ws", "openai/responses"}}}}
			ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: settings}}
			service := new(biz.ChannelService)
			p := &PersistentOutboundTransformer{state: &PersistenceState{ChannelService: service, CurrentCandidate: &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "m"}}}}}
			ctx := shared.WithResponsesWebSocket(t.Context())
			if tc.httpSource {
				ctx = shared.WithResponsesAPI(t.Context())
			}
			raw := &httpclient.Request{URL: "https://fixture.invalid/responses", APIFormat: "openai/responses-ws", Body: []byte(`{"model":"m","input":"hello"}`)}
			execution := &ent.RequestExecution{ID: 1, CreatedAt: time.Now(), Selection: &objects.RequestExecutionSelection{}}
			require.NoError(t, p.configureWebSocket(ctx, raw, execution))
			require.Equal(t, tc.wantBudget, raw.ResponsesWebSocket.HandshakeTimeout)
			complete, err := raw.ResponsesWebSocket.BeginDial(ctx)
			require.NoError(t, err)
			// A channel update during the physical handshake must not reclassify
			// the deadline that was actually used by this attempt.
			settings.ResponsesHandshakeLegacy = new(!tc.legacy)
			complete(httpclient.WebSocketObservation{Stage: "handshake", Reason: "timeout", Handshake: time.Second})
			key := biz.WebSocketScope{ChannelID: 1, Profile: ch.WebSocketProfile(), Model: "m", EndpointRef: execution.Selection.WebSocketEndpoint, CredentialRef: execution.Selection.WebSocketIdentity}
			_, budget := service.WebSocketDecision(key, false)
			want := 8 * time.Second
			if tc.adaptive {
				want = 10 * time.Second
			}
			require.Equal(t, want, budget)
			settings.ResponsesHandshakeLegacy = new(false)
			require.NoError(t, p.configureWebSocket(ctx, raw, execution))
			if tc.wantBudget == 0 {
				require.Zero(t, raw.ResponsesWebSocket.HandshakeTimeout)
			} else {
				require.Equal(t, want, raw.ResponsesWebSocket.HandshakeTimeout)
			}
			settings.ResponsesHandshakeLegacy = new(true)
			require.NoError(t, p.configureWebSocket(ctx, raw, execution))
			if tc.wantBudget == 0 {
				require.Zero(t, raw.ResponsesWebSocket.HandshakeTimeout)
			} else {
				require.Equal(t, 3*time.Second, raw.ResponsesWebSocket.HandshakeTimeout)
			}
		})
	}
}

func TestChannelWebSocketHeartbeatPolicyScopeAndNativeBudget(t *testing.T) {
	settings := &objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportPreferWS, ModelProtocols: []objects.ModelProtocol{{Model: "m", APIFormats: []string{"openai/responses-ws", "openai/responses"}}}}
	ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: settings}}
	p := &PersistentOutboundTransformer{state: &PersistenceState{ChannelService: new(biz.ChannelService), CurrentCandidate: &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "m"}}}}}
	ctx := shared.WithResponsesWebSocket(t.Context())
	configure := func(requestCtx context.Context, model, endpoint, credential string) *httpclient.ResponsesWebSocketPolicy {
		raw := &httpclient.Request{URL: endpoint, APIFormat: "openai/responses-ws", Headers: http.Header{"Authorization": {credential}}, Body: []byte(`{"model":"` + model + `","input":"hello"}`)}
		require.NoError(t, p.configureWebSocket(requestCtx, raw, &ent.RequestExecution{Selection: &objects.RequestExecutionSelection{}}))
		return raw.ResponsesWebSocket
	}
	const endpoint, credential = "https://fixture.invalid/responses?secret=private", "Bearer private"
	disabled := configure(ctx, "m", endpoint, credential)
	require.Empty(t, disabled.HeartbeatScope)
	require.False(t, disabled.NamedStream)
	settings.ResponsesHeartbeat = objects.ResponsesHeartbeatMode("observe")
	observed := configure(ctx, "m", endpoint, credential)
	require.Equal(t, "observe", observed.HeartbeatMode)
	require.Len(t, observed.HeartbeatScope, 64)
	require.False(t, strings.Contains(observed.HeartbeatScope, "private"))
	require.Equal(t, observed.HeartbeatScope, configure(ctx, "other", endpoint, credential).HeartbeatScope, "compatibility evidence is shared across models of one endpoint and credential")
	require.NotEqual(t, observed.HeartbeatScope, configure(ctx, "m", endpoint, "Bearer another").HeartbeatScope)
	require.NotEqual(t, observed.HeartbeatScope, configure(ctx, "m", "https://other.invalid/responses", credential).HeartbeatScope)
	ch.ID = 2
	require.NotEqual(t, observed.HeartbeatScope, configure(ctx, "m", endpoint, credential).HeartbeatScope)
	named := contexts.WithResponsesWebSocketTurn(ctx, contexts.ResponsesWebSocketTurn{StreamIDHash: "hash"})
	require.True(t, configure(named, "m", endpoint, credential).NamedStream)
	settings.ResponsesHeartbeat = objects.ResponsesHeartbeatMode("off")
	require.Empty(t, configure(ctx, "m", endpoint, credential).HeartbeatScope)
	settings.ResponsesTransportMode = objects.ResponsesTransportWSOnly
	require.Zero(t, configure(ctx, "m", endpoint, credential).HandshakeTimeout, "native WS-only retains the transport's original handshake deadline")
	settings.ResponsesHandshakeLegacy = new(true)
	require.Zero(t, configure(ctx, "m", endpoint, credential).HandshakeTimeout)
}
