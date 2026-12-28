package api

import (
	"context"
	"encoding/json"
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
	"github.com/looplj/axonhub/internal/ent/budgetaccount"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/lifecycle"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesProtocolRecoveryDisabledStillUsesNativeID(t *testing.T) {
	testResponsesProtocolRecovery(t, "cache_disabled")
}

func TestResponsesProtocolRecoveryKeepsPluginInputAndWireRecord(t *testing.T) {
	testResponsesProtocolRecovery(t, "before")
}

func TestResponsesProtocolRecoveryAfterPluginEvictsConnection(t *testing.T) {
	testResponsesProtocolRecovery(t, "plugin_eviction")
}

func TestResponsesProtocolRecoveryAfterAccountHeaderChanges(t *testing.T) {
	testResponsesProtocolRecovery(t, "account")
}

func TestResponsesProtocolRecoveryAfterPeerClosesIdleConnection(t *testing.T) {
	testResponsesProtocolRecovery(t, "peer_close")
}

func TestResponsesProtocolRecoveryWhenPeerClosesAfterVerification(t *testing.T) {
	testResponsesProtocolRecovery(t, "after_verify")
}

func TestResponsesProtocolRecoveryWhileMarkingBudgetSent(t *testing.T) {
	testResponsesProtocolRecovery(t, "budget")
}

func TestResponsesProtocolRecoveryRejectedHandshakeReleasesBudget(t *testing.T) {
	testResponsesProtocolRecovery(t, "rejected_handshake")
}

