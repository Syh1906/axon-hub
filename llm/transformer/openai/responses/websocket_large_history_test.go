package responses

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func makeSyntheticPNGDataURL(t *testing.T, targetBytes int) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 4), G: uint8(y * 4), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	require.NoError(t, enc.Encode(&buf, img))
	// Keep raw bytes a genuine decodable PNG; if targetBytes is larger, encode a wider PNG.
	if buf.Len() < targetBytes {
		side := 256
		for side*side*4 < targetBytes {
			side += 256
		}
		big := image.NewNRGBA(image.Rect(0, 0, side, side))
		for y := 0; y < side; y += 8 {
			for x := 0; x < side; x += 8 {
				big.SetNRGBA(x, y, color.NRGBA{R: uint8(x ^ y), G: uint8(x), B: uint8(y), A: 255})
			}
		}
		buf.Reset()
		require.NoError(t, enc.Encode(&buf, big))
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

type wsCaptureTurn struct {
	frameBytes int
	previousID string
	inputCount int
	raw        []byte
}

type wsTestHarness struct {
	server     *httptest.Server
	handshakes atomic.Int32
	mu         sync.Mutex
	turns      []wsCaptureTurn
	turnIndex  int
}

func (h *wsTestHarness) turn(idx int) wsCaptureTurn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.turns[idx]
}

func startLargeHistoryWSServer(t *testing.T, independent bool, outputs [][]json.RawMessage, emitDeltaEvents bool) *wsTestHarness {
	t.Helper()
	h := &wsTestHarness{}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.handshakes.Add(1)
		respHeaders := http.Header{}
		if independent {
			respHeaders.Set(IndependentRequestsHeader, "1")
		}
		conn, err := upgrader.Upgrade(w, r, respHeaders)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			h.mu.Lock()
			idx := h.turnIndex
			h.turnIndex++
			h.turns = append(h.turns, wsCaptureTurn{
				frameBytes: len(msg),
				previousID: gjson.GetBytes(msg, "previous_response_id").String(),
				inputCount: len(gjson.GetBytes(msg, "input").Array()),
				raw:        bytes.Clone(msg),
			})
			h.mu.Unlock()

			var out []json.RawMessage
			if idx < len(outputs) {
				out = outputs[idx]
			}
			if out == nil {
				out = []json.RawMessage{}
			}
			if emitDeltaEvents {
				for outIdx, item := range out {
					added, _ := json.Marshal(map[string]any{
						"type":         "response.output_item.added",
						"output_index": outIdx,
						"item":         item,
					})
					if err := conn.WriteMessage(websocket.TextMessage, added); err != nil {
						return
					}
					done, _ := json.Marshal(map[string]any{
						"type":         "response.output_item.done",
						"output_index": outIdx,
						"item":         item,
					})
					if err := conn.WriteMessage(websocket.TextMessage, done); err != nil {
						return
					}
				}
			}
			respID := "resp_turn_" + string(rune('1'+idx))
			completed, _ := json.Marshal(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id":     respID,
					"status": "completed",
					"output": out,
				},
			})
			if err := conn.WriteMessage(websocket.TextMessage, completed); err != nil {
				return
			}
		}
	}))
	t.Cleanup(h.server.Close)
	return h
}

func runWSTurn(t *testing.T, ctx context.Context, exec *WebSocketExecutor, url string, headers http.Header, body []byte, policy *httpclient.ResponsesWebSocketPolicy) *httpclient.WebSocketTimings {
	t.Helper()
	trace := new(httpclient.TransportTrace)
	req := &httpclient.Request{
		Method:             http.MethodPost,
		URL:                url,
		Headers:            headers,
		Body:               body,
		TransportTrace:     trace,
		ResponsesWebSocket: policy,
	}
	stream, err := exec.DoStream(ctx, req)
	require.NoError(t, err)
	for stream.Next() {
	}
	require.NoError(t, stream.Err())
	require.NoError(t, stream.Close())
	return trace.Snapshot().WebSocket
}

