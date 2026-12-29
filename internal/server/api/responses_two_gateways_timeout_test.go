package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/lifecycle"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const (
	timeoutRoot      = `{"type":"response.create","model":"synthetic-model","input":"root"}`
	timeoutDelta     = `{"type":"response.create","model":"synthetic-model","previous_response_id":"parent","input":"more"}`
	timeoutCreated   = `{"type":"response.created","response":{"id":"slow","model":"synthetic-model","status":"in_progress"}}`
	timeoutReasoning = `{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs","summary":[]}}`
)

func timeoutCompleted(id string) string {
	return fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"object":"response","model":"synthetic-model","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first answer"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`, id)
}

type timeoutGateway struct {
	ctx  context.Context
	db   *ent.Client
	h    *OpenAIHandlers
	site *httptest.Server
}

// Both knobs are scaled by 1/60. The system setting accepts whole seconds;
// the upgraded socket uses its per-turn budget, not HTTP WriteTimeout.
func newTimeoutGateway(t *testing.T, upstream string, first, total int, hooks ...gin.HandlerFunc) timeoutGateway {
	t.Helper()
	db, h, project := newResponsesIntegrationFixture(t, upstream, responsesReplayWSChannel)
	responsesReplayBudget(t, db, h, project, false)
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	policy := h.SystemService.RetryPolicyOrDefault(ctx)
	policy.Enabled, policy.EmptyResponseDetection = true, true
	policy.MaxSingleChannelRetries, policy.MaxChannelRetries, policy.RetryDelayMs = 1, 0, 0
	policy.StreamFirstEventTimeoutSeconds = first / 60
	policy.UpstreamErrorPolicy = biz.UpstreamErrorPolicy{Mode: biz.UpstreamErrorModePassthrough}
	require.NoError(t, h.SystemService.SetRetryPolicy(ctx, policy))
	manager := lifecycle.New()
	router := responsesFixtureRouter(db, project, manager)
	router.Use(hooks...)
	timeout := time.Duration(total/60) * time.Second
	body := middleware.WithInferenceBody(h.ResponseCompletionHandlers.ChatCompletionOrchestrator.RequestService.PayloadService)
	router.GET("/v1/responses", body, h.CreateResponseWebSocket(timeout))
	router.POST("/v1/responses", middleware.WithTimeout(timeout), middleware.WithInferenceDeadline(), body, h.CreateResponse)
	site := responsesIntegrationServer(t, router)
	t.Cleanup(func() { manager.Shutdown(nil) })
	return timeoutGateway{ctx, db, h, site}
}

func (g timeoutGateway) checkExecutions(t *testing.T, statuses ...budgetcharge.Status) []*ent.RequestExecution {
	t.Helper()
	rows := g.db.RequestExecution.Query().Order(ent.Asc("id")).AllX(g.ctx)
	require.Len(t, rows, len(statuses))
	for i, row := range rows {
		require.NotNil(t, row.Selection)
		require.Equal(t, "websocket", row.Selection.UpstreamTransport)
		responsesReplayAssertCharge(t, g.db, row.ID, statuses[i])
	}
	responsesReplayAssertLedger(t, g.db)
	return rows
}

func (g timeoutGateway) checkVerified(t *testing.T) {
	t.Helper()
	ctx, id, tester := fixtureChannelTester(g.ctx, g.db, g.h, g.db.Project.Query().OnlyIDX(g.ctx))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		evidence, err := tester.WebSocketEvidence(ctx, id, "synthetic-model")
		require.NoError(c, err)
		require.Equal(c, "verified", evidence.State)
	}, 2*time.Second, 10*time.Millisecond)
}

// A nil reply keeps reading the same socket. A replay on that socket is just
// as observable as a replay over a fresh connection or an HTTP fallback.
func timeoutSupplier(t *testing.T, reply func(*websocket.Conn, int32, []byte) []string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			t.Errorf("unexpected supplier %s", r.Method)
			http.Error(w, "no HTTP fallback", http.StatusBadGateway)
			return
		}
		conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		// httptest.Server.Close does not reclaim hijacked, pooled sockets.
		stop := context.AfterFunc(t.Context(), func() { _ = conn.Close() })
		defer stop()
		for {
			if !assert.NoError(t, conn.SetReadDeadline(time.Now().Add(12*time.Second))) {
				return
			}
			_, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			assert.Equal(t, "response.create", gjson.GetBytes(body, "type").Str)
			for _, event := range reply(conn, calls.Add(1), body) {
				if !assert.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(event))) {
					return
				}
			}
		}
	}))
	return server, &calls
}

func requireFirstEventTimeout(t *testing.T, event []byte, stream string) {
	t.Helper()
	frame := gjson.ParseBytes(event)
	require.Equal(t, "error", frame.Get("type").Str, string(event))
	require.Equal(t, stream, frame.Get("stream_id").Str, string(event))
	require.EqualValues(t, http.StatusGatewayTimeout, frame.Get("status").Int(), string(event))
	require.Equal(t, "upstream_first_event_timeout", frame.Get("error.code").Str, string(event))
}

// Delegate to the live socket: a recorder alone cannot prove a 504 is writable
// after the original net/http write deadline.
type timeoutDeliveryWriter struct {
	gin.ResponseWriter
	first time.Time
}

func (w *timeoutDeliveryWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *timeoutDeliveryWriter) SetWriteDeadline(deadline time.Time) error {
	if w.first.IsZero() {
		w.first = deadline
	}
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(deadline)
}

func TestResponsesTwoGatewaysHTTPDeliveryWindow(t *testing.T) {
	supplier, calls := timeoutSupplier(t, func(*websocket.Conn, int32, []byte) []string { return nil })
	inner := newTimeoutGateway(t, supplier.URL, 60, 540)
	window := make(chan time.Duration, 1)
	outer := newTimeoutGateway(t, inner.site.URL, 240, 600, func(c *gin.Context) {
		w := &timeoutDeliveryWriter{ResponseWriter: c.Writer}
		c.Writer = w
		c.Next()
		deadline, ok := c.Request.Context().Deadline()
		assert.True(t, ok)
		window <- w.first.Sub(deadline)
	})
	server := httptest.NewUnstartedServer(outer.site.Config.Handler)
	server.Config.WriteTimeout = 200 * time.Millisecond
	server.Start()
	defer server.Close()

	start := time.Now()
	status, body := responsesIntegrationPost(t, server, "/v1/responses", `{"model":"synthetic-model","input":"silent","stream":true}`)
	require.Equal(t, http.StatusGatewayTimeout, status, string(body))
	require.Equal(t, "upstream_first_event_timeout", gjson.GetBytes(body, "error.code").Str, string(body))
	require.GreaterOrEqual(t, time.Since(start), time.Second)
	require.Equal(t, 30*time.Second, <-window)
	require.EqualValues(t, 1, calls.Load())
	for _, g := range []timeoutGateway{inner, outer} {
		rows := g.checkExecutions(t, budgetcharge.StatusUnknown)
		require.NotNil(t, rows[0].Failure)
		require.True(t, rows[0].Failure.MayHaveExecuted)
		require.Equal(t, "upstream_first_event_timeout", rows[0].Failure.Code)
	}
}

func (g timeoutGateway) updateTransport(mode objects.ResponsesHeartbeatMode, legacy bool) error {
	service := g.h.ChannelService
	id, err := g.db.Channel.Query().OnlyID(g.ctx)
	if err != nil {
		return err
	}
	_, err = service.UpdateChannelSettings(g.ctx, id, &biz.UpdateChannelSettingsInput{
		ResponsesHeartbeat: &mode, ResponsesHandshakeLegacy: &legacy,
	})
	if err != nil {
		return err
	}
	return service.ReloadEnabledChannelsCache(g.ctx)
}

func (g timeoutGateway) captureDispatchPolicies() <-chan *httpclient.ResponsesWebSocketPolicy {
	// Request adaptation clones the extension's input before policy selection.
	// The executor returns the actual dispatched request after the live update.
	seen := make(chan *httpclient.ResponsesWebSocketPolicy, 3)
	orch := g.h.ResponseCompletionHandlers.ChatCompletionOrchestrator
	orch.Middlewares = append(orch.Middlewares, pipeline.OnRawResponse("capture-dispatch-policy", func(_ context.Context, response *httpclient.Response) (*httpclient.Response, error) {
		seen <- response.Request.ResponsesWebSocket
		return response, nil
	}))
	return seen
}

type observedChannelShutdown struct {
	*responses.OutboundTransformer
	stopped chan struct{}
}

func (o *observedChannelShutdown) Stop() {
	// A second Stop can see an empty executor map while the first caller is
	// still closing it. Wait for the cache cleanup's own Stop to return.
	o.OutboundTransformer.Stop()
	close(o.stopped)
}

func TestResponsesTwoGatewaysChannelReloadDuringUpgrade(t *testing.T) {
	supplier, calls := timeoutSupplier(t, func(_ *websocket.Conn, n int32, _ []byte) []string {
		return []string{timeoutCompleted(fmt.Sprintf("upgrade-%d", n))}
	})
	var upgrades atomic.Int32
	reload := make(chan func() error, 1)
	oldClosed := make(chan struct{})
	inner := newTimeoutGateway(t, supplier.URL, 180, 540, func(c *gin.Context) {
		if !assert.True(t, websocket.IsWebSocketUpgrade(c.Request), "unexpected HTTP fallback") {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		assert.Equal(t, "1", c.Request.Header.Get(responses.WebSocketConnectionHeader), "expected pooled dial")
		if upgrades.Add(1) == 1 {
			// The peer received the Upgrade request but has not yet sent 101.
			if !assert.NoError(t, (<-reload)()) {
				c.AbortWithStatus(http.StatusInternalServerError)
				return
			}
			defer close(oldClosed)
			c.Next()
		}
	})
	outer := newTimeoutGateway(t, inner.site.URL, 240, 600, func(c *gin.Context) {
		c.Request = c.Request.WithContext(shared.WithSessionID(c.Request.Context(), "reload-during-upgrade"))
	})
	for _, g := range []timeoutGateway{inner, outer} {
		policy := g.h.SystemService.RetryPolicyOrDefault(g.ctx)
		policy.Enabled, policy.MaxSingleChannelRetries, policy.MaxChannelRetries = false, 0, 0
		require.NoError(t, g.h.SystemService.SetRetryPolicy(g.ctx, policy))
	}
	seen := outer.captureDispatchPolicies()
	service := outer.h.ChannelService
	old := service.GetEnabledChannels()[0]
	const format = "openai/responses-ws"
	ws, ok := old.Outbounds[format].(*responses.OutboundTransformer)
	require.True(t, ok)
	observer := &observedChannelShutdown{OutboundTransformer: ws, stopped: make(chan struct{})}
	old.Outbounds[format] = observer
	reload <- func() error {
		if err := outer.updateTransport(objects.ResponsesHeartbeatEnforce, true); err != nil {
			return err
		}
		if service.GetEnabledChannels()[0] == old {
			return fmt.Errorf("channel cache did not swap")
		}
		select {
		case <-observer.stopped:
			return nil
		case <-time.After(5 * time.Second):
			return fmt.Errorf("old Responses executor was not stopped before Upgrade")
		}
	}

	var legacyBudget time.Duration
	for i := 1; i <= 2; i++ {
		status, body := responsesIntegrationPost(t, outer.site, "/v1/responses", fmt.Sprintf(`{"model":"synthetic-model","input":"turn-%d"}`, i))
		require.Equal(t, http.StatusOK, status, string(body))
		require.Equal(t, fmt.Sprintf("upgrade-%d", i), gjson.GetBytes(body, "id").Str, string(body))
		require.EqualValues(t, i, upgrades.Load())
		require.EqualValues(t, i, calls.Load())
		require.Len(t, seen, 1)
		dispatched := <-seen
		require.NotNil(t, dispatched)
		if i == 1 {
			require.Empty(t, dispatched.HeartbeatMode)
			require.Empty(t, dispatched.HeartbeatScope)
			require.Equal(t, 8*time.Second, dispatched.HandshakeTimeout)
			responsesIntegrationAwait(t, oldClosed)
			// The first handshake includes the cache swap. Its measured latency
			// can raise the legacy budget all the way to the modern 5s floor.
			selection := outer.db.RequestExecution.Query().OnlyX(outer.ctx).Selection
			require.NotNil(t, selection)
			_, legacyBudget = service.WebSocketDecision(biz.WebSocketScope{
				ChannelID: old.ID, Profile: selection.WebSocketProfile, Model: "synthetic-model",
				EndpointRef: selection.WebSocketEndpoint, CredentialRef: selection.WebSocketIdentity,
			}, true)
		} else {
			require.Equal(t, "enforce", dispatched.HeartbeatMode)
			require.NotEmpty(t, dispatched.HeartbeatScope)
			require.Equal(t, legacyBudget, dispatched.HandshakeTimeout)
		}
	}
	for _, g := range []timeoutGateway{inner, outer} {
		g.checkExecutions(t, budgetcharge.StatusSettled, budgetcharge.StatusSettled)
	}
}

func TestResponsesTwoGatewaysChannelPolicyHotRollback(t *testing.T) {
	// The supplier changes the channel only after both gateways have sent
	// their business frame, while the HTTP client is awaiting the same turn.
	switches := make(chan func() error, 2)
	supplier, calls := timeoutSupplier(t, func(_ *websocket.Conn, n int32, _ []byte) []string {
		if n <= 2 {
			assert.NoError(t, (<-switches)())
		}
		return []string{timeoutCompleted(fmt.Sprintf("policy-%d", n))}
	})
	var handshakes atomic.Int32
	inner := newTimeoutGateway(t, supplier.URL, 180, 540, func(c *gin.Context) {
		assert.True(t, websocket.IsWebSocketUpgrade(c.Request))
		handshakes.Add(1)
	})
	outer := newTimeoutGateway(t, inner.site.URL, 240, 600, func(c *gin.Context) {
		// Keep the session key stable: a missing session bypasses the pool
		// entirely, which would not exercise retirement on a channel reload.
		c.Request = c.Request.WithContext(shared.WithSessionID(c.Request.Context(), "policy-rollout"))
	})
	require.NoError(t, outer.updateTransport(objects.ResponsesHeartbeatEnforce, false))
	switches <- func() error { return outer.updateTransport(objects.ResponsesHeartbeatOff, true) }
	switches <- func() error { return outer.updateTransport(objects.ResponsesHeartbeatObserve, false) }

	seen := outer.captureDispatchPolicies()
	for i, mode := range []string{"enforce", "off", "observe"} {
		status, body := responsesIntegrationPost(t, outer.site, "/v1/responses", fmt.Sprintf(`{"model":"synthetic-model","input":"request-%d"}`, i+1))
		require.Equal(t, http.StatusOK, status, string(body))
		require.Equal(t, fmt.Sprintf("policy-%d", i+1), gjson.GetBytes(body, "id").Str, string(body))
		require.Len(t, seen, 1)
		got := <-seen
		require.NotNil(t, got)
		require.Equal(t, mode, got.HeartbeatMode, "in-flight heartbeat policy changed")
		require.Equal(t, mode != "off", got.HeartbeatScope != "")
		if i == 0 {
			require.Equal(t, 8*time.Second, got.HandshakeTimeout)
		} else if i == 1 {
			require.GreaterOrEqual(t, got.HandshakeTimeout, 2*time.Second)
			require.Less(t, got.HandshakeTimeout, 5*time.Second)
		} else {
			require.GreaterOrEqual(t, got.HandshakeTimeout, 5*time.Second)
			require.LessOrEqual(t, got.HandshakeTimeout, 12*time.Second)
		}
	}
	require.EqualValues(t, 3, handshakes.Load())
	require.EqualValues(t, 3, calls.Load())
	for _, g := range []timeoutGateway{inner, outer} {
		g.checkExecutions(t, budgetcharge.StatusSettled, budgetcharge.StatusSettled, budgetcharge.StatusSettled)
	}
}

func TestResponsesTwoGatewaysSilentHotRollback(t *testing.T) {
	inFlight := make(chan struct{})
	supplier, calls := timeoutSupplier(t, func(_ *websocket.Conn, n int32, _ []byte) []string {
		switch n {
		case 1:
			return []string{timeoutCompleted("parent")}
		case 2:
			close(inFlight)
		}
		return nil
	})
	inner := newTimeoutGateway(t, supplier.URL, 180, 540)
	outer := newTimeoutGateway(t, inner.site.URL, 240, 600)
	conn := responsesIntegrationDial(t, outer.site)
	parent := responsesIntegrationTurn(t, conn, timeoutRoot)
	require.Equal(t, "parent", gjson.GetBytes(parent, "response.id").Str, string(parent))
	for _, g := range []timeoutGateway{inner, outer} {
		g.checkVerified(t)
	}

	start := time.Now()
	require.NoError(t, conn.SetReadDeadline(start.Add(7*time.Second)))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(timeoutDelta)))
	responsesIntegrationAwait(t, inFlight)
	policy := inner.h.SystemService.RetryPolicyOrDefault(inner.ctx)
	policy.StreamFirstEventTimeoutSeconds, policy.Enabled = 1, false
	require.NoError(t, inner.h.SystemService.SetRetryPolicy(inner.ctx, policy))
	_, event, err := conn.ReadMessage()
	require.NoError(t, err)
	requireFirstEventTimeout(t, event, "")
	require.GreaterOrEqual(t, time.Since(start), 3*time.Second)
	require.Less(t, time.Since(start), 4*time.Second, "inner failure must reach the client before the outer timer")

	start = time.Now()
	event = responsesIntegrationTurn(t, conn, timeoutRoot)
	requireFirstEventTimeout(t, event, "")
	require.GreaterOrEqual(t, time.Since(start), time.Second)
	require.Less(t, time.Since(start), 3*time.Second, "new turn still used the previous policy")
	require.EqualValues(t, 3, calls.Load())
	for _, g := range []timeoutGateway{inner, outer} {
		rows := g.checkExecutions(t, budgetcharge.StatusSettled, budgetcharge.StatusUnknown, budgetcharge.StatusUnknown)
		for _, row := range rows[1:] {
			require.NotNil(t, row.Failure)
			require.True(t, row.Failure.MayHaveExecuted)
			require.Equal(t, "upstream_first_event_timeout", row.Failure.Code)
		}
		g.checkVerified(t)
	}
}

func TestResponsesTwoGatewaysReasoningDeadline(t *testing.T) {
	for _, tc := range []struct {
		name          string
		named, legacy bool
	}{
		{name: "negotiated_default"},
		{name: "negotiated_named", named: true},
		{name: "fork64_handshake", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			supplier, calls := timeoutSupplier(t, func(conn *websocket.Conn, n int32, body []byte) []string {
				if !tc.named && !tc.legacy {
					switch n {
					case 1:
						return []string{timeoutCompleted("parent")}
					case 2:
						assert.Equal(t, "parent", gjson.GetBytes(body, "previous_response_id").Str)
						return []string{`{"type":"error","status":409,"error":{"code":"previous_response_not_found","message":"expired"}}`}
					case 3:
						assert.False(t, gjson.GetBytes(body, "previous_response_id").Exists())
						for _, text := range []string{"root", "first answer", "more"} {
							assert.Contains(t, string(body), text)
						}
					default:
						t.Errorf("unexpected recovery create %d", n)
						return nil
					}
				}
				// The role chunk stops the inner clock. Pre-read keeps it and
				// the empty reasoning item private until meaningful output.
				for _, event := range []string{timeoutCreated, timeoutReasoning} {
					if !assert.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(event))) {
						return nil
					}
				}
				if tc.named {
					return nil
				}
				time.Sleep(4250 * time.Millisecond)
				return []string{`{"type":"response.output_text.delta","output_index":1,"content_index":0,"delta":"first answer"}`, timeoutCompleted("slow")}
			})
			// ecec722e9 echoed Progress but did not know Ws-Connection.
			// Only the negotiation is emulated; both pipelines are current.
			inner := newTimeoutGateway(t, supplier.URL, 180, 540, func(c *gin.Context) {
				assert.True(t, websocket.IsWebSocketUpgrade(c.Request))
				assert.Equal(t, "1", c.Request.Header.Get(responses.WebSocketProgressHeader))
				if tc.legacy {
					c.Request.Header.Del(responses.WebSocketConnectionHeader)
				}
			})
			outer := newTimeoutGateway(t, inner.site.URL, 240, 600)
			var conn *websocket.Conn
			var progress []string
			if tc.legacy {
				var handshake *http.Response
				var err error
				conn, handshake, err = websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(outer.site.URL, "http")+"/v1/responses",
					http.Header{responses.WebSocketProgressHeader: {"1"}})
				require.NoError(t, err)
				defer conn.Close()
				require.Equal(t, "1", handshake.Header.Get(responses.WebSocketProgressHeader))
				require.Empty(t, handshake.Header.Get(responses.WebSocketConnectionHeader))
				conn.SetPongHandler(func(data string) error { progress = append(progress, data); return nil })
			} else {
				conn = responsesIntegrationDial(t, outer.site)
			}
			body := timeoutRoot
			if !tc.named && !tc.legacy {
				first := responsesIntegrationTurn(t, conn, timeoutRoot)
				require.Equal(t, "parent", gjson.GetBytes(first, "response.id").Str, string(first))
				body = timeoutDelta
			}
			if tc.named {
				body = strings.Replace(body, `"input"`, `"stream_id":"branch","input"`, 1)
			}
			start := time.Now()
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(body)))
			if !tc.named {
				// A late terminal alone would also pass if response.created
				// accidentally leaked through pre-read and stopped both clocks.
				service := outer.h.ResponseCompletionHandlers.ChatCompletionOrchestrator.RequestService
				require.Eventually(t, func() bool {
					row, err := outer.db.Request.Query().Order(ent.Desc("id")).First(outer.ctx)
					if err != nil {
						return false
					}
					service.PopulateLiveStreamTiming(row)
					return row.StreamTiming != nil && row.StreamTiming.FirstEvent == httpclient.WebSocketReasoningSignal
				}, 3*time.Second, 10*time.Millisecond, "outer gateway never observed the provisional progress Pong")
			}
			require.NoError(t, conn.SetReadDeadline(start.Add(8*time.Second)))
			var event []byte
			for {
				_, frame, err := conn.ReadMessage()
				require.NoError(t, err)
				kind := gjson.GetBytes(frame, "type").Str
				if kind == "error" || kind == "response.failed" || kind == "response.completed" {
					event = frame
					break
				}
			}
			duration := time.Since(start)
			if tc.named {
				requireFirstEventTimeout(t, event, "branch")
				require.GreaterOrEqual(t, duration, 4*time.Second)
				require.Less(t, duration, 6*time.Second)
				outer.checkExecutions(t, budgetcharge.StatusUnknown)
				inner.checkExecutions(t, budgetcharge.StatusUnknown)
				require.EqualValues(t, 1, calls.Load())
				return
			}
			require.Equal(t, "slow", gjson.GetBytes(event, "response.id").Str, string(event))
			require.Greater(t, duration, 4*time.Second)
			if tc.legacy {
				require.Contains(t, progress, httpclient.WebSocketReasoningSignal)
				outer.checkExecutions(t, budgetcharge.StatusSettled)
				inner.checkExecutions(t, budgetcharge.StatusSettled)
				require.EqualValues(t, 1, calls.Load())
			} else {
				outer.checkExecutions(t, budgetcharge.StatusSettled, budgetcharge.StatusSettled)
				rows := inner.checkExecutions(t, budgetcharge.StatusSettled, budgetcharge.StatusReleased, budgetcharge.StatusSettled)
				responsesReplayAssertRejected(t, rows[1])
				require.Equal(t, "continuation_recovery", rows[1].RetryDecision)
				require.EqualValues(t, 3, calls.Load())
			}
			outer.checkVerified(t)
			inner.checkVerified(t)
		})
	}
}
