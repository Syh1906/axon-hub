package orchestrator

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestChannelWebSocketRealNativeReuseWithoutSnapshotDuringDialProtection(t *testing.T) {
	var rejectNew atomic.Bool
	var gets, frames atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		if rejectNew.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			turn := frames.Add(1)
			if turn == 2 && gjson.GetBytes(body, "previous_response_id").Str != "parent" {
				t.Error("healthy delta lost its native parent")
			}
			if conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"parent","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}}`)) != nil {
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
	client := httpclient.NewHttpClientWithClient(server.Client())
	t.Cleanup(client.CloseIdleConnections)
	executor := out.CustomizeExecutor(client)
	lane := shared.NewResponsesLane("native", shared.NewResponsesBudget(1))
	t.Cleanup(lane.Close)
	attempt := new(shared.ResponsesAttempt)
	ctx := shared.WithResponsesAttempt(shared.WithSessionScope(shared.WithResponsesLane(shared.WithResponsesWebSocket(t.Context()), lane), "project:1:key:1"), attempt)
	raw := &httpclient.Request{Method: http.MethodPost, URL: out.ResponsesURL(), APIFormat: "openai/responses-ws", Body: []byte(`{"model":"m","input":"root"}`)}
	attempt.SetOrigin(shared.ResponsesOrigin{ChannelID: 1, Endpoint: raw.URL, Format: raw.APIFormat, Model: "m", Auth: responses.ContinuationAuthIdentity(raw)})
	require.NoError(t, p.configureWebSocket(ctx, raw, &ent.RequestExecution{Selection: &objects.RequestExecutionSelection{}}))
	stream, err := executor.DoStream(ctx, raw)
	require.NoError(t, err)
	for stream.Next() {
	}
	require.NoError(t, stream.Err())
	require.NoError(t, stream.Close())
	owner := shared.ResponsesRecord{ID: "parent", Origin: attempt.Origin()}
	lane.Remember(owner)
	require.Nil(t, lane.Record().Snapshot)
	require.True(t, lane.CanContinue(owner))
	rejectNew.Store(true)
	for i := range 3 {
		otherLane := shared.NewResponsesLane(string(rune('a'+i)), shared.NewResponsesBudget(1))
		otherCtx := shared.WithSessionScope(shared.WithResponsesLane(shared.WithResponsesWebSocket(t.Context()), otherLane), "project:1:key:1")
		request := &httpclient.Request{Method: http.MethodPost, URL: out.ResponsesURL(), APIFormat: "openai/responses-ws", Body: []byte(`{"model":"m","input":"independent"}`)}
		require.NoError(t, p.configureWebSocket(otherCtx, request, &ent.RequestExecution{Selection: &objects.RequestExecutionSelection{}}))
		_, err := executor.DoStream(otherCtx, request)
		require.Error(t, err)
		require.NotErrorIs(t, err, httpclient.ErrWebSocketDialProtected)
		var handshake *httpclient.Error
		require.ErrorAs(t, err, &handshake)
		require.Equal(t, http.StatusServiceUnavailable, handshake.StatusCode)
		otherLane.Close()
	}
	raw.Body = []byte(`{"model":"m","previous_response_id":"parent","input":"delta"}`)
	turn := newResponsesContinuation(nil, raw.Body)
	turn.owner, turn.lane = &owner, lane
	p.state.ResponsesContinuation = turn
	require.NoError(t, p.configureWebSocket(ctx, raw, &ent.RequestExecution{Selection: &objects.RequestExecutionSelection{}}))
	require.Nil(t, raw.ResponsesWebSocket.RestoreBeforeWrite)
	_, err = raw.ResponsesWebSocket.BeginDial(ctx)
	require.ErrorIs(t, err, httpclient.ErrWebSocketDialProtected)
	stream, err = executor.DoStream(ctx, raw)
	require.NoError(t, err)
	for stream.Next() {
	}
	require.NoError(t, stream.Err())
	require.NoError(t, stream.Close())
	require.EqualValues(t, 4, gets.Load(), "native reuse must not enter new-dial admission")
	require.EqualValues(t, 2, frames.Load())
}
