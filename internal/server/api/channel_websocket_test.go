package api

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func fixtureChannelTester(ctx context.Context, client *ent.Client, api *OpenAIHandlers, projectID int) (context.Context, objects.GUID, *orchestrator.TestChannelOrchestrator) {
	ctx = authz.WithTestBypass(ent.NewContext(ctx, client))
	ctx = contexts.WithSource(contexts.WithProjectID(contexts.WithUser(ctx, client.User.Query().OnlyX(ctx)), projectID), request.SourceTest)
	p := api.ChatCompletionHandlers.ChatCompletionOrchestrator
	return ctx, objects.GUID{Type: "Channel", ID: client.Channel.Query().OnlyIDX(ctx)}, orchestrator.NewTestChannelOrchestrator(p.ChannelService, p.RequestService, p.SystemService, p.UsageLogService, p.PromptProtecter.(*biz.PromptProtectionRuleService), httpclient.NewHttpClient(), orchestrator.ChannelTestTimeout(5*time.Second))
}

func TestWebSocketPeerRetryDuringFirstReplyInspection(t *testing.T) {
	observe := make(chan func() bool, 1)
	upstream := newResponsesWebSocketTestServer(t, func(ctx context.Context, req *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		hasProgress := <-observe
		clock := contexts.GetRequestClock(ctx)
		first := clock.AddAttempt(1, 2, nil)
		reasoning := &httpclient.StreamEvent{Data: []byte(`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs","summary":[]}}`)}
		first.ObserveOutputProgress(llm.APIFormatOpenAIResponse, reasoning)
		// 首段规则仍在等待第一个业务帧，此时应能看到对端的临时进度。
		assert.Eventually(t, hasProgress, 2*time.Second, 5*time.Millisecond)
		// 对端在同一条 WS 请求内重试。第二次由其他协议转换出推理项，没有提前通知。
		clock.AddAttempt(2, 3, nil)
		assert.Eventually(t, func() bool { return !hasProgress() }, 2*time.Second, 5*time.Millisecond)
		return orchestrator.ChatCompletionResult{ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{
			reasoning,
			{Data: []byte(`{"type":"response.reasoning_summary_text.delta","delta":"ok","output_index":0,"summary_index":0,"item_id":"rs"}`)},
			{Data: []byte(`{"type":"response.completed","response":{"id":"r","object":"response","model":"synthetic-model","status":"completed","output":[]}}`)},
		})}, nil
	}, nil, 6*time.Second)
	db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
		c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses-ws"}})
		c.SetSettings(&objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportWSOnly})
	})
	gateway := responsesIntegrationGateway(t, db, handlers, project)
	orch := handlers.ResponseCompletionHandlers.ChatCompletionOrchestrator
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	rules := `{"mode":"custom","rules":[{"name":"first","enabled":true,"stage":"first","prefixes":["blocked"],"conditions":[{"field":"text","match":"contains","value":"blocked"}],"actions":[{"kind":"log"}]}]}`
	require.NoError(t, orch.SystemService.SaveReplyRules(ctx, 0, []byte(rules)))
	observe <- func() bool {
		row, err := db.Request.Query().Only(ctx)
		if err != nil {
			t.Errorf("read request: %v", err)
			return false
		}
		orch.RequestService.PopulateLiveStreamTiming(row)
		return row.StreamTiming != nil && row.StreamTiming.FirstEvent == httpclient.WebSocketReasoningSignal
	}
	status, body := responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","stream":true,"input":"hello"}`)
	require.Equal(t, http.StatusOK, status, string(body))
	require.Contains(t, string(body), "response.completed")
	require.NotContains(t, string(body), httpclient.WebSocketReasoningSignal)
	require.NotContains(t, string(body), httpclient.WebSocketReasoningReset)
	row := db.Request.Query().OnlyX(ctx)
	require.NotNil(t, row.StreamTiming)
	require.Equal(t, "response.output_item.added.reasoning", row.StreamTiming.FirstEvent)
	require.NotNil(t, row.StreamTiming.ContentWriteMs)
}

