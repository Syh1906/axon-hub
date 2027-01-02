package api

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/tracing"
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
	testResponsesWebSocketUpstreamMissingHistory(t, http.StatusBadRequest)
}

func TestResponsesWebSocketConflictMissingHistory(t *testing.T) {
	testResponsesWebSocketUpstreamMissingHistory(t, http.StatusConflict)
}

func testResponsesWebSocketUpstreamMissingHistory(t *testing.T, rejectionStatus int) {
	t.Helper()
	for _, mode := range []string{"restored", "multi_key", "cache_disabled", "expired", "evicted", "second_rejection", "handshake_fallback", "budget_denied", "budget_revoked", "channel_disabled"} {
		t.Run(mode, func(t *testing.T) {
			missing := mode == "cache_disabled" || mode == "expired" || mode == "evicted"
			var calls, connections, posts atomic.Int32
			type sentFrame struct {
				body          []byte
				connection    int32
				authorization string
			}
			frames := make(chan sentFrame, 8)
			recoveryStarted, otherFinished := make(chan struct{}), make(chan struct{})
			beforeRejection := make(chan func(), 1)
			supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !websocket.IsWebSocketUpgrade(r) {
					posts.Add(1)
					if mode != "handshake_fallback" {
						http.Error(w, "unexpected HTTP fallback", http.StatusBadGateway)
						return
					}
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						return
					}
					frames <- sentFrame{body, 0, r.Header.Get("Authorization")}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"recovered-http","status":"completed","output":[]}}`+"\n\n")
					return
				}
				if mode == "handshake_fallback" && connections.Load() != 0 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				generation := connections.Add(1)
				for {
					_, frame, err := conn.ReadMessage()
					if err != nil {
						return
					}
					frames <- sentFrame{frame, generation, r.Header.Get("Authorization")}
					n := calls.Add(1)
					msg := fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","model":"synthetic-model","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"reply-%d"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`, n, n)
					if n == 2 {
						(<-beforeRejection)()
					}
					if mode == "second_rejection" && n == 3 {
						// Let another session choose its transport before this
						// attempt can publish any fresh model evidence.
						close(recoveryStarted)
						select {
						case <-otherFinished:
						case <-t.Context().Done():
							return
						}
					}
					if n == 2 || mode == "second_rejection" && n == 3 {
						msg = fmt.Sprintf(`{"type":"error","status":%d,"error":{"code":"previous_response_not_found","message":"unknown ID"}}`, rejectionStatus)
					}
					if conn.WriteMessage(websocket.TextMessage, []byte(msg)) != nil || n >= 4 || missing && n == 3 {
						return
					}
				}
			}))
			db, h, project := newResponsesIntegrationFixture(t, supplier.URL, func(c *ent.ChannelCreate) {
				responsesReplayWSChannel(c)
				if mode == "multi_key" {
					c.SetCredentials(objects.ChannelCredentials{APIKeys: []string{"first-key", "second-key"}})
				}
			})
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			if mode == "restored" {
				responsesReplayAddBackup(t, db, h, supplier.URL)
			}
			responsesReplayBudget(t, db, h, project, false)
			if rejectionStatus == http.StatusConflict {
				defer responsesReplayAssertLedger(t, db)
			}
			beforeRejection <- func() {
				var err error
				switch mode {
				case "budget_denied":
					var account *ent.BudgetAccount
					account, err = db.BudgetAccount.Query().Only(ctx)
					if err == nil {
						// Zero disables a limit. Lower it below the settled first turn
						// after the delta was admitted but before its rejection arrives.
						account.State.Policy.Rules[0].Limit = 1
						err = account.Update().SetState(account.State).Exec(ctx)
					}
				case "budget_revoked":
					var charge *ent.BudgetCharge
					charge, err = db.BudgetCharge.Query().Order(ent.Desc("id")).First(ctx)
					if err == nil {
						err = charge.Update().SetOwnerExpiresAt(time.Now().Add(-time.Minute)).Exec(ctx)
					}
					if err == nil {
						err = h.ResponseCompletionHandlers.ChatCompletionOrchestrator.UsageLogService.BudgetService.RecoverAttempt(ctx, charge.ExecutionID)
					}
				case "channel_disabled":
					err = db.Channel.Update().SetStatus(channel.StatusDisabled).Exec(ctx)
				}
				if err != nil {
					t.Error(err)
				}
			}
			policy := h.SystemService.RetryPolicyOrDefault(ctx)
			policy.Enabled, policy.MaxChannelRetries, policy.MaxSingleChannelRetries = false, 0, 0
			require.NoError(t, h.SystemService.SetRetryPolicy(ctx, policy))
			gateway := responsesIntegrationGateway(t, db, h, project)
			conn := responsesIntegrationDial(t, gateway)
			first := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"start","prompt_cache_key":"private-root"}`)
			require.Equal(t, "r1", gjson.GetBytes(first, "response.id").Str, string(first))
			require.NotEmpty(t, frames)
			initial := <-frames
			if missing {
				cache := h.responsesCache
				require.Eventually(t, func() bool {
					cache.mu.Lock()
					defer cache.mu.Unlock()
					return len(cache.idle) == 1
				}, 3*time.Second, time.Millisecond)
				switch mode {
				case "cache_disabled":
					require.NoError(t, h.SystemService.UpdateResponsesWebSocketSettings(ctx, biz.UpdateResponsesWebSocketSettingsInput{CacheEnabled: new(false)}))
				case "expired":
					cache.mu.Lock()
					cache.sweepLocked(time.Now().Add(time.Hour))
					cache.mu.Unlock()
				case "evicted":
					limit := cache.policy.Load().CacheMiB << 20
					require.True(t, cache.adjust(int(limit)))
					require.True(t, cache.adjust(-int(limit)))
				}
			}
			const turn = `{"type":"response.create","model":"synthetic-model","previous_response_id":"r1","input":"more"}`
			var event []byte
			if mode == "second_rejection" {
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(turn)))
				responsesIntegrationAwait(t, recoveryStarted)
				status, answer := responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","input":"unrelated session"}`)
				close(otherFinished)
				require.Equal(t, http.StatusOK, status, string(answer))
				require.Zero(t, posts.Load())
				require.Equal(t, "r4", gjson.GetBytes(answer, "id").Str, string(answer))
				var err error
				_, event, err = conn.ReadMessage()
				require.NoError(t, err)
			} else {
				event = responsesIntegrationTurn(t, conn, turn)
			}
			require.NotEmpty(t, frames, string(event))
			delta := <-frames
			require.Equal(t, "r1", gjson.GetBytes(delta.body, "previous_response_id").Str)
			require.Equal(t, initial.connection, delta.connection)
			executions := db.RequestExecution.Query().Order(ent.Asc("id")).AllX(ctx)
			require.GreaterOrEqual(t, len(executions), 2)
			rejected := executions[1]
			rootCache := executions[0].Selection.Cache
			require.NotNil(t, rootCache)
			require.NotEmpty(t, rootCache.InboundKey)
			require.NotEqual(t, "private-root", rootCache.InboundKey)
			require.Equal(t, rootCache.InboundKey, rootCache.OutboundKey)
			require.NotEmpty(t, rootCache.Handshake)
			require.NotEqual(t, rootCache.InboundKey, rootCache.Handshake)
			require.Equal(t, "new", rootCache.Connection)
			require.NotNil(t, rejected.Selection.Cache)
			require.Equal(t, "reused", rejected.Selection.Cache.Connection)
			require.Equal(t, rootCache.Handshake, rejected.Selection.Cache.Handshake)
			if mode == "budget_revoked" {
				require.NotEqual(t, "response.completed", gjson.GetBytes(event, "type").Str, string(event))
				require.Len(t, executions, 2, "revoked execution authority must stop recovery")
				require.EqualValues(t, 2, calls.Load())
				require.Zero(t, posts.Load())
				require.Equal(t, "budget_denied", rejected.RetryDecision)
				responsesReplayAssertCharge(t, db, rejected.ID, budgetcharge.StatusUnknown)
				charge := db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(rejected.ID)).OnlyX(ctx)
				require.NotNil(t, charge.OwnerToken)
				require.Empty(t, *charge.OwnerToken)
				return
			}
			responsesReplayAssertRejected(t, rejected)
			if rejectionStatus == http.StatusConflict {
				require.Equal(t, http.StatusConflict, rejected.Failure.WebSocketRejectionStatus)
				require.NotNil(t, rejected.Failure.WebSocket)
				diagnostic := rejected.Failure.WebSocket
				require.Equal(t, http.StatusConflict, diagnostic.Status)
				require.Zero(t, diagnostic.CloseCode)
				require.Equal(t, "awaiting_event", diagnostic.Phase)
				require.Equal(t, "continuation_rejected", diagnostic.Reason)
				require.False(t, diagnostic.SeenEvent)
				require.False(t, diagnostic.HasResponse)
				require.False(t, diagnostic.HasUsage)
			}
			responsesReplayAssertCharge(t, db, rejected.ID, budgetcharge.StatusReleased)
			if mode == "channel_disabled" {
				require.Equal(t, "previous_response_not_found", gjson.GetBytes(event, "error.code").Str, string(event))
				require.EqualValues(t, rejectionStatus, gjson.GetBytes(event, "status").Int(), string(event))
				require.Len(t, executions, 2, "disabled channels must not dispatch a recovery elsewhere")
				require.Equal(t, "continuation_unavailable", rejected.RetryDecision)
				require.EqualValues(t, 2, calls.Load())
				require.Zero(t, posts.Load())
				return
			}
			if missing {
				require.Equal(t, "previous_response_not_found", gjson.GetBytes(event, "error.code").Str, string(event))
				require.EqualValues(t, rejectionStatus, gjson.GetBytes(event, "status").Int(), string(event))
				require.Len(t, executions, 2, "missing snapshots must not create a recovery execution")
				require.Equal(t, "continuation_unavailable", rejected.RetryDecision)
				require.EqualValues(t, 2, calls.Load())
			} else {
				if mode == "second_rejection" {
					require.Len(t, executions, 4)
					other := executions[3]
					require.NotEqual(t, rejected.RequestID, other.RequestID)
					require.Equal(t, rejected.ChannelID, other.ChannelID)
					require.Equal(t, rejected.Selection.WebSocketIdentity, other.Selection.WebSocketIdentity)
					require.Equal(t, "websocket", other.Selection.UpstreamTransport)
				} else {
					require.Len(t, executions, 3)
				}
				recovery := executions[2]
				require.Equal(t, rejected.RequestID, recovery.RequestID)
				require.Equal(t, "continuation_recovery", rejected.RetryDecision)
				require.Equal(t, rejected.ChannelID, recovery.ChannelID)
				require.Equal(t, rejected.ModelID, recovery.ModelID)
				require.Equal(t, rejected.Selection.KeyRef, recovery.Selection.KeyRef)
				require.Equal(t, rejected.Selection.UpstreamRef, recovery.Selection.UpstreamRef)
				require.Equal(t, rejected.Selection.WebSocketEndpoint, recovery.Selection.WebSocketEndpoint)
				require.Equal(t, rejected.Selection.WebSocketIdentity, recovery.Selection.WebSocketIdentity)
				if mode == "budget_denied" {
					require.Equal(t, "insufficient_budget", gjson.GetBytes(event, "error.code").Str, string(event))
					require.Equal(t, objects.RequestExecutionDispatchPending, recovery.Selection.Dispatch)
					require.Equal(t, "budget_denied", recovery.RetryDecision)
					require.EqualValues(t, 2, calls.Load())
					require.Zero(t, posts.Load())
					require.Zero(t, db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(recovery.ID)).CountX(ctx), "a denied recovery must not acquire a fresh reservation")
					return
				}
				require.NotNil(t, recovery.Selection.Transfer.RestoredBytes)
				if mode != "second_rejection" {
					require.Equal(t, "restored", recovery.Selection.Transfer.History)
				}
				require.Equal(t, "full", recovery.Selection.Transfer.UpstreamMode)
				require.NotEmpty(t, frames, string(event))
				restored := <-frames
				require.NotEqual(t, delta.connection, restored.connection)
				require.NotEmpty(t, delta.authorization)
				require.Equal(t, initial.authorization, delta.authorization)
				require.Equal(t, initial.authorization, restored.authorization)
				require.Equal(t, gjson.GetBytes(delta.body, "model").Str, gjson.GetBytes(restored.body, "model").Str)
				require.False(t, gjson.GetBytes(restored.body, "previous_response_id").Exists())
				for _, text := range []string{"start", "reply-1", "more"} {
					require.Contains(t, string(restored.body), text)
				}
				if mode == "handshake_fallback" {
					require.Equal(t, "recovered-http", gjson.GetBytes(event, "response.id").Str, string(event))
					require.EqualValues(t, 1, posts.Load())
					require.Equal(t, "http", recovery.Selection.UpstreamTransport)
					require.Equal(t, "websocket_handshake_failed", recovery.Selection.TransportFallbackReason)
					return
				}
				if mode == "second_rejection" {
					require.Equal(t, "previous_response_not_found", gjson.GetBytes(event, "error.code").Str, string(event))
					require.EqualValues(t, 4, calls.Load(), "one initial turn, two attempts and one unrelated request")
					responsesReplayAssertCharge(t, db, recovery.ID, budgetcharge.StatusUnknown)
					if rejectionStatus == http.StatusConflict {
						require.NotNil(t, recovery.Failure)
						require.True(t, recovery.Failure.MayHaveExecuted, "a full-history attempt cannot authorize another replay")
						require.Zero(t, recovery.Failure.WebSocketRejectionStatus)
						require.Nil(t, recovery.ResponseStatusCode)
						require.NotNil(t, recovery.Failure.WebSocket)
						require.Equal(t, http.StatusConflict, recovery.Failure.WebSocket.Status)
						require.NotEqual(t, "continuation_rejected", recovery.Failure.WebSocket.Reason)
					}
				} else {
					require.EqualValues(t, 3, calls.Load(), "the rejected delta permits exactly one full-history resend")
					require.Equal(t, "r3", gjson.GetBytes(event, "response.id").Str, string(event))
					responsesReplayAssertCharge(t, db, recovery.ID, budgetcharge.StatusSettled)
					next := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","previous_response_id":"r3","input":"again"}`)
					require.Equal(t, "r4", gjson.GetBytes(next, "response.id").Str, string(next))
					require.NotEmpty(t, frames, string(next))
					continued := <-frames
					require.Equal(t, restored.connection, continued.connection)
					require.Equal(t, "r3", gjson.GetBytes(continued.body, "previous_response_id").Str)
					require.NotContains(t, string(continued.body), "reply-1")
				}
			}
			if missing {
				// A new HTTP session shares the verified route but not the rejected lane.
				status, answer := responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","input":"unrelated session"}`)
				require.Equal(t, http.StatusOK, status, string(answer))
				require.Zero(t, posts.Load(), "continuation errors must not downgrade other sessions to HTTP")
				require.NotEmpty(t, frames, string(answer))
				unrelated := <-frames
				require.False(t, gjson.GetBytes(unrelated.body, "previous_response_id").Exists())
			}
		})
	}
}