func testResponsesProtocolRecovery(t *testing.T, recoveryMode string) {
	// Given two completed native turns, including the rc1 raw-request plugin stage.
	var connections, calls atomic.Int32
	closeIdle := make(chan struct{})
	frames := make(chan []byte, 4)
	upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if recoveryMode == "rejected_handshake" && connections.Load() > 0 {
			http.Error(w, "synthetic handshake rejection", http.StatusForbidden)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		connections.Add(1)
		defer conn.Close()
		for {
			_, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			frames <- body
			n := calls.Add(1)
			event := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp-%d","status":"completed","output":[{"type":"message","id":"msg-%d","role":"assistant","content":[{"type":"output_text","text":"reply-%d"}]}]}}`, n, n, n)
			if err := conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
				return
			}
			if (recoveryMode == "peer_close" || recoveryMode == "after_verify" || recoveryMode == "budget" || recoveryMode == "rejected_handshake") && n == 2 {
				select {
				case <-closeIdle:
				case <-time.After(5 * time.Second):
				}
				return
			}
		}
	}))
	client, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(create *ent.ChannelCreate) {
		create.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses-ws"}})
		create.SetSettings(&objects.ChannelSettings{ModelProtocols: []objects.ModelProtocol{{Model: "synthetic-model", APIFormats: []string{"openai/responses-ws"}}}})
	})
	hook := &responsesRecoveryHook{lanes: make(chan *shared.ResponsesLane, 4)}
	if recoveryMode == "plugin_eviction" {
		hook.retireOn = 3
	}
	if recoveryMode == "account" {
		hook.accountOn = 3
	}
	waitForClose := func(ctx context.Context) error {
		close(closeIdle)
		lane := shared.GetResponsesLane(ctx)
		deadline := time.Now().Add(3 * time.Second)
		for lane.CanContinue(lane.Record()) {
			if time.Now().After(deadline) {
				return fmt.Errorf("upstream close was not observed")
			}
			time.Sleep(5 * time.Millisecond)
		}
		return nil
	}
	if recoveryMode == "after_verify" {
		// Execution creation follows final continuation verification, before any
		// provider data is written. Close the peer at exactly that boundary.
		client.RequestExecution.Use(func(next ent.Mutator) ent.Mutator {
			return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
				if m.Op() == ent.OpCreate && hook.calls.Load() == 3 {
					if err := waitForClose(ctx); err != nil {
						return nil, err
					}
				}
				return next.Mutate(ctx, m)
			})
		})
	}
	if recoveryMode == "budget" || recoveryMode == "rejected_handshake" {
		ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
		key := client.APIKey.Query().OnlyX(ctx)
		state := budget.NewState()
		state.Policy.StartedAt = time.Now().Add(-time.Second)
		client.BudgetAccount.Create().SetProjectID(project.ID).SetOwnerKind(budgetaccount.OwnerKindKey).SetOwnerID(key.ID).SetState(state).SaveX(ctx)
		client.BudgetCharge.Use(func(next ent.Mutator) ent.Mutator {
			return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
				if change, ok := m.(*ent.BudgetChargeMutation); ok && hook.calls.Load() == 3 {
					if status, set := change.Status(); set && status == budgetcharge.StatusSent {
						if err := waitForClose(ctx); err != nil {
							return nil, err
						}
					}
				}
				return next.Mutate(ctx, m)
			})
		})
	}
	processor := handlers.ResponseCompletionHandlers.ChatCompletionOrchestrator
	processor.Plugins.Hooks = hook
	gateway := responsesIntegrationGateway(t, client, handlers, project)
	conn := responsesIntegrationDial(t, gateway)
	first := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","store":false,"input":"root"}`)
	require.Equal(t, "resp-1", gjson.GetBytes(first, "response.id").String(), string(first))
	<-frames
	lane := <-hook.lanes
	if recoveryMode == "cache_disabled" {
		require.NoError(t, processor.SystemService.UpdateResponsesWebSocketSettings(authz.WithTestBypass(ent.NewContext(t.Context(), client)), biz.UpdateResponsesWebSocketSettingsInput{CacheEnabled: new(false)}))
	}
	second := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","store":false,"previous_response_id":"resp-1","input":"delta"}`)
	require.Equal(t, "resp-2", gjson.GetBytes(second, "response.id").String(), string(second))
	sent := <-frames
	<-hook.lanes
	require.Equal(t, "resp-1", gjson.GetBytes(sent, "previous_response_id").String())
	require.NotContains(t, string(sent), "plugin-1")
	require.Contains(t, string(sent), "plugin-2")
	if recoveryMode == "cache_disabled" {
		require.EqualValues(t, 1, connections.Load())
		// The client can read the terminal before Deliver commits its ID.
		require.Eventually(t, func() bool {
			return lane.Record().ID == "resp-2"
		}, 3*time.Second, 5*time.Millisecond)
		require.Nil(t, lane.Record().Snapshot)
		require.Equal(t, "disabled", lane.HistoryReason("resp-2"))
		require.Zero(t, handlers.responsesCache.used.Load())
		return
	}
	// When the gateway knows the owning connection was evicted before the next send.
	if recoveryMode == "before" {
		lane.RetireLeases()
	}
	if recoveryMode == "peer_close" {
		close(closeIdle)
		require.Eventually(t, func() bool {
			record := lane.Record()
			return record.ID == "resp-2" && !lane.CanContinue(record)
		}, 3*time.Second, 5*time.Millisecond)
	}
	third := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","store":false,"previous_response_id":"resp-2","service_tier":"priority","input":"recover"}`)
	if recoveryMode == "rejected_handshake" {
		require.Equal(t, int64(http.StatusForbidden), gjson.GetBytes(third, "status").Int(), string(third))
		require.EqualValues(t, 2, calls.Load())
		ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
		exec := client.RequestExecution.Query().Order(ent.Desc("id")).FirstX(ctx)
		require.Equal(t, objects.RequestExecutionDispatchPending, exec.Selection.Dispatch)
		require.NotNil(t, exec.Selection.Transfer)
		require.Empty(t, exec.Selection.Transfer.UpstreamMode)
		require.Nil(t, exec.Selection.Transfer.UpstreamBytes)
		require.Nil(t, exec.Selection.Transfer.CompressedBytes)
		charge := client.BudgetCharge.Query().Where(budgetcharge.ExecutionIDEQ(exec.ID)).OnlyX(ctx)
		require.Equal(t, budgetcharge.StatusReleased, charge.Status)
		require.Nil(t, charge.Actual)
		return
	}
	require.Equal(t, "resp-3", gjson.GetBytes(third, "response.id").String(), string(third))
	recovered := <-frames
	<-hook.lanes
	// Then only the new request is sent, with complete plugin-adjusted history.
	require.Equal(t, int32(2), connections.Load())
	require.Equal(t, int32(3), calls.Load())
	require.Equal(t, int32(3), hook.calls.Load())
	require.False(t, gjson.GetBytes(recovered, "previous_response_id").Exists())
	require.Equal(t, "priority", gjson.GetBytes(recovered, "service_tier").String())
	for _, text := range []string{"root", "reply-1", "delta", "reply-2", "recover", "plugin-1", "plugin-2", "plugin-3"} {
		require.Contains(t, string(recovered), text)
	}
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	require.Equal(t, 3, client.RequestExecution.Query().CountX(ctx))
	execution := client.RequestExecution.Query().Order(ent.Desc("id")).FirstX(ctx)
	transfer := execution.Selection.Transfer
	require.NotNil(t, transfer)
	require.Equal(t, "delta", transfer.ClientMode)
	require.Equal(t, "restored", transfer.History)
	require.NotNil(t, transfer.RestoredBytes)
	require.Equal(t, "full", transfer.UpstreamMode)
	require.Equal(t, new(len(recovered)), transfer.UpstreamBytes)
	if recoveryMode == "budget" {
		require.Equal(t, 3, client.BudgetCharge.Query().CountX(ctx))
	}
	recorded, err := processor.RequestService.LoadRequestExecutionRequestBody(ctx, execution)
	require.NoError(t, err)
	require.JSONEq(t, gjson.GetBytes(recovered, "input").Raw, gjson.GetBytes(recorded, "input").Raw)
	require.False(t, gjson.GetBytes(recorded, "previous_response_id").Exists())
	// Recovery remains scoped to this lane and downstream connection.
	other := responsesIntegrationDial(t, gateway)
	denied := responsesIntegrationTurn(t, other, `{"type":"response.create","model":"synthetic-model","previous_response_id":"resp-3","input":"foreign"}`)
	require.Equal(t, "previous_response_not_found", gjson.GetBytes(denied, "error.code").String())
	failure := client.Request.Query().Order(ent.Desc("id")).FirstX(ctx).Failure
	require.NotNil(t, failure)
	require.Equal(t, "previous_response_not_found", failure.Code)
	require.Contains(t, failure.Message, "No usable history")
	require.Equal(t, 3, client.RequestExecution.Query().CountX(ctx))
	denied = responsesIntegrationTurn(t, conn, `{"type":"response.create","stream_id":"other","model":"synthetic-model","previous_response_id":"resp-3","input":"foreign"}`)
	require.Equal(t, "previous_response_not_found", gjson.GetBytes(denied, "error.code").String())
	require.Equal(t, int32(3), calls.Load())
}

