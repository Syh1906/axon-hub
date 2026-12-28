package api

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestResponsesWebSocketStatuslessTerminalAcrossTransports(t *testing.T) {
	for _, protocol := range []string{"http", "websocket"} {
		for _, kind := range []string{"response.completed", "response.done"} {
			t.Run(protocol+"/"+kind, func(t *testing.T) {
				var connections, calls atomic.Int32
				frames := make(chan []byte, 2)
				terminal := func(body []byte) string {
					turn := calls.Add(1)
					if turn <= 2 {
						frames <- body
					}
					return fmt.Sprintf(`{"type":%q,"response":{"id":"resp_%d","model":"synthetic-model","object":"response","output":[{"type":"message","id":"msg_%d","role":"assistant","content":[{"type":"output_text","text":"answer-%d"}]}],"usage":{"input_tokens":4,"output_tokens":1,"total_tokens":5}}}`, kind, turn, turn, turn)
				}
				upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if protocol == "http" {
						body, err := readRequestBody(r)
						if err != nil {
							t.Error(err)
							return
						}
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, terminal(body))
						return
					}
					conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					connections.Add(1)
					for {
						_, body, err := conn.ReadMessage()
						if err != nil {
							return
						}
						if err := conn.WriteMessage(websocket.TextMessage, []byte(terminal(body))); err != nil {
							return
						}
					}
				}))
				db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(create *ent.ChannelCreate) {
					if protocol == "websocket" {
						create.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses-ws"}})
						create.SetSettings(&objects.ChannelSettings{ModelProtocols: []objects.ModelProtocol{{Model: "synthetic-model", APIFormats: []string{"openai/responses-ws"}}}})
					}
				})
				conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, handlers, project))
				for i, body := range []string{
					`{"type":"response.create","stream_id":"chat","model":"synthetic-model","store":false,"input":"first-question"}`,
					`{"type":"response.create","stream_id":"chat","model":"synthetic-model","store":false,"previous_response_id":"resp_1","input":"second-question"}`,
				} {
					event := responsesIntegrationTurn(t, conn, body)
					require.Equal(t, "response.completed", gjson.GetBytes(event, "type").Str, string(event))
					require.Equal(t, "chat", gjson.GetBytes(event, "stream_id").Str)
					require.Equal(t, fmt.Sprintf("resp_%d", i+1), gjson.GetBytes(event, "response.id").Str)
					require.Equal(t, fmt.Sprintf("answer-%d", i+1), gjson.GetBytes(event, "response.output.0.content.0.text").Str)
				}
				require.EqualValues(t, 2, calls.Load())
				require.Contains(t, string(<-frames), "first-question")
				second := <-frames
				require.Contains(t, string(second), "second-question")
				if protocol == "http" {
					require.False(t, gjson.GetBytes(second, "previous_response_id").Exists())
					require.Contains(t, string(second), "first-question")
					require.Contains(t, string(second), "answer-1")
				} else {
					require.EqualValues(t, 1, connections.Load())
					require.Equal(t, "resp_1", gjson.GetBytes(second, "previous_response_id").Str)
					require.NotContains(t, string(second), "first-question")
					require.NotContains(t, string(second), "answer-1")
				}
				ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
				require.Eventually(t, func() bool {
					completed, err := db.Request.Query().Where(request.StatusEQ(request.StatusCompleted)).Count(ctx)
					return err == nil && completed == 2
				}, 3*time.Second, 10*time.Millisecond, "both terminal frames must be acknowledged")
			})
		}
	}
}

func TestResponsesWebSocketSSECreatedIDCompletesWithoutAuthorizingHistory(t *testing.T) {
	var calls atomic.Int32
	upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `event: response.created
data: {"type":"response.created","response":{"id":"resp_created"}}

event: response.completed
data: {"type":"response.completed","response":{"status":"completed"}}

`)
	}))
	db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL)
	conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, handlers, project))
	first := responsesIntegrationTurn(t, conn, `{"type":"response.create","stream_id":"chat","model":"synthetic-model","store":false,"input":"question"}`)
	require.Equal(t, "response.completed", gjson.GetBytes(first, "type").Str, string(first))
	require.Equal(t, "chat", gjson.GetBytes(first, "stream_id").Str)
	require.Equal(t, "resp_created", gjson.GetBytes(first, "response.id").Str)
	require.Equal(t, "completed", gjson.GetBytes(first, "response.status").Str)

	// The synthesized ID completes the client event, but the provider never
	// supplied it in the terminal used to authenticate continuation history.
	next := responsesIntegrationTurn(t, conn, `{"type":"response.create","stream_id":"chat","model":"synthetic-model","store":false,"previous_response_id":"resp_created","input":"next"}`)
	require.Equal(t, "error", gjson.GetBytes(next, "type").Str, string(next))
	require.Equal(t, "chat", gjson.GetBytes(next, "stream_id").Str)
	require.Equal(t, "previous_response_not_found", gjson.GetBytes(next, "error.code").Str)
	require.EqualValues(t, 1, calls.Load())
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	require.Eventually(t, func() bool {
		completed, err := db.Request.Query().Where(request.StatusEQ(request.StatusCompleted)).Count(ctx)
		return err == nil && completed == 1
	}, 3*time.Second, 10*time.Millisecond, "the first terminal must be acknowledged")
}

func TestResponsesWebSocketAcknowledgesOnlySuccessfulAliases(t *testing.T) {
	for _, kind := range []string{"response.done", "response.completed"} {
		for _, tc := range []struct {
			response, want string
		}{
			{`{"id":"resp_1"}`, "response.completed"},
			{`{"id":"resp_1","status":"completed"}`, "response.completed"},
			{`{"id":"resp_1","status":"failed","error":{"code":"server_error"}}`, "response.failed"},
			{`{"id":"resp_1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}`, "response.incomplete"},
			{`{"id":"resp_1","status":"cancelled"}`, "response.failed"},
			{`{"id":"resp_1","status":""}`, "response.failed"},
			{`{"output":[]}`, "response.failed"},
		} {
			source := newResponsesWebSocketDeliveryStream(kind)
			data := []byte(`{"type":"` + kind + `","response":` + tc.response + `}`)
			source.Stream = streams.SliceStream([]*httpclient.StreamEvent{{Type: kind, Data: data}})
			var sent []byte
			writer := &responsesWebSocketWriter{conn: &responsesWebSocketDeliveryWriter{write: func(data []byte) error {
				require.False(t, source.DeliveryAcknowledged())
				sent = data
				return nil
			}}}
			err := writeResponsesWebSocketResult(t.Context(), writer, orchestrator.ChatCompletionResult{ChatCompletionStream: source}, nil, "lane", newDeliveryWebSocketControl("lane"))
			require.NoError(t, err)
			require.Equal(t, tc.want, gjson.GetBytes(sent, "type").Str, tc.response)
			require.JSONEq(t, tc.response, gjson.GetBytes(sent, "response").Raw)
			require.Equal(t, tc.want == "response.completed", source.DeliveryAcknowledged(), tc.response)
		}
	}
}
