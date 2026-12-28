package api

import (
	"context"
	"errors"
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
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/lifecycle"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func TestResponsesWebSocketTransformError1011(t *testing.T) {
	cause := errors.Join(httpclient.ErrRequestMayHaveExecuted, &websocket.CloseError{
		Code: websocket.CloseInternalServerErr,
		Text: "private-token https://private.invalid request-body",
	})
	failure := transformResponsesWebSocketError(t.Context(), cause, responses.NewInboundTransformer().TransformError)
	require.Equal(t, http.StatusBadGateway, failure.StatusCode)
	require.Equal(t, httpclient.ErrCodeUpstreamWebSocketClosed1011, gjson.GetBytes(failure.Body, "error.code").String())
	require.Equal(t, orchestrator.ErrTypeUpstreamError, gjson.GetBytes(failure.Body, "error.type").String())
	require.Equal(t, "Upstream provider closed the WebSocket connection before the response completed (1011).", gjson.GetBytes(failure.Body, "error.message").String())
	require.NotContains(t, string(failure.Body), "private")
	require.NotContains(t, string(failure.Body), "request-body")
}

func TestResponsesWebSocketErrorPolicyPreservesLocalErrors(t *testing.T) {
	for _, mode := range []string{biz.UpstreamErrorModeHidden, biz.UpstreamErrorModeCustom} {
		t.Run(mode, func(t *testing.T) {
			ctx, service := setupUpstreamErrorPolicyTest(t, biz.UpstreamErrorPolicy{Mode: mode, CustomMessage: "safe custom failure"})
			cause := &llm.ResponseError{StatusCode: http.StatusForbidden, Detail: llm.ErrorDetail{
				Code: "local_admission_denied", Type: "permission_error", Message: "Local admission denied this request.",
			}}
			failure := transformResponsesWebSocketError(ctx, cause, func(ctx context.Context, err error) *httpclient.Error {
				return responses.NewInboundTransformer().TransformError(ctx, applyUpstreamErrorPolicy(ctx, err, service))
			})
			require.Equal(t, http.StatusForbidden, failure.StatusCode)
			require.Equal(t, cause.Detail.Code, gjson.GetBytes(failure.Body, "error.code").String())
			require.Equal(t, cause.Detail.Message, gjson.GetBytes(failure.Body, "error.message").String())
		})
	}
}

