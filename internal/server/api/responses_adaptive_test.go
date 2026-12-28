package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func TestResponsesWebSocketAdaptiveFullReprobesAndIsolatesStreams(t *testing.T) {
	type upstreamFrame struct {
		body []byte
		turn string
	}
	frames := make(chan upstreamFrame, 20)
	var calls, rejected, posts atomic.Int32
	output := func(turn string) json.RawMessage {
		items := fmt.Sprintf(`{"type":"reasoning","id":"rs-%s","summary":[],"encrypted_content":"sealed-%s"},{"type":"message","id":"msg-%s","role":"assistant","status":"completed","content":[{"type":"output_text","text":"reply-%s"}]}`, turn, turn, turn, turn)
		if turn == "main-0" {
			items += `,{"type":"function_call","id":"fc-root","call_id":"call-root","name":"lookup","arguments":"{}","status":"completed"}`
		}
		return json.RawMessage("[" + items + "]")
	}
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
		for {
			_, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			turn := ""
			for _, item := range gjson.GetBytes(body, "input").Array() {
				if item.Get("role").Str == "user" {
					turn = item.Get("content.0.text").Str
				}
			}
			calls.Add(1)
			frames <- upstreamFrame{body: body, turn: turn}
			event := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp-%s","model":"synthetic-model","status":"completed","output":%s,"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`, turn, output(turn))
			if (turn == "main-1" || turn == "main-2") && gjson.GetBytes(body, "previous_response_id").Str != "" {
				rejected.Add(1)
				event = `{"type":"error","status":409,"error":{"code":"previous_response_not_found","message":"continuation unavailable"}}`
			}
			if err := conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
				return
			}
		}
	}))
	db, handlers, project := newResponsesIntegrationFixture(t, supplier.URL, responsesReplayWSChannel)
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	responsesReplayBudget(t, db, handlers, project, false)
	policy := handlers.SystemService.RetryPolicyOrDefault(ctx)
	policy.Enabled, policy.MaxChannelRetries, policy.MaxSingleChannelRetries = false, 0, 0
	require.NoError(t, handlers.SystemService.SetRetryPolicy(ctx, policy))
	conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, handlers, project))
	marshal := func(value any) []byte {
		t.Helper()
		body, err := json.Marshal(value)
		require.NoError(t, err)
		return body
	}
	user := func(turn string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"type":"message","role":"user","content":[{"type":"input_text","text":"%s"}]}`, turn))
	}
	readFrame := func(turn string) []byte {
		t.Helper()
		select {
		case frame := <-frames:
			require.Equal(t, turn, frame.turn, string(frame.body))
			return frame.body
		case <-time.After(3 * time.Second):
			t.Fatal("supplier did not receive the expected business frame")
			return nil
		}
	}
	turn := func(stream, name, previous string, input []json.RawMessage) []json.RawMessage {
		t.Helper()
		request := map[string]any{"type": "response.create", "stream_id": stream, "model": "synthetic-model", "input": input}
		if previous != "" {
			request["previous_response_id"] = previous
		}
		terminal := responsesIntegrationTurn(t, conn, string(marshal(request)))
		require.Equal(t, "response.completed", gjson.GetBytes(terminal, "type").Str, string(terminal))
		require.Equal(t, stream, gjson.GetBytes(terminal, "stream_id").Str)
		require.Equal(t, "resp-"+name, gjson.GetBytes(terminal, "response.id").Str)
		require.JSONEq(t, string(output(name)), gjson.GetBytes(terminal, "response.output").Raw)
		var result []json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(terminal, "response.output").Raw), &result))
		return result
	}

	history := []json.RawMessage{user("main-0")}
	history = append(history, turn("adaptive", "main-0", "", history)...)
	require.False(t, gjson.GetBytes(readFrame("main-0"), "previous_response_id").Exists())
	turn("independent", "other-0", "", []json.RawMessage{user("other-0")})
	readFrame("other-0")
	for n := 1; n <= 8; n++ {
		name := fmt.Sprintf("main-%d", n)
		input := []json.RawMessage{user(name)}
		if n == 1 {
			input = append([]json.RawMessage{json.RawMessage(`{"type":"function_call_output","call_id":"call-root","output":"tool-result-canary"}`)}, input...)
		}
		history = append(history, input...)
		previous := fmt.Sprintf("resp-main-%d", n-1)
		before := calls.Load()
		result := turn("adaptive", name, previous, input)
		frame := readFrame(name)
		if n <= 2 {
			require.Equal(t, previous, gjson.GetBytes(frame, "previous_response_id").Str)
			require.JSONEq(t, string(marshal(input)), gjson.GetBytes(frame, "input").Raw)
			frame = readFrame(name)
			require.EqualValues(t, 2, calls.Load()-before, "each rejected delta gets exactly one full recovery")
		} else {
			require.EqualValues(t, 1, calls.Load()-before, "adaptive full and re-probe turns must not send shadow requests")
		}
		if n <= 6 {
			require.False(t, gjson.GetBytes(frame, "previous_response_id").Exists(), string(frame))
			require.JSONEq(t, string(marshal(history)), gjson.GetBytes(frame, "input").Raw, "complete history must occur exactly once, including tool and reasoning items")
		} else {
			require.Equal(t, previous, gjson.GetBytes(frame, "previous_response_id").Str, "turn seven probes with the real business delta; its success restores delta mode")
			require.JSONEq(t, string(marshal(input)), gjson.GetBytes(frame, "input").Raw)
		}
		// The terminal is visible on the wire before the stream's final
		// database update publishes the actual transport and payload mode.
		var execution *ent.RequestExecution
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			var err error
			execution, err = db.RequestExecution.Query().Where(requestexecution.ExternalIDEQ("resp-" + name)).Only(ctx)
			require.NoError(collect, err)
			require.Equal(collect, requestexecution.StatusCompleted, execution.Status)
		}, 3*time.Second, 5*time.Millisecond)
		transfer := execution.Selection.Transfer
		require.NotNil(t, transfer)
		require.Equal(t, "websocket", execution.Selection.UpstreamTransport)
		switch {
		case n <= 2:
			require.Equal(t, "restored", transfer.History)
		case n <= 6:
			require.Equal(t, "adaptive_full", transfer.History)
		default:
			require.Equal(t, "delta", transfer.UpstreamMode)
		}
		history = append(history, result...)
		if n == 4 {
			before := calls.Load()
			turn("independent", "other-1", "resp-other-0", []json.RawMessage{user("other-1")})
			independent := readFrame("other-1")
			require.EqualValues(t, 1, calls.Load()-before)
			require.Equal(t, "resp-other-0", gjson.GetBytes(independent, "previous_response_id").Str)
			require.JSONEq(t, string(marshal([]json.RawMessage{user("other-1")})), gjson.GetBytes(independent, "input").Raw)
		}
	}
	require.EqualValues(t, 13, calls.Load(), "eleven logical requests plus two rejected deltas, without extra probes")
	require.EqualValues(t, 2, rejected.Load())
	require.Zero(t, posts.Load())
	require.Empty(t, frames)
	executions := db.RequestExecution.Query().AllX(ctx)
	require.Len(t, executions, 13)
	for _, execution := range executions {
		status := budgetcharge.StatusSettled
		if execution.Failure != nil && execution.Failure.Code == "previous_response_not_found" {
			status = budgetcharge.StatusReleased
		}
		responsesReplayAssertCharge(t, db, execution.ID, status)
	}
	require.Equal(t, 11, db.UsageLog.Query().CountX(ctx), "only real successful business turns may produce a bill")
	responsesReplayAssertLedger(t, db)
}

