package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/lifecycle"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/tracing"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// Headers arrive immediately on both protocols. Only the first real Chat
// delta is delayed, and the POST is much smaller than the upload threshold.
func TestChatGatewayLearnsProtocolFromFirstOutput(t *testing.T) {
	observed := make(chan int, 7)
	encodings := make(chan string, 7)
	supplier := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed <- r.ProtoMajor
		encodings <- r.Header.Get("Content-Encoding")
		decoded, err := httpclient.ReadHTTPRequest(r)
		require.NoError(t, err)
		require.True(t, gjson.GetBytes(decoded.Body, "messages.0.content").Exists())
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Accept-Encoding", "zstd")
		const chunk = `{"id":"chat","object":"chat.completion.chunk","model":"synthetic-model","choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`
		fmt.Fprintf(w, "data: "+chunk+"\n\n", `{"role":"assistant"}`, "null")
		w.(http.Flusher).Flush()
		if r.ProtoMajor == 2 {
			time.Sleep(200 * time.Millisecond)
		}
		fmt.Fprintf(w, "data: "+chunk+"\n\n", `{"content":"hello"}`, "null")
		fmt.Fprintf(w, "data: "+chunk+"\n\ndata: [DONE]\n\n", "{}", `"stop"`)
	}))
	supplier.EnableHTTP2 = true
	supplier.StartTLS()
	t.Cleanup(supplier.Close)
	client := httpclient.NewHttpClientWithProxy(&httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled}, httpclient.WithInsecureSkipVerify(true))
	t.Cleanup(client.CloseIdleConnections)
	db, handlers, project := newResponsesIntegrationFixtureWithClient(t, supplier.URL, client, func(c *ent.ChannelCreate) {
		c.SetType(channel.TypeOpenai)
	})
	site := responsesIntegrationGateway(t, db, handlers, project)
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	for i, want := range []int{2, 2, 1, 2, 1, 1} {
		code, body := responsesIntegrationPost(t, site, "/v1/chat/completions", `{"model":"synthetic-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
		require.Equal(t, http.StatusOK, code, string(body))
		require.Contains(t, string(body), "hello")
		protocol := <-observed
		require.Empty(t, <-encodings)
		// Final timing is persisted after protocol feedback. Do not start
		// the next comparison while the previous stream is still settling.
		require.Eventually(t, func() bool {
			row, err := db.Request.Get(ctx, i+1)
			return err == nil && row.StreamTiming != nil && row.StreamTiming.FirstEventMs != nil
		}, 2*time.Second, 5*time.Millisecond)
		timing := db.Request.GetX(ctx, i+1).StreamTiming
		t.Logf("POST %d used HTTP version %d and delivered first event %s at %d ms", i+1, protocol, timing.FirstEvent, *timing.FirstEventMs)
		require.Equalf(t, want, protocol, "upstream POST %d", i+1)
	}
	// The Chat peer has advertised its decoder. This new size/encoding
	// group starts its own protocol comparison with a single compressed POST.
	large := `{"model":"synthetic-model","stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("abc", 400000) + `"}]}`
	code, body := responsesIntegrationPost(t, site, "/v1/chat/completions", large)
	require.Equal(t, http.StatusOK, code, string(body))
	require.Equal(t, 2, <-observed)
	require.Equal(t, "zstd", <-encodings)
	settings := handlers.ChatCompletionHandlers.ChatCompletionOrchestrator.SystemService
	require.NoError(t, settings.SetUpstreamHTTPProtocol(ctx, httpclient.ProtocolHTTP1))
	require.NoError(t, settings.SetUpstreamAutomaticCompression(ctx, false))
	code, body = responsesIntegrationPost(t, site, "/v1/chat/completions", large)
	require.Equal(t, http.StatusOK, code, string(body))
	require.Equal(t, 1, <-observed)
	require.Empty(t, <-encodings)
	require.Empty(t, observed)
}

func TestResponsesGatewayLearnsAfterEmptyMessageStart(t *testing.T) {
	protocols := make(chan int, 6)
	supplier := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protocols <- r.ProtoMajor
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg","role":"assistant","content":[]}}`+"\n\n")
		w.(http.Flusher).Flush()
		if r.ProtoMajor == 2 {
			time.Sleep(200 * time.Millisecond)
		}
		fmt.Fprint(w, "data: "+`{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"msg","delta":"hello"}`+"\n\n")
		fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"resp","model":"synthetic-model","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}]}}`+"\n\n")
	}))
	supplier.EnableHTTP2 = true
	supplier.StartTLS()
	t.Cleanup(supplier.Close)
	client := httpclient.NewHttpClientWithProxy(&httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled}, httpclient.WithInsecureSkipVerify(true))
	t.Cleanup(client.CloseIdleConnections)
	db, handlers, project := newResponsesIntegrationFixtureWithClient(t, supplier.URL, client)
	site := responsesIntegrationGateway(t, db, handlers, project)
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	for i, want := range []int{2, 2, 1, 2, 1, 1} {
		code, body := responsesIntegrationPost(t, site, "/v1/responses", `{"model":"synthetic-model","input":"hello","stream":true}`)
		require.Equal(t, http.StatusOK, code, string(body))
		require.Contains(t, string(body), "response.completed")
		require.Equal(t, want, <-protocols)
		require.Eventually(t, func() bool {
			row, err := db.Request.Get(ctx, i+1)
			return err == nil && row.StreamTiming != nil && row.StreamTiming.FirstEvent == "response.output_item.added.message"
		}, 2*time.Second, 5*time.Millisecond)
	}
}

