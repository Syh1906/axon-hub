package api

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

const localRejectionReplyRules = `{"mode":"custom","rules":[
{"name":"retry-size","enabled":true,"stage":"retry","conditions":[{"field":"status","match":"exact","value":"413"}],"actions":[{"kind":"error","status":409,"code":"rewritten_size","message":"rewritten size","retry":true}]},
{"name":"final-size","enabled":true,"stage":"final","conditions":[{"field":"status","match":"exact","value":"413"}],"actions":[{"kind":"error","status":409,"code":"rewritten_size","message":"rewritten size"}]},
{"name":"retry-protection","enabled":true,"stage":"retry","conditions":[{"field":"status","match":"exact","value":"503"}],"actions":[{"kind":"error","status":409,"code":"rewritten_protection","message":"rewritten protection","retry":true}]},
{"name":"final-protection","enabled":true,"stage":"final","conditions":[{"field":"status","match":"exact","value":"503"}],"actions":[{"kind":"error","status":409,"code":"rewritten_protection","message":"rewritten protection"}]}
]}`

func localRejectionWSOnlyChannel(create *ent.ChannelCreate) {
	responsesReplayWSChannel(create)
	create.SetSettings(&objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportWSOnly})
}

func enableLocalRejectionRules(t *testing.T, db *ent.Client, handlers *OpenAIHandlers) {
	t.Helper()
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	require.NoError(t, handlers.SystemService.SaveReplyRules(ctx, 0, []byte(localRejectionReplyRules)))
	policy := handlers.SystemService.RetryPolicyOrDefault(ctx)
	policy.Enabled, policy.RetryDelayMs = true, 0
	policy.MaxSingleChannelRetries, policy.MaxChannelRetries = 1, 1
	require.NoError(t, handlers.SystemService.SetRetryPolicy(ctx, policy))
}

func localRejectionCompleted(id string) []byte {
	return fmt.Appendf(nil, `{"type":"response.completed","response":{"id":%q,"model":"synthetic-model","status":"completed","output":[{"id":"msg_%s","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`, id, id)
}

func readLocalRejectionTerminal(t *testing.T, conn *websocket.Conn) []byte {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	for {
		_, frame, err := conn.ReadMessage()
		require.NoError(t, err)
		switch gjson.GetBytes(frame, "type").String() {
		case "error", "response.completed", "response.failed":
			return frame
		}
	}
}

func assertLocalRejectionExecution(t *testing.T, execution *ent.RequestExecution, code string) {
	t.Helper()
	require.NotNil(t, execution.Failure)
	require.Equal(t, code, execution.Failure.Code)
	require.True(t, execution.Failure.ConfirmedUnsent)
	require.False(t, execution.Failure.MayHaveExecuted)
	require.NotEqual(t, "upstream_http", execution.Failure.Source)
	require.Equal(t, objects.RequestExecutionDispatchPending, execution.Selection.Dispatch)
	require.Empty(t, execution.Selection.ReplyRules)
}

type localLimitUpstream struct {
	frames, upgrades, posts atomic.Int32
	sent                    chan []byte
	url                     string
}

func newLocalLimitUpstream(t *testing.T) *localLimitUpstream {
	t.Helper()
	u := &localLimitUpstream{sent: make(chan []byte, 2)}
	server := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			u.posts.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		u.upgrades.Add(1)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, http.Header{responses.MaxMessageBytesHeader: {"2048"}})
		if err != nil {
			t.Error(err)
			return
		}
		// A local 413 deliberately leaves even an unused HTTP-bridged
		// socket pooled. Hijacked sockets outlive httptest.Server.Close.
		t.Cleanup(func() { _ = conn.Close() })
		defer conn.Close()
		for {
			_, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			id := "local-parent"
			switch u.frames.Add(1) {
			case 1:
			case 2:
				id = "local-child"
			default:
				t.Error("unexpected additional business frame")
				return
			}
			u.sent <- body
			if err := conn.WriteMessage(websocket.TextMessage, localRejectionCompleted(id)); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	u.url = server.URL
	return u
}

