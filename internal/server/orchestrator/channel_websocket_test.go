package orchestrator

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestChannelWebSocketRealDialProtection(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		status                    int
		body                      string
		probe, timeout, protected bool
	}{
		{name: "ws only 503", status: 503, protected: true},
		{name: "ws only timeout", timeout: true, protected: true},
		{name: "probe 503", status: 503, probe: true},
		{name: "other 500", status: 500},
		{name: "detailed 400", status: 400, body: `{"error":{"message":"invalid model"}}`},
		{name: "blank 400", status: 400, protected: true},
		{name: "Bad Request 400", status: 400, body: "Bad Request", protected: true},
		{name: "auth 401", status: 401},
		{name: "rate 429", status: 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets, posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					posts.Add(1)
					w.WriteHeader(http.StatusOK)
					return
				}
				gets.Add(1)
				if tc.timeout {
					select {
					case <-r.Context().Done():
					case <-time.After(150 * time.Millisecond):
					}
					return
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			out, err := responses.NewOutboundTransformerWithConfig(&responses.Config{BaseURL: server.URL, Transport: responses.TransportWebSocket, APIKeyProvider: auth.NewStaticKeyProvider("fixture")})
			require.NoError(t, err)
			t.Cleanup(out.Stop)
			ch := &biz.Channel{Channel: &ent.Channel{ID: 1, BaseURL: server.URL, Settings: &objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportWSOnly}}}
			p := &PersistentOutboundTransformer{state: &PersistenceState{CurrentCandidate: &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "m"}}}, ChannelService: new(biz.ChannelService)}}
			ctx := shared.WithResponsesWebSocket(t.Context())
			if tc.probe {
				ctx = context.WithValue(ctx, wsProbeKey{}, new(wsProbe))
			}
			executor := out.CustomizeExecutor(httpclient.NewHttpClientWithClient(server.Client()))
			for attempt := range 4 {
				raw := &httpclient.Request{Method: http.MethodPost, URL: out.ResponsesURL(), APIFormat: "openai/responses-ws", Body: []byte(`{"model":"m","input":"hello"}`)}
				require.NoError(t, p.configureWebSocket(ctx, raw, &ent.RequestExecution{Selection: &objects.RequestExecutionSelection{}}))
				if tc.probe {
					require.Nil(t, raw.ResponsesWebSocket.BeginDial)
				} else {
					require.NotNil(t, raw.ResponsesWebSocket.BeginDial)
				}
				if tc.timeout {
					raw.ResponsesWebSocket.HandshakeTimeout = 15 * time.Millisecond
				}
				_, err := executor.DoStream(ctx, raw)
				require.Error(t, err)
				if attempt == 3 && tc.protected {
					require.ErrorIs(t, err, httpclient.ErrWebSocketDialProtected)
					require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
					require.True(t, isLocalAdmissionError(err))
				} else {
					require.NotErrorIs(t, err, httpclient.ErrWebSocketDialProtected)
					require.False(t, isLocalAdmissionError(err), "a real handshake failure retains its own upstream attribution")
				}
			}
			if tc.protected {
				require.EqualValues(t, 3, gets.Load())
			} else {
				require.EqualValues(t, 4, gets.Load())
			}
			require.Zero(t, posts.Load(), "WS-only and explicit probes never fallback")
		})
	}
}

func TestChannelWebSocketAcceptedReleasesDialTrialBeforeTerminal(t *testing.T) {
	var gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	out, err := responses.NewOutboundTransformerWithConfig(&responses.Config{BaseURL: server.URL, Transport: responses.TransportWebSocket, APIKeyProvider: auth.NewStaticKeyProvider("fixture")})
	require.NoError(t, err)
	t.Cleanup(out.Stop)
	ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: &objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportWSOnly}}}
	service := new(biz.ChannelService)
	p := &PersistentOutboundTransformer{state: &PersistenceState{ChannelService: service, CurrentCandidate: &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "m"}}}}}
	ctx := shared.WithResponsesWebSocket(t.Context())
	executor := out.CustomizeExecutor(httpclient.NewHttpClientWithClient(server.Client()))
	for i := range 2 {
		raw := &httpclient.Request{Method: http.MethodPost, URL: out.ResponsesURL(), APIFormat: "openai/responses-ws", Body: []byte(`{"model":"m","input":"hello"}`)}
		require.NoError(t, p.configureWebSocket(ctx, raw, &ent.RequestExecution{ID: i + 1, CreatedAt: time.Now(), Selection: &objects.RequestExecutionSelection{}}))
		stream, err := executor.DoStream(ctx, raw)
		require.NoError(t, err)
		t.Cleanup(func() { _ = stream.Close() })
	}
	require.EqualValues(t, 2, gets.Load())
	require.Equal(t, "handshake_only", service.LatestWebSocketEvidence(ch, "m").State, "accepted is visible without claiming model verification")
}