func TestResponsesTransportModeForHTTPClient(t *testing.T) {
	for _, tc := range []struct {
		name               string
		mode               objects.ResponsesTransportMode
		refuse, background bool
		upgrades, posts    int32
	}{
		{"automatic", objects.ResponsesTransportAuto, false, false, 0, 1},
		{"preferred", objects.ResponsesTransportPreferWS, false, false, 1, 0},
		{"after_write_disconnect", objects.ResponsesTransportPreferWS, false, false, 1, 0},
		{"preferred_handshake_failure", objects.ResponsesTransportPreferWS, true, false, 1, 1},
		{"required_foreground_override", objects.ResponsesTransportWSOnly, false, false, 1, 0},
		{"required_background_override", objects.ResponsesTransportWSOnly, false, false, 0, 1},
		{"required", objects.ResponsesTransportWSOnly, false, false, 1, 0},
		{"required_handshake_failure", objects.ResponsesTransportWSOnly, true, false, 1, 0},
		{"background", objects.ResponsesTransportWSOnly, false, true, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upgrades, posts atomic.Int32
			const answer = `{"id":"test-transport","object":"response","model":"synthetic-model","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`
			upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !websocket.IsWebSocketUpgrade(r) {
					posts.Add(1)
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, answer)
					return
				}
				upgrades.Add(1)
				if tc.refuse {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				if _, _, err = conn.ReadMessage(); err == nil && tc.name != "after_write_disconnect" {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":`+answer+`}`))
				}
			}))
			db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
				c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}, {APIFormat: "openai/responses-ws"}})
				settings := &objects.ChannelSettings{ResponsesTransportMode: tc.mode}
				switch tc.name {
				case "required_foreground_override", "required_background_override":
					settings.BodyOverrideOperations = []objects.OverrideOperation{{Op: "set", Path: "background", Value: fmt.Sprint(tc.name == "required_background_override")}}
				}
				c.SetSettings(settings)
			})
			gateway := responsesIntegrationGateway(t, db, handlers, project)
			status, result := responsesIntegrationPost(t, gateway, "/v1/responses", fmt.Sprintf(`{"model":"synthetic-model","input":"hello","background":%t}`, tc.background))
			if tc.name == "after_write_disconnect" || tc.refuse && tc.mode == objects.ResponsesTransportWSOnly {
				require.GreaterOrEqual(t, status, 400)
			} else {
				require.Equal(t, 200, status, string(result))
				require.Contains(t, string(result), "test-transport")
			}
			require.Equal(t, tc.upgrades, upgrades.Load())
			require.Equal(t, tc.posts, posts.Load())
		})
	}
}

func TestWSOnlyChannelSendsCompactOverHTTP(t *testing.T) {
	var posts atomic.Int32
	upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses/compact" {
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		posts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"cmp_test","object":"response.compaction","model":"synthetic-model","output":[{"type":"compaction","encrypted_content":"fixture"}]}`)
	}))
	db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
		c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses-ws"}, {APIFormat: "openai/responses_compact"}})
		c.SetSettings(&objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportWSOnly})
	})
	router := responsesFixtureRouter(db, project)
	router.POST("/v1/responses/compact", handlers.CompactResponse)
	status, data := responsesIntegrationPost(t, responsesIntegrationServer(t, router), "/v1/responses/compact", `{"model":"synthetic-model","input":[{"role":"user","content":"hello"}]}`)
	require.Equal(t, http.StatusOK, status, string(data))
	require.Equal(t, "cmp_test", gjson.GetBytes(data, "id").String())
	require.EqualValues(t, 1, posts.Load())
}

func TestPreferWebSocketContinuesHTTPHistoryByID(t *testing.T) {
	var posts atomic.Int32
	upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(405)
			return
		}
		body, err := readRequestBody(r)
		if err != nil {
			t.Error(err)
			return
		}
		n := posts.Add(1)
		previous := gjson.GetBytes(body, "previous_response_id").String()
		if n == 1 && previous != "external" || n == 2 && previous != "r1" {
			t.Errorf("turn %d previous_response_id %q", n, previous)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"r%d","object":"response","model":"synthetic-model","status":"completed","output":[]}`, n)
	}))
	db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
		c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}, {APIFormat: "openai/responses-ws"}})
		c.SetSettings(&objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportPreferWS})
	})
	gateway := responsesIntegrationGateway(t, db, handlers, project)
	for _, previous := range []string{"external", "r1"} {
		status, data := responsesIntegrationPost(t, gateway, "/v1/responses", fmt.Sprintf(`{"model":"synthetic-model","previous_response_id":%q,"input":"next"}`, previous))
		require.Equal(t, 200, status, string(data))
	}
	require.EqualValues(t, 2, posts.Load())
}