func TestWebSocketPoolHeaderMatrixAndPortBlocking(t *testing.T) {
	ctx := shared.WithResponsesAPI(shared.WithSessionScope(t.Context(), "scope-a"))
	bigText := strings.Repeat("a", 256<<10)
	turn1Body := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + bigText + `"}]}]}`)
	turn2Body := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + bigText + `"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]}`)

	t.Run("MergeHTTPHeaders blocks changing X-Real-Port and reuses socket", func(t *testing.T) {
		srv := startLargeHistoryWSServer(t, false, nil, true)
		exec := NewWebSocketExecutor(nil)
		defer exec.Close()

		h1 := httpclient.MergeHTTPHeaders(http.Header{"Session_id": {"sess-1"}}, http.Header{"X-Real-Port": {"40001"}, "X-Custom": {"v1"}})
		h2 := httpclient.MergeHTTPHeaders(http.Header{"Session_id": {"sess-1"}}, http.Header{"x-real-port": {"40002"}, "X-Custom": {"v1"}})
		runWSTurn(t, ctx, exec, srv.server.URL, h1, turn1Body, nil)
		ws2 := runWSTurn(t, ctx, exec, srv.server.URL, h2, turn2Body, nil)

		require.Equal(t, int32(1), srv.handshakes.Load())
		require.Equal(t, "reused", ws2.Connection)
		require.Equal(t, "delta", ws2.Payload)
		require.Equal(t, "resp_turn_1", srv.turn(1).previousID)
		require.Equal(t, 1, srv.turn(1).inputCount)
	})

	t.Run("direct changing X-Real-Port and X-Codex-Window-Id report classified header_diff", func(t *testing.T) {
		srv := startLargeHistoryWSServer(t, false, nil, true)
		exec := NewWebSocketExecutor(nil)
		defer exec.Close()

		// Simulate explicit override or direct header carrying X-Real-Port.
		runWSTurn(t, ctx, exec, srv.server.URL, http.Header{"Session_id": {"sess-2"}, "X-Real-Port": {"50001"}}, turn1Body, nil)
		wsPort := runWSTurn(t, ctx, exec, srv.server.URL, http.Header{"Session_id": {"sess-2"}, "X-Real-Port": {"50002"}}, turn2Body, nil)
		require.Equal(t, "header_diff", wsPort.PoolMiss)
		require.Equal(t, "port_only", wsPort.HeaderDiff)

		// Window ID change gets classified as window_id.
		wsWin := runWSTurn(t, ctx, exec, srv.server.URL, http.Header{"Session_id": {"sess-2"}, "X-Real-Port": {"50002"}, "X-Codex-Window-Id": {"win-2"}}, turn2Body, nil)
		require.Equal(t, "header_diff", wsWin.PoolMiss)
		require.Equal(t, "window_id", wsWin.HeaderDiff)

		// Custom routing header change gets classified as other.
		wsOther := runWSTurn(t, ctx, exec, srv.server.URL, http.Header{"Session_id": {"sess-2"}, "X-Real-Port": {"50002"}, "X-Codex-Window-Id": {"win-2"}, "X-Route": {"canary"}}, turn2Body, nil)
		require.Equal(t, "header_diff", wsOther.PoolMiss)
		require.Equal(t, "other", wsOther.HeaderDiff)

		stats := exec.PoolStats()
		require.EqualValues(t, 1, stats.HeaderDiffPortOnly)
		require.EqualValues(t, 1, stats.HeaderDiffWindowID)
		require.EqualValues(t, 1, stats.HeaderDiffOther)
	})

	t.Run("cross-scope isolation never reuses another scope socket", func(t *testing.T) {
		srv := startLargeHistoryWSServer(t, false, nil, true)
		exec := NewWebSocketExecutor(nil)
		defer exec.Close()

		ctxB := shared.WithResponsesAPI(shared.WithSessionScope(t.Context(), "scope-b"))
		runWSTurn(t, ctx, exec, srv.server.URL, http.Header{"Session_id": {"shared-sess"}}, turn1Body, nil)
		wsB := runWSTurn(t, ctxB, exec, srv.server.URL, http.Header{"Session_id": {"shared-sess"}}, turn2Body, nil)
		require.Equal(t, int32(2), srv.handshakes.Load())
		require.Equal(t, "new", wsB.Connection)
		require.Equal(t, "full", wsB.Payload)
	})
}