type responsesRecoveryHook struct {
	calls     atomic.Int32
	lanes     chan *shared.ResponsesLane
	retireOn  int32
	accountOn int32
}

func (h *responsesRecoveryHook) PassThroughApplied(context.Context, int) {}
func (h *responsesRecoveryHook) Middleware(context.Context) (orchestrator.RequestHooks, error) {
	return orchestrator.RequestHooks{Attempt: pipeline.OnRawRequest("recovery_fixture", func(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(request.Body, &payload); err != nil {
			return nil, err
		}
		input := gjson.GetBytes(request.Body, "input")
		var items []json.RawMessage
		if input.IsArray() {
			if err := json.Unmarshal(payload["input"], &items); err != nil {
				return nil, err
			}
		} else {
			item, err := json.Marshal(map[string]string{"role": "user", "content": input.String()})
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		n := h.calls.Add(1)
		if n == h.retireOn {
			shared.GetResponsesLane(ctx).RetireLeases()
		}
		if n == h.accountOn {
			request.Headers.Set("Chatgpt-Account-Id", "new-fixture-account")
		}
		items = append(items, json.RawMessage(fmt.Sprintf(`{"role":"user","content":"plugin-%d"}`, n)))
		payload["input"], _ = json.Marshal(items)
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		request.Body = body
		h.lanes <- shared.GetResponsesLane(ctx)
		return request, nil
	})}, nil
}

func TestResponsesShutdownRetiresIdleUpstream(t *testing.T) {
	exited := make(chan struct{})
	upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer close(exited)
		defer conn.Close()
		if _, _, err = conn.ReadMessage(); err != nil {
			return
		}
		if err = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-shutdown","status":"completed","output":[]}}`)); err != nil {
			return
		}
		_, _, _ = conn.ReadMessage()
	}))
	db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
		c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses-ws"}})
		c.SetSettings(&objects.ChannelSettings{ModelProtocols: []objects.ModelProtocol{{Model: "synthetic-model", APIFormats: []string{"openai/responses-ws"}}}})
	})
	manager := lifecycle.New()
	gateway := responsesIntegrationGateway(t, db, handlers, project, manager)
	conn := responsesIntegrationDial(t, gateway)
	body := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"test"}`)
	require.Equal(t, "resp-shutdown", gjson.GetBytes(body, "response.id").String(), string(body))
	manager.Shutdown(nil)
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("idle provider connection remained open after shutdown")
	}
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	_, _, err := conn.ReadMessage()
	require.Error(t, err)
}