// The outer gateway uses WS to the inner gateway. Only the inner gateway
// can observe its final HTTP supplier and restore the second turn for it.
func TestResponsesTwoGatewaysWebSocketToHTTP(t *testing.T) {
	var posts atomic.Int32
	type received struct {
		body      []byte
		encoding  string
		wireBytes int64
	}
	receivedRequests := make(chan received, 3)
	supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		encoding, size := r.Header.Get("Content-Encoding"), r.ContentLength
		b, err := httpclient.ReadHTTPRequest(r)
		require.NoError(t, err)
		receivedRequests <- received{b.Body, encoding, size}
		n := posts.Add(1)
		item := `{"type":"message","id":"msg","role":"assistant","content":[{"type":"output_text","text":"OK"}]}`
		if n == 2 {
			item = `{"type":"function_call","id":"fc","name":"lookup","call_id":"tool-1","arguments":"{}"}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":%s}\n\n", item)
		fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r-%d\",\"model\":\"synthetic-model\",\"object\":\"response\",\"status\":\"completed\",\"output\":[%s],\"usage\":{\"input_tokens\":100,\"output_tokens\":5,\"total_tokens\":105}}}\n\n", n, item)
	}))
	innerDB, inner, innerProject := newResponsesIntegrationFixture(t, supplier.URL)
	// Global compression off does not revoke this explicitly verified endpoint.
	require.NoError(t, inner.ResponseCompletionHandlers.ChatCompletionOrchestrator.SystemService.SetUpstreamAutomaticCompression(
		authz.WithTestBypass(ent.NewContext(t.Context(), innerDB)), false))
	inner.ResponseCompletionHandlers.ChatCompletionOrchestrator.RequestService.PayloadService = biz.NewRequestPayloadService(biz.RequestPayloadConfig{
		Directory: t.TempDir(), ResponsesZstdEndpoints: []string{supplier.URL + "/v1/responses"},
	})
	innerSite := responsesIntegrationGateway(t, innerDB, inner, innerProject)
	t.Run("outer", func(t *testing.T) {
		db, h, project := newResponsesIntegrationFixture(t, innerSite.URL, func(c *ent.ChannelCreate) {
			c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses", SupportsWebSockets: new(true)}})
		})
		ctx, id, tester := fixtureChannelTester(t.Context(), db, h, project.ID)
		proof, err := tester.VerifyChannelWebSocket(ctx, id, "synthetic-model", false)
		require.NoError(t, err)
		require.Equal(t, "verified", proof.State)
		require.EqualValues(t, 1, posts.Load())
		<-receivedRequests
		site := responsesIntegrationGateway(t, db, h, project)
		conn := responsesIntegrationDial(t, site)
		img := image.NewGray(image.Rect(0, 0, 1536, 1024))
		rng := rand.New(rand.NewPCG(11, 19))
		for i := range img.Pix {
			img.Pix[i] = uint8(rng.Uint32())
		}
		var encoded bytes.Buffer
		require.NoError(t, jpeg.Encode(&encoded, img, &jpeg.Options{Quality: 90}))
		imageURL := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(encoded.Bytes())
		code := strings.Repeat("<&>", 64<<10)
		create := `{"type":"response.create","model":"synthetic-model","input":[{"role":"user","content":[{"type":"input_text","text":"first-question` + code + `"},{"type":"input_image","image_url":"` + imageURL + `"}]}]}`
		first := responsesIntegrationTurn(t, conn, create)
		require.Equal(t, "r-2", gjson.GetBytes(first, "response.id").String(), string(first))
		firstRequest := <-receivedRequests
		require.True(t, bytes.Contains(firstRequest.body, []byte(imageURL)), "first HTTP turn retains the complete image")
		require.True(t, bytes.Contains(firstRequest.body, []byte(code)), "the converted HTTP turn keeps literal code")
		require.Equalf(t, "zstd", firstRequest.encoding, "first logical body %d bytes, wire %d bytes", len(firstRequest.body), firstRequest.wireBytes)
		require.Less(t, firstRequest.wireBytes, int64(len(firstRequest.body)))
		const delta = `{"type":"response.create","model":"synthetic-model","previous_response_id":"r-2","input":[{"type":"function_call_output","call_id":"tool-1","output":"lookup-result"}]}`
		second := responsesIntegrationTurn(t, conn, delta)
		require.Equal(t, "r-3", gjson.GetBytes(second, "response.id").String(), string(second))
		secondRequest := <-receivedRequests
		body, wire := secondRequest.body, secondRequest.wireBytes
		require.Equal(t, "zstd", secondRequest.encoding)
		require.Less(t, wire, int64(len(body)))
		require.True(t, bytes.Contains(body, []byte(imageURL)), "the HTTP continuation restores the complete image")
		require.Contains(t, string(body), "first-question")
		require.True(t, bytes.Contains(body, []byte(code)), "recovery must not expand HTML in the retained prefix")
		require.Contains(t, string(body), "lookup-result")
		require.Contains(t, string(body), `"type":"function_call"`)
		require.False(t, gjson.GetBytes(body, "previous_response_id").Exists())
		require.EqualValues(t, 3, posts.Load())
		// A WS terminal can arrive before either gateway closes its stream.
		// Late HTTP upload evidence and usage are persisted during finalization.
		for _, siteDB := range []*ent.Client{innerDB, db} {
			turns := siteDB.Request.Query().Order(request.ByID()).AllX(ctx)
			require.Len(t, turns, 3)
			ids := []int{turns[1].ID, turns[2].ID}
			require.Eventually(t, func() bool {
				settled, err := siteDB.Request.Query().Where(request.IDIn(ids...), request.StatusEQ(request.StatusCompleted)).Count(ctx)
				if err != nil || settled != len(ids) {
					return false
				}
				completed, err := siteDB.RequestExecution.Query().Where(
					requestexecution.RequestIDIn(ids...), requestexecution.StatusEQ(requestexecution.StatusCompleted),
				).Count(ctx)
				if err != nil || completed != len(ids) {
					return false
				}
				rows, err := siteDB.UsageLog.Query().Where(usagelog.RequestIDIn(ids...)).Count(ctx)
				return err == nil && rows == len(ids)
			}, 5*time.Second, 10*time.Millisecond)
			for _, turn := range turns[1:] {
				usage := siteDB.UsageLog.Query().Where(usagelog.RequestIDEQ(turn.ID)).OnlyX(ctx)
				require.EqualValues(t, 100, usage.PromptTokens)
				require.EqualValues(t, 5, usage.CompletionTokens)
			}
		}
		outerRows := db.RequestExecution.Query().Order(ent.Asc("id")).AllX(ctx)
		require.Len(t, outerRows, 3)
		for _, row := range outerRows {
			require.Equal(t, "websocket", row.Selection.UpstreamTransport)
		}
		innerRows := innerDB.RequestExecution.Query().Order(ent.Asc("id")).AllX(ctx)
		require.Len(t, innerRows, 3)
		for _, row := range innerRows {
			require.Equal(t, "websocket", row.Selection.ClientTransport)
			require.Equal(t, "http", row.Selection.UpstreamTransport)
		}
		firstUpload := outerRows[1].Selection.Transfer
		require.NotNil(t, firstUpload.UpstreamBytes)
		require.Equal(t, new(len(create)), firstUpload.ClientBytes)
		require.Equal(t, firstUpload.UpstreamBytes, innerRows[1].Selection.Transfer.ClientBytes)
		// Allow transport metadata, but not six bytes per ASCII code character.
		require.Less(t, *firstUpload.UpstreamBytes, len(create)+4096)
		outerTransfer := outerRows[2].Selection.Transfer
		require.NotNil(t, outerTransfer)
		require.Equal(t, "delta", outerTransfer.ClientMode)
		require.Equal(t, new(len(delta)), outerTransfer.ClientBytes)
		require.Equal(t, "delta", outerTransfer.UpstreamMode)
		require.Equal(t, "native", outerTransfer.History)
		require.Nil(t, outerTransfer.RestoredBytes)
		require.Nil(t, outerTransfer.CompressedBytes)
		innerTransfer := innerRows[2].Selection.Transfer
		require.NotNil(t, innerTransfer)
		require.Equal(t, "delta", innerTransfer.ClientMode)
		require.NotNil(t, innerTransfer.ClientBytes)
		require.Less(t, *innerTransfer.ClientBytes, 4096)
		require.Equal(t, outerTransfer.UpstreamBytes, innerTransfer.ClientBytes)
		require.Equal(t, "restored", innerTransfer.History)
		require.NotNil(t, innerTransfer.RestoredBytes)
		require.Greater(t, *innerTransfer.RestoredBytes, len(imageURL))
		require.Equal(t, "full", innerTransfer.UpstreamMode)
		require.Equal(t, new(len(body)), innerTransfer.UpstreamBytes)
		require.Equal(t, new(int(wire)), innerTransfer.CompressedBytes)
		innerTurns := innerDB.Request.Query().Order(request.ByID()).AllX(ctx)
		require.Len(t, innerTurns, 3)
		secondBytes := gjson.GetBytes(innerTurns[2].RequestBody, "_axon_payload.size").Int()
		require.True(t, secondBytes > 0 && secondBytes < 4096, "middle hop should receive only the new tool output")
		t.Logf("second turn: inner ingress %d bytes, final HTTP JSON %d bytes, zstd body %d bytes, business posts %d", secondBytes, len(body), wire, posts.Load()-1)
	})
}

func TestResponsesTwoGatewaysRecoverInnerMissingHistory(t *testing.T) {
	t.Run("http", func(t *testing.T) { testInnerMissingHistory(t, false) })
	t.Run("ws_checkout", func(t *testing.T) { testInnerMissingHistory(t, true) })
}

func testInnerMissingHistory(t *testing.T, checkout bool) {
	// Only the outer site retains history. The inner site must not send
	// the unresolved delta to its provider, or suppress outer recovery.
	var calls atomic.Int32
	frames := make(chan []byte, 4)
	reply := func(body []byte) string {
		frames <- body
		return fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","model":"synthetic-model","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first answer"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`, calls.Add(1))
	}
	supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if checkout {
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			for {
				_, frame, err := conn.ReadMessage()
				if err != nil || conn.WriteMessage(websocket.TextMessage, []byte(reply(frame))) != nil {
					return
				}
			}
		}
		body, err := httpclient.ReadHTTPRequest(r)
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", reply(body.Body))
	}))
	innerDB, inner, innerProject := newResponsesIntegrationFixture(t, supplier.URL, func(c *ent.ChannelCreate) {
		if checkout {
			responsesReplayWSChannel(c)
		} else {
			c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}})
		}
	})
	var retired atomic.Bool
	if checkout {
		// The original lane is valid through routing. Retire it between
		// final origin verification and transport checkout, with no snapshot.
		innerDB.RequestExecution.Use(func(next ent.Mutator) ent.Mutator {
			return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
				if m.Op() == ent.OpCreate && calls.Load() == 1 && !retired.Load() {
					lane := shared.GetResponsesLane(ctx)
					record := lane.Record()
					if record.ID != "r1" || record.Snapshot != nil || !lane.CanContinue(record) {
						return nil, fmt.Errorf("expected live native continuation without snapshot")
					}
					lane.RetireLeases()
					retired.Store(true)
				}
				return next.Mutate(ctx, m)
			})
		})
	}
	innerCtx := authz.WithTestBypass(ent.NewContext(t.Context(), innerDB))
	require.NoError(t, inner.SystemService.UpdateResponsesWebSocketSettings(innerCtx, biz.UpdateResponsesWebSocketSettingsInput{CacheEnabled: new(false)}))
	require.NoError(t, inner.SystemService.SetStoragePolicy(innerCtx, &biz.StoragePolicy{}))
	innerLifetime := lifecycle.New()
	defer innerLifetime.Shutdown(nil)
	innerSite := responsesIntegrationGateway(t, innerDB, inner, innerProject, innerLifetime)
	db, outer, project := newResponsesIntegrationFixture(t, innerSite.URL, responsesReplayWSChannel)
	responsesReplayBudget(t, db, outer, project, false)
	outerLifetime := lifecycle.New()
	defer outerLifetime.Shutdown(nil)
	conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, outer, project, outerLifetime))
	first := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"root"}`)
	require.Equal(t, "r1", gjson.GetBytes(first, "response.id").Str, string(first))
	next := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","previous_response_id":"r1","input":"more"}`)
	require.Equal(t, "r2", gjson.GetBytes(next, "response.id").Str, string(next))
	require.Equal(t, checkout, retired.Load())
	require.EqualValues(t, 2, calls.Load())
	require.Len(t, frames, 2)
	<-frames
	full := <-frames
	require.False(t, gjson.GetBytes(full, "previous_response_id").Exists())
	for _, text := range []string{"root", "first answer", "more"} {
		require.Contains(t, string(full), text)
	}
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	execs := db.RequestExecution.Query().Order(ent.Asc("id")).AllX(ctx)
	require.Len(t, execs, 3)
	require.NotNil(t, execs[1].Failure)
	require.NotNil(t, execs[1].Failure.WebSocket)
	require.Equal(t, 400, execs[1].Failure.WebSocket.Status)
	require.Equal(t, "continuation_rejected", execs[1].Failure.WebSocket.Reason)
	require.False(t, execs[1].Failure.MayHaveExecuted)
	responsesReplayAssertCharge(t, db, execs[1].ID, budgetcharge.StatusReleased)
	responsesReplayAssertCharge(t, db, execs[2].ID, budgetcharge.StatusSettled)
	responsesReplayAssertLedger(t, db)
}