func TestResponsesWebSocketAdaptiveFullRespectsPeerLimitAndAccountChange(t *testing.T) {
	for _, mode := range []string{"peer_limit", "account_change"} {
		t.Run(mode, func(t *testing.T) {
			type received struct {
				body    []byte
				account string
			}
			frames := make(chan received, 10)
			var calls, posts atomic.Int32
			supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !websocket.IsWebSocketUpgrade(r) {
					posts.Add(1)
					http.Error(w, "unexpected HTTP fallback", http.StatusBadGateway)
					return
				}
				headers := http.Header{}
				if mode == "peer_limit" {
					headers.Set(responses.MaxMessageBytesHeader, "4096")
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, headers)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
					t.Error(err)
					return
				}
				for {
					_, body, err := conn.ReadMessage()
					if err != nil {
						return
					}
					frames <- received{body: body, account: r.Header.Get("Chatgpt-Account-Id")}
					n := calls.Add(1)
					event := fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","model":"synthetic-model","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer-%d"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`, n, n)
					if n == 2 || n == 4 {
						event = `{"type":"error","status":409,"error":{"code":"previous_response_not_found","message":"unknown continuation"}}`
					}
					if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
						return
					}
				}
			}))
			db, handlers, project := newResponsesIntegrationFixture(t, supplier.URL, responsesReplayWSChannel)
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			policy := handlers.SystemService.RetryPolicyOrDefault(ctx)
			policy.Enabled, policy.MaxChannelRetries, policy.MaxSingleChannelRetries = false, 0, 0
			require.NoError(t, handlers.SystemService.SetRetryPolicy(ctx, policy))
			if mode == "account_change" {
				handlers.ResponseCompletionHandlers.ChatCompletionOrchestrator.Plugins.Hooks = &responsesAdaptiveAccountHook{}
			}
			conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, handlers, project))
			read := func() received {
				t.Helper()
				select {
				case frame := <-frames:
					return frame
				case <-time.After(3 * time.Second):
					t.Fatal("expected supplier request was not dispatched")
					return received{}
				}
			}
			previous := ""
			var history []json.RawMessage
			for turn := 0; turn <= 4; turn++ {
				text := fmt.Sprintf("turn-%d", turn)
				if mode == "peer_limit" && (turn == 0 || turn == 3) {
					text += strings.Repeat("x", 2500)
				}
				input := json.RawMessage(fmt.Sprintf(`{"type":"message","role":"user","content":[{"type":"input_text","text":"%s"}]}`, text))
				history = append(history, input)
				request := map[string]any{"type": "response.create", "model": "synthetic-model", "input": []json.RawMessage{input}}
				if previous != "" {
					request["previous_response_id"] = previous
				}
				body, err := json.Marshal(request)
				require.NoError(t, err)
				before := calls.Load()
				terminal := responsesIntegrationTurn(t, conn, string(body))
				require.Equal(t, "response.completed", gjson.GetBytes(terminal, "type").Str, string(terminal))
				expectedCall := []int{1, 3, 5, 6, 7}[turn]
				require.Equal(t, fmt.Sprintf("r%d", expectedCall), gjson.GetBytes(terminal, "response.id").Str)
				frame := read()
				if turn == 1 || turn == 2 {
					require.Equal(t, previous, gjson.GetBytes(frame.body, "previous_response_id").Str)
					frame = read()
					require.False(t, gjson.GetBytes(frame.body, "previous_response_id").Exists())
					full, err := json.Marshal(history)
					require.NoError(t, err)
					require.JSONEq(t, string(full), gjson.GetBytes(frame.body, "input").Raw, "both real 409 refusals must complete a full-history recovery before the boundary")
					require.EqualValues(t, 2, calls.Load()-before)
				} else {
					require.EqualValues(t, 1, calls.Load()-before, "the boundary must not trigger extra recovery or probe requests")
				}
				if turn == 3 && mode == "account_change" {
					require.Equal(t, "changed-account", frame.account)
					require.False(t, gjson.GetBytes(frame.body, "previous_response_id").Exists())
					full, err := json.Marshal(history)
					require.NoError(t, err)
					require.JSONEq(t, string(full), gjson.GetBytes(frame.body, "input").Raw)
				} else if turn >= 3 {
					require.Equal(t, previous, gjson.GetBytes(frame.body, "previous_response_id").Str, "oversized adaptive history or a new identity must not inherit forced full mode")
					require.JSONEq(t, "["+string(input)+"]", gjson.GetBytes(frame.body, "input").Raw)
				}
				if mode == "peer_limit" {
					require.LessOrEqual(t, len(frame.body), 4096)
					if turn == 3 {
						full, err := json.Marshal(history)
						require.NoError(t, err)
						require.Greater(t, len(full), 4096, "the current full history really crosses the negotiated peer limit")
					}
				} else if turn < 3 {
					require.Empty(t, frame.account)
				} else {
					require.Equal(t, "changed-account", frame.account)
				}
				var completedOutput []json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(terminal, "response.output").Raw), &completedOutput))
				history = append(history, completedOutput...)
				previous = gjson.GetBytes(terminal, "response.id").Str
			}
			require.EqualValues(t, 7, calls.Load(), "five business turns and two explicit refusals only")
			require.Zero(t, posts.Load())
			require.Empty(t, frames)
			require.Equal(t, 7, db.RequestExecution.Query().CountX(ctx))
		})
	}
}

type responsesAdaptiveAccountHook struct{ calls atomic.Int32 }

func (*responsesAdaptiveAccountHook) PassThroughApplied(context.Context, int) {}
func (h *responsesAdaptiveAccountHook) Middleware(context.Context) (orchestrator.RequestHooks, error) {
	return orchestrator.RequestHooks{Attempt: pipeline.OnRawRequest("adaptive-account-change", func(_ context.Context, request *httpclient.Request) (*httpclient.Request, error) {
		if h.calls.Add(1) >= 6 {
			request.Headers.Set("Chatgpt-Account-Id", "changed-account")
		}
		return request, nil
	})}, nil
}