func TestResponsesWebSocketContinuationUnsafeFramesNeverReplay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []string
	}{
		{"response_failed", []string{`{"type":"response.failed","response":{"id":"failed","status":"failed","output":[],"error":{"code":"previous_response_not_found","message":"unknown ID"}}}`}},
		{"failed_hidden", []string{`{"type":"response.failed","response":{"status":"failed","error":{"code":"previous_response_not_found","message":"private provider message"}}}`}},
		{"failed_custom", []string{`{"type":"response.failed","response":{"status":"failed","error":{"code":"previous_response_not_found","message":"private provider message"}}}`}},
		{"raw_failed_hidden", []string{`{"type":"response.failed","response":{"id":"failed","status":"failed","error":{"code":"previous_response_not_found","message":"private provider message","private":"private provider data"}}}`}},
		{"raw_failed_custom", []string{`{"type":"response.failed","response":{"id":"failed","status":"failed","error":{"code":"previous_response_not_found","message":"private provider message"}}}`}},
		{"raw_failed_server", []string{`{"type":"response.done","response":{"id":"failed","status":"failed","error":{"code":"previous_response_not_found","status_code":503,"message":"private provider message"}}}`}},
		{"raw_duplicate_hidden", []string{`{"type":"response.failed","response":{"id":"failed","status":"failed","error":{"code":"previous_response_not_found","message":"private provider first"},"error":{"code":"other","message":"private provider last"}}}`}},
		{"raw_duplicate_custom", []string{`{"type":"response.failed","response":{"id":"failed","status":"failed","error":{"code":"other","message":"private provider first"},"error":{"code":"previous_response_not_found","message":"private provider last"}}}`}},
		{"raw_duplicate_code", []string{`{"type":"response.failed","response":{"id":"failed","status":"failed","error":{"code":"other","code":"previous_response_not_found","message":"private provider last"}}}`}},
		{"late_failed_hidden", []string{`{"type":"response.created","response":{"id":"failed","status":"in_progress"}}`, `{"type":"response.output_text.delta","delta":"text","output_index":0,"content_index":0}`, `{"type":"response.failed","response":{"id":"failed","status":"failed","error":{"code":"previous_response_not_found","message":"private provider message"},"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`}},
		{"response_failed_flat_fee", []string{`{"type":"response.failed","response":{"id":"failed","status":"failed","output":[],"error":{"code":"previous_response_not_found","message":"unknown ID"}}}`}},
		{"response_failed_flat_fee_with_usage", []string{`{"type":"response.failed","response":{"id":"failed","status":"failed","output":[],"error":{"code":"previous_response_not_found","message":"unknown ID"},"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`}},
		{"after_created", []string{`{"type":"response.created","response":{"id":"started","status":"in_progress"}}`, `{"type":"error","status":400,"error":{"code":"previous_response_not_found","message":"unknown ID"}}`}},
		{"late_hidden", []string{`{"type":"response.created","response":{"id":"started","status":"in_progress"}}`, `{"type":"response.output_text.delta","delta":"started","output_index":0,"content_index":0}`, `{"type":"error","status":400,"error":{"code":"previous_response_not_found","message":"private provider message","private":"private provider data"}}`}},
		{"with_usage", []string{`{"type":"error","status":400,"error":{"code":"previous_response_not_found","message":"unknown ID"},"usage":{"input_tokens":1}}`}},
		{"with_response", []string{`{"type":"error","status":400,"error":{"code":"previous_response_not_found","message":"unknown ID"},"response":{"id":"started"}}`}},
		{"nested_status_503", []string{`{"type":"error","error":{"status":503,"code":"previous_response_not_found","message":"server unavailable"}}`}},
		{"malformed_status", []string{`{"type":"error","status":"500","error":{"status":400,"code":"server_error","message":"ambiguous status"}}`}},
		{"ordinary_failed", []string{`{"type":"response.failed","response":{"id":"failed","status":"failed","error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"try later","status":429}}}`}},
		{"after_write_disconnect", nil},
		{"conflict_usage_null", []string{`{"type":"error","status":409,"error":{"code":"previous_response_not_found","message":"unknown ID"},"usage":null}`}},
		{"conflict_response_null", []string{`{"type":"error","status":409,"error":{"code":"previous_response_not_found","message":"unknown ID"},"response":null}`}},
		{"conflict_nested_usage_null", []string{`{"type":"error","status":409,"error":{"code":"previous_response_not_found","message":"unknown ID","usage":null}}`}},
		{"conflict_nested_response_null", []string{`{"type":"error","status":409,"error":{"code":"previous_response_not_found","message":"unknown ID","response":null}}`}},
		{"conflict_prior_event", []string{`{"type":"response.created","response":{"id":"started","status":"in_progress"}}`, `{"type":"error","status":409,"error":{"code":"previous_response_not_found","message":"unknown ID"}}`}},
		{"conflict_other_code", []string{`{"type":"error","status":409,"error":{"code":"server_error","message":"previous_response_not_found"}}`}},
		{"conflict_plain", []string{`{"type":"error","status":409,"error":{"message":"previous_response_not_found"}}`}},
		{"conflict_unrelated", []string{`{"type":"error","status":409,"error":{"code":"conflict","message":"ordinary conflict"}}`}},
		{"conflict_not_found", []string{`{"type":"error","status":404,"error":{"code":"previous_response_not_found","message":"unknown ID"}}`}},
		{"conflict_status_disagreement", []string{`{"type":"error","status":409,"error":{"status":400,"code":"previous_response_not_found","message":"unknown ID"}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				for {
					_, _, err := conn.ReadMessage()
					if err != nil {
						return
					}
					events := []string{`{"type":"response.completed","response":{"id":"old","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`}
					n := calls.Add(1)
					if n == 2 {
						events = tc.events
						if len(events) == 0 {
							return
						}
					}
					for _, event := range events {
						if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
							return
						}
					}
					if n > 2 {
						return
					}
				}
			}))
			db, h, project := newResponsesIntegrationFixture(t, supplier.URL, responsesReplayWSChannel)
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			responsesReplayBudget(t, db, h, project, strings.Contains(tc.name, "flat_fee"))
			if strings.HasPrefix(tc.name, "conflict_") {
				defer responsesReplayAssertLedger(t, db)
			}
			policy := h.SystemService.RetryPolicyOrDefault(ctx)
			policy.Enabled, policy.MaxChannelRetries, policy.MaxSingleChannelRetries, policy.RetryDelayMs = true, 1, 2, 0
			switch tc.name {
			case "late_hidden", "failed_hidden", "raw_failed_hidden", "raw_failed_server", "late_failed_hidden", "raw_duplicate_hidden", "raw_duplicate_code":
				policy.Enabled = tc.name == "failed_hidden" || tc.name == "late_failed_hidden"
				policy.UpstreamErrorPolicy = biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeHidden}
			case "failed_custom", "raw_failed_custom", "raw_duplicate_custom":
				policy.Enabled = tc.name == "failed_custom"
				policy.UpstreamErrorPolicy = biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModeCustom, CustomMessage: "safe message"}
			}
			require.NoError(t, h.SystemService.SetRetryPolicy(ctx, policy))
			conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, h, project))
			first := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"start"}`)
			require.Equal(t, "old", gjson.GetBytes(first, "response.id").Str, string(first))
			event := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","previous_response_id":"old","input":"more"}`)
			require.NotEqual(t, "response.completed", gjson.GetBytes(event, "type").Str, string(event))
			require.EqualValues(t, 2, calls.Load())
			executions := db.RequestExecution.Query().Order(ent.Asc("id")).AllX(ctx)
			require.Len(t, executions, 2)
			status := budgetcharge.StatusUnknown
			if tc.name == "response_failed_flat_fee_with_usage" || tc.name == "late_failed_hidden" {
				status = budgetcharge.StatusSettled
			}
			responsesReplayAssertCharge(t, db, executions[1].ID, status)
			if strings.HasPrefix(tc.name, "conflict_") {
				failure := executions[1].Failure
				require.NotNil(t, failure)
				require.True(t, failure.MayHaveExecuted, "only an unambiguous first delta rejection proves non-execution")
				require.Zero(t, failure.WebSocketRejectionStatus)
				require.Nil(t, executions[1].ResponseStatusCode, "WS business statuses are not HTTP response statuses")
				require.NotNil(t, failure.WebSocket)
				diagnostic := failure.WebSocket
				if tc.name == "conflict_not_found" {
					require.Equal(t, http.StatusNotFound, diagnostic.Status)
				} else {
					require.Equal(t, http.StatusConflict, diagnostic.Status)
				}
				require.Zero(t, diagnostic.CloseCode)
				require.NotEqual(t, "continuation_rejected", diagnostic.Reason)
				require.Equal(t, tc.name == "conflict_prior_event", diagnostic.SeenEvent)
				if tc.name == "conflict_prior_event" {
					require.Equal(t, "streaming", diagnostic.Phase)
					require.Equal(t, "prior_event", diagnostic.Reason)
				} else {
					require.Equal(t, "awaiting_event", diagnostic.Phase)
				}
				hasUsage := tc.name == "conflict_usage_null" || tc.name == "conflict_nested_usage_null"
				hasResponse := tc.name == "conflict_response_null" || tc.name == "conflict_nested_response_null"
				require.Equal(t, hasUsage, diagnostic.HasUsage, "explicit null is still ambiguous execution evidence")
				require.Equal(t, hasResponse, diagnostic.HasResponse, "diagnostics describe the failed frame, not earlier response.created")
				if hasUsage || hasResponse {
					require.Equal(t, "execution_evidence", diagnostic.Reason)
				}
			}
			if strings.Contains(tc.name, "flat_fee") {
				if status == budgetcharge.StatusUnknown {
					require.Zero(t, db.UsageLog.Query().Where(usagelog.ExecutionIDEQ(executions[1].ID)).CountX(ctx), "a failed response without final usage must not create a fixed-fee bill")
				} else {
					usage := db.UsageLog.Query().Where(usagelog.ExecutionIDEQ(executions[1].ID)).OnlyX(ctx)
					require.EqualValues(t, 10, usage.PromptTokens)
					require.EqualValues(t, 2, usage.CompletionTokens)
					require.NotNil(t, usage.TotalCost)
					require.InDelta(t, 1.0, *usage.TotalCost, 1e-9)
				}
			}
			switch tc.name {
			case "raw_failed_hidden", "raw_failed_custom", "raw_failed_server", "late_failed_hidden", "raw_duplicate_hidden", "raw_duplicate_custom", "raw_duplicate_code":
				want := biz.DefaultUpstreamErrorMessage
				if tc.name == "raw_failed_custom" || tc.name == "raw_duplicate_custom" {
					want = "safe message"
				}
				require.Equal(t, "response.failed", gjson.GetBytes(event, "type").Str, string(event))
				require.Equal(t, "failed", gjson.GetBytes(event, "response.id").Str)
				require.Equal(t, want, gjson.GetBytes(event, "response.error.message").Str)
				require.NotContains(t, string(event), "private provider")
				if tc.name == "late_failed_hidden" {
					require.EqualValues(t, 12, gjson.GetBytes(event, "response.usage.total_tokens").Int())
				}
				if tc.name == "raw_failed_server" {
					require.EqualValues(t, 503, gjson.GetBytes(event, "response.error.status").Int(), string(event))
				}
				if strings.HasPrefix(tc.name, "raw_duplicate_") {
					require.Equal(t, 1, strings.Count(string(event), `"error":`), string(event))
					require.EqualValues(t, 502, gjson.GetBytes(event, "response.error.status").Int(), string(event))
				}
			case "late_hidden", "failed_hidden", "failed_custom":
				want := biz.DefaultUpstreamErrorMessage
				if tc.name == "failed_custom" {
					want = "safe message"
				}
				require.Equal(t, want, gjson.GetBytes(event, "error.message").Str, string(event))
				require.NotContains(t, string(event), "private provider")
				require.True(t, gjson.GetBytes(event, "response").Exists())
			case "nested_status_503":
				require.EqualValues(t, 503, gjson.GetBytes(event, "status").Int(), string(event))
				require.Nil(t, executions[1].ResponseStatusCode, "a WS error frame is not an HTTP response")
				require.NotNil(t, executions[1].Failure)
				require.Equal(t, "upstream_stream", executions[1].Failure.Source)
				require.Equal(t, "previous_response_not_found", executions[1].Failure.Code)
				require.True(t, executions[1].Failure.MayHaveExecuted)
			case "ordinary_failed":
				failure := executions[1].Failure
				require.NotNil(t, failure)
				require.Equal(t, "rate_limit_exceeded", failure.Code)
				require.Equal(t, "rate_limit_error", failure.Type)
				require.True(t, failure.MayHaveExecuted)
				require.NotNil(t, failure.WebSocket)
				require.Equal(t, 429, failure.WebSocket.Status)
				require.True(t, failure.WebSocket.HasResponse)
			case "response_failed":
				require.NotNil(t, executions[1].Failure)
				require.True(t, executions[1].Failure.MayHaveExecuted, "pre-read must persist the write before the first failure snapshot")
			}
			if tc.name != "after_write_disconnect" && tc.name != "nested_status_503" && tc.name != "malformed_status" && tc.name != "raw_failed_server" {
				gateway := responsesIntegrationGateway(t, db, h, project)
				status, body := responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","input":"unrelated session"}`)
				require.Equal(t, http.StatusOK, status, string(body))
				require.EqualValues(t, 3, calls.Load())
			}
		})
	}
}