func TestResponsesTwoGatewaysPreserveUnsafeContinuationRejection(t *testing.T) {
	for _, tc := range []struct {
		name, field, message string
		policy               string
		finalRule, httpSSE   bool
	}{
		{"with_usage", `"usage":{"input_tokens":1}`, "supplier-private-message", biz.UpstreamErrorModePassthrough, false, false},
		{"with_response", `"response":{"id":"private-response-evidence","output":[]}`, "supplier-private-message", biz.UpstreamErrorModePassthrough, false, false},
		{"nested_usage", `"usage":{"input_tokens":1,"private":"nested-private-usage"}`, "supplier-private-message", biz.UpstreamErrorModePassthrough, false, false},
		{"nested_response", `"response":{"id":"private-response-evidence","private":"nested-private-response","output":[]}`, "supplier-private-message", biz.UpstreamErrorModePassthrough, false, false},
		{"nested_usage_409", `"usage":{"input_tokens":1,"private":"nested-private-usage"}`, "supplier-private-message", biz.UpstreamErrorModePassthrough, false, false},
		{"nested_response_409", `"response":{"id":"private-response-evidence","private":"nested-private-response","output":[]}`, "supplier-private-message", biz.UpstreamErrorModePassthrough, false, false},
		{"nested_hidden_usage", `"usage":{"input_tokens":1,"private":"nested-private-usage"}`, biz.DefaultUpstreamErrorMessage, biz.UpstreamErrorModeHidden, false, false},
		{"nested_custom_response", `"response":{"id":"private-response-evidence","private":"nested-private-response","output":[]}`, "safe custom message", biz.UpstreamErrorModeCustom, false, false},
		{"final_rule", `"response":{"id":"private-response-evidence","output":[]}`, "safe final message", biz.UpstreamErrorModePassthrough, true, false},
		{"hidden_usage", `"usage":{"input_tokens":1}`, biz.DefaultUpstreamErrorMessage, biz.UpstreamErrorModeHidden, false, false},
		{"hidden_response", `"response":{"id":"private-response-evidence","output":[]}`, biz.DefaultUpstreamErrorMessage, biz.UpstreamErrorModeHidden, false, false},
		{"custom", `"response":{"id":"private-response-evidence","output":[]}`, "safe custom message", biz.UpstreamErrorModeCustom, false, false},
		{"http_sse", "", "supplier-private-message", biz.UpstreamErrorModePassthrough, false, true},
		{"http_sse_hidden", "", biz.DefaultUpstreamErrorMessage, biz.UpstreamErrorModeHidden, false, true},
		{"http_sse_custom", "", "safe custom message", biz.UpstreamErrorModeCustom, false, true},
		{"http_sse_existing_usage", `"usage":{"input_tokens":1}`, "supplier-private-message", biz.UpstreamErrorModePassthrough, false, true},
		{"http_sse_existing_response", `"response":{"id":"private-response-evidence","output":[]}`, "supplier-private-message", biz.UpstreamErrorModePassthrough, false, true},
		{"http_sse_hidden_response", `"response":{"id":"private-response-evidence","output":[]}`, biz.DefaultUpstreamErrorMessage, biz.UpstreamErrorModeHidden, false, true},
		{"http_sse_top_code", "", "supplier-private-message", biz.UpstreamErrorModePassthrough, false, true},
		{"http_sse_hidden_top_code", "", biz.DefaultUpstreamErrorMessage, biz.UpstreamErrorModeHidden, false, true},
		{"http_sse_nested_503", "", "supplier-private-message", biz.UpstreamErrorModePassthrough, false, true},
		{"http_sse_duplicate_code", "", "supplier-private-message", biz.UpstreamErrorModePassthrough, false, true},
		{"http_sse_duplicate_error", "", "supplier-private-message", biz.UpstreamErrorModePassthrough, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, posts, middleRequests atomic.Int32
			frames := make(chan []byte, 4)
			reply := func(frame []byte) string {
				frames <- frame
				if calls.Add(1) == 1 {
					return `{"type":"response.completed","response":{"id":"first","model":"synthetic-model","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`
				}
				switch tc.name {
				case "http_sse_duplicate_code":
					return `{"type":"error","status":400,"code":"other","code":"previous_response_not_found","message":"supplier-private-message"}`
				case "http_sse_duplicate_error":
					return `{"type":"error","status":400,"error":{"code":"other"},"error":{"code":"previous_response_not_found","message":"supplier-private-message"}}`
				}
				if strings.HasSuffix(tc.name, "top_code") {
					return `{"type":"error","status_code":400,"code":"previous_response_not_found","message":"supplier-private-message","private_extension":"supplier-private-extension"}`
				}
				if tc.name == "http_sse_nested_503" {
					return `{"type":"error","error":{"status_code":503,"code":"previous_response_not_found","message":"supplier-private-message","private_extension":"supplier-private-extension"}}`
				}
				if strings.HasPrefix(tc.name, "nested_") {
					status := http.StatusBadRequest
					if strings.HasSuffix(tc.name, "_409") {
						status = http.StatusConflict
					}
					return fmt.Sprintf(`{"type":"error","status":%d,"error":{"code":"previous_response_not_found","message":"supplier-private-message",%s}}`, status, tc.field)
				}
				extra := ""
				if tc.field != "" {
					extra = "," + tc.field
				}
				return `{"type":"error","status":400,"error":{"code":"previous_response_not_found","message":"supplier-private-message","private_extension":"supplier-private-extension"}` + extra + `}`
			}
			supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !websocket.IsWebSocketUpgrade(r) {
					posts.Add(1)
					if !tc.httpSSE {
						http.Error(w, "unexpected HTTP fallback", http.StatusBadGateway)
						return
					}
					body, err := httpclient.ReadHTTPRequest(r)
					if err != nil {
						t.Error(err)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: "+reply(body.Body)+"\n\n")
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
					event := reply(frame)
					if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil || calls.Load() > 1 {
						return
					}
				}
			}))
			innerDB, inner, innerProject := newResponsesIntegrationFixture(t, supplier.URL, func(c *ent.ChannelCreate) {
				if tc.httpSSE {
					c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}})
				} else {
					responsesReplayWSChannel(c)
				}
			})
			duplicate := strings.HasPrefix(tc.name, "http_sse_duplicate_")
			responsesReplayBudget(t, innerDB, inner, innerProject, duplicate)
			innerCtx := authz.WithTestBypass(ent.NewContext(t.Context(), innerDB))
			policy := inner.SystemService.RetryPolicyOrDefault(innerCtx)
			if tc.httpSSE {
				policy.Enabled, policy.MaxSingleChannelRetries, policy.MaxChannelRetries = false, 0, 0
			}
			policy.UpstreamErrorPolicy = biz.UpstreamErrorPolicy{Mode: tc.policy, CustomMessage: "safe custom message"}
			require.NoError(t, inner.SystemService.SetRetryPolicy(innerCtx, policy))
			if tc.finalRule {
				rules := `{"mode":"custom","rules":[{"name":"safe continuation error","enabled":true,"stage":"final","conditions":[{"field":"status","match":"exact","value":"400"}],"actions":[{"kind":"error","status":400,"code":"previous_response_not_found","message":"safe final message"}]}]}`
				require.NoError(t, inner.SystemService.SaveReplyRules(innerCtx, 0, []byte(rules)))
			}
			innerLifetime := lifecycle.New()
			defer innerLifetime.Shutdown(nil)
			innerSite := responsesIntegrationGateway(t, innerDB, inner, innerProject, innerLifetime)
			counted := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				middleRequests.Add(1)
				innerSite.Config.Handler.ServeHTTP(w, r)
			}))
			db, outer, project := newResponsesIntegrationFixture(t, counted.URL, responsesReplayWSChannel)
			responsesReplayBudget(t, db, outer, project, false)
			outerLifetime := lifecycle.New()
			defer outerLifetime.Shutdown(nil)
			conn := responsesIntegrationDial(t, responsesIntegrationGateway(t, db, outer, project, outerLifetime))
			first := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","input":"root"}`)
			require.Equal(t, "first", gjson.GetBytes(first, "response.id").Str, string(first))
			event := responsesIntegrationTurn(t, conn, `{"type":"response.create","model":"synthetic-model","previous_response_id":"first","input":"more"}`)
			require.Equal(t, "previous_response_not_found", gjson.GetBytes(event, "error.code").Str, string(event))
			status := http.StatusBadRequest
			if tc.name == "http_sse_nested_503" {
				status = http.StatusServiceUnavailable
			} else if duplicate {
				status = http.StatusBadGateway
			} else if strings.HasSuffix(tc.name, "_409") {
				status = http.StatusConflict
			}
			require.EqualValues(t, status, gjson.GetBytes(event, "status").Int(), string(event))
			require.NotContains(t, string(event), "private-response-evidence")
			if strings.HasPrefix(tc.name, "nested_") {
				require.NotContains(t, string(event), "nested-private-")
				require.False(t, gjson.GetBytes(event, "error.response").Exists(), string(event))
				require.False(t, gjson.GetBytes(event, "error.usage").Exists(), string(event))
			}
			require.Equal(t, tc.message, gjson.GetBytes(event, "error.message").Str, string(event))
			require.True(t, gjson.GetBytes(event, "response").Exists(), "uncertain execution evidence must cross both gateways")
			require.Equal(t, gjson.Null, gjson.GetBytes(event, "response").Type)
			if tc.finalRule || tc.policy != biz.UpstreamErrorModePassthrough {
				require.NotContains(t, string(event), "supplier-private-message")
				require.NotContains(t, string(event), "supplier-private-extension")
			}
			require.EqualValues(t, 2, calls.Load(), "neither gateway may replay the supplier's unsafe rejection")
			require.EqualValues(t, 1, middleRequests.Load(), "the outer gateway must keep its original upstream connection")
			require.Len(t, frames, 2)
			<-frames
			delta := <-frames
			if tc.httpSSE {
				require.EqualValues(t, 2, posts.Load(), "the HTTP supplier must receive only the initial turn and one full continuation")
				require.False(t, gjson.GetBytes(delta, "previous_response_id").Exists())
				for _, text := range []string{"root", "ok", "more"} {
					require.Contains(t, string(delta), text)
				}
			} else {
				require.Zero(t, posts.Load())
				require.Equal(t, "first", gjson.GetBytes(delta, "previous_response_id").Str)
			}
			for _, siteDB := range []*ent.Client{innerDB, db} {
				ctx := authz.WithTestBypass(ent.NewContext(t.Context(), siteDB))
				executions := siteDB.RequestExecution.Query().Order(ent.Asc("id")).AllX(ctx)
				require.Len(t, executions, 2, "each hop must retain only the normal turn and rejected increment")
				require.Equal(t, "failed", string(executions[1].Status))
				require.NotNil(t, executions[1].Failure)
				require.Equal(t, "previous_response_not_found", executions[1].Failure.Code)
				require.True(t, executions[1].Failure.MayHaveExecuted)
				require.Zero(t, siteDB.UsageLog.Query().Where(usagelog.ExecutionIDEQ(executions[1].ID)).CountX(ctx))
				responsesReplayAssertCharge(t, siteDB, executions[1].ID, budgetcharge.StatusUnknown)
				if strings.HasPrefix(tc.name, "nested_") {
					require.Zero(t, executions[1].Failure.WebSocketRejectionStatus)
					require.Nil(t, executions[1].ResponseStatusCode)
					require.NotNil(t, executions[1].Failure.WebSocket)
					require.Equal(t, status, executions[1].Failure.WebSocket.Status)
					require.Equal(t, "execution_evidence", executions[1].Failure.WebSocket.Reason)
					responsesReplayAssertCharge(t, siteDB, executions[0].ID, budgetcharge.StatusSettled)
					responsesReplayAssertLedger(t, siteDB)
				}
			}
		})
	}
}