func TestPreferWebSocketWithWSOnlyEndpointDoesNotPostDuringCooldown(t *testing.T) {
	var handshakes, posts atomic.Int32
	upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			handshakes.Add(1)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		posts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"unexpected","object":"response","status":"completed","output":[]}`)
	}))
	db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
		c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses-ws"}})
		c.SetSettings(&objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportPreferWS})
	})
	gateway := responsesIntegrationGateway(t, db, handlers, project)
	for range 2 {
		status, _ := responsesIntegrationPost(t, gateway, "/v1/responses", `{"model":"synthetic-model","input":"test"}`)
		require.GreaterOrEqual(t, status, 400)
	}
	require.EqualValues(t, 1, handshakes.Load())
	require.Zero(t, posts.Load())
}

func TestWSOnlyBusinessHandshakeKeepsNativeBudget(t *testing.T) {
	upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("unexpected HTTP fallback")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		select {
		case <-time.After(3500 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err = conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"native-after-3s","status":"completed","output":[]}}`))
	}))
	cl, h, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
		c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses-ws"}})
	})
	conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, cl, h, project))
	result := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"hello"}`)
	require.Equal(t, "native-after-3s", gjson.GetBytes(result, "response.id").String(), string(result))
}

func TestOrdinaryChannelTestFinalizesStreamAndJSON(t *testing.T) {
	for _, ws := range []bool{false, true} {
		t.Run(fmt.Sprint(ws), func(t *testing.T) {
			var gets, posts atomic.Int32
			up := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					gets.Add(1)
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				posts.Add(1)
				final := `{"id":"r-test","model":"synthetic-model","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}`
				if !ws {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, final)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r-test\",\"model\":\"synthetic-model\",\"status\":\"in_progress\",\"output\":[]}}\n\n")
				fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"OK\"}\n\n")
				fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", final)
			}))
			cl, h, project := newResponsesIntegrationFixture(t, up.URL, func(c *ent.ChannelCreate) {
				c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses", SupportsWebSockets: new(ws)}})
				if ws {
					c.SetSettings(&objects.ChannelSettings{ModelProtocols: []objects.ModelProtocol{{Model: "synthetic-model", APIFormats: []string{"openai/responses-ws"}}}})
				}
			})
			ctx, id, tester := fixtureChannelTester(t.Context(), cl, h, project.ID)
			result, err := tester.TestChannel(ctx, id, new("synthetic-model"), nil)
			require.NoError(t, err)
			require.True(t, result.Success, "%+v", result.Error)
			require.EqualValues(t, 1, posts.Load())
			if ws {
				require.EqualValues(t, 1, gets.Load())
			} else {
				require.Zero(t, gets.Load())
			}
		})
	}
}

