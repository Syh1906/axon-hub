package orchestrator

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesLateRecoveryHandshakeFallback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		post   bool
	}{
		{"method not allowed", 405, true},
		{"temporarily unavailable", 503, true},
		{"authentication refused", 401, false},
		{"different endpoint", 405, false},
		{"changed credential", 405, false},
		{"ws only", 503, false},
		{"disabled http", 503, false},
		{"model forbids http", 405, false},
		{"model forbids ws", 405, false},
		{"missing snapshot", 405, false},
		{"media denied", 405, false},
		{"budget denied", 405, false},
		{"disconnect after frame", 101, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upgrades, frames, posts atomic.Int32
			var posted atomic.Pointer[[]byte]
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !websocket.IsWebSocketUpgrade(r) {
					posts.Add(1)
					assert.Equal(t, http.MethodPost, r.Method)
					assert.Equal(t, "Bearer fixture", r.Header.Get("Authorization"))
					body, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					posted.Store(&body)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"child\",\"status\":\"completed\",\"output\":[]}}\n\n")
					return
				}
				if upgrades.Add(1) > 1 && tc.status != http.StatusSwitchingProtocols {
					w.WriteHeader(tc.status)
					return
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if !assert.NoError(t, err) {
					return
				}
				defer conn.Close()
				_, frame, err := conn.ReadMessage()
				if !assert.NoError(t, err) {
					return
				}
				if frames.Add(1) > 1 {
					assert.False(t, gjson.GetBytes(frame, "previous_response_id").Exists())
					assert.Contains(t, string(frame), "follow-up")
					return
				}
				assert.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"parent","status":"completed","output":[]}}`)))
				_, _, _ = conn.ReadMessage()
			}))
			t.Cleanup(server.Close)
			const model = "gpt-6.3-astra"
			wsOut, err := responses.NewOutboundTransformerWithConfig(&responses.Config{BaseURL: server.URL, Transport: responses.TransportWebSocket, APIKeyProvider: auth.NewStaticKeyProvider("fixture")})
			require.NoError(t, err)
			t.Cleanup(wsOut.Stop)
			httpBase := server.URL
			settings := &objects.ChannelSettings{ModelProtocols: []objects.ModelProtocol{{Model: model, APIFormats: []string{"openai/responses-ws", "openai/responses"}}}}
			input := json.RawMessage(`{"role":"user","content":"root"}`)
			switch tc.name {
			case "different endpoint":
				httpBase += "/other"
			case "ws only":
				settings.ResponsesTransportMode = objects.ResponsesTransportWSOnly
			case "disabled http":
				settings.DisabledEndpoints = []string{"openai/responses"}
			case "model forbids http":
				settings.ModelProtocols[0].APIFormats = []string{"openai/responses-ws"}
			case "model forbids ws":
				settings.ModelProtocols[0].APIFormats = []string{"openai/responses"}
			case "media denied":
				input = json.RawMessage(`{"role":"user","content":[{"type":"input_audio","file_id":"private"}]}`)
			}
			httpOut, err := responses.NewOutboundTransformer(httpBase, "fixture")
			require.NoError(t, err)
			ch := &biz.Channel{Channel: &ent.Channel{ID: 1, BaseURL: server.URL, Settings: settings}, Outbounds: map[string]transformer.Outbound{"openai/responses-ws": wsOut, "openai/responses": httpOut}}
			exec := &ent.RequestExecution{ID: 2, Selection: &objects.RequestExecutionSelection{}, RequestBody: []byte(`{"_axon_payload":{"version":1,"state":"disabled"}}`)}
			state := &PersistenceState{
				CurrentCandidate: &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: model}}},
				ChannelService:   new(biz.ChannelService), RequestService: new(biz.RequestService), RequestExec: exec,
				ExecutionTransport: &executionTransport{}, LlmRequest: &llm.Request{Model: model}, OriginalModel: model,
			}
			ctx := t.Context()
			if tc.name == "budget denied" {
				budgetCtx, _, _, _, _, usage, key := setupBudgetRequest(t)
				ctx, state.APIKey, state.UsageLogService = budgetCtx, key, usage
				require.NoError(t, usage.BudgetService.Reserve(ctx, key.ProjectID, key.ID, 1, exec.ID, 1, nil))
				require.NoError(t, usage.BudgetService.MarkSent(ctx, exec.ID))
			}
			lane := shared.NewResponsesLane("late", shared.NewResponsesBudget(1<<20))
			t.Cleanup(lane.Close)
			attempt := &shared.ResponsesAttempt{}
			ctx = shared.WithResponsesAttempt(shared.WithSessionScope(shared.WithResponsesLane(shared.WithResponsesWebSocket(ctx), lane), "project:1:key:1"), attempt)
			client := httpclient.NewHttpClientWithClient(server.Client())
			t.Cleanup(client.CloseIdleConnections)
			executor := wsOut.CustomizeExecutor(client)
			raw := &httpclient.Request{Method: http.MethodPost, URL: wsOut.ResponsesURL(), APIFormat: "openai/responses-ws", Headers: http.Header{"Authorization": {"Bearer fixture"}}, Body: []byte(`{"model":"gpt-6.3-astra","input":[` + string(input) + `],"stream":true}`)}
			attempt.SetOrigin(shared.ResponsesOrigin{ChannelID: ch.ID, Model: model, Endpoint: raw.URL, Format: raw.APIFormat, Auth: responses.ContinuationAuthIdentity(raw)})
			first, err := executor.DoStream(ctx, raw)
			require.NoError(t, err)
			for first.Next() {
			}
			require.NoError(t, first.Err())
			require.NoError(t, first.Close())
			owner := shared.ResponsesRecord{ID: "parent", Origin: attempt.Origin(), Snapshot: shared.NewResponsesSnapshot(nil, []json.RawMessage{input}, nil)}
			lane.Remember(owner)
			require.True(t, lane.CanContinue(owner))

			raw.Body = []byte(`{"model":"gpt-6.3-astra","previous_response_id":"parent","input":[{"role":"user","content":"follow-up"}],"stream":true}`)
			raw.TransportTrace = new(httpclient.TransportTrace)
			turn := newResponsesContinuation(nil, raw.Body)
			turn.owner, turn.lane = &owner, lane
			state.ResponsesContinuation = turn
			p := &PersistentOutboundTransformer{state: state, wrapped: wsOut}
			require.NoError(t, p.configureWebSocket(ctx, raw, exec))
			require.True(t, raw.ResponsesWebSocket.NativeOnly)
			// The owning socket disappears only after transport policy has been fixed.
			lane.RetireLeases()
			switch tc.name {
			case "missing snapshot":
				lane.DropHistory("expired")
			case "changed credential":
				raw.Headers.Set("Authorization", "Bearer changed")
			}
			stream, err := executor.DoStream(ctx, raw)
			if err == nil {
				for stream.Next() {
				}
				err = stream.Err()
				_ = stream.Close()
			}
			size, compressed, mode, sent := raw.TransportTrace.UploadedPayload()
			if tc.post {
				require.NoError(t, err)
				require.EqualValues(t, 2, upgrades.Load())
				require.EqualValues(t, 1, frames.Load())
				require.EqualValues(t, 1, posts.Load())
				body := *posted.Load()
				require.False(t, gjson.GetBytes(body, "previous_response_id").Exists())
				require.Equal(t, "root", gjson.GetBytes(body, "input.0.content").String())
				require.Equal(t, "follow-up", gjson.GetBytes(body, "input.1.content").String())
				require.True(t, sent)
				require.Equal(t, len(body), size)
				require.Zero(t, compressed)
				require.Empty(t, mode)
				return
			}
			require.Error(t, err)
			require.Zero(t, posts.Load())
			if tc.name == "disconnect after frame" {
				require.EqualValues(t, 2, upgrades.Load())
				require.EqualValues(t, 2, frames.Load())
				require.True(t, sent)
				require.Equal(t, "full", mode)
				return
			}
			require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
			require.False(t, sent)
			require.EqualValues(t, 1, frames.Load())
			switch tc.name {
			case "budget denied":
				var denied *biz.BudgetDenied
				require.ErrorAs(t, err, &denied)
				require.Equal(t, "pricing_unavailable", denied.Reason)
				require.EqualValues(t, 1, upgrades.Load())
			case "media denied", "missing snapshot":
				require.EqualValues(t, 1, upgrades.Load())
			default:
				require.EqualValues(t, 2, upgrades.Load())
				var upstream *httpclient.Error
				require.ErrorAs(t, err, &upstream)
				require.Equal(t, tc.status, upstream.StatusCode)
			}
		})
	}
}