func TestResponsesHTTPPreservesAggregateFailureWithoutID(t *testing.T) {
	for _, tc := range []struct {
		name        string
		flatFee     bool
		progress    bool
		statusField string
	}{
		{name: "no usage", flatFee: true},
		{name: "intermediate usage only flat fee", flatFee: true, progress: true},
		{name: "intermediate usage only token price", progress: true},
		{name: "explicit server failure", flatFee: true, statusField: `"status_code":503,`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if _, _, err := conn.ReadMessage(); err != nil {
					t.Error(err)
					return
				}
				calls.Add(1)
				if tc.progress {
					assert.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.in_progress","response":{"status":"in_progress","usage":{"input_tokens":13,"output_tokens":2,"total_tokens":15}}}`)))
				}
				assert.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.failed",`+tc.statusField+`"response":{"status":"failed","output":[],"error":{"code":"previous_response_not_found","message":"missing history"}}}`)))
			}))
			db, h, project := newResponsesIntegrationFixture(t, supplier.URL, responsesReplayWSChannel)
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			responsesReplayBudget(t, db, h, project, tc.flatFee)
			gateway := responsesIntegrationGateway(t, db, h, project)
			status, body := responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","input":"hello","stream":false}`)
			require.Equal(t, http.StatusOK, status, string(body))
			require.Equal(t, "failed", gjson.GetBytes(body, "status").Str, string(body))
			require.Equal(t, "previous_response_not_found", gjson.GetBytes(body, "error.code").Str)
			require.EqualValues(t, 1, calls.Load())
			ex := db.RequestExecution.Query().OnlyX(ctx)
			require.Equal(t, "failed", string(ex.Status))
			require.Nil(t, ex.ResponseStatusCode)
			require.NotNil(t, ex.Failure)
			require.True(t, ex.Failure.MayHaveExecuted)
			require.Equal(t, "upstream_stream", ex.Failure.Source)
			require.False(t, gjson.GetBytes(body, "usage").Exists(), string(body))
			if tc.statusField == "" {
				require.Equal(t, "upstream_missing", ex.Selection.Transfer.History)
			} else {
				require.EqualValues(t, 503, gjson.GetBytes(body, "error.status").Int())
				require.NotEqual(t, "upstream_missing", ex.Selection.Transfer.History)
			}
			responsesReplayAssertCharge(t, db, ex.ID, budgetcharge.StatusUnknown)
			require.Zero(t, db.UsageLog.Query().CountX(ctx))
		})
	}
}