func TestVerifiedChannelConnectionFailureDoesNotDisableOtherSessions(t *testing.T) {
	var frames, posts atomic.Int32
	const terminal = `{"type":"response.completed","response":{"id":"proof","object":"response","model":"synthetic-model","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}}`
	ws := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/native" {
			t.Error("unexpected request to WS endpoint")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, err = conn.ReadMessage()
		if err != nil {
			return
		}
		if frames.Add(1) == 1 {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(terminal))
			return
		}
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1013, "no available account"), time.Now().Add(time.Second))
	}))
	https := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/stream", r.URL.Path)
		posts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", terminal)
	}))
	cl, h, project := newResponsesIntegrationFixture(t, https.URL, func(c *ent.ChannelCreate) {
		c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses", BaseURL: https.URL, Path: "/stream"}, {APIFormat: "openai/responses-ws", BaseURL: ws.URL, Path: "/native"}})
	})
	ctx, id, tester := fixtureChannelTester(t.Context(), cl, h, project.ID)
	gateway := responsesIntegrationGateway(t, cl, h, project)
	turn := func() string {
		conn := responsesIntegrationDial(t, gateway)
		defer conn.Close()
		reply := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"new independent turn"}`)
		return gjson.GetBytes(reply, "type").String()
	}
	require.Equal(t, "response.completed", turn())
	v, err := tester.WebSocketEvidence(ctx, id, "synthetic-model")
	require.NoError(t, err)
	require.Equal(t, "verified", v.State)
	require.Equal(t, "traffic", v.Source)
	require.Contains(t, []string{"error", "response.failed"}, turn())
	require.EqualValues(t, 2, frames.Load())
	require.Zero(t, posts.Load())
	require.Contains(t, []string{"error", "response.failed"}, turn())
	require.EqualValues(t, 3, frames.Load())
	require.Zero(t, posts.Load())
	v, err = tester.WebSocketEvidence(ctx, id, "synthetic-model")
	require.NoError(t, err)
	require.Equal(t, "verified", v.State)
}

func TestWebSocketTrafficEmptyOutputKeepsVerifiedRouteAcrossSessionsAndReload(t *testing.T) {
	var frames, posts atomic.Int32
	const answer = `{"type":"response.completed","response":{"id":"proof","object":"response","model":"synthetic-model","status":"completed","output":[{"type":"reasoning","encrypted_content":"opaque"}]}}`
	upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			posts.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\n", answer)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err = conn.ReadMessage(); err != nil {
			return
		}
		switch frames.Add(1) {
		case 1, 3:
			_ = conn.WriteMessage(websocket.TextMessage, []byte(answer))
		case 2:
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"empty","status":"completed","output":[],"usage":{"output_tokens":9}}}`))
		default:
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "private upstream failure"), time.Now().Add(time.Second))
		}
	}))
	db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
		c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}, {APIFormat: "openai/responses-ws"}})
	})
	ctx, id, tester := fixtureChannelTester(t.Context(), db, handlers, project.ID)
	service := handlers.ChatCompletionHandlers.ChatCompletionOrchestrator.ChannelService
	gateway := responsesIntegrationGateway(t, db, handlers, project)
	turn := func() string {
		conn := responsesIntegrationDial(t, gateway)
		defer conn.Close()
		return string(responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"independent session"}`))
	}
	require.Equal(t, "proof", gjson.Get(turn(), "response.id").Str)
	verified, err := tester.WebSocketEvidence(ctx, id, "synthetic-model")
	require.NoError(t, err)
	require.Equal(t, "verified", verified.State)
	require.Equal(t, "empty", gjson.Get(turn(), "response.id").Str)
	// The last frame can reach the client before the stream finalizer writes the evidence.
	var latest *ent.RequestExecution
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		row, err := db.RequestExecution.Query().Order(ent.Desc("id")).First(ctx)
		require.NoError(collect, err)
		require.NotNil(collect, row.Selection)
		require.NotNil(collect, row.Selection.WebSocketEvidence)
		require.Equal(collect, "empty_output", row.Selection.WebSocketEvidence.Reason)
		latest = row
	}, 3*time.Second, 5*time.Millisecond)
	require.Equal(t, "handshake_only", latest.Selection.WebSocketEvidence.State)
	warm, err := tester.WebSocketEvidence(ctx, id, "synthetic-model")
	require.NoError(t, err)
	require.Equal(t, verified, warm)
	load := func() objects.ChannelWebSocketEvidence {
		cold := biz.NewChannelService(biz.ChannelServiceParams{Ent: db, CacheConfig: xcache.Config{Mode: xcache.ModeMemory}, SystemService: handlers.ChatCompletionHandlers.ChatCompletionOrchestrator.SystemService, HttpClient: httpclient.NewHttpClient()})
		ch, err := cold.GetChannel(ctx, id.ID)
		require.NoError(t, err)
		evidence, err := cold.LoadWebSocketEvidence(ctx, ch, "synthetic-model")
		require.NoError(t, err)
		return evidence
	}
	cold := load()
	require.Equal(t, "verified", cold.State)
	require.True(t, cold.ExpiresAt.Equal(*verified.ExpiresAt), "cold reads must not renew the original verification TTL")
	require.Equal(t, "proof", gjson.Get(turn(), "response.id").Str)
	require.EqualValues(t, 3, frames.Load())
	require.Zero(t, posts.Load())
	require.Contains(t, []string{"error", "response.failed"}, gjson.Get(turn(), "type").Str)
	require.Eventually(t, func() bool {
		row, err := db.RequestExecution.Query().Order(ent.Desc("id")).First(ctx)
		return err == nil && row.Selection != nil && row.Selection.WebSocketEvidence != nil && row.Selection.WebSocketEvidence.Reason == "connection_closed"
	}, 3*time.Second, 5*time.Millisecond)
	require.Equal(t, "verified", load().State)
	require.Contains(t, []string{"error", "response.failed"}, gjson.Get(turn(), "type").Str)
	require.EqualValues(t, 5, frames.Load())
	require.Zero(t, posts.Load())

	// Session-local outcomes preserve the latest decisive protocol conclusion
	// in both the live cache and management cold reads.
	selection := latest.Selection
	ch, err := service.GetChannel(ctx, id.ID)
	require.NoError(t, err)
	key := biz.WebSocketScope{ChannelID: id.ID, Profile: ch.WebSocketProfile(), Model: "synthetic-model", EndpointRef: selection.WebSocketEndpoint, CredentialRef: selection.WebSocketIdentity}
	empty := service.RecordWebSocketObservation(key, key.Model, upstream.URL, "", "traffic", time.Now(), latest.ID+1, httpclient.WebSocketObservation{Stage: "model", Reason: "empty_output"})
	selection.WebSocketEvidence = &empty
	db.RequestExecution.Create().SetRequestID(latest.RequestID).SetProjectID(latest.ProjectID).SetChannelID(id.ID).
		SetModelID(latest.ModelID).SetRequestBody([]byte(`{}`)).SetStatus(latest.Status).SetSelection(selection).SaveX(ctx)
	require.Equal(t, "verified", load().State)
}

func TestWebSocketInvalidCompletionPreservesPriorProtocolEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []string
	}{
		{"missing id", []string{`{"type":"response.completed","response":{"status":"completed","output":[]}}`}},
		{"invalid id", []string{`{"type":"response.completed","response":{"id":42,"status":"completed","output":[]}}`}},
		{"conflicting id", []string{
			`{"type":"response.created","response":{"id":"r","status":"in_progress","output":[]}}`,
			`{"type":"response.output_text.delta","response_id":"other","delta":"text"}`,
			`{"type":"response.completed","response":{"id":"r","status":"completed","output":[]}}`,
		}},
		{"unfinished status", []string{`{"type":"response.completed","response":{"id":"r","status":"in_progress","output":[]}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var frames, posts atomic.Int32
			const completed = `{"type":"response.completed","response":{"id":"good","object":"response","model":"synthetic-model","status":"completed","output":[{"type":"function_call","name":"run","call_id":"call","arguments":"{}","status":"completed"}]}}`
			upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !websocket.IsWebSocketUpgrade(r) {
					posts.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: %s\n\n", completed)
					return
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				if _, _, err = conn.ReadMessage(); err != nil {
					return
				}
				if frames.Add(1) == 1 {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(completed))
					return
				}
				for _, event := range tc.events {
					if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
						return
					}
				}
			}))
			db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
				c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}, {APIFormat: "openai/responses-ws"}})
			})
			ctx, id, tester := fixtureChannelTester(t.Context(), db, handlers, project.ID)
			gateway := responsesIntegrationGateway(t, db, handlers, project)
			turn := func() string {
				conn := responsesIntegrationDial(t, gateway)
				defer conn.Close()
				return string(responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"independent session"}`))
			}
			require.Equal(t, "good", gjson.Get(turn(), "response.id").Str)
			turn()
			require.Eventually(t, func() bool {
				row, err := db.RequestExecution.Query().Order(ent.Desc("id")).First(ctx)
				return err == nil && row.Selection != nil && row.Selection.WebSocketEvidence != nil && row.Selection.WebSocketEvidence.Reason == "model_failed"
			}, 3*time.Second, 5*time.Millisecond)
			warm, err := tester.WebSocketEvidence(ctx, id, "synthetic-model")
			require.NoError(t, err)
			require.Equal(t, "verified", warm.State)
			cold := biz.NewChannelService(biz.ChannelServiceParams{Ent: db, CacheConfig: xcache.Config{Mode: xcache.ModeMemory}, SystemService: handlers.ChatCompletionHandlers.ChatCompletionOrchestrator.SystemService, HttpClient: httpclient.NewHttpClient()})
			ch, err := cold.GetChannel(ctx, id.ID)
			require.NoError(t, err)
			reloaded, err := cold.LoadWebSocketEvidence(ctx, ch, "synthetic-model")
			require.NoError(t, err)
			require.Equal(t, "verified", reloaded.State)
			require.Equal(t, "verified", reloaded.Reason)
			require.EqualValues(t, 2, frames.Load())
			require.Zero(t, posts.Load())
		})
	}
}

func TestChannelWebSocketForcedProbeHonorsRateLimitAfterVerification(t *testing.T) {
	var gets atomic.Int32
	upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gets.Add(1) > 1 {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err = conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"verified","model":"synthetic-model","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}}`))
	}))
	db, handlers, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
		c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}, {APIFormat: "openai/responses-ws"}})
	})
	ctx, id, tester := fixtureChannelTester(t.Context(), db, handlers, project.ID)
	first, err := tester.VerifyChannelWebSocket(ctx, id, "synthetic-model", false)
	require.NoError(t, err)
	require.Equal(t, "verified", first.State)
	limited, err := tester.VerifyChannelWebSocket(ctx, id, "synthetic-model", false)
	require.NoError(t, err)
	require.Equal(t, "rate_limited", limited.Reason)
	for range 2 {
		again, err := tester.VerifyChannelWebSocket(ctx, id, "synthetic-model", false)
		require.NoError(t, err)
		require.Equal(t, "rate_limited", again.Reason)
	}
	require.EqualValues(t, 2, gets.Load())
	reused, err := tester.VerifyChannelWebSocket(ctx, id, "synthetic-model", true)
	require.NoError(t, err)
	require.Equal(t, "verified", reused.State)
	require.EqualValues(t, 2, gets.Load(), "reuse of an existing verification bypasses rate-limit lookup and a real handshake")
	protocol, err := tester.WebSocketEvidence(ctx, id, "synthetic-model")
	require.NoError(t, err)
	require.Equal(t, "verified", protocol.State, "account refusal must not replace protocol evidence")
	require.Eventually(t, func() bool {
		row, err := db.RequestExecution.Query().Order(ent.Desc("id")).First(ctx)
		return err == nil && row.Selection != nil && row.Selection.WebSocketEvidence != nil && row.Selection.WebSocketEvidence.Reason == "rate_limited"
	}, 3*time.Second, 5*time.Millisecond)
	p := handlers.ChatCompletionHandlers.ChatCompletionOrchestrator
	cold := biz.NewChannelService(biz.ChannelServiceParams{Ent: db, CacheConfig: xcache.Config{Mode: xcache.ModeMemory}, SystemService: p.SystemService, HttpClient: httpclient.NewHttpClient()})
	t.Cleanup(cold.Stop)
	coldTester := orchestrator.NewTestChannelOrchestrator(cold, p.RequestService, p.SystemService, p.UsageLogService, p.PromptProtecter.(*biz.PromptProtectionRuleService), httpclient.NewHttpClient(), orchestrator.ChannelTestTimeout(5*time.Second))
	reused, err = coldTester.VerifyChannelWebSocket(ctx, id, "synthetic-model", true)
	require.NoError(t, err)
	require.Equal(t, "verified", reused.State)
	require.EqualValues(t, 2, gets.Load())
	again, err := coldTester.VerifyChannelWebSocket(ctx, id, "synthetic-model", false)
	require.NoError(t, err)
	require.Equal(t, "rate_limited", again.Reason)
	require.EqualValues(t, 2, gets.Load(), "cold management probe reloads rate limit before any real handshake")
}

