package api

import (
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
)

func TestResponsesWebSocketHTTPReplayBoundary(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		sameChannel, backups int
		reject               bool
	}{
		{"disconnect_same_channel", 1, 0, false},
		{"disconnect_with_backup", 1, 1, false},
		{"rejection_allows_backup", 0, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			supplier := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || !gjson.GetBytes(body, "input").Exists() {
					t.Errorf("incomplete supplier POST: %s, %v", body, err)
					return
				}
				if posts.Add(1) == 1 {
					if tc.reject {
						http.Error(w, `{"error":{"message":"busy"}}`, http.StatusServiceUnavailable)
						return
					}
					panic(http.ErrAbortHandler) // POST accepted, no response headers or events.
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"next","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`+"\n\n")
			})
			primary := responsesIntegrationServer(t, supplier)
			db, h, project := newResponsesIntegrationFixture(t, primary.URL)
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			if tc.backups > 0 {
				backup := responsesIntegrationServer(t, supplier)
				b := db.Channel.Create().SetType(channel.TypeOpenaiResponses).SetName("backup").SetStatus(channel.StatusEnabled).
					SetBaseURL(backup.URL).SetSupportedModels([]string{"synthetic-model"}).SetDefaultTestModel("synthetic-model").
					SetCredentials(objects.ChannelCredentials{APIKey: "fixture-b"}).SaveX(ctx)
				model := db.Model.Query().OnlyX(ctx)
				settings := *model.Settings
				settings.Associations = append(settings.Associations, &objects.ModelAssociation{Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: b.ID, ModelID: "synthetic-model"}})
				model.Update().SetSettings(&settings).SaveX(ctx)
				require.NoError(t, h.ChannelService.ReloadEnabledChannelsCache(ctx))
			}
			policy := h.SystemService.RetryPolicyOrDefault(ctx)
			policy.Enabled, policy.RetryDelayMs = true, 0
			policy.MaxChannelRetries, policy.MaxSingleChannelRetries = tc.backups, tc.sameChannel
			require.NoError(t, h.SystemService.SetRetryPolicy(ctx, policy))
			conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, h, project))
			event := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"once"}`)
			executions := db.RequestExecution.Query().Order(ent.Asc("id")).AllX(ctx)
			if tc.reject {
				require.Equal(t, "next", gjson.GetBytes(event, "response.id").Str, string(event))
				require.EqualValues(t, 2, posts.Load())
				require.Len(t, executions, 2)
				require.NotEqual(t, executions[0].ChannelID, executions[1].ChannelID)
				return
			}
			require.NotEqual(t, "response.completed", gjson.GetBytes(event, "type").Str, string(event))
			require.EqualValues(t, 1, posts.Load())
			require.Len(t, executions, 1)
			require.Len(t, executions[0].Selection.Candidates, 1+tc.backups)
			require.NotNil(t, executions[0].Selection.Transfer.UpstreamBytes)
		})
	}
}

func TestResponsesWebSocketUpstreamMissingHistory(t *testing.T) {
	var calls atomic.Int32
	supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				return
			}
			msg := `{"type":"response.completed","response":{"id":"old","status":"completed","output":[]}}`
			if calls.Add(1) > 1 {
				if gjson.GetBytes(frame, "previous_response_id").Str != "old" {
					t.Errorf("missing native delta: %s", frame)
				}
				msg = `{"type":"error","status":400,"error":{"code":"previous_response_not_found","message":"unknown ID"}}`
			}
			if conn.WriteMessage(websocket.TextMessage, []byte(msg)) != nil {
				return
			}
		}
	}))
	db, h, project := newResponsesIntegrationFixture(t, supplier.URL, func(c *ent.ChannelCreate) {
		c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses-ws"}})
		c.SetSettings(&objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportWSOnly})
	})
	conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, h, project))
	first := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"start"}`)
	require.Equal(t, "old", gjson.GetBytes(first, "response.id").Str, string(first))
	event := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","previous_response_id":"old","input":"more"}`)
	require.Equal(t, "previous_response_not_found", gjson.GetBytes(event, "error.code").Str, string(event))
	require.EqualValues(t, 2, calls.Load())
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	exec := db.RequestExecution.Query().Order(ent.Desc("id")).FirstX(ctx)
	require.Equal(t, objects.RequestExecutionDispatchStarted, exec.Selection.Dispatch)
	require.Equal(t, "upstream_missing", exec.Selection.Transfer.History)
	require.Equal(t, "delta", exec.Selection.Transfer.UpstreamMode)
	require.NotNil(t, exec.Selection.Transfer.UpstreamBytes)
	require.NotNil(t, exec.Failure)
	require.Equal(t, "upstream_stream", exec.Failure.Source)
	require.Equal(t, "previous_response_not_found", exec.Failure.Code)
}