func TestResponsesHTTPMatchedPrefixRecovery(t *testing.T) {
	const answer = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}`
	for _, tc := range []struct {
		stream bool
		mode   string
	}{
		{false, "matched_prefix"},
		{true, "matched_prefix"},
		{false, "null_previous"},
		{true, "null_previous"},
		{false, "explicit_previous"},
		{true, "explicit_previous"},
	} {
		t.Run(fmt.Sprintf("%s/stream_%t", tc.mode, tc.stream), func(t *testing.T) {
			var calls, connections, posts atomic.Int32
			frames := make(chan []byte, 8)
			generations := make(chan int32, 8)
			supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !websocket.IsWebSocketUpgrade(r) {
					posts.Add(1)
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
				generation := connections.Add(1)
				for {
					_, frame, err := conn.ReadMessage()
					if err != nil {
						return
					}
					frames <- frame
					generations <- generation
					n := calls.Add(1)
					event := fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","object":"response","model":"synthetic-model","status":"completed","output":[%s]}}`, n, answer)
					if n == 2 {
						event = `{"type":"error","error":{"code":"previous_response_not_found","message":"unknown ID"}}`
					}
					if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil || n >= 3 {
						return
					}
				}
			}))
			db, h, project := newResponsesIntegrationFixture(t, supplier.URL, responsesReplayWSChannel)
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			responsesReplayBudget(t, db, h, project, false)
			policy := h.SystemService.RetryPolicyOrDefault(ctx)
			policy.Enabled, policy.MaxChannelRetries, policy.MaxSingleChannelRetries = false, 0, 0
			require.NoError(t, h.SystemService.SetRetryPolicy(ctx, policy))
			router := responsesFixtureRouter(db, project)
			rs := h.ResponseCompletionHandlers.ChatCompletionOrchestrator.RequestService
			router.Use(middleware.WithInferenceBody(rs.PayloadService), middleware.WithTrace(tracing.Config{CodexTraceEnabled: true}, biz.NewTraceService(biz.TraceServiceParams{Ent: db, RequestService: rs})))
			router.POST("/v1/responses", h.CreateResponse)
			gateway := responsesIntegrationServer(t, router)
			post := func(input, previous string) []byte {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, gateway.URL+"/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":"synthetic-model","stream":%t,%s"input":%s}`, tc.stream, previous, input)))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Session_id", "prefix-recovery")
				response, err := gateway.Client().Do(req)
				require.NoError(t, err)
				body, err := io.ReadAll(response.Body)
				require.NoError(t, response.Body.Close())
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, response.StatusCode, string(body))
				require.NotContains(t, string(body), "previous_response_not_found")
				return body
			}
			const first = `{"type":"message","role":"user","content":[{"type":"input_text","text":"root"}]}`
			const next = `{"type":"message","role":"user","content":[{"type":"input_text","text":"more"}]}`
			require.Contains(t, string(post("["+first+"]", "")), `"r1"`)
			require.NotEmpty(t, frames)
			<-frames
			require.NotEmpty(t, generations)
			originalGeneration := <-generations
			const input = "[" + first + "," + answer + "," + next + "]"
			requestInput, previous := input, ""
			switch tc.mode {
			case "null_previous":
				previous = `"previous_response_id":null,`
			case "explicit_previous":
				requestInput, previous = "["+next+"]", `"previous_response_id":"r1",`
			}
			require.Contains(t, string(post(requestInput, previous)), `"r3"`)
			require.Len(t, frames, 2)
			require.Len(t, generations, 2)
			delta, full := <-frames, <-frames
			require.Equal(t, originalGeneration, <-generations)
			require.NotEqual(t, originalGeneration, <-generations)
			require.Equal(t, "r1", gjson.GetBytes(delta, "previous_response_id").Str)
			require.JSONEq(t, "["+next+"]", gjson.GetBytes(delta, "input").Raw)
			require.False(t, gjson.GetBytes(full, "previous_response_id").Exists())
			require.JSONEq(t, input, gjson.GetBytes(full, "input").Raw)
			require.EqualValues(t, 3, calls.Load())
			require.Zero(t, posts.Load())
			executions := db.RequestExecution.Query().Order(ent.Asc("id")).AllX(ctx)
			require.Len(t, executions, 3)
			rejected, recovered := executions[1], executions[2]
			responsesReplayAssertRejected(t, rejected)
			responsesReplayAssertCharge(t, db, rejected.ID, budgetcharge.StatusReleased)
			require.Equal(t, "continuation_recovery", rejected.RetryDecision)
			require.Equal(t, "full", recovered.Selection.Transfer.UpstreamMode)
			require.Equal(t, "restored", recovered.Selection.Transfer.History)
			require.Equal(t, rejected.ChannelID, recovered.ChannelID)
			require.Equal(t, rejected.Selection.KeyRef, recovered.Selection.KeyRef)
		})
	}
}

func TestResponsesHTTPMatchedPrefixRecoveryContinuesDeltaNextTurn(t *testing.T) {
	const answer1 = `{"id":"msg_r1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok1"}]}`
	const answer1Echo = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok1"}],"id":"msg_r1"}`
	const answer3 = `{"id":"msg_r3","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok3"}]}`
	const answer3Echo = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok3"}],"id":"msg_r3"}`

	for _, tc := range []struct {
		name         string
		largeHistory bool
	}{
		{"raw_below_16MiB", false},
		{"hybrid_above_16MiB", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, connections, posts atomic.Int32
			frames := make(chan []byte, 8)
			generations := make(chan int32, 8)
			supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !websocket.IsWebSocketUpgrade(r) {
					posts.Add(1)
					http.Error(w, "unexpected HTTP fallback", http.StatusBadGateway)
					return
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
					t.Error(err)
					return
				}
				generation := connections.Add(1)
				for {
					_, frame, err := conn.ReadMessage()
					if err != nil {
						return
					}
					frames <- frame
					generations <- generation
					n := calls.Add(1)
					var event string
					switch n {
					case 1:
						event = fmt.Sprintf(`{"type":"response.completed","response":{"id":"r1","object":"response","model":"synthetic-model","status":"completed","output":[%s]}}`, answer1)
					case 2:
						event = `{"type":"error","error":{"code":"previous_response_not_found","message":"unknown ID"}}`
					case 3:
						event = fmt.Sprintf(`{"type":"response.completed","response":{"id":"r3","object":"response","model":"synthetic-model","status":"completed","output":[%s]}}`, answer3)
					default:
						event = fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","object":"response","model":"synthetic-model","status":"completed","output":[]}}`, n)
					}
					if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
						return
					}
					if n == 2 || n >= 4 {
						return
					}
				}
			}))

			db, h, project := newResponsesIntegrationFixture(t, supplier.URL, responsesReplayWSChannel)
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			responsesReplayBudget(t, db, h, project, false)
			policy := h.SystemService.RetryPolicyOrDefault(ctx)
			policy.Enabled, policy.MaxChannelRetries, policy.MaxSingleChannelRetries = false, 0, 0
			require.NoError(t, h.SystemService.SetRetryPolicy(ctx, policy))
			rs := h.ResponseCompletionHandlers.ChatCompletionOrchestrator.RequestService
			if tc.largeHistory {
				rs.PayloadService = biz.NewRequestPayloadService(biz.RequestPayloadConfig{
					MaxInflightBodyMiB:                  64,
					ResponsesWSLargeHistoryMode:         "trial",
					ResponsesWSLargeHistoryTrialPercent: 100,
				})
			}
			router := responsesFixtureRouter(db, project)
			router.Use(middleware.WithInferenceBody(rs.PayloadService), middleware.WithTrace(tracing.Config{CodexTraceEnabled: true}, biz.NewTraceService(biz.TraceServiceParams{Ent: db, RequestService: rs})))
			router.POST("/v1/responses", h.CreateResponse)
			gateway := responsesIntegrationServer(t, router)

			post := func(input string) []byte {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, gateway.URL+"/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":"synthetic-model","stream":true,"input":%s}`, input)))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Session_id", "prefix-recovery-continue-"+tc.name)
				response, err := gateway.Client().Do(req)
				require.NoError(t, err)
				body, err := io.ReadAll(response.Body)
				require.NoError(t, response.Body.Close())
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, response.StatusCode, string(body))
				require.NotContains(t, string(body), "previous_response_not_found")
				return body
			}

			first := `{"type":"message","role":"user","content":[{"type":"input_text","text":"root"}]}`
			if tc.largeHistory {
				// >16 MiB item triggers hybrid evidence mode on default 16 MiB executor limit.
				big := strings.Repeat("A", 17<<20)
				first = `{"type":"message","role":"user","content":[{"type":"input_text","text":"` + big + `"}]}`
			}
			const next2 = `{"type":"message","role":"user","content":[{"type":"input_text","text":"turn2"}]}`
			const next3 = `{"type":"message","role":"user","content":[{"type":"input_text","text":"turn3"}]}`

			// Turn 1: full history establishes r1.
			require.Contains(t, string(post("["+first+"]")), `"r1"`)
			<-frames
			gen1 := <-generations

			// Turn 2: delta referencing r1 is rejected, then recovered with full history -> r3 on a fresh connection.
			turn2Input := "[" + first + "," + answer1Echo + "," + next2 + "]"
			require.Contains(t, string(post(turn2Input)), `"r3"`)
			delta2, full2 := <-frames, <-frames
			require.Equal(t, gen1, <-generations)
			gen2 := <-generations
			require.NotEqual(t, gen1, gen2)
			require.Equal(t, "r1", gjson.GetBytes(delta2, "previous_response_id").Str)
			require.JSONEq(t, "["+next2+"]", gjson.GetBytes(delta2, "input").Raw)
			require.False(t, gjson.GetBytes(full2, "previous_response_id").Exists())
			full2Inputs := gjson.GetBytes(full2, "input").Array()
			require.Len(t, full2Inputs, 3)
			require.JSONEq(t, first, full2Inputs[0].Raw)
			require.JSONEq(t, answer1Echo, full2Inputs[1].Raw)
			require.JSONEq(t, next2, full2Inputs[2].Raw)
			if tc.largeHistory {
				require.Greater(t, len(full2), 16<<20)
			} else {
				require.JSONEq(t, turn2Input, gjson.GetBytes(full2, "input").Raw)
			}

			// Turn 3: MUST reuse the recovered connection (gen2) and continue as a tiny delta referencing r3!
			turn3Input := "[" + first + "," + answer1Echo + "," + next2 + "," + answer3Echo + "," + next3 + "]"
			require.Contains(t, string(post(turn3Input)), `"r4"`)
			delta3 := <-frames
			gen3 := <-generations
			require.Equal(t, gen2, gen3, "Turn 3 must reuse the recovered WebSocket connection")
			require.Equal(t, "r3", gjson.GetBytes(delta3, "previous_response_id").Str)
			require.JSONEq(t, "["+next3+"]", gjson.GetBytes(delta3, "input").Raw)
			require.Less(t, len(delta3), 2048)

			require.EqualValues(t, 4, calls.Load())
			require.EqualValues(t, 2, connections.Load())
			require.Zero(t, posts.Load())

			executions := db.RequestExecution.Query().Order(ent.Asc("id")).AllX(ctx)
			require.Len(t, executions, 4)
			rejected, recovered, continued := executions[1], executions[2], executions[3]
			responsesReplayAssertRejected(t, rejected)
			responsesReplayAssertCharge(t, db, rejected.ID, budgetcharge.StatusReleased)
			require.Equal(t, "full", recovered.Selection.Transfer.UpstreamMode)
			require.Equal(t, "restored", recovered.Selection.Transfer.History)
			require.Equal(t, "delta", continued.Selection.Transfer.UpstreamMode)
		})
	}
}

func responsesReplayAddBackup(t *testing.T, db *ent.Client, handlers *OpenAIHandlers, upstreamURL string) {
	t.Helper()
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	create := db.Channel.Create().SetType(channel.TypeOpenaiResponses).SetName("recovery-backup").SetStatus(channel.StatusEnabled).
		SetBaseURL(upstreamURL).SetSupportedModels([]string{"synthetic-model"}).SetDefaultTestModel("synthetic-model").
		SetCredentials(objects.ChannelCredentials{APIKey: "backup-key"})
	responsesReplayWSChannel(create)
	backup := create.SaveX(ctx)
	model := db.Model.Query().OnlyX(ctx)
	settings := *model.Settings
	settings.Associations = append(settings.Associations, &objects.ModelAssociation{Type: "channel_model", ChannelModel: &objects.ChannelModelAssociation{ChannelID: backup.ID, ModelID: "synthetic-model"}})
	model.Update().SetSettings(&settings).SaveX(ctx)
	require.NoError(t, handlers.ChannelService.ReloadEnabledChannelsCache(ctx))
}

func responsesReplayWSChannel(c *ent.ChannelCreate) {
	c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}, {APIFormat: "openai/responses-ws"}})
	c.SetSettings(&objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportPreferWS})
}

func responsesReplayBudget(t *testing.T, db *ent.Client, handlers *OpenAIHandlers, project *ent.Project, flatFee bool) {
	t.Helper()
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	key := db.APIKey.Query().OnlyX(ctx)
	state := budget.NewState()
	state.Policy.StartedAt = time.Now().Add(-time.Second)
	state.Policy.Rules = []budget.Rule{{Period: budget.Total, Mode: budget.Fixed, Limit: 1_000_000_000}}
	db.BudgetAccount.Create().SetProjectID(project.ID).SetOwnerKind(budgetaccount.OwnerKindKey).SetOwnerID(key.ID).SetState(state).SaveX(ctx)
	service := handlers.ChannelService
	pricing := objects.Pricing{Mode: objects.PricingModeUsagePerUnit, UsagePerUnit: lo.ToPtr(decimal.NewFromInt(1))}
	price := objects.ModelPrice{Items: []objects.ModelPriceItem{
		{ItemCode: objects.PriceItemCodeUsage, Pricing: pricing},
		{ItemCode: objects.PriceItemCodeCompletion, Pricing: pricing},
	}}
	if flatFee {
		price.Items = []objects.ModelPriceItem{{ItemCode: objects.PriceItemCodeUsage, Pricing: objects.Pricing{Mode: objects.PricingModeFlatFee, FlatFee: lo.ToPtr(decimal.NewFromInt(1))}}}
	}
	for _, ch := range service.GetEnabledChannels() {
		db.ChannelModelPrice.Create().SetChannelID(ch.ID).SetModelID("synthetic-model").SetPrice(price).SetReferenceID(fmt.Sprintf("continuation-recovery-%d", ch.ID)).SaveX(ctx)
		service.PreloadModelPricesForTest(ctx, ch)
	}
}

func responsesReplayAssertRejected(t *testing.T, execution *ent.RequestExecution) {
	t.Helper()
	require.NotNil(t, execution.Selection)
	require.Equal(t, objects.RequestExecutionDispatchStarted, execution.Selection.Dispatch)
	require.NotNil(t, execution.Selection.Transfer)
	require.Equal(t, "upstream_missing", execution.Selection.Transfer.History)
	require.Equal(t, "delta", execution.Selection.Transfer.UpstreamMode)
	require.NotNil(t, execution.Selection.Transfer.UpstreamBytes)
	require.NotNil(t, execution.Failure)
	require.Equal(t, "upstream_stream", execution.Failure.Source)
	require.False(t, execution.Failure.MayHaveExecuted)
	require.Equal(t, "previous_response_not_found", execution.Failure.Code)
	require.Nil(t, execution.ResponseStatusCode, "a WS error frame is not an HTTP response")
}

func responsesReplayAssertLedger(t *testing.T, db *ent.Client) {
	t.Helper()
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		charges, err := db.BudgetCharge.Query().All(ctx)
		require.NoError(collect, err)
		var actual int64
		settled := make(map[int]struct{})
		for _, charge := range charges {
			require.NotNil(collect, charge.ReservationReleasedAt)
			if charge.Status == budgetcharge.StatusSettled {
				require.NotNil(collect, charge.Actual)
				require.NotNil(collect, charge.UsageLogID)
				actual += *charge.Actual
				settled[charge.ID] = struct{}{}
			} else {
				require.Contains(collect, []budgetcharge.Status{budgetcharge.StatusReleased, budgetcharge.StatusUnknown}, charge.Status)
				require.Nil(collect, charge.Actual)
				require.Nil(collect, charge.UsageLogID, "a rejected or ambiguous attempt must not add a bill")
			}
		}
		account, err := db.BudgetAccount.Query().Only(ctx)
		require.NoError(collect, err)
		require.Zero(collect, account.Reserved, "neither the old attempt nor recovery may leak its hold")
		require.EqualValues(collect, actual, account.State.Counters[budget.Total].Amount)
		postings, err := db.BudgetPosting.Query().All(ctx)
		require.NoError(collect, err)
		require.Len(collect, postings, len(settled), "only successfully settled attempts may post a charge")
		var posted int64
		for _, posting := range postings {
			require.Contains(collect, settled, posting.ChargeID)
			posted += posting.Amount
		}
		require.Equal(collect, actual, posted)
		usages, err := db.UsageLog.Query().Count(ctx)
		require.NoError(collect, err)
		require.Equal(collect, len(settled), usages, "rejection and recovery must not duplicate usage logs")
	}, 3*time.Second, 5*time.Millisecond)
}

func responsesReplayAssertCharge(t *testing.T, db *ent.Client, executionID int, status budgetcharge.Status) {
	t.Helper()
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		charge, err := db.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(executionID)).Only(ctx)
		require.NoError(collect, err)
		require.Equal(collect, status, charge.Status)
		require.Positive(collect, charge.Estimate)
		require.NotNil(collect, charge.ReservationReleasedAt)
		if status == budgetcharge.StatusSettled {
			require.NotNil(collect, charge.Actual)
			require.Positive(collect, *charge.Actual)
		} else {
			require.Nil(collect, charge.Actual)
		}
		if status == budgetcharge.StatusUnknown {
			require.False(collect, charge.CheckAfter.IsZero())
		}
	}, 3*time.Second, 5*time.Millisecond)
}
