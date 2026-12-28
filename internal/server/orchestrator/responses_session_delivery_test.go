package orchestrator

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesWebSocketHistoryCommitsOnlyDeliveredTerminal(t *testing.T) {
	const visible = `{"id":"rs_visible","type":"reasoning","status":"completed","summary":[],"encrypted_content":"gAAAA_visible"}`
	const tail = `{"id":"msg_tail","type":"message","role":"assistant","content":[{"type":"output_text","text":"terminal-only"}]}`
	const interrupted = `{"id":"resp_race","status":"incomplete","incomplete_details":{"reason":"interrupted"},"output":[` + visible + `]}`
	for _, mode := range []string{"deliver", "direct_ack", "interrupted", "write_failed", "timeout", "not_written", "closed"} {
		t.Run(mode, func(t *testing.T) {
			executor := &mockExecutor{streamEvents: []*httpclient.StreamEvent{
				{Data: []byte(`{"type":"response.created","response":{"id":"resp_race","object":"response","model":"gpt-4","status":"in_progress","output":[]}}`)},
				{Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":` + visible + `}`)},
				{Data: []byte(`{"type":"response.completed","response":{"id":"resp_race","object":"response","model":"gpt-4","status":"completed","output":[` + visible + `,` + tail + `],"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`)},
			}}
			ctx, processor, db, source := responsesOriginGateway(t, executor)
			passthrough := true
			source.Channel.Settings = &objects.ChannelSettings{PassThroughBody: &passthrough}
			projectID, _ := contexts.GetProjectID(ctx)
			key := db.APIKey.Create().SetProjectID(projectID).SetName("history-owner").SetKey("fixture-history-owner").SaveX(ctx)
			ctx = contexts.WithAPIKey(ctx, key)
			config := biz.RequestPayloadConfig{Directory: t.TempDir()}
			processor.RequestService.PayloadService = biz.NewRequestPayloadService(config)
			require.NoError(t, processor.SystemService.SetStoragePolicy(ctx, &biz.StoragePolicy{StoreRequestBody: true, StoreResponseBody: true}))
			saves := 0
			processor.responsesSessions.save = func(saveCtx context.Context, input, output []byte) {
				saves++
				processor.RequestService.SaveResponsesContext(saveCtx, input, output)
			}
			lane := shared.NewResponsesLane("race", shared.NewResponsesBudget(4096))
			t.Cleanup(lane.Close)
			ws, cancel := context.WithCancel(shared.WithResponsesLane(shared.WithResponsesWebSocket(ctx), lane))
			defer cancel()
			body := []byte(`{"model":"gpt-4","stream":true,"input":"question"}`)
			lane.BeginUpload(len(body), "full", true)
			result, err := processor.Process(ws, &httpclient.Request{Method: "POST", Body: body})
			require.NoError(t, err)
			stream := result.ChatCompletionStream
			defer stream.Close()
			boundary := stream.(streams.DeliveryBoundary)
			observer := stream.(streams.DeliveryAcknowledger)
			var createdID string
			seen := false
			for stream.Next() {
				event := stream.Current()
				if gjson.GetBytes(event.Data, "type").Str == "response.completed" {
					require.Contains(t, string(event.Data), "terminal-only")
					break
				}
				require.NoError(t, boundary.Deliver(ws, func() (bool, error) {
					if gjson.GetBytes(event.Data, "type").Str == "response.created" {
						createdID = gjson.GetBytes(event.Data, "response.id").Str
					}
					seen = seen || gjson.GetBytes(event.Data, "item.id").Str == "rs_visible"
					return false, nil
				}))
			}
			require.True(t, seen)
			require.Equal(t, "resp_race", createdID)
			require.NotNil(t, stream.Current(), "terminal must be read before the interruption")
			require.Empty(t, lane.Record().ID, "reading the terminal does not authorize continuation")
			require.Zero(t, saves)
			require.Nil(t, processor.responsesSessions.lookup(ctx, "resp_race"))
			_, _, found, err := processor.RequestService.LoadCompletedResponsesSession(ctx, "resp_race")
			require.NoError(t, err)
			require.False(t, found, "reading a terminal cannot claim its first-write-wins disk key")

			switch mode {
			case "deliver":
				require.NoError(t, boundary.Deliver(ws, func() (bool, error) {
					require.Zero(t, saves)
					require.Empty(t, lane.Record().ID)
					return true, nil
				}))
				require.Equal(t, 1, saves, "a successful write commits before close")
				require.Equal(t, createdID, lane.Record().ID)
				observer.AcknowledgeDelivery()
			case "direct_ack":
				observer.AcknowledgeDelivery()
				observer.AcknowledgeDelivery()
				require.Equal(t, 1, saves)
			case "interrupted":
				cancel()
				require.NoError(t, result.RetainResponsesContinuation([]byte(interrupted)))
				observer.AcknowledgeDelivery()
			case "timeout":
				expired, stop := context.WithDeadline(ws, time.Time{})
				err = boundary.Deliver(expired, func() (bool, error) {
					t.Error("expired turn entered the socket write")
					return true, nil
				})
				stop()
				require.ErrorIs(t, err, context.DeadlineExceeded)
				cancel()
			case "write_failed":
				err = boundary.Deliver(ws, func() (bool, error) { return true, io.ErrClosedPipe })
				require.ErrorIs(t, err, io.ErrClosedPipe)
				observer.AcknowledgeDelivery()
			case "not_written":
				require.NoError(t, boundary.Deliver(ws, func() (bool, error) { return false, nil }))
				observer.AcknowledgeDelivery()
			}
			_ = stream.Close()
			observer.AcknowledgeDelivery()
			stream.(streams.FinalizationWaiter).WaitForFinalization()
			record := lane.Record()
			switch mode {
			case "deliver", "direct_ack", "interrupted":
				require.Equal(t, createdID, record.ID)
				require.NotNil(t, record.Snapshot)
				if mode == "interrupted" {
					require.Len(t, record.Snapshot.Output, 1)
				} else {
					require.Len(t, record.Snapshot.Output, 2)
					require.JSONEq(t, tail, string(record.Snapshot.Output[1]))
				}
				require.JSONEq(t, visible, string(record.Snapshot.Output[0]))
			default:
				require.Empty(t, record.ID)
				require.Nil(t, record.Snapshot)
				require.True(t, lane.Budget().Replace(0, 4096), "stream close leaked its reservation")
				require.True(t, lane.Budget().Replace(4096, 0))
			}
			if mode == "timeout" {
				// The failed turn ended, not the connection. The client already
				// knows the ID from response.created and may try it immediately.
				next := []byte(`{"model":"gpt-4","stream":true,"previous_response_id":"` + createdID + `","input":"retry"}`)
				lane.BeginUpload(len(next), "delta", true)
				nextCtx := shared.WithResponsesLane(shared.WithResponsesWebSocket(ctx), lane)
				_, err := processor.Process(nextCtx, &httpclient.Request{Method: "POST", Body: next})
				require.ErrorIs(t, err, shared.ErrResponsesContinuationUnavailable)
				var wire *httpclient.Error
				require.ErrorAs(t, err, &wire)
				require.Equal(t, "previous_response_not_found", gjson.GetBytes(wire.Body, "error.code").Str)
				require.EqualValues(t, 1, executor.requestCalls.Load())
				require.Equal(t, 1, db.RequestExecution.Query().CountX(ctx))
			}
			lane.Close()
			require.True(t, lane.Budget().Replace(0, 4096), "lane close leaked its snapshot")
			require.True(t, lane.Budget().Replace(4096, 0))

			// Reopen both stores. The live lane and the previous session map
			// must not mask a conflicting first write to the payload directory.
			processor.RequestService.PayloadService = biz.NewRequestPayloadService(config)
			restarted := newResponsesSessionStore(processor.RequestService.LoadCompletedResponsesSession)
			restored, _, err := restarted.prepare(ctx, []byte(`{"previous_response_id":"resp_race","input":"next"}`))
			require.NoError(t, err)
			if mode == "write_failed" || mode == "timeout" || mode == "not_written" || mode == "closed" {
				require.Zero(t, saves)
				require.Nil(t, processor.responsesSessions.lookup(ctx, "resp_race"))
				require.Equal(t, "resp_race", gjson.GetBytes(restored, "previous_response_id").Str)
				return
			}
			require.Equal(t, 1, saves)
			require.False(t, gjson.GetBytes(restored, "previous_response_id").Exists())
			require.Contains(t, string(restored), "question")
			require.Contains(t, string(restored), "gAAAA_visible")
			if mode == "interrupted" {
				require.NotContains(t, string(restored), "terminal-only")
			} else {
				require.Contains(t, string(restored), "terminal-only")
			}
		})
	}
}

func TestResponsesNativeDeltaCommitsOnDeliveryWithoutFullBody(t *testing.T) {
	for _, mode := range []string{"snapshot", "id_only", "write_failed"} {
		t.Run(mode, func(t *testing.T) {
			frames := make(chan []byte, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				for _, id := range []string{"parent", "child"} {
					_, frame, err := conn.ReadMessage()
					if err != nil {
						return
					}
					frames <- frame
					terminal := `{"type":"response.completed","response":{"id":"` + id + `","model":"gpt-4","status":"completed","output":[{"id":"msg_` + id + `","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`
					if err := conn.WriteMessage(websocket.TextMessage, []byte(terminal)); err != nil {
						t.Error(err)
						return
					}
				}
				_, _, _ = conn.ReadMessage()
			}))
			t.Cleanup(server.Close)
			ctx, processor, _, source := responsesOriginGateway(t, &mockExecutor{})
			upstream, err := responses.NewOutboundTransformerWithConfig(&responses.Config{
				BaseURL: server.URL, Transport: responses.TransportWebSocket,
				APIKeyProvider: biz.NewChannelAPIKeyContextProvider(auth.NewStaticKeyProvider(source.Channel.Credentials.APIKey)),
			})
			require.NoError(t, err)
			t.Cleanup(upstream.Stop)
			source.Channel.BaseURL, source.Channel.Outbound, source.APIFormat = server.URL, upstream, upstream.APIFormat().String()
			source.Channel.Settings = &objects.ChannelSettings{PassThroughBody: new(true), ResponsesTransportMode: objects.ResponsesTransportWSOnly}
			limit := 4096
			if mode == "id_only" {
				limit = 1
			}
			lane := shared.NewResponsesLane("native", shared.NewResponsesBudget(limit))
			t.Cleanup(lane.Close)
			ctx, cancel := context.WithTimeout(shared.WithResponsesLane(shared.WithResponsesWebSocket(ctx), lane), 5*time.Second)
			defer cancel()
			for i, body := range []string{
				`{"model":"gpt-4","stream":true,"input":"root"}`,
				`{"model":"gpt-4","stream":true,"previous_response_id":"parent","input":"delta"}`,
			} {
				id, previous, upload := "parent", "", "full"
				if i == 1 {
					id, previous, upload = "child", "parent", "delta"
				}
				lane.BeginUpload(len(body), upload, true)
				result, err := processor.Process(ctx, &httpclient.Request{Method: http.MethodPost, Body: []byte(body)})
				require.NoError(t, err)
				stream := result.ChatCompletionStream
				defer stream.Close()
				select {
				case frame := <-frames:
					require.Equal(t, previous, gjson.GetBytes(frame, "previous_response_id").Str)
					if i == 1 {
						require.NotContains(t, string(frame), "root")
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				boundary := stream.(streams.DeliveryBoundary)
				delivered := false
				for stream.Next() {
					event := stream.Current()
					terminal := gjson.GetBytes(event.Data, "type").Str == "response.completed"
					if terminal {
						require.Equal(t, id, gjson.GetBytes(event.Data, "response.id").Str)
						require.Equal(t, previous, lane.Record().ID)
					}
					err := boundary.Deliver(ctx, func() (bool, error) {
						if terminal && i == 1 && mode == "write_failed" {
							return true, io.ErrClosedPipe
						}
						return terminal, nil
					})
					if terminal && i == 1 && mode == "write_failed" {
						require.ErrorIs(t, err, io.ErrClosedPipe)
						_ = stream.Close()
						require.NotEqual(t, id, lane.Record().ID)
						return
					}
					require.NoError(t, err)
					if terminal {
						require.Equal(t, id, lane.Record().ID)
						delivered = true
					}
				}
				require.True(t, delivered)
				require.NoError(t, stream.Err())
				require.NoError(t, stream.Close())
				record := lane.Record()
				require.True(t, lane.CanContinue(record))
				if mode == "id_only" {
					require.Nil(t, record.Snapshot)
				} else {
					require.NotNil(t, record.Snapshot)
					require.Equal(t, 2*(i+1), record.Snapshot.ItemCount())
				}
			}
		})
	}
}
