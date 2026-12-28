package responses

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestWebSocketStatuslessTerminalContinuesOnSameConnection(t *testing.T) {
	for _, kind := range []string{"response.completed", "response.done"} {
		t.Run(kind, func(t *testing.T) {
			var connections atomic.Int32
			frames := make(chan []byte, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				connections.Add(1)
				for _, id := range []string{"parent", "child"} {
					_, frame, err := conn.ReadMessage()
					if err != nil {
						return
					}
					frames <- frame
					if conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"`+kind+`","response":{"id":"`+id+`","output":[{"type":"message","content":"answer"}]}}`)) != nil {
						return
					}
				}
			}))
			t.Cleanup(server.Close)
			executor := NewWebSocketExecutor(nil)
			t.Cleanup(func() { require.NoError(t, executor.Close()) })
			lane := shared.NewResponsesLane("terminal", shared.NewResponsesBudget(4096))
			t.Cleanup(lane.Close)
			ctx := shared.WithResponsesLane(shared.WithResponsesWebSocket(webSocketTestContext()), lane)
			for _, body := range []string{`{"input":"root"}`, `{"previous_response_id":"parent","input":[{"role":"user","content":"delta"}]}`} {
				stream, err := executor.DoStream(shared.WithResponsesAttempt(ctx, &shared.ResponsesAttempt{}), &httpclient.Request{URL: server.URL, Body: []byte(body)})
				require.NoError(t, err)
				require.True(t, stream.Next())
				require.False(t, stream.Next())
				require.NoError(t, stream.Err())
				require.NoError(t, stream.Close())
			}
			require.EqualValues(t, 1, connections.Load())
			<-frames
			second := <-frames
			require.Equal(t, "parent", gjson.GetBytes(second, "previous_response_id").Str)
			require.JSONEq(t, `[{"role":"user","content":"delta"}]`, gjson.GetBytes(second, "input").Raw)
		})
	}
}

func TestWebSocketHistoryRejectsNonSuccessTerminals(t *testing.T) {
	for _, raw := range []string{
		`{"type":"response.failed","response":{"id":"r"}}`,
		`{"type":"response.done","response":{"id":"r","status":"failed"}}`,
		`{"type":"response.completed","response":{"id":"r","status":"incomplete"}}`,
		`{"type":"response.completed","response":{"id":"r","status":""}}`,
		`{"type":"response.done","response":{"output":[]}}`,
		`{"type":"response.done","response":{"id":"r","status":false}}`,
	} {
		require.Empty(t, responseIDFromWebSocketEvent([]byte(raw)), raw)
	}
}