func TestWebSocketHybridLargeHistoryContinuationAndEdgeCases(t *testing.T) {
	ctx := shared.WithResponsesAPI(shared.WithSessionScope(t.Context(), "scope-large"))
	// Use a valid decodable PNG (>256 KiB) with a test executor maxRetainedInput of 128 KiB
	// to exercise the exact >16 MiB hybrid retention boundary cleanly and fast.
	pngDataURL := makeSyntheticPNGDataURL(t, 192<<10)
	imgItem := `{"type":"message","role":"user","content":[{"type":"input_text","text":"describe"},{"type":"input_image","image_url":"` + pngDataURL + `"}]}`

	// Turn 1 upstream output includes status:"completed" on message, function_call, and reasoning.
	// NormalizeHistoryItem strips "status" and re-encodes keys in alphabetical order.
	turn1Output := []json.RawMessage{
		json.RawMessage(`{"id":"rs_1","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"thinking"}]}`),
		json.RawMessage(`{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"png\"}"}`),
		json.RawMessage(`{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"found"}]}`),
	}
	// Turn 2 client echoes Turn 1 output WITHOUT "status", in NON-ALPHABETICAL key order with spaces.
	turn1OutputClientEcho := strings.Join([]string{
		`{ "type": "reasoning", "summary": [ { "type": "summary_text", "text": "thinking" } ], "id": "rs_1" }`,
		`{ "type": "function_call", "name": "lookup", "call_id": "call_1", "arguments": "{\"q\":\"png\"}", "id": "fc_1" }`,
		`{ "type": "message", "role": "assistant", "content": [ { "type": "output_text", "text": "found" } ], "id": "msg_1" }`,
	}, ",")
	turn2Output := []json.RawMessage{
		json.RawMessage(`{"id":"msg_2","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done"}]}`),
	}
	turn2OutputClientEcho := `{ "type": "message", "role": "assistant", "content": [ { "type": "output_text", "text": "done" } ], "id": "msg_2" }`

	body1 := []byte(`{"model":"gpt-6.3-astra","input":[` + imgItem + `]}`)
	body2 := []byte(`{"model":"gpt-6.3-astra","input":[` + imgItem + `,` + turn1OutputClientEcho + `,{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`)
	body3 := []byte(`{"model":"gpt-6.3-astra","input":[` + imgItem + `,` + turn1OutputClientEcho + `,{"type":"function_call_output","call_id":"call_1","output":"ok"},` + turn2OutputClientEcho + `,{"type":"message","role":"user","content":[{"type":"input_text","text":"turn3"}]}]}`)

	t.Run("enforce mode hits prefix across non-alphabetical output echo and 3 turns", func(t *testing.T) {
		srv := startLargeHistoryWSServer(t, false, [][]json.RawMessage{turn1Output, turn2Output, nil}, true)
		exec := NewWebSocketExecutor(nil)
		exec.maxRetainedInput = 128 << 10
		defer exec.Close()

		headers := http.Header{"Session_id": {"sess-hybrid-1"}}
		policy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryEnforce}

		ws1 := runWSTurn(t, ctx, exec, srv.server.URL, headers, body1, policy)
		require.Equal(t, "new", ws1.Connection)
		require.Equal(t, "full", ws1.Payload)

		ws2 := runWSTurn(t, ctx, exec, srv.server.URL, headers, body2, policy)
		require.Equal(t, int32(1), srv.handshakes.Load())
		require.Equal(t, "reused", ws2.Connection)
		require.Equal(t, "delta", ws2.Payload)
		require.Equal(t, "hybrid", ws2.PrefixMode)
		require.Equal(t, "matched", ws2.PrefixOutcome)
		require.Equal(t, "resp_turn_1", srv.turn(1).previousID)
		require.Equal(t, 1, srv.turn(1).inputCount)

		// Turn 3 verifies incremental evidence extension without losing prefix continuity.
		ws3 := runWSTurn(t, ctx, exec, srv.server.URL, headers, body3, policy)
		require.Equal(t, int32(1), srv.handshakes.Load())
		require.Equal(t, "reused", ws3.Connection)
		require.Equal(t, "delta", ws3.Payload)
		require.Equal(t, "resp_turn_2", srv.turn(2).previousID)
		require.Equal(t, 1, srv.turn(2).inputCount)
	})

	t.Run("shadow mode measures savings without changing wire payload", func(t *testing.T) {
		srv := startLargeHistoryWSServer(t, false, [][]json.RawMessage{turn1Output, nil}, true)
		exec := NewWebSocketExecutor(nil)
		exec.maxRetainedInput = 128 << 10
		defer exec.Close()

		headers := http.Header{"Session_id": {"sess-shadow"}}
		policy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryShadow}

		runWSTurn(t, ctx, exec, srv.server.URL, headers, body1, policy)
		ws2 := runWSTurn(t, ctx, exec, srv.server.URL, headers, body2, policy)
		require.Equal(t, int32(2), srv.handshakes.Load())
		require.Equal(t, "full", ws2.Payload)
		require.Equal(t, "hybrid_shadow", ws2.PrefixMode)
		require.Equal(t, "shadow_matched", ws2.PrefixOutcome)
		require.Equal(t, "shadow_matched", ws2.Reason)
		require.NotEqual(t, "evicted", ws2.PoolMiss)
		require.Greater(t, ws2.ShadowSavedBytes, 128<<10)
		require.Empty(t, srv.turn(1).previousID)
		require.Equal(t, 5, srv.turn(1).inputCount)
	})

	t.Run("mismatch classifies image_item, prev_output, and shrunk accurately", func(t *testing.T) {
		srv := startLargeHistoryWSServer(t, false, [][]json.RawMessage{turn1Output, turn1Output, turn1Output, nil, turn1Output, nil, nil, nil}, true)
		exec := NewWebSocketExecutor(nil)
		exec.maxRetainedInput = 128 << 10
		defer exec.Close()

		policy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryEnforce}

		// Case 1: Image byte changed.
		h1 := http.Header{"Session_id": {"sess-mis-img"}}
		runWSTurn(t, ctx, exec, srv.server.URL, h1, body1, policy)
		mutatedImg := strings.Replace(imgItem, `"describe"`, `"describe!"`, 1)
		wsImg := runWSTurn(t, ctx, exec, srv.server.URL, h1, []byte(`{"model":"gpt-6.3-astra","input":[`+mutatedImg+`,`+turn1OutputClientEcho+`,{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]}`), policy)
		require.Equal(t, "mismatch", wsImg.PrefixOutcome)
		require.Equal(t, "image_item", wsImg.MismatchAt)
		require.Equal(t, "digest_only", wsImg.MismatchDetail)
		require.NotNil(t, wsImg.MismatchIndex)
		require.Equal(t, 0, *wsImg.MismatchIndex)

		// Case 2: Previous output modified.
		h2 := http.Header{"Session_id": {"sess-mis-out"}}
		runWSTurn(t, ctx, exec, srv.server.URL, h2, body1, policy)
		mutatedEcho := strings.Replace(turn1OutputClientEcho, `"found"`, `"altered"`, 1)
		wsOut := runWSTurn(t, ctx, exec, srv.server.URL, h2, []byte(`{"model":"gpt-6.3-astra","input":[`+imgItem+`,`+mutatedEcho+`,{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]}`), policy)
		require.Equal(t, "mismatch", wsOut.PrefixOutcome)
		require.Equal(t, "prev_output", wsOut.MismatchAt)
		require.Equal(t, "content", wsOut.MismatchDetail)

		// Case 3: History shrunk (previous turn had 1 input + 3 outputs = 4 items; next turn sends 1 item).
		h3 := http.Header{"Session_id": {"sess-mis-shrunk"}}
		runWSTurn(t, ctx, exec, srv.server.URL, h3, body1, policy)
		wsShrunk := runWSTurn(t, ctx, exec, srv.server.URL, h3, body1, policy)
		require.Equal(t, "mismatch", wsShrunk.PrefixOutcome)
		require.Equal(t, "shrunk", wsShrunk.MismatchAt)

		// Case 4: Exact same history with no new suffix classifies as no_new_input.
		h4 := http.Header{"Session_id": {"sess-mis-nonew"}}
		runWSTurn(t, ctx, exec, srv.server.URL, h4, body1, policy)
		wsNoNew := runWSTurn(t, ctx, exec, srv.server.URL, h4, body1, policy)
		require.Equal(t, "mismatch", wsNoNew.PrefixOutcome)
		require.Equal(t, "no_new_input", wsNoNew.MismatchAt)
	})

	t.Run("sparse terminal without HistoryOutput coverage does not authorize large-history delta", func(t *testing.T) {
		// Emit a text delta that conflicts with the completed output so HistoryOutput.Covers rejects it.
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		var handshakes atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handshakes.Add(1)
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				_, _, err := conn.ReadMessage()
				if err != nil {
					return
				}
				// Emit a text delta "hello" that does NOT match the completed output "tampered".
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"hello"}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_sparse","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"tampered"}]}]}}`))
			}
		}))
		defer srv.Close()

		exec := NewWebSocketExecutor(nil)
		exec.maxRetainedInput = 128 << 10
		defer exec.Close()

		headers := http.Header{"Session_id": {"sess-sparse"}}
		policy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryEnforce}
		runWSTurn(t, ctx, exec, srv.URL, headers, body1, policy)
		ws2 := runWSTurn(t, ctx, exec, srv.URL, headers, body2, policy)
		require.Equal(t, int32(2), handshakes.Load())
		require.Equal(t, "full", ws2.Payload)
		require.Equal(t, "history_unavailable", ws2.PrefixOutcome)
	})

	t.Run("write-time image optimization does not break prefix match or re-compress history on delta", func(t *testing.T) {
		srv := startLargeHistoryWSServer(t, false, [][]json.RawMessage{turn1Output, nil}, true)
		exec := NewWebSocketExecutor(nil)
		exec.maxRetainedInput = 128 << 10
		defer exec.Close()

		headers := http.Header{"Session_id": {"sess-img-opt"}}
		var optInputSizes []int
		policy := &httpclient.ResponsesWebSocketPolicy{
			LargeHistoryMode: httpclient.ResponsesWSLargeHistoryEnforce,
			OptimizeBeforeWrite: func(_ context.Context, frame []byte) []byte {
				optInputSizes = append(optInputSizes, len(frame))
				// Simulate Turn 1 PNG compression changing wire bytes (e.g. shortening base64).
				return bytes.Replace(frame, []byte("describe"), []byte("desc"), 1)
			},
		}

		runWSTurn(t, ctx, exec, srv.server.URL, headers, body1, policy)
		ws2 := runWSTurn(t, ctx, exec, srv.server.URL, headers, body2, policy)
		require.Equal(t, int32(1), srv.handshakes.Load())
		require.Equal(t, "delta", ws2.Payload)
		require.Len(t, optInputSizes, 2)
		require.Greater(t, optInputSizes[0], 128<<10)
		// Turn 2 delta frame passed to OptimizeBeforeWrite is tiny, never the 192+ KiB history!
		require.Less(t, optInputSizes[1], 4096)
	})

	t.Run("forced recovery sends full and populates evidence for next delta turn", func(t *testing.T) {
		srv := startLargeHistoryWSServer(t, false, [][]json.RawMessage{turn1Output, turn2Output, nil}, true)
		exec := NewWebSocketExecutor(nil)
		exec.maxRetainedInput = 128 << 10
		defer exec.Close()

		headers := http.Header{"Session_id": {"sess-recovery"}}
		// Turn 1: recovery full turn with SkipPrefixMatch=true.
		recoveryPolicy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryEnforce, SkipPrefixMatch: true}
		wsRec := runWSTurn(t, ctx, exec, srv.server.URL, headers, body1, recoveryPolicy)
		require.Equal(t, "full", wsRec.Payload)

		// Turn 2: normal turn immediately resumes delta on the recovered socket!
		normalPolicy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryEnforce}
		wsNext := runWSTurn(t, ctx, exec, srv.server.URL, headers, body2, normalPolicy)
		require.Equal(t, int32(1), srv.handshakes.Load())
		require.Equal(t, "reused", wsNext.Connection)
		require.Equal(t, "delta", wsNext.Payload)
		require.Equal(t, "resp_turn_1", srv.turn(1).previousID)
	})

	t.Run("native WS ingress never invokes HTTP hybrid prefix inference", func(t *testing.T) {
		srv := startLargeHistoryWSServer(t, true, [][]json.RawMessage{turn1Output, nil}, true)
		exec := NewWebSocketExecutor(nil)
		exec.maxRetainedInput = 128 << 10
		defer exec.Close()

		nativeCtx := shared.WithResponsesWebSocket(ctx)
		headers := http.Header{"Session_id": {"sess-native"}}
		policy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryEnforce}
		runWSTurn(t, nativeCtx, exec, srv.server.URL, headers, body1, policy)
		ws2 := runWSTurn(t, nativeCtx, exec, srv.server.URL, headers, body2, policy)
		require.Equal(t, "full", ws2.Payload)
		require.Empty(t, ws2.PrefixMode)
		require.Empty(t, srv.turn(1).previousID)
	})

	t.Run("duplicate JSON keys refuse hybrid and raw prefix matches, shadow budget stays isolated, and reconnect never inflates Reused", func(t *testing.T) {
		dupBody1 := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"message","role":"user","content":"a","content":"b"},` + imgItem + `]}`)
		dupBody2 := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"message","role":"user","content":"b"},` + imgItem + `,` + turn1OutputClientEcho + `,{"type":"message","role":"user","content":"next"}]}`)
		srv := startLargeHistoryWSServer(t, false, [][]json.RawMessage{turn1Output, nil, turn1Output, nil, turn1Output, nil}, true)
		exec := NewWebSocketExecutor(nil)
		exec.maxRetainedInput = 128 << 10
		defer exec.Close()

		headers := http.Header{"Session_id": {"sess-dup-keys"}}
		policy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryEnforce}
		runWSTurn(t, ctx, exec, srv.server.URL, headers, dupBody1, policy)
		ws2 := runWSTurn(t, ctx, exec, srv.server.URL, headers, dupBody2, policy)
		require.Equal(t, "full", ws2.Payload)
		require.Empty(t, srv.turn(1).previousID)

		// Small-to-large raw prefix transition must also reject duplicate keys instead of matching via map folding.
		smallDup1 := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"message","role":"user","content":"a","content":"b"}]}`)
		smallToLarge2 := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"message","role":"user","content":"b"},` + turn1OutputClientEcho + `,` + imgItem + `]}`)
		hRawDup := http.Header{"Session_id": {"sess-raw-dup"}}
		runWSTurn(t, ctx, exec, srv.server.URL, hRawDup, smallDup1, policy)
		wsRaw2 := runWSTurn(t, ctx, exec, srv.server.URL, hRawDup, smallToLarge2, policy)
		require.Equal(t, "full", wsRaw2.Payload)
		require.Equal(t, "new", wsRaw2.Connection)
		require.Empty(t, srv.turn(3).previousID)
		// Internal reconnect on mismatch must NOT inflate PoolStats().Reused.
		require.Zero(t, exec.PoolStats().Reused)

		// Off mode >maxRetainedInput reports explicit history_exceeded_limit on Turn 2 instead of generic history_unavailable.
		hOff := http.Header{"Session_id": {"sess-off-limit"}}
		offPolicy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryOff}
		runWSTurn(t, ctx, exec, srv.server.URL, hOff, body1, offPolicy)
		wsOff2 := runWSTurn(t, ctx, exec, srv.server.URL, hOff, body2, offPolicy)
		require.Equal(t, "full", wsOff2.Payload)
		require.Equal(t, "history_exceeded_limit", wsOff2.Reason)

		// Shadow evidence uses isolated shadowBudget and must not consume production retainedBudget.
		exec.retainedBudget = shared.NewResponsesBudget(1024)
		shadowHeaders := http.Header{"Session_id": {"sess-shadow-iso"}}
		shadowPolicy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryShadow}
		runWSTurn(t, ctx, exec, srv.server.URL, shadowHeaders, body1, shadowPolicy)
		// Production retainedBudget must remain 100% free (can still claim its full 1024 B).
		require.True(t, exec.retainedBudget.Replace(0, 1024))
		exec.retainedBudget.Replace(1024, 0)
	})
}

func makeVerifiedDecodablePNGDataURL(t *testing.T, side int, seed byte) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, side, side))
	for y := range side {
		row := img.Pix[y*img.Stride : y*img.Stride+side*4]
		for x := range side {
			off := x * 4
			row[off] = uint8((x + int(seed)*17) & 0xff)
			row[off+1] = uint8((y + int(seed)*31) & 0xff)
			row[off+2] = uint8((x ^ y ^ int(seed)) & 0xff)
			row[off+3] = 255
		}
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	require.NoError(t, enc.Encode(&buf, img))
	cfg, err := png.DecodeConfig(bytes.NewReader(buf.Bytes()))
	require.NoError(t, err)
	require.Equal(t, side, cfg.Width)
	require.Equal(t, side, cfg.Height)
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestWebSocketReal16MiBBoundaryAnd25MBDecodableImages(t *testing.T) {
	ctx := shared.WithResponsesAPI(shared.WithSessionScope(t.Context(), "scope-real-25mb"))

	// Build 5 distinct, genuine decodable PNGs (~5.29 MB base64 each, total > 26 MB > 25,000,000 B).
	// Note: opaque NRGBA encodes as 3-byte RGB in Go's png.Encoder, so 1150x1150*3*4/3 ≈ 5.29 MB.
	// Use the default WebSocketExecutor limits (16 MiB maxRetainedInput, 64 MiB retainedBudget).
	pngURLs := make([]string, 5)
	for i := range pngURLs {
		pngURLs[i] = makeVerifiedDecodablePNGDataURL(t, 1150, byte(i+1))
	}
	makeImageItem := func(idx int) string {
		return `{"type":"message","role":"user","content":[{"type":"input_text","text":"img-` + string(rune('1'+idx)) + `"},{"type":"input_image","image_url":"` + pngURLs[idx] + `"}]}`
	}

	turn1Output := []json.RawMessage{
		json.RawMessage(`{"id":"rs_big_1","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"inspecting 25MB images"}]}`),
		json.RawMessage(`{"id":"fc_big_1","type":"function_call","status":"completed","call_id":"call_big_1","name":"inspect","arguments":"{\"count\":5}"}`),
		json.RawMessage(`{"id":"msg_big_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"analyzed"}]}`),
	}
	turn1EchoNonAlpha := strings.Join([]string{
		`{ "type": "reasoning", "summary": [ { "type": "summary_text", "text": "inspecting 25MB images" } ], "id": "rs_big_1" }`,
		`{ "type": "function_call", "name": "inspect", "call_id": "call_big_1", "arguments": "{\"count\":5}", "id": "fc_big_1" }`,
		`{ "type": "message", "role": "assistant", "content": [ { "type": "output_text", "text": "analyzed" } ], "id": "msg_big_1" }`,
	}, ",")
	turn2Output := []json.RawMessage{
		json.RawMessage(`{"id":"msg_big_2","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"turn2 ok"}]}`),
	}
	turn2EchoNonAlpha := `{ "type": "message", "role": "assistant", "content": [ { "type": "output_text", "text": "turn2 ok" } ], "id": "msg_big_2" }`

	t.Run("real 16 MiB boundary transition from below 16 MiB raw to above 16 MiB hybrid", func(t *testing.T) {
		// 3 PNGs (~15.87 MB = ~15.1 MiB < 16 MiB real default limit).
		item15MiB := makeImageItem(0) + `,` + makeImageItem(1) + `,` + makeImageItem(2)
		bodyBelow := []byte(`{"model":"gpt-6.3-astra","input":[` + item15MiB + `]}`)
		require.Less(t, len(bodyBelow), defaultWebSocketMaxRetainedIn)
		require.Greater(t, len(bodyBelow), 14<<20)

		// Turn 2 appends a ~1.96 MB decodable PNG => crosses 16 MiB real default limit (~17.8 MB).
		crossPNG := makeVerifiedDecodablePNGDataURL(t, 700, 10)
		crossItem := `{"type":"message","role":"user","content":[{"type":"input_image","image_url":"` + crossPNG + `"}]}`
		bodyAbove := []byte(`{"model":"gpt-6.3-astra","input":[` + item15MiB + `,` + turn1EchoNonAlpha + `,` + crossItem + `]}`)
		require.Greater(t, len(bodyAbove), defaultWebSocketMaxRetainedIn)

		bodyTurn3 := []byte(`{"model":"gpt-6.3-astra","input":[` + item15MiB + `,` + turn1EchoNonAlpha + `,` + crossItem + `,` + turn2EchoNonAlpha + `,{"type":"message","role":"user","content":[{"type":"input_text","text":"follow-up"}]}]}`)

		srv := startLargeHistoryWSServer(t, false, [][]json.RawMessage{turn1Output, turn2Output, nil}, true)
		exec := NewWebSocketExecutor(nil) // default 16 MiB maxRetainedInput, 64 MiB budget
		defer exec.Close()
		require.Equal(t, 16<<20, exec.maxRetainedInput)

		headers := http.Header{"Session_id": {"sess-16m-boundary"}}
		policy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryEnforce}

		ws1 := runWSTurn(t, ctx, exec, srv.server.URL, headers, bodyBelow, policy)
		require.Equal(t, "full", ws1.Payload)

		// Turn 2 matches Turn 1's raw <16 MiB history and sends ONLY the new ~2.0 MiB PNG as delta,
		// then transitions the retained state to hybrid evidence because total > 16 MiB.
		ws2 := runWSTurn(t, ctx, exec, srv.server.URL, headers, bodyAbove, policy)
		require.Equal(t, int32(1), srv.handshakes.Load())
		require.Equal(t, "reused", ws2.Connection)
		require.Equal(t, "delta", ws2.Payload)
		require.Equal(t, "raw", ws2.PrefixMode)
		require.Equal(t, "resp_turn_1", srv.turn(1).previousID)
		require.Less(t, srv.turn(1).frameBytes, 3<<20)

		// Turn 3 (>16 MiB) matches the hybrid evidence produced at Turn 2 completion.
		ws3 := runWSTurn(t, ctx, exec, srv.server.URL, headers, bodyTurn3, policy)
		require.Equal(t, int32(1), srv.handshakes.Load())
		require.Equal(t, "reused", ws3.Connection)
		require.Equal(t, "delta", ws3.Payload)
		require.Equal(t, "hybrid", ws3.PrefixMode)
		require.Equal(t, "matched", ws3.PrefixOutcome)
		require.Equal(t, "resp_turn_2", srv.turn(2).previousID)
		require.Less(t, srv.turn(2).frameBytes, 2048)
	})

	t.Run("real 25 MB decodable PNG history across 3 turns and 3 sessions within default 64 MiB budget", func(t *testing.T) {
		allFive := makeImageItem(0) + `,` + makeImageItem(1) + `,` + makeImageItem(2) + `,` + makeImageItem(3) + `,` + makeImageItem(4)
		body1 := []byte(`{"model":"gpt-6.3-astra","input":[` + allFive + `]}`)
		require.Greater(t, len(body1), 25_000_000)

		body2 := []byte(`{"model":"gpt-6.3-astra","input":[` + allFive + `,` + turn1EchoNonAlpha + `,{"type":"function_call_output","call_id":"call_big_1","output":"ok"}]}`)
		body3 := []byte(`{"model":"gpt-6.3-astra","input":[` + allFive + `,` + turn1EchoNonAlpha + `,{"type":"function_call_output","call_id":"call_big_1","output":"ok"},` + turn2EchoNonAlpha + `,{"type":"message","role":"user","content":[{"type":"input_text","text":"final"}]}]}`)

		outputs := [][]json.RawMessage{
			turn1Output, turn2Output, nil, // session 1 (3 turns)
			turn1Output, nil, // session 2 (2 turns)
			turn1Output, nil, // session 3 (2 turns)
		}
		srv := startLargeHistoryWSServer(t, false, outputs, true)
		exec := NewWebSocketExecutor(nil) // default 16 MiB maxRetainedInput, 64 MiB retainedBudget
		defer exec.Close()
		require.Equal(t, 16<<20, exec.maxRetainedInput)

		policy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryEnforce}

		// Session 1: 3 turns with real >25 MB PNGs.
		h1 := http.Header{"Session_id": {"sess-25mb-1"}}
		ws1 := runWSTurn(t, ctx, exec, srv.server.URL, h1, body1, policy)
		require.Equal(t, "full", ws1.Payload)
		require.Greater(t, srv.turn(0).frameBytes, 25_000_000)

		ws2 := runWSTurn(t, ctx, exec, srv.server.URL, h1, body2, policy)
		require.Equal(t, int32(1), srv.handshakes.Load())
		require.Equal(t, "reused", ws2.Connection)
		require.Equal(t, "delta", ws2.Payload)
		require.Equal(t, "hybrid", ws2.PrefixMode)
		require.Equal(t, "matched", ws2.PrefixOutcome)
		require.Equal(t, "resp_turn_1", srv.turn(1).previousID)
		require.Less(t, srv.turn(1).frameBytes, 2048)

		ws3 := runWSTurn(t, ctx, exec, srv.server.URL, h1, body3, policy)
		require.Equal(t, int32(1), srv.handshakes.Load())
		require.Equal(t, "reused", ws3.Connection)
		require.Equal(t, "delta", ws3.Payload)
		require.Equal(t, "resp_turn_2", srv.turn(2).previousID)
		require.Less(t, srv.turn(2).frameBytes, 2048)

		// Sessions 2 & 3: total 3 * >25 MB = >75 MB exceeds the default 64 MiB budget if raw,
		// but hybrid evidence keeps all 3 active concurrently with tiny retained memory.
		for _, sid := range []string{"sess-25mb-2", "sess-25mb-3"} {
			h := http.Header{"Session_id": {sid}}
			runWSTurn(t, ctx, exec, srv.server.URL, h, body1, policy)
			wsDelta := runWSTurn(t, ctx, exec, srv.server.URL, h, body2, policy)
			require.Equal(t, "reused", wsDelta.Connection)
			require.Equal(t, "delta", wsDelta.Payload)
			require.Equal(t, "hybrid", wsDelta.PrefixMode)
			require.Equal(t, "matched", wsDelta.PrefixOutcome)
			require.Less(t, wsDelta.FrameBytes, 2048)
		}
		require.Equal(t, int32(3), srv.handshakes.Load())
	})

	t.Run("real 25 MB shadow mode reports >25 MB savings while sending full wire frame", func(t *testing.T) {
		allFive := makeImageItem(0) + `,` + makeImageItem(1) + `,` + makeImageItem(2) + `,` + makeImageItem(3) + `,` + makeImageItem(4)
		body1 := []byte(`{"model":"gpt-6.3-astra","input":[` + allFive + `]}`)
		body2 := []byte(`{"model":"gpt-6.3-astra","input":[` + allFive + `,` + turn1EchoNonAlpha + `,{"type":"function_call_output","call_id":"call_big_1","output":"ok"}]}`)

		srv := startLargeHistoryWSServer(t, false, [][]json.RawMessage{turn1Output, nil}, true)
		exec := NewWebSocketExecutor(nil)
		defer exec.Close()

		h := http.Header{"Session_id": {"sess-25mb-shadow"}}
		policy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryShadow}
		runWSTurn(t, ctx, exec, srv.server.URL, h, body1, policy)
		ws2 := runWSTurn(t, ctx, exec, srv.server.URL, h, body2, policy)
		require.Equal(t, int32(2), srv.handshakes.Load())
		require.Equal(t, "full", ws2.Payload)
		require.Equal(t, "hybrid_shadow", ws2.PrefixMode)
		require.Equal(t, "shadow_matched", ws2.PrefixOutcome)
		require.Greater(t, ws2.ShadowSavedBytes, 25_000_000)
		require.Empty(t, srv.turn(1).previousID)
		require.Greater(t, srv.turn(1).frameBytes, 25_000_000)
	})
}