func TestChannelWebSocketWithoutSnapshotRequiresMatchingLiveGeneration(t *testing.T) {
	for _, tc := range []struct {
		name           string
		generation     uint64
		live, snapshot bool
	}{
		{"live no snapshot", 1, true, false}, {"changed generation", 2, true, false}, {"dead no snapshot", 1, false, false}, {"snapshot survives dead socket", 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lane := shared.NewResponsesLane("native", shared.NewResponsesBudget(1<<20))
			t.Cleanup(lane.Close)
			origin := shared.ResponsesOrigin{ChannelID: 1, Model: "m", Format: "openai/responses-ws", Endpoint: "https://fixture.invalid/v1/responses", Generation: 1}
			owner := shared.ResponsesRecord{ID: "parent", Origin: origin}
			if tc.snapshot {
				owner.Snapshot = shared.NewResponsesSnapshot(nil, nil, nil)
			}
			lane.Remember(owner)
			require.True(t, lane.RegisterLease(origin, func(string) bool { return tc.live }, func() {}))
			attempt := new(shared.ResponsesAttempt)
			current := origin
			current.Generation = tc.generation
			attempt.SetOrigin(current)
			ctx := shared.WithResponsesAttempt(shared.WithResponsesWebSocket(t.Context()), attempt)
			ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: &objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportPreferWS, ModelProtocols: []objects.ModelProtocol{{Model: "m", APIFormats: []string{"openai/responses-ws", "openai/responses"}}}}}}
			service := new(biz.ChannelService)
			p := &PersistentOutboundTransformer{state: &PersistenceState{ChannelService: service, CurrentCandidate: &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "m"}}}, ResponsesContinuation: &responsesContinuation{owner: &owner, lane: lane, previous: "parent"}}}
			raw := &httpclient.Request{URL: origin.Endpoint, APIFormat: origin.Format, Body: []byte(`{"model":"m","previous_response_id":"parent","input":"delta"}`)}
			key := biz.WebSocketScope{ChannelID: ch.ID, Profile: ch.WebSocketProfile(), Model: "m", EndpointRef: biz.ResponsesUpstreamRef(raw.URL, raw.Headers), CredentialRef: responses.WebSocketCredentialIdentity(raw)}
			service.RecordWebSocketObservation(key, "m", raw.URL, "", "traffic", time.Now().Add(-time.Minute), 1, httpclient.WebSocketObservation{Stage: "handshake", Reason: "upgrade_rejected"})
			err := p.configureWebSocket(ctx, raw, &ent.RequestExecution{Selection: &objects.RequestExecutionSelection{}})
			require.NoError(t, err)
			require.Equal(t, 8*time.Second, raw.ResponsesWebSocket.HandshakeTimeout)
			if tc.snapshot {
				require.Empty(t, raw.ResponsesWebSocket.HTTPReason, "a retained snapshot registers recovery despite the saved rejection and dead socket")
				require.NotNil(t, raw.ResponsesWebSocket.RestoreBeforeWrite)
				require.True(t, raw.ResponsesWebSocket.NativeOnly)
			} else {
				require.Nil(t, raw.ResponsesWebSocket.RestoreBeforeWrite)
				if tc.live && tc.generation == 1 {
					require.Empty(t, raw.ResponsesWebSocket.HTTPReason, "matching live generation bypasses the saved protocol rejection")
				} else {
					require.Equal(t, "websocket_temporarily_unavailable", raw.ResponsesWebSocket.HTTPReason)
				}
			}
		})
	}
}

