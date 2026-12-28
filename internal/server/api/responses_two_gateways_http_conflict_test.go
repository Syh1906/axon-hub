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
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/lifecycle"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesTwoGatewaysHTTPConflictNeverAuthorizesReplay(t *testing.T) {
	type testCase struct {
		name   string
		status int
		field  string
		nested bool
	}
	cases := []testCase{
		{name: "reconnect_handshake", status: http.StatusConflict},
		{name: "http_response", status: http.StatusConflict},
		{name: "received", status: http.StatusConflict},
		{name: "final", status: http.StatusConflict},
		{name: "http_bad_request", status: http.StatusBadRequest},
	}
	for _, status := range []int{http.StatusBadRequest, http.StatusConflict} {
		for _, scope := range []string{"top", "nested"} {
			for _, field := range []struct{ name, value string }{
				{"response_null", `"response":null`},
				{"usage_null", `"usage":null`},
				{"response_object", `"response":{"id":"supplier-private-execution-response","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"supplier-private-execution-output"}]}]}`},
				{"usage_object", `"usage":{"input_tokens":91,"output_tokens":7,"total_tokens":98,"private":"supplier-private-execution-usage"}`},
			} {
				cases = append(cases, testCase{name: fmt.Sprintf("http_%d_%s_%s", status, scope, field.name), status: status, field: field.value, nested: scope == "nested"})
			}
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mode := tc.name
			rewrite := mode == "received" || mode == "final"
			handshake := mode == "reconnect_handshake" || rewrite
			var handshakes, posts, business, middleHandshakes, middlePosts atomic.Int32
			frames := make(chan []byte, 8)
			closeIdle := make(chan struct{})
			const completed = `{"type":"response.completed","response":{"id":"first","model":"synthetic-model","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first answer"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`
			detail := `"code":"previous_response_not_found","type":"invalid_request_error","message":"supplier history unavailable"`
			conflict := `{"error":{` + detail + `}}`
			if tc.field != "" {
				if tc.nested {
					conflict = `{"error":{` + detail + `,` + tc.field + `}}`
				} else {
					conflict = `{"error":{` + detail + `},` + tc.field + `}`
				}
			}
			writeConflict := func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, conflict)
			}
			supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if websocket.IsWebSocketUpgrade(r) {
					n := handshakes.Add(1)
					if !handshake || n != 1 {
						writeConflict(w)
						return
					}
					conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
						t.Error(err)
						return
					}
					_, frame, err := conn.ReadMessage()
					if err != nil {
						t.Error(err)
						return
					}
					business.Add(1)
					frames <- frame
					if err := conn.WriteMessage(websocket.TextMessage, []byte(completed)); err != nil {
						t.Error(err)
						return
					}
					select {
					case <-closeIdle:
					case <-t.Context().Done():
					}
					return
				}
				posts.Add(1)
				if handshake {
					http.Error(w, "unexpected HTTP fallback", http.StatusBadGateway)
					return
				}
				body, err := httpclient.ReadHTTPRequest(r)
				if err != nil {
					t.Error(err)
					return
				}
				frames <- body.Body
				if business.Add(1) != 1 {
					writeConflict(w)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: "+completed+"\n\n")
			}))
			innerDB, inner, innerProject := newResponsesIntegrationFixture(t, supplier.URL, func(c *ent.ChannelCreate) {
				if handshake {
					responsesReplayWSChannel(c)
				} else {
					c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}})
				}
			})
			innerCtx := authz.WithTestBypass(ent.NewContext(t.Context(), innerDB))
			responsesReplayBudget(t, innerDB, inner, innerProject, false)
			innerPolicy := inner.SystemService.RetryPolicyOrDefault(innerCtx)
			innerPolicy.Enabled, innerPolicy.MaxSingleChannelRetries, innerPolicy.MaxChannelRetries = false, 0, 0
			innerPolicy.UpstreamErrorPolicy = biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModePassthrough}
			require.NoError(t, inner.SystemService.SetRetryPolicy(innerCtx, innerPolicy))
			if rewrite {
				rules := fmt.Sprintf(`{"mode":"custom","rules":[{"name":"conflict remapped to missing history","enabled":true,"stage":%q,"conditions":[{"field":"status","match":"exact","value":"409"}],"actions":[{"kind":"error","status":400,"code":"previous_response_not_found","message":"rewritten conflict"}]}]}`, mode)
				require.NoError(t, inner.SystemService.SaveReplyRules(innerCtx, 0, []byte(rules)))
			}
			hook := &responsesRecoveryHook{lanes: make(chan *shared.ResponsesLane, 4)}
			inner.ResponseCompletionHandlers.ChatCompletionOrchestrator.Plugins.Hooks = hook
			innerLifetime := lifecycle.New()
			defer innerLifetime.Shutdown(nil)
			innerSite := responsesIntegrationGateway(t, innerDB, inner, innerProject, innerLifetime)
			counted := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if websocket.IsWebSocketUpgrade(r) {
					middleHandshakes.Add(1)
				} else {
					middlePosts.Add(1)
				}
				innerSite.Config.Handler.ServeHTTP(w, r)
			}))
			db, outer, project := newResponsesIntegrationFixture(t, counted.URL, responsesReplayWSChannel)
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			responsesReplayBudget(t, db, outer, project, false)
			outerPolicy := outer.SystemService.RetryPolicyOrDefault(ctx)
			outerPolicy.Enabled, outerPolicy.MaxSingleChannelRetries, outerPolicy.MaxChannelRetries, outerPolicy.RetryDelayMs = true, 2, 1, 0
			outerPolicy.UpstreamErrorPolicy = biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModePassthrough}
			require.NoError(t, outer.SystemService.SetRetryPolicy(ctx, outerPolicy))
			outerLifetime := lifecycle.New()
			defer outerLifetime.Shutdown(nil)
			conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, outer, project, outerLifetime))
			first := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"root"}`)
			require.Equal(t, "first", gjson.GetBytes(first, "response.id").Str, string(first))
			require.NotEmpty(t, frames)
			initial := <-frames
			require.Contains(t, string(initial), "root")
			if handshake {
				require.NotEmpty(t, hook.lanes)
				lane := <-hook.lanes
				require.Eventually(t, func() bool { return lane.Record().ID == "first" }, 3*time.Second, 5*time.Millisecond)
				close(closeIdle)
				require.Eventually(t, func() bool { return !lane.CanContinue(lane.Record()) }, 3*time.Second, 5*time.Millisecond)
			}
			event := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","previous_response_id":"first","input":"more"}`)
			require.Equal(t, "error", gjson.GetBytes(event, "type").Str, string(event))
			status, message := tc.status, "supplier history unavailable"
			if rewrite {
				status, message = http.StatusBadRequest, "rewritten conflict"
			}
			require.EqualValues(t, status, gjson.GetBytes(event, "status").Int(), string(event))
			require.Equal(t, "previous_response_not_found", gjson.GetBytes(event, "error.code").Str, string(event))
			if tc.status == http.StatusBadRequest && !rewrite {
				require.NotEmpty(t, gjson.GetBytes(event, "error.message").Str, string(event))
			} else {
				require.Equal(t, message, gjson.GetBytes(event, "error.message").Str, string(event))
			}
			require.True(t, gjson.GetBytes(event, "response").Exists(), "an HTTP refusal is not proof that the inner gateway rejected the delta before execution")
			require.Equal(t, gjson.Null, gjson.GetBytes(event, "response").Type)
			require.False(t, gjson.GetBytes(event, "usage").Exists(), string(event))
			require.False(t, gjson.GetBytes(event, "error.response").Exists(), string(event))
			require.False(t, gjson.GetBytes(event, "error.usage").Exists(), string(event))
			require.NotContains(t, string(event), "supplier-private-execution-")
			require.EqualValues(t, 1, middleHandshakes.Load(), "the outer gateway must not reconnect to replay full history")
			require.Zero(t, middlePosts.Load(), "the outer gateway must not downgrade and resend over HTTP")
			require.EqualValues(t, 2, hook.calls.Load(), "the inner gateway must see only the initial turn and one continuation attempt")
			if handshake {
				require.EqualValues(t, 2, handshakes.Load(), "only the initial handshake and one rejected reconnect are allowed")
				require.EqualValues(t, 1, business.Load(), "the rejected reconnect must not deliver a second supplier business frame")
				require.Zero(t, posts.Load())
				require.Empty(t, frames)
			} else {
				require.Zero(t, handshakes.Load())
				require.EqualValues(t, 2, posts.Load())
				require.EqualValues(t, 2, business.Load(), "the ordinary HTTP conflict must not trigger another supplier POST")
				require.Len(t, frames, 1)
				full := <-frames
				require.False(t, gjson.GetBytes(full, "previous_response_id").Exists())
				for _, text := range []string{"root", "first answer", "more"} {
					require.Contains(t, string(full), text)
				}
			}
			for _, siteDB := range []*ent.Client{innerDB, db} {
				siteCtx := authz.WithTestBypass(ent.NewContext(t.Context(), siteDB))
				require.Equal(t, 2, siteDB.Request.Query().CountX(siteCtx), "neither hop may create a recovery request")
				executions := siteDB.RequestExecution.Query().Order(ent.Asc("id")).AllX(siteCtx)
				require.Len(t, executions, 2, "neither hop may create a recovery execution")
				failed := executions[1]
				require.NotNil(t, failed.Failure)
				require.Equal(t, "previous_response_not_found", failed.Failure.Code)
				require.Zero(t, failed.Failure.WebSocketRejectionStatus)
				require.NotEqual(t, "continuation_recovery", failed.RetryDecision)
				chargeStatus := budgetcharge.StatusUnknown
				if siteDB == innerDB {
					require.NotNil(t, failed.ResponseStatusCode)
					require.Equal(t, tc.status, *failed.ResponseStatusCode)
					if handshake {
						chargeStatus = budgetcharge.StatusReleased
						require.False(t, failed.Failure.MayHaveExecuted)
						require.Equal(t, objects.RequestExecutionDispatchPending, failed.Selection.Dispatch)
						require.Nil(t, failed.Selection.Transfer.UpstreamBytes)
						require.NotNil(t, failed.Failure.WebSocket)
						require.Zero(t, failed.Failure.WebSocket.Status, "the reconnect status belongs to HTTP, not a WS error frame")
						require.Equal(t, "not_sent", failed.Failure.WebSocket.Phase)
						require.Equal(t, "handshake_failed", failed.Failure.WebSocket.Reason)
					} else if tc.status == http.StatusBadRequest {
						chargeStatus = budgetcharge.StatusReleased
						require.False(t, failed.Failure.MayHaveExecuted, "the inner site's ordinary HTTP 400 retains its rejection accounting")
					} else {
						require.True(t, failed.Failure.MayHaveExecuted)
					}
				} else {
					require.Nil(t, failed.ResponseStatusCode)
					require.True(t, failed.Failure.MayHaveExecuted, "the outer gateway already wrote the delta to the inner gateway")
					require.Equal(t, objects.RequestExecutionDispatchStarted, failed.Selection.Dispatch)
					require.NotNil(t, failed.Selection.Transfer.UpstreamBytes)
					require.Equal(t, "delta", failed.Selection.Transfer.UpstreamMode)
					require.NotNil(t, failed.Failure.WebSocket)
					require.Equal(t, status, failed.Failure.WebSocket.Status)
					require.Equal(t, "execution_evidence", failed.Failure.WebSocket.Reason)
					require.True(t, failed.Failure.WebSocket.HasResponse)
				}
				require.Zero(t, siteDB.UsageLog.Query().Where(usagelog.ExecutionIDEQ(failed.ID)).CountX(siteCtx))
				require.Equal(t, 2, siteDB.BudgetCharge.Query().CountX(siteCtx))
				responsesReplayAssertCharge(t, siteDB, executions[0].ID, budgetcharge.StatusSettled)
				responsesReplayAssertCharge(t, siteDB, failed.ID, chargeStatus)
				responsesReplayAssertLedger(t, siteDB)
			}
		})
	}
}
