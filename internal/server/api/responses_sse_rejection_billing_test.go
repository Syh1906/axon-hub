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
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestResponsesSSEToWebSocketAnonymizesExecutionEvidence(t *testing.T) {
	for _, scope := range []string{"top", "nested"} {
		for _, field := range []struct{ name, value string }{
			{"response_null", `"response":null`},
			{"usage_null", `"usage":null`},
			{"response_object", `"response":{"id":"supplier-private-execution-response","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"supplier-private-execution-output"}]}]}`},
			{"usage_object", `"usage":{"input_tokens":91,"output_tokens":7,"total_tokens":98,"private":"supplier-private-execution-usage"}`},
		} {
			t.Run(scope+"_"+field.name, func(t *testing.T) {
				var posts, upgrades atomic.Int32
				detail := `"code":"previous_response_not_found","message":"safe supplier message"`
				var terminal string
				if scope == "nested" {
					terminal = `{"type":"error","status":400,"error":{` + detail + `,` + field.value + `}}`
				} else {
					terminal = `{"type":"error","status":400,"error":{` + detail + `},` + field.value + `}`
				}
				supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if websocket.IsWebSocketUpgrade(r) {
						upgrades.Add(1)
						http.Error(w, "unexpected WebSocket supplier request", http.StatusBadGateway)
						return
					}
					posts.Add(1)
					if _, err := readRequestBody(r); err != nil {
						t.Error(err)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, `data: {"type":"response.created","response":{"id":"started","model":"synthetic-model","status":"in_progress"}}`+"\n\n")
					// Metadata alone is buffered by pre-read while retries are
					// enabled. Commit real content before the raw error arrives.
					fmt.Fprint(w, `data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"partial answer"}`+"\n\n")
					w.(http.Flusher).Flush()
					fmt.Fprint(w, "data: "+terminal+"\n\n")
				}))
				db, handlers, project := newResponsesIntegrationFixture(t, supplier.URL, func(c *ent.ChannelCreate) {
					c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}})
				})
				ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
				responsesReplayBudget(t, db, handlers, project, true)
				policy := handlers.SystemService.RetryPolicyOrDefault(ctx)
				policy.Enabled, policy.MaxChannelRetries, policy.MaxSingleChannelRetries, policy.RetryDelayMs = true, 1, 2, 0
				policy.UpstreamErrorPolicy = biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModePassthrough}
				require.NoError(t, handlers.SystemService.SetRetryPolicy(ctx, policy))
				conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, handlers, project))
				require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"synthetic-model","input":"once"}`)))
				_, created, err := conn.ReadMessage()
				require.NoError(t, err)
				require.Equal(t, "response.created", gjson.GetBytes(created, "type").Str, string(created))
				_, output, err := conn.ReadMessage()
				require.NoError(t, err)
				require.Equal(t, "partial answer", gjson.GetBytes(output, "delta").Str, string(output))
				_, event, err := conn.ReadMessage()
				require.NoError(t, err)
				require.Equal(t, "error", gjson.GetBytes(event, "type").Str, string(event))
				require.EqualValues(t, http.StatusBadRequest, gjson.GetBytes(event, "status").Int(), string(event))
				require.Equal(t, "previous_response_not_found", gjson.GetBytes(event, "error.code").Str, string(event))
				require.Equal(t, "safe supplier message", gjson.GetBytes(event, "error.message").Str, string(event))
				require.True(t, gjson.GetBytes(event, "response").Exists(), "the raw SSE exit must preserve anonymous no-replay evidence without another gateway sanitizing it")
				require.Equal(t, gjson.Null, gjson.GetBytes(event, "response").Type)
				require.False(t, gjson.GetBytes(event, "usage").Exists(), string(event))
				require.False(t, gjson.GetBytes(event, "error.response").Exists(), string(event))
				require.False(t, gjson.GetBytes(event, "error.usage").Exists(), string(event))
				require.NotContains(t, string(event), "supplier-private-execution-")
				require.Zero(t, upgrades.Load())
				require.EqualValues(t, 1, posts.Load(), "the raw SSE refusal must not be replayed")
				require.Equal(t, 1, db.Request.Query().CountX(ctx))
				execution := db.RequestExecution.Query().OnlyX(ctx)
				responsesReplayAssertCharge(t, db, execution.ID, budgetcharge.StatusUnknown)
				execution = db.RequestExecution.GetX(ctx, execution.ID)
				require.NotNil(t, execution.Failure)
				require.True(t, execution.Failure.MayHaveExecuted)
				require.Zero(t, execution.Failure.WebSocketRejectionStatus)
				require.Equal(t, "http", execution.Selection.UpstreamTransport)
				require.Equal(t, "websocket", execution.Selection.ClientTransport)
				require.Zero(t, db.UsageLog.Query().CountX(ctx), "error-frame usage must not become a bill")
				responsesReplayAssertLedger(t, db)
			})
		}
	}
}

func TestResponsesSSEHistoryRefusalFixedFeeBilling(t *testing.T) {
	for _, tc := range []struct {
		name, terminal string
		billed         bool
		prompt, output int64
	}{
		{"named flat error", "event: error\ndata: " + `{"type":"error","code":"previous_response_not_found","message":"missing history"}`, false, 0, 0},
		{"named nested error", "event: error\ndata: " + `{"type":"error","error":{"code":"previous_response_not_found","message":"missing history"}}`, false, 0, 0},
		{"generic flat error", "event: message\ndata: " + `{"type":"error","code":"previous_response_not_found","message":"missing history"}`, false, 0, 0},
		{"generic nested error", "event: message\ndata: " + `{"type":"error","error":{"code":"previous_response_not_found","message":"missing history"}}`, false, 0, 0},
		{"failed terminal explicit server error", `data: {"type":"response.failed","status":503,"response":{"status":"failed","error":{"code":"previous_response_not_found","message":"missing history"}}}`, false, 0, 0},
		{"data only error", `data: {"type":"error","code":"previous_response_not_found","message":"missing history"}`, false, 0, 0},
		{"failed terminal", `data: {"type":"response.failed","response":{"id":"failed","model":"synthetic-model","status":"failed","output":[],"error":{"code":"previous_response_not_found","message":"missing history"}}}`, false, 0, 0},
		{"failed terminal final usage", "event: message\ndata: " + `{"type":"response.failed","response":{"id":"failed","model":"synthetic-model","status":"failed","output":[],"error":{"code":"previous_response_not_found","message":"missing history"},"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`, true, 10, 2},
		{"successful invocation without tokens", `data: {"type":"response.completed","response":{"id":"completed","model":"synthetic-model","status":"completed","output":[]}}`, true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				// Establish a real streaming response before the failure. This keeps
				// the test on SSE finalization rather than an HTTP error shortcut.
				fmt.Fprint(w, `data: {"type":"response.created","response":{"id":"started","model":"synthetic-model","status":"in_progress"}}`+"\n\n")
				w.(http.Flusher).Flush()
				fmt.Fprint(w, tc.terminal+"\n\n")
			}))
			db, handlers, project := newResponsesIntegrationFixture(t, supplier.URL)
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			responsesReplayBudget(t, db, handlers, project, true)
			policy := handlers.SystemService.RetryPolicyOrDefault(ctx)
			policy.Enabled, policy.MaxChannelRetries, policy.MaxSingleChannelRetries = false, 0, 0
			require.NoError(t, handlers.SystemService.SetRetryPolicy(ctx, policy))
			gateway := responsesIntegrationGateway(t, db, handlers, project)
			status, body := responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","stream":true,"input":"once"}`)
			require.Equal(t, http.StatusOK, status, string(body))
			if tc.name != "successful invocation without tokens" {
				require.Contains(t, string(body), "previous_response_not_found")
			}
			require.EqualValues(t, 1, calls.Load())
			execution := db.RequestExecution.Query().OnlyX(ctx)
			chargeStatus := budgetcharge.StatusUnknown
			if tc.billed {
				chargeStatus = budgetcharge.StatusSettled
			}
			responsesReplayAssertCharge(t, db, execution.ID, chargeStatus)
			account := db.BudgetAccount.Query().OnlyX(ctx)
			if !tc.billed {
				require.Zero(t, db.UsageLog.Query().Where(usagelog.ExecutionIDEQ(execution.ID)).CountX(ctx), "an SSE refusal without final usage must not create a flat-fee bill")
				require.Zero(t, account.State.Counters[budget.Total].Amount)
				return
			}
			usage := db.UsageLog.Query().Where(usagelog.ExecutionIDEQ(execution.ID)).OnlyX(ctx)
			require.Equal(t, tc.prompt, usage.PromptTokens)
			require.Equal(t, tc.output, usage.CompletionTokens)
			require.NotNil(t, usage.TotalCost)
			require.InDelta(t, 1.0, *usage.TotalCost, 1e-9)
			charge := db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(execution.ID)).OnlyX(ctx)
			require.EqualValues(t, 100_000_000, *charge.Actual)
			require.EqualValues(t, 100_000_000, account.State.Counters[budget.Total].Amount)
		})
	}
}