func TestResponsesHTTPGatewaysNegotiatePerHop(t *testing.T) {
	var posts atomic.Int32
	var wireBytes atomic.Int64
	supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		wireBytes.Store(r.ContentLength)
		_, err := httpclient.ReadHTTPRequest(r)
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Accept-Encoding", "zstd")
		_, _ = io.WriteString(w, `{"id":"r","model":"synthetic-model","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":1,"total_tokens":11}}`)
	}))
	innerDB, inner, project := newResponsesIntegrationFixture(t, supplier.URL)
	inner.ResponseCompletionHandlers.ChatCompletionOrchestrator.RequestService.PayloadService = biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir()})
	innerSite := responsesIntegrationGateway(t, innerDB, inner, project)
	codings := make(chan string, 2)
	observed := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		codings <- r.Header.Get("Content-Encoding")
		innerSite.Config.Handler.ServeHTTP(w, r)
	}))
	t.Run("outer", func(t *testing.T) {
		db, h, p := newResponsesIntegrationFixture(t, observed.URL)
		h.ResponseCompletionHandlers.ChatCompletionOrchestrator.RequestService.PayloadService = biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir()})
		site := responsesIntegrationGateway(t, db, h, p)
		longInput := strings.Repeat("plain input ", 110000)
		for _, input := range []string{"small", longInput} {
			code, b := responsesIntegrationPost(t, site, "/v1/responses", `{"model":"synthetic-model","input":[{"role":"user","content":"`+input+`"}]}`)
			require.Equal(t, 200, code, string(b))
		}
		require.Equal(t, "", <-codings)
		require.Equal(t, "zstd", <-codings)
		require.EqualValues(t, 2, posts.Load())
		require.Less(t, wireBytes.Load(), int64(len(longInput)))
		t.Logf("two HTTP gateways: final wire body %d bytes for %d bytes of input text", wireBytes.Load(), len(longInput))
		inner.ResponseCompletionHandlers.ChatCompletionOrchestrator.RequestService.PayloadService = biz.NewRequestPayloadService(biz.RequestPayloadConfig{Directory: t.TempDir(), DisableZstdAdvertisement: true})
		res, err := innerSite.Client().Post(innerSite.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"synthetic-model","input":[{"role":"user","content":"last"}]}`))
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, 200, res.StatusCode)
		require.Empty(t, res.Header.Get("Accept-Encoding"), "the supplier's own declaration must never leak across the disabled gateway")
	})
}

func TestHTTPClientsRewriteHistoryAcrossTwoGateways(t *testing.T) {
	const answer = `{"type":"message","id":"reply","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}`
	inputs := make(chan string, 3)
	var calls, upgrades atomic.Int32
	supplier := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		req, err := httpclient.ReadHTTPRequest(r)
		require.NoError(t, err)
		inputs <- gjson.GetBytes(req.Body, "input").Raw
		require.False(t, gjson.GetBytes(req.Body, "previous_response_id").Exists())
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"response.output_item.added","output_index":0,"item":{"id":"reply","type":"message","role":"assistant","status":"in_progress","content":[]}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"response.content_part.added","item_id":"reply","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"response.output_text.delta","item_id":"reply","output_index":0,"content_index":0,"delta":"ok"}`+"\n\n")
		fmt.Fprintf(w, `data: {"type":"response.output_item.done","output_index":0,"item":%s}`+"\n\n", answer)
		fmt.Fprintf(w, `data: {"type":"response.completed","response":{"id":"turn-%d","model":"synthetic-model","object":"response","status":"completed","output":[%s]}}`+"\n\n", calls.Add(1), answer)
	}))
	innerDB, innerHandlers, innerProject := newResponsesIntegrationFixture(t, supplier.URL)
	shutdown := lifecycle.New()
	inner := responsesIntegrationGateway(t, innerDB, innerHandlers, innerProject, shutdown)
	counted := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.True(t, websocket.IsWebSocketUpgrade(r))
		upgrades.Add(1)
		inner.Config.Handler.ServeHTTP(w, r)
	}))
	defer shutdown.Shutdown(nil)

	t.Run("outer", func(t *testing.T) {
		db, h, project := newResponsesIntegrationFixture(t, counted.URL, func(c *ent.ChannelCreate) {
			c.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: "openai/responses"}, {APIFormat: "openai/responses-ws"}})
			c.SetSettings(&objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportWSOnly})
		})
		router := responsesFixtureRouter(db, project)
		rs := h.ResponseCompletionHandlers.ChatCompletionOrchestrator.RequestService
		router.Use(middleware.WithInferenceBody(rs.PayloadService), middleware.WithTrace(tracing.Config{CodexTraceEnabled: true}, biz.NewTraceService(biz.TraceServiceParams{Ent: db, RequestService: rs})))
		router.POST("/v1/responses", h.CreateResponse)
		site := responsesIntegrationServer(t, router)
		ctx := authz.WithTestBypass(ent.NewContext(t.Context(), innerDB))
		var previousItem, previousAnswer string
		for i, input := range []string{"old-question", "fresh-question", "follow-up"} {
			item := `{"type":"message","role":"user","content":[{"type":"input_text","text":"` + input + `"}]}`
			itemsJSON := item
			if i == 2 {
				itemsJSON = previousItem + "," + previousAnswer + "," + item
			}
			body := `{"model":"synthetic-model","input":[` + itemsJSON + `]}`
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, site.URL+"/v1/responses", strings.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Session_id", "rewrite-session")
			req.Header.Set("Content-Type", "application/json")
			res, err := site.Client().Do(req)
			require.NoError(t, err)
			data, err := io.ReadAll(res.Body)
			require.NoError(t, res.Body.Close())
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, res.StatusCode, string(data))
			require.Equal(t, fmt.Sprintf("turn-%d", i+1), gjson.GetBytes(data, "id").String(), string(data))
			items := gjson.Parse(<-inputs).Array()
			if i < 2 {
				require.Len(t, items, 1)
			} else {
				require.Len(t, items, 3)
				require.Equal(t, "fresh-question", items[0].Get("content.0.text").String())
				require.Equal(t, "reply", items[1].Get("id").String())
				last := innerDB.Request.Query().Order(ent.Desc(request.FieldID)).FirstX(ctx)
				received, err := innerHandlers.ResponseCompletionHandlers.ChatCompletionOrchestrator.RequestService.LoadRequestBody(ctx, last)
				require.NoError(t, err)
				require.Equal(t, "turn-2", gjson.GetBytes(received, "previous_response_id").String(), "inner gateway must receive a delta")
				require.Len(t, gjson.GetBytes(received, "input").Array(), 1)
				outerCtx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
				outer := db.RequestExecution.Query().Order(ent.Desc("id")).FirstX(outerCtx).Selection.Transfer
				inner := innerDB.RequestExecution.Query().Order(ent.Desc("id")).FirstX(ctx).Selection.Transfer
				require.NotNil(t, outer)
				require.NotNil(t, inner)
				require.Equal(t, "full", outer.ClientMode)
				require.Equal(t, new(len(body)), outer.ClientBytes)
				require.Equal(t, "delta", outer.UpstreamMode)
				require.Equal(t, "native", outer.History)
				require.Nil(t, outer.RestoredBytes)
				require.NotNil(t, outer.UpstreamBytes)
				require.Equal(t, inner.ClientBytes, outer.UpstreamBytes)
				require.Equal(t, "restored", inner.History)
			}
			require.Equal(t, input, items[len(items)-1].Get("content.0.text").String())
			previousItem, previousAnswer = item, gjson.GetBytes(data, "output.0").Raw
			require.NotEmpty(t, previousAnswer, string(data))
		}
		require.EqualValues(t, 1, upgrades.Load())
		require.EqualValues(t, 3, calls.Load())
	})
}