func TestChannelWebSocketColdWSOnlyConcurrentDialUsesOneTrial(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gets.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(server.Close)
	var released atomic.Bool
	unblock := func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	}
	t.Cleanup(unblock)
	out, err := responses.NewOutboundTransformerWithConfig(&responses.Config{BaseURL: server.URL, Transport: responses.TransportWebSocket, APIKeyProvider: auth.NewStaticKeyProvider("fixture")})
	require.NoError(t, err)
	t.Cleanup(out.Stop)
	ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: &objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportWSOnly}}}
	p := &PersistentOutboundTransformer{state: &PersistenceState{ChannelService: new(biz.ChannelService), CurrentCandidate: &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "m"}}}}}
	ctx, cancel := context.WithCancel(shared.WithResponsesWebSocket(t.Context()))
	t.Cleanup(cancel)
	makeRequest := func() *httpclient.Request {
		raw := &httpclient.Request{Method: http.MethodPost, URL: out.ResponsesURL(), APIFormat: "openai/responses-ws", Body: []byte(`{"model":"m","input":"hello"}`)}
		require.NoError(t, p.configureWebSocket(ctx, raw, &ent.RequestExecution{Selection: &objects.RequestExecutionSelection{}}))
		return raw
	}
	first, second := makeRequest(), makeRequest()
	executor := out.CustomizeExecutor(httpclient.NewHttpClientWithClient(server.Client()))
	done := make(chan error, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Errorf("dial worker panic: %v", recovered)
				done <- fmt.Errorf("dial worker panic: %v", recovered)
			}
		}()
		stream, err := executor.DoStream(ctx, first)
		if err == nil {
			err = stream.Close()
		}
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first physical handshake did not start")
	}
	_, err = executor.DoStream(ctx, second)
	require.ErrorIs(t, err, httpclient.ErrWebSocketDialProtected)
	require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
	require.NotErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
	require.EqualValues(t, 1, gets.Load(), "cold WS-only route admits a single real discovery handshake")
	unblock()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("accepted discovery did not finish")
	}
}

func TestChannelWebSocketObservationUsesPersistedExecutionOrder(t *testing.T) {
	for _, sameTime := range []bool{false, true} {
		t.Run(fmt.Sprint(sameTime), func(t *testing.T) {
			service := new(biz.ChannelService)
			ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: &objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportWSOnly}}}
			p := &PersistentOutboundTransformer{state: &PersistenceState{ChannelService: service, CurrentCandidate: &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "m"}}}}}
			at := time.Now().UTC().Truncate(time.Microsecond)
			newer := at.Add(time.Second)
			if sameTime {
				newer = at
			}
			configure := func(id int, created time.Time) *httpclient.ResponsesWebSocketPolicy {
				raw := &httpclient.Request{URL: "https://fixture.invalid/responses", APIFormat: "openai/responses-ws", Body: []byte(`{"model":"m","input":"hello"}`)}
				require.NoError(t, p.configureWebSocket(shared.WithResponsesWebSocket(t.Context()), raw, &ent.RequestExecution{ID: id, CreatedAt: created, Selection: &objects.RequestExecutionSelection{}}))
				return raw.ResponsesWebSocket
			}
			// The newer persisted execution reaches configuration first; delayed
			// request-channel bookkeeping lets the older execution arrive last.
			newPolicy, oldPolicy := configure(20, newer), configure(10, at)
			newPolicy.Observe(httpclient.WebSocketObservation{Stage: "handshake", Reason: "upgrade_rejected"})
			oldPolicy.Observe(httpclient.WebSocketObservation{Stage: "model", Reason: "verified"})
			require.Equal(t, "unavailable", service.LatestWebSocketEvidence(ch, "m").State)
		})
	}
}

func TestChannelWebSocketHTTPContinuationKeepsLazyRestore(t *testing.T) {
	owner := &shared.ResponsesRecord{ID: "parent", Origin: shared.ResponsesOrigin{ChannelID: 1, Format: "openai/responses-ws", Model: "m", Generation: 1}}
	ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: &objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportPreferWS}}}
	p := &PersistentOutboundTransformer{state: &PersistenceState{ChannelService: new(biz.ChannelService), CurrentCandidate: &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "m"}}}, ResponsesContinuation: &responsesContinuation{owner: owner, previous: "parent"}}}
	raw := &httpclient.Request{URL: "https://fixture.invalid/v1/responses", APIFormat: "openai/responses-ws", Body: []byte(`{"model":"m","previous_response_id":"parent","input":"delta"}`)}
	require.NoError(t, p.configureWebSocket(shared.WithResponsesAPI(t.Context()), raw, &ent.RequestExecution{Selection: &objects.RequestExecutionSelection{}}))
	require.True(t, raw.ResponsesWebSocket.NativeOnly)
	require.True(t, raw.ResponsesWebSocket.VerifiedHTTP)
	require.NotNil(t, raw.ResponsesWebSocket.RestoreBeforeWrite, "HTTP history is loaded lazily only if transport recovery becomes necessary")
}