func TestResponsesLocalMessageLimitPreservesParentWithReplyRules(t *testing.T) {
	u := newLocalLimitUpstream(t)
	db, handlers, project := newResponsesIntegrationFixture(t, u.url, localRejectionWSOnlyChannel)
	enableLocalRejectionRules(t, db, handlers)
	gateway := responsesIntegrationGateway(t, db, handlers, project)
	conn := responsesIntegrationDial(t, gateway)
	terminal := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"root"}`)
	require.Equal(t, "local-parent", gjson.GetBytes(terminal, "response.id").String(), string(terminal))
	terminal = responsesIntegrationTurn(t, conn, fmt.Sprintf(`{"type":"response.create","model":"synthetic-model","previous_response_id":"local-parent","input":%q}`, strings.Repeat("x", 4096)))
	require.Equal(t, "error", gjson.GetBytes(terminal, "type").String(), string(terminal))
	require.Equal(t, "websocket_message_too_large", gjson.GetBytes(terminal, "error.code").String())
	require.EqualValues(t, 413, gjson.GetBytes(terminal, "status").Int())
	require.EqualValues(t, 1, u.frames.Load(), "local rejection must not emit a business frame")
	require.Contains(t, string(<-u.sent), "root")
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	local := db.RequestExecution.Query().Order(ent.Desc(requestexecution.FieldID)).FirstX(ctx)
	assertLocalRejectionExecution(t, local, "websocket_message_too_large")

	terminal = responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","previous_response_id":"local-parent","input":"small"}`)
	require.Equal(t, "local-child", gjson.GetBytes(terminal, "response.id").String(), string(terminal))
	select {
	case sent := <-u.sent:
		require.Equal(t, "local-parent", gjson.GetBytes(sent, "previous_response_id").String(), "a healthy parent must remain eligible for native incremental continuation")
		require.NotContains(t, string(sent), "root", "the accepted child must not silently expand history")
	case <-time.After(3 * time.Second):
		t.Fatal("the resumed business frame was not received")
	}
	require.EqualValues(t, 2, u.frames.Load())
	require.EqualValues(t, 1, u.upgrades.Load(), "the local rejection must preserve the same healthy upstream connection")

	for _, stream := range []bool{false, true} {
		status, body := responsesIntegrationPost(t, gateway, "/v1/responses", fmt.Sprintf(`{"model":"synthetic-model","input":%q,"stream":%t}`, strings.Repeat("x", 4096), stream))
		require.Equal(t, http.StatusRequestEntityTooLarge, status, string(body))
		require.Equal(t, "websocket_message_too_large", gjson.GetBytes(body, "error.code").String(), string(body))
		require.NotContains(t, string(body), "rewritten")
		local := db.RequestExecution.Query().Order(ent.Desc(requestexecution.FieldID)).FirstX(ctx)
		assertLocalRejectionExecution(t, local, "websocket_message_too_large")
	}
	require.EqualValues(t, 2, u.frames.Load())
	require.Zero(t, u.posts.Load())
}

func TestResponsesLocalMessageLimitPreservesWarmupWithReplyRules(t *testing.T) {
	u := newLocalLimitUpstream(t)
	db, handlers, project := newResponsesIntegrationFixture(t, u.url, localRejectionWSOnlyChannel)
	enableLocalRejectionRules(t, db, handlers)
	gateway := responsesIntegrationGateway(t, db, handlers, project)
	conn := responsesIntegrationDial(t, gateway)
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))

	terminal := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","generate":false,"input":"warmup-original-input"}`)
	warmupID := gjson.GetBytes(terminal, "response.id").String()
	require.NotEmpty(t, warmupID)
	require.Equal(t, "response.completed", gjson.GetBytes(terminal, "type").String(), string(terminal))
	require.Zero(t, u.frames.Load(), "prewarming must not send a business frame")
	require.Zero(t, u.upgrades.Load(), "prewarming must remain local")
	require.Zero(t, db.RequestExecution.Query().CountX(ctx))

	terminal = responsesIntegrationTurn(t, conn, fmt.Sprintf(`{"type":"response.create","model":"synthetic-model","previous_response_id":%q,"input":%q}`, warmupID, strings.Repeat("x", 4096)))
	require.Equal(t, "error", gjson.GetBytes(terminal, "type").String(), string(terminal))
	require.EqualValues(t, http.StatusRequestEntityTooLarge, gjson.GetBytes(terminal, "status").Int())
	require.Equal(t, "websocket_message_too_large", gjson.GetBytes(terminal, "error.code").String())
	require.NotContains(t, string(terminal), "rewritten")
	require.Zero(t, u.frames.Load(), "merged warmup rejection must happen before any upstream business frame")
	require.Zero(t, u.posts.Load(), "WS-only local rejection must not fall back to HTTP")
	require.EqualValues(t, 1, u.upgrades.Load())
	require.Equal(t, 1, db.RequestExecution.Query().CountX(ctx), "retry rules must not dispatch the local rejection again")
	local := db.RequestExecution.Query().Order(ent.Desc(requestexecution.FieldID)).FirstX(ctx)
	assertLocalRejectionExecution(t, local, "websocket_message_too_large")

	terminal = responsesIntegrationTurn(t, conn, fmt.Sprintf(`{"type":"response.create","model":"synthetic-model","previous_response_id":%q,"input":"small"}`, warmupID))
	require.Equal(t, "local-parent", gjson.GetBytes(terminal, "response.id").String(), string(terminal))
	select {
	case body := <-u.sent:
		require.Empty(t, gjson.GetBytes(body, "previous_response_id").String(), "the synthetic warmup ID must not reach upstream")
		items := gjson.GetBytes(body, "input").Array()
		require.Len(t, items, 2, "the preserved warmup must be expanded exactly once")
		for i, text := range []string{"warmup-original-input", "small"} {
			require.Equal(t, "user", items[i].Get("role").String())
			require.Len(t, items[i].Get("content").Array(), 1)
			require.Equal(t, "input_text", items[i].Get("content.0.type").String())
			require.Equal(t, text, items[i].Get("content.0.text").String())
		}
		require.Equal(t, 1, strings.Count(string(body), "warmup-original-input"))
	case <-time.After(3 * time.Second):
		t.Fatal("the original warmup ID did not resume a small business request")
	}
	require.EqualValues(t, 1, u.frames.Load())
	require.EqualValues(t, 1, u.upgrades.Load(), "the previously unused socket must survive the local rejection")

	terminal = responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","previous_response_id":"local-parent","input":"native-next"}`)
	require.Equal(t, "local-child", gjson.GetBytes(terminal, "response.id").String(), string(terminal))
	select {
	case body := <-u.sent:
		require.Equal(t, "local-parent", gjson.GetBytes(body, "previous_response_id").String())
		require.Equal(t, "native-next", gjson.GetBytes(body, "input").String())
		require.NotContains(t, string(body), "warmup-original-input", "successful warmup consumption must not repeat its original input")
		require.NotContains(t, string(body), warmupID)
	case <-time.After(3 * time.Second):
		t.Fatal("the native continuation did not reach upstream")
	}
	require.EqualValues(t, 2, u.frames.Load())
	require.EqualValues(t, 1, u.upgrades.Load())
	require.Zero(t, u.posts.Load())
	require.Equal(t, 3, db.RequestExecution.Query().CountX(ctx), "local rejection and each successful generation must have exactly one execution")
}