func TestChannelWebSocketVerificationAndRouting(t *testing.T) {
	for _, tc := range []struct {
		mode, state, reason string
		enabled             bool
	}{
		{"refused", "unavailable", "upgrade_rejected", false},
		{"bad_request", "unknown", "handshake_bad_request", true},
		{"empty", "handshake_only", "empty_output", false},
		{"no_account", "unknown", "no_available_account", true},
		{"verified", "verified", "verified", true},
		{"verified", "verified", "verified", false},
	} {
		t.Run(fmt.Sprintf("%s_enabled_%t", tc.mode, tc.enabled), func(t *testing.T) {
			var handshakes, posts, frames atomic.Int32
			completed := `{"type":"response.completed","response":{"id":"r-fixture","object":"response","model":"synthetic-model","status":"completed","output":[{"id":"msg","type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}}`
			up := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", completed)
					return
				}
				handshakes.Add(1)
				if tc.mode == "bad_request" {
					http.Error(w, "Bad Request", http.StatusBadRequest)
					return
				}
				if tc.mode == "refused" {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer ws.Close()
				for {
					_, raw, err := ws.ReadMessage()
					if err != nil {
						return
					}
					if gjson.GetBytes(raw, "type").String() != "response.create" {
						t.Error("expected response.create")
						return
					}
					frame := frames.Add(1)
					if tc.mode == "verified" && frame == 1 {
						input := gjson.GetBytes(raw, "input")
						if !input.IsArray() || input.Get("0.role").String() != "user" ||
							input.Get("0.content.0.type").String() != "input_text" ||
							input.Get("0.content.0.text").String() != "Reply OK." {
							_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","error":{"message":"Input must be a list of messages"}}`))
							return
						}
						if gjson.GetBytes(raw, "store").Type != gjson.False {
							_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","error":{"message":"Store must be set to false"}}`))
							return
						}
					}
					if tc.mode == "no_account" {
						_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1013, "no available account"), time.Now().Add(time.Second))
						return
					}
					if tc.mode == "empty" {
						_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"r-empty","status":"completed","output":[]}}`))
						return
					}
					if ws.WriteMessage(websocket.TextMessage, []byte(completed)) != nil {
						return
					}
				}
			}))
			cl, h, project := newResponsesIntegrationFixture(t, up.URL, func(c *ent.ChannelCreate) {
				ep := []objects.ChannelEndpoint{{APIFormat: "openai/responses"}}
				if tc.enabled {
					ep = append(ep, objects.ChannelEndpoint{APIFormat: "openai/responses-ws"})
				}
				c.SetEndpoints(ep)
			})
			ctx, id, tester := fixtureChannelTester(t.Context(), cl, h, project.ID)
			p := h.ChatCompletionHandlers.ChatCompletionOrchestrator
			unknown, err := tester.WebSocketEvidence(ctx, id, "synthetic-model")
			require.NoError(t, err)
			require.Equal(t, "unknown", unknown.State)
			gateway := responsesIntegrationGateway(t, cl, h, project)
			turn := func() {
				conn := responsesIntegrationDial(t, gateway)
				defer conn.Close()
				reply := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"hello"}`)
				require.Equal(t, "r-fixture", gjson.GetBytes(reply, "response.id").String(), string(reply))
			}
			var initialGET, initialPOST int32
			if !tc.enabled || tc.mode == "bad_request" {
				turn()
				initialPOST = 1
				if tc.enabled {
					initialGET = 1
				}
				require.Equal(t, initialGET, handshakes.Load())
				require.Equal(t, initialPOST, posts.Load())
			}
			res, err := tester.VerifyChannelWebSocket(ctx, id, "synthetic-model", false)
			require.NoError(t, err)
			require.Equal(t, tc.reason, res.Reason)
			require.Equal(t, tc.state, res.State)
			require.Equal(t, initialGET+1, handshakes.Load())
			require.Equal(t, initialPOST, posts.Load())
			if tc.mode == "refused" || tc.mode == "bad_request" {
				require.Zero(t, frames.Load())
			} else {
				require.EqualValues(t, 1, frames.Load())
			}
			again, err := tester.WebSocketEvidence(ctx, id, "synthetic-model")
			require.NoError(t, err)
			require.Equal(t, res.State, again.State)
			if tc.state == "verified" && !tc.enabled {
				cold := biz.NewChannelService(biz.ChannelServiceParams{Ent: cl, CacheConfig: xcache.Config{Mode: xcache.ModeMemory}, SystemService: p.SystemService, HttpClient: httpclient.NewHttpClient()})
				ch, err := cold.GetChannel(ctx, id.ID)
				require.NoError(t, err)
				logged := cl.RequestExecution.Query().Order(ent.Desc("id")).FirstX(ctx)
				require.NotNil(t, logged.Selection)
				require.Equal(t, ch.WebSocketProfile(), logged.Selection.WebSocketProfile)
				require.NotEmpty(t, logged.Selection.WebSocketEndpoint)
				require.NotNil(t, logged.Selection.WebSocketEvidence, "terminal status %s", logged.Status)
				require.Equal(t, res.State, logged.Selection.WebSocketEvidence.State)
				stored, err := cold.LoadWebSocketEvidence(ctx, ch, "synthetic-model")
				require.NoError(t, err)
				require.Equal(t, "verified", stored.State)
				changed, err := cl.Channel.UpdateOneID(id.ID).SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses", SupportsWebSockets: new(true)}}).Save(ctx)
				require.NoError(t, err)
				require.NotNil(t, changed)
				enabled, err := cold.GetChannel(ctx, id.ID)
				require.NoError(t, err)
				require.Equal(t, ch.WebSocketProfile(), enabled.WebSocketProfile())
				_, err = cl.Channel.UpdateOneID(id.ID).SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}}).Save(ctx)
				require.NoError(t, err)
			}
			if tc.state == "verified" {
				_, err = tester.VerifyChannelWebSocket(ctx, id, "synthetic-model", true)
				require.NoError(t, err)
				require.EqualValues(t, 1, handshakes.Load())
			}
			if tc.mode == "no_account" {
				conn := responsesIntegrationDial(t, gateway)
				defer conn.Close()
				reply := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"hello"}`)
				require.Contains(t, []string{"error", "response.failed"}, gjson.GetBytes(reply, "type").Str)
				require.Equal(t, initialGET+2, handshakes.Load(), "model failure does not suppress the next physical handshake")
				require.Equal(t, initialPOST, posts.Load())
				require.EqualValues(t, 2, frames.Load())
				return
			}
			turn()
			if tc.mode == "bad_request" {
				require.Equal(t, initialGET+2, handshakes.Load(), "probe and one transient traffic failure cannot suppress the next handshake")
				require.Equal(t, initialPOST+1, posts.Load())
			} else if tc.enabled && tc.state == "verified" {
				require.Equal(t, initialGET+2, handshakes.Load())
				require.Equal(t, initialPOST, posts.Load())
			} else {
				require.Equal(t, initialGET+1, handshakes.Load())
				require.Equal(t, initialPOST+1, posts.Load())
			}
		})
	}
}