func TestAdaptRequestBodyZeroCopyFastPathAndValidation(t *testing.T) {
	largeBody := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + strings.Repeat("x", 256<<10) + `"}]}]}`)
	out, err := AdaptRequestBody(largeBody, llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponse)
	require.NoError(t, err)
	// Fast path returns exact original backing slice with zero copy.
	require.Same(t, &largeBody[0], &out[0])

	// Duplicate top-level keys fall back to canonical map re-encoding (no ambiguous aliasing).
	dupModel := []byte(`{"model":"first","model":"second","input":[]}`)
	dupOut, err := AdaptRequestBody(dupModel, llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponse)
	require.NoError(t, err)
	require.NotSame(t, &dupModel[0], &dupOut[0])
	require.Equal(t, "second", gjson.GetBytes(dupOut, "model").String())

	// Non-canonical case envelope keys preserve legacy encoding/json struct semantics.
	caseModel, err := AdaptRequestBody([]byte(`{"Model":"gpt-6.3-astra","input":[]}`), llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponse)
	require.NoError(t, err)
	require.NotEmpty(t, caseModel)
	_, err = AdaptRequestBody([]byte(`{"model":"gpt-6.3-astra","Generate":false}`), llm.APIFormatOpenAIResponseWebSocket, llm.APIFormatOpenAIResponse)
	require.Error(t, err)
	_, err = AdaptRequestBody([]byte(`{"model":2,"model":"gpt-6.3-astra"}`), llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponse)
	require.Error(t, err)

	// WS frame strips type and stream_id for HTTP target.
	wsBody := []byte(`{"type":"response.create","stream_id":"s1","model":"gpt-6.3-astra","input":[]}`)
	adapted, err := AdaptRequestBody(wsBody, llm.APIFormatOpenAIResponseWebSocket, llm.APIFormatOpenAIResponse)
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(adapted, "type").Exists())
	require.False(t, gjson.GetBytes(adapted, "stream_id").Exists())
	require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(adapted, "model").String())

	// Validation errors preserved.
	_, err = AdaptRequestBody([]byte(`{"input":[]}`), llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponse)
	require.Error(t, err)
	_, err = AdaptRequestBody([]byte(`{"model":"gpt-6.3-astra","generate":false}`), llm.APIFormatOpenAIResponseWebSocket, llm.APIFormatOpenAIResponse)
	require.Error(t, err)
	_, err = AdaptRequestBody([]byte(`{"model":"gpt-6.3-astra"} trailing`), llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponse)
	require.Error(t, err)
}

func BenchmarkAdaptRequestBody21MBFastPath(b *testing.B) {
	img := strings.Repeat("QUFB", 5<<20)
	body := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,` + img + `"}]}]}`)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out, err := AdaptRequestBody(body, llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponse)
		if err != nil || len(out) != len(body) {
			b.Fatalf("unexpected result: err=%v len=%d", err, len(out))
		}
	}
}