func TestResponsesWebSocketSingleGatewayMasks1011AfterOutput(t *testing.T) {
	for _, mode := range []string{biz.UpstreamErrorModeHidden, biz.UpstreamErrorModeCustom} {
		t.Run(mode, func(t *testing.T) {
			var calls, supplierRequests atomic.Int32
			supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				supplierRequests.Add(1)
				if !websocket.IsWebSocketUpgrade(r) {
					http.Error(w, "unexpected HTTP fallback", http.StatusBadGateway)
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
				if _, _, err := conn.ReadMessage(); err != nil {
					t.Error(err)
					return
				}
				calls.Add(1)
				for _, event := range []string{
					`{"type":"response.created","sequence_number":0,"response":{"id":"partial","model":"synthetic-model","status":"in_progress","output":[]}}`,
					`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"partial-message","type":"message","role":"assistant","status":"in_progress","content":[]}}`,
					`{"type":"response.output_text.delta","sequence_number":2,"output_index":0,"content_index":0,"item_id":"partial-message","delta":"partial answer"}`,
				} {
					if err := conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
						t.Error(err)
						return
					}
				}
				if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "private-token https://private.invalid request-body"), time.Now().Add(time.Second)); err != nil {
					t.Error(err)
				}
			}))
			db, handlers, project := newResponsesIntegrationFixture(t, supplier.URL, responsesReplayWSChannel)
			responsesReplayAddBackup(t, db, handlers, supplier.URL)
			responsesReplayBudget(t, db, handlers, project, false)
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			policy := handlers.SystemService.RetryPolicyOrDefault(ctx)
			policy.Enabled, policy.RetryDelayMs = true, 0
			policy.MaxSingleChannelRetries, policy.MaxChannelRetries = 1, 1
			policy.UpstreamErrorPolicy = biz.UpstreamErrorPolicy{Mode: mode, CustomMessage: "safe custom failure"}
			require.NoError(t, handlers.SystemService.SetRetryPolicy(ctx, policy))
			lifetime := lifecycle.New()
			defer lifetime.Shutdown(nil)
			conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, handlers, project, lifetime))
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"synthetic-model","input":"once"}`)))
			sawOutput := false
			for {
				_, event, err := conn.ReadMessage()
				require.NoError(t, err)
				kind := gjson.GetBytes(event, "type").String()
				require.NotEqual(t, "response.completed", kind, string(event))
				if kind == "response.output_text.delta" {
					sawOutput = true
					require.Equal(t, "partial answer", gjson.GetBytes(event, "delta").String())
				}
				if kind != "error" {
					continue
				}
				require.True(t, sawOutput, "the failure must occur on the live stream path")
				require.EqualValues(t, http.StatusBadGateway, gjson.GetBytes(event, "status").Int(), string(event))
				require.Equal(t, httpclient.ErrCodeUpstreamWebSocketClosed1011, gjson.GetBytes(event, "error.code").String())
				require.Equal(t, orchestrator.ErrTypeUpstreamError, gjson.GetBytes(event, "error.type").String())
				message := biz.DefaultUpstreamErrorMessage
				if mode == biz.UpstreamErrorModeCustom {
					message = "safe custom failure"
				}
				require.Equal(t, message, gjson.GetBytes(event, "error.message").String())
				require.NotContains(t, string(event), "private")
				require.NotContains(t, string(event), "request-body")
				break
			}
			require.EqualValues(t, 1, calls.Load())
			require.EqualValues(t, 1, supplierRequests.Load(), "a written create cannot reconnect, fall back to HTTP, or retry a backup")
			require.Eventually(t, func() bool {
				failed, err := db.Request.Query().Where(request.StatusEQ(request.StatusFailed)).Count(ctx)
				return err == nil && failed == 1
			}, 3*time.Second, 5*time.Millisecond)
			execution := db.RequestExecution.Query().OnlyX(ctx)
			require.Equal(t, requestexecution.StatusFailed, execution.Status)
			require.NotNil(t, execution.Failure)
			require.Equal(t, httpclient.ErrCodeUpstreamWebSocketClosed1011, execution.Failure.Code)
			require.True(t, execution.Failure.MayHaveExecuted)
			require.Zero(t, execution.Failure.WebSocketRejectionStatus)
			require.NotNil(t, execution.Failure.WebSocket)
			require.Equal(t, "streaming", execution.Failure.WebSocket.Phase)
			require.True(t, execution.Failure.WebSocket.SeenEvent)
			require.Equal(t, websocket.CloseInternalServerErr, execution.Failure.WebSocket.CloseCode)
			require.Zero(t, execution.Failure.WebSocket.Status)
			require.False(t, execution.Failure.WebSocket.HasResponse)
			require.False(t, execution.Failure.WebSocket.HasUsage)
			require.Equal(t, "connection_closed", execution.Failure.WebSocket.Reason)
			require.NotContains(t, execution.Failure.Body, "private")
			responsesReplayAssertCharge(t, db, execution.ID, budgetcharge.StatusUnknown)
			require.Zero(t, db.UsageLog.Query().CountX(ctx))
		})
	}
}

func TestResponsesTwoGatewaysPreserveWebSocket1011(t *testing.T) {
	for _, stage := range []string{"awaiting_event", "output"} {
		for _, mode := range []string{biz.UpstreamErrorModePassthrough, biz.UpstreamErrorModeHidden, biz.UpstreamErrorModeCustom} {
			t.Run(stage+"/"+mode, func(t *testing.T) {
				var calls, supplierRequests, middleRequests atomic.Int32
				frames := make(chan []byte, 8)
				supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					supplierRequests.Add(1)
					if !websocket.IsWebSocketUpgrade(r) {
						http.Error(w, "unexpected HTTP fallback", http.StatusBadGateway)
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
					for {
						_, frame, err := conn.ReadMessage()
						if err != nil {
							return
						}
						frames <- frame
						if calls.Add(1) == 1 {
							if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"first","model":"synthetic-model","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`)); err != nil {
								t.Error(err)
								return
							}
							continue
						}
						if stage != "awaiting_event" {
							if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","sequence_number":0,"response":{"id":"partial","model":"synthetic-model","status":"in_progress","output":[]}}`)); err != nil {
								t.Error(err)
								return
							}
						}
						if stage == "output" {
							for _, event := range []string{
								`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"partial-message","type":"message","role":"assistant","status":"in_progress","content":[]}}`,
								`{"type":"response.output_text.delta","sequence_number":2,"output_index":0,"content_index":0,"item_id":"partial-message","delta":"partial answer"}`,
							} {
								if err := conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
									t.Error(err)
									return
								}
							}
						}
						if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "private-token https://private.invalid request-body"), time.Now().Add(time.Second)); err != nil {
							t.Error(err)
						}
						return
					}
				}))

				configure := func(db *ent.Client, handlers *OpenAIHandlers, project *ent.Project, upstreamURL, errorMode string) {
					responsesReplayAddBackup(t, db, handlers, upstreamURL)
					responsesReplayBudget(t, db, handlers, project, false)
					ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
					policy := handlers.SystemService.RetryPolicyOrDefault(ctx)
					policy.Enabled, policy.RetryDelayMs = true, 0
					policy.MaxSingleChannelRetries, policy.MaxChannelRetries = 1, 1
					policy.UpstreamErrorPolicy = biz.UpstreamErrorPolicy{Mode: errorMode, CustomMessage: "safe custom failure"}
					require.NoError(t, handlers.SystemService.SetRetryPolicy(ctx, policy))
				}
				innerDB, inner, innerProject := newResponsesIntegrationFixture(t, supplier.URL, responsesReplayWSChannel)
				configure(innerDB, inner, innerProject, supplier.URL, mode)
				innerLifetime := lifecycle.New()
				defer innerLifetime.Shutdown(nil)
				innerSite := responsesIntegrationGateway(t, innerDB, inner, innerProject, innerLifetime)
				counted := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					middleRequests.Add(1)
					innerSite.Config.Handler.ServeHTTP(w, r)
				}))
				db, outer, project := newResponsesIntegrationFixture(t, counted.URL, responsesReplayWSChannel)
				configure(db, outer, project, counted.URL, biz.UpstreamErrorModePassthrough)
				outerLifetime := lifecycle.New()
				defer outerLifetime.Shutdown(nil)
				conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, outer, project, outerLifetime))
				first := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"root"}`)
				require.Equal(t, "first", gjson.GetBytes(first, "response.id").String(), string(first))
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"synthetic-model","previous_response_id":"first","input":"more"}`)))
				sawOutput := false
				var failure []byte
				for {
					_, event, err := conn.ReadMessage()
					require.NoError(t, err)
					kind := gjson.GetBytes(event, "type").String()
					require.NotEqual(t, "response.completed", kind, string(event))
					if kind == "response.output_text.delta" {
						sawOutput = true
						require.Equal(t, "partial answer", gjson.GetBytes(event, "delta").String())
					}
					if kind == "error" {
						failure = event
						break
					}
				}
				require.Equal(t, stage == "output", sawOutput)
				require.EqualValues(t, http.StatusBadGateway, gjson.GetBytes(failure, "status").Int(), string(failure))
				require.Equal(t, httpclient.ErrCodeUpstreamWebSocketClosed1011, gjson.GetBytes(failure, "error.code").String(), string(failure))
				require.Equal(t, orchestrator.ErrTypeUpstreamError, gjson.GetBytes(failure, "error.type").String())
				message := "Upstream provider closed the WebSocket connection before the response completed (1011)."
				switch mode {
				case biz.UpstreamErrorModeHidden:
					message = biz.DefaultUpstreamErrorMessage
				case biz.UpstreamErrorModeCustom:
					message = "safe custom failure"
				}
				require.Equal(t, message, gjson.GetBytes(failure, "error.message").String())
				require.NotContains(t, string(failure), "private")
				require.NotContains(t, string(failure), "request-body")
				require.EqualValues(t, 2, calls.Load(), "a written create cannot be replayed after 1011")
				require.EqualValues(t, 1, supplierRequests.Load(), "no reconnect or HTTP fallback may retry the supplier")
				require.EqualValues(t, 1, middleRequests.Load(), "no reconnect or backup channel may retry the inner gateway")
				require.Len(t, frames, 2)
				<-frames
				require.Equal(t, "first", gjson.GetBytes(<-frames, "previous_response_id").String())

				for hop, siteDB := range []*ent.Client{innerDB, db} {
					ctx := authz.WithTestBypass(ent.NewContext(t.Context(), siteDB))
					require.Eventually(t, func() bool {
						failed, err := siteDB.RequestExecution.Query().Where(requestexecution.StatusEQ(requestexecution.StatusFailed)).Count(ctx)
						if err != nil || failed != 1 {
							return false
						}
						completed, err := siteDB.Request.Query().Where(request.StatusEQ(request.StatusFailed)).Count(ctx)
						return err == nil && completed == 1
					}, 3*time.Second, 5*time.Millisecond)
					executions := siteDB.RequestExecution.Query().Order(ent.Asc("id")).AllX(ctx)
					require.Len(t, executions, 2)
					execution := executions[1]
					require.NotNil(t, execution.Failure)
					require.Equal(t, httpclient.ErrCodeUpstreamWebSocketClosed1011, execution.Failure.Code)
					require.True(t, execution.Failure.MayHaveExecuted)
					require.Zero(t, execution.Failure.WebSocketRejectionStatus, "a close frame is not an explicit provider rejection")
					diagnostic := execution.Failure.WebSocket
					require.NotNil(t, diagnostic)
					require.Equal(t, websocket.CloseInternalServerErr, diagnostic.CloseCode)
					status := 0
					if hop == 1 {
						status = http.StatusBadGateway
					}
					require.Equal(t, status, diagnostic.Status)
					phase := "awaiting_event"
					if stage != "awaiting_event" {
						phase = "streaming"
					}
					require.Equal(t, phase, diagnostic.Phase)
					require.Equal(t, stage != "awaiting_event", diagnostic.SeenEvent)
					require.False(t, diagnostic.HasResponse, "a previous response.created is not a field on the close frame")
					require.False(t, diagnostic.HasUsage)
					require.Equal(t, "connection_closed", diagnostic.Reason)
					require.NotContains(t, execution.Failure.Body, "private")
					require.Zero(t, siteDB.UsageLog.Query().Where(usagelog.ExecutionIDEQ(execution.ID)).CountX(ctx))
					responsesReplayAssertCharge(t, siteDB, execution.ID, budgetcharge.StatusUnknown)
					responsesReplayAssertCharge(t, siteDB, executions[0].ID, budgetcharge.StatusSettled)
					require.Equal(t, 1, siteDB.UsageLog.Query().CountX(ctx), "the failed turn cannot invent usage or overwrite the completed turn")
				}
			})
		}
	}
}