func TestResponsesLocalDialProtectionKeeps503WithReplyRules(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	releaseDial := sync.OnceFunc(func() { close(release) })
	var handshakes, frames, posts atomic.Int32
	upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			posts.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if handshakes.Add(1) == 1 {
			close(started)
			<-release
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		// A local 413 deliberately leaves even an unused HTTP-bridged
		// socket pooled. Hijacked sockets outlive httptest.Server.Close.
		t.Cleanup(func() { _ = conn.Close() })
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			id := fmt.Sprintf("protected-success-%d", frames.Add(1))
			if err := conn.WriteMessage(websocket.TextMessage, localRejectionCompleted(id)); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	defer releaseDial()
	db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, localRejectionWSOnlyChannel)
	enableLocalRejectionRules(t, db, handlers)
	gateway := responsesIntegrationGateway(t, db, handlers, project)
	first := responsesIntegrationDial(t, gateway)
	require.NoError(t, first.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"synthetic-model","input":"first"}`)))
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the first real upstream handshake did not start")
	}
	second := responsesIntegrationDial(t, gateway)
	terminal := responsesIntegrationTurn(t, second, `{"type":"response.create","model":"synthetic-model","input":"blocked"}`)
	require.Equal(t, "error", gjson.GetBytes(terminal, "type").String(), string(terminal))
	require.Equal(t, "websocket_dial_protected", gjson.GetBytes(terminal, "error.code").String(), string(terminal))
	require.EqualValues(t, 503, gjson.GetBytes(terminal, "status").Int())
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	local := db.RequestExecution.Query().Order(ent.Desc(requestexecution.FieldID)).FirstX(ctx)
	assertLocalRejectionExecution(t, local, "websocket_dial_protected")
	for _, stream := range []bool{false, true} {
		status, body := responsesIntegrationPost(t, gateway, "/v1/responses", fmt.Sprintf(`{"model":"synthetic-model","input":"blocked-http","stream":%t}`, stream))
		require.Equal(t, http.StatusServiceUnavailable, status, string(body))
		require.Equal(t, "websocket_dial_protected", gjson.GetBytes(body, "error.code").String(), string(body))
		local := db.RequestExecution.Query().Order(ent.Desc(requestexecution.FieldID)).FirstX(ctx)
		assertLocalRejectionExecution(t, local, "websocket_dial_protected")
	}
	require.EqualValues(t, 1, handshakes.Load(), "a local dial gate must not be counted as another network failure")
	require.Zero(t, frames.Load())
	releaseDial()
	terminal = readLocalRejectionTerminal(t, first)
	require.Equal(t, "response.completed", gjson.GetBytes(terminal, "type").String(), string(terminal))
	terminal = responsesIntegrationTurn(t, second, `{"type":"response.create","model":"synthetic-model","input":"now-allowed"}`)
	require.Equal(t, "response.completed", gjson.GetBytes(terminal, "type").String(), string(terminal))
	require.EqualValues(t, 2, frames.Load())
	require.Zero(t, posts.Load())
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		require.Equal(collect, 2, db.RequestExecution.Query().Where(requestexecution.StatusEQ(requestexecution.StatusCompleted)).CountX(ctx))
	}, time.Second, 5*time.Millisecond)
}
