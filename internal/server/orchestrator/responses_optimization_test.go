package orchestrator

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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/clientsession"
	"github.com/looplj/axonhub/internal/pkg/requestpayload"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResolveResponsesWSLargeHistoryModeBucketing(t *testing.T) {
	makeState := func(mode string, percent int) *PersistenceState {
		payload := biz.NewRequestPayloadService(biz.RequestPayloadConfig{
			MaxInflightBodyMiB:                  64,
			ResponsesWSLargeHistoryMode:         mode,
			ResponsesWSLargeHistoryTrialPercent: percent,
		})
		return &PersistenceState{
			RequestService: &biz.RequestService{PayloadService: payload},
		}
	}

	ctx := clientsession.WithID(shared.WithSessionScope(t.Context(), "proj:1"), "sess-stable-1")

	require.Equal(t, httpclient.ResponsesWSLargeHistoryOff, resolveResponsesWSLargeHistoryMode(ctx, makeState("off", 50), nil))
	require.Equal(t, httpclient.ResponsesWSLargeHistoryShadow, resolveResponsesWSLargeHistoryMode(ctx, makeState("shadow", 0), nil))
	require.Equal(t, httpclient.ResponsesWSLargeHistoryOff, resolveResponsesWSLargeHistoryMode(ctx, makeState("trial", 0), nil))
	require.Equal(t, httpclient.ResponsesWSLargeHistoryEnforce, resolveResponsesWSLargeHistoryMode(ctx, makeState("trial", 100), nil))

	// Ephemeral gateway-generated shared.WithSessionID without client session or trace stays off even at 100%.
	randomTurnCtx := shared.WithSessionID(shared.WithSessionScope(t.Context(), "proj:1"), "responses-random-uuid")
	require.Equal(t, httpclient.ResponsesWSLargeHistoryOff, resolveResponsesWSLargeHistoryMode(randomTurnCtx, makeState("trial", 100), nil))

	// Trace with ThreadID provides a stable fallback session key even when shared.WithSessionID is present.
	traceCtx := contexts.WithTrace(randomTurnCtx, &ent.Trace{TraceID: "trace-1", ThreadID: 42})
	require.Equal(t, httpclient.ResponsesWSLargeHistoryEnforce, resolveResponsesWSLargeHistoryMode(traceCtx, makeState("trial", 100), nil))

	// Outbound Session_id (after channel header overrides) matches WS pool priority ahead of inbound Session_id and clientsession.
	trialHalf := makeState("trial", 50)
	var sessionA, sessionB string
	for i := range 200 {
		cand := "sess-prio-" + strconv.Itoa(i)
		m := resolveResponsesWSLargeHistoryMode(clientsession.WithID(shared.WithSessionScope(t.Context(), "proj:1"), cand), trialHalf, nil)
		if m == httpclient.ResponsesWSLargeHistoryEnforce && sessionA == "" {
			sessionA = cand
		}
		if m == httpclient.ResponsesWSLargeHistoryOff && sessionB == "" {
			sessionB = cand
		}
		if sessionA != "" && sessionB != "" {
			break
		}
	}
	require.NotEmpty(t, sessionA)
	require.NotEmpty(t, sessionB)
	stateWithSessionID := makeState("trial", 50)
	stateWithSessionID.RawRequest = &httpclient.Request{Headers: http.Header{"Session_id": {sessionB}}}
	// Outbound overridden Session_id=sessionA (enforce) wins over inbound Session_id=sessionB (off) and clientsession=sessionB.
	require.Equal(t, httpclient.ResponsesWSLargeHistoryEnforce, resolveResponsesWSLargeHistoryMode(
		clientsession.WithID(shared.WithSessionScope(t.Context(), "proj:1"), sessionB),
		stateWithSessionID,
		http.Header{"Session_id": {sessionA}},
	))

	// Stable session bucketing: same session always resolves identically,
	// and a 50% trial splits distinct sessions into enforce vs off control group.
	trialState := makeState("trial", 50)
	first := resolveResponsesWSLargeHistoryMode(ctx, trialState, nil)
	for range 10 {
		require.Equal(t, first, resolveResponsesWSLargeHistoryMode(ctx, trialState, nil))
	}

	enforced := 0
	for i := range 200 {
		c := clientsession.WithID(shared.WithSessionScope(t.Context(), "proj:1"), "sess-"+strconv.Itoa(i))
		mode := resolveResponsesWSLargeHistoryMode(c, trialState, nil)
		require.Contains(t, []httpclient.ResponsesWSLargeHistoryMode{httpclient.ResponsesWSLargeHistoryEnforce, httpclient.ResponsesWSLargeHistoryOff}, mode)
		if mode == httpclient.ResponsesWSLargeHistoryEnforce {
			enforced++
		}
	}
	require.Greater(t, enforced, 60)
	require.Less(t, enforced, 140)
}

func TestRequestPhaseTimingRecordsReadToWrittenAndSubPhases(t *testing.T) {
	bodyRead := time.Now().Add(-250 * time.Millisecond)
	pt := newRequestPhaseTiming(bodyRead)
	// Sub-millisecond durations accumulate without truncating each call to 0.
	pt.addPersistRequest(600 * time.Microsecond)
	pt.addPersistRequest(700 * time.Microsecond)
	pt.addPrepareEnvelope(8 * time.Millisecond)
	pt.addInboundTransform(15 * time.Millisecond)
	pt.addOutboundTransform(5 * time.Millisecond)
	pt.addPassThroughAdapt(3 * time.Millisecond)
	pt.addImageOptimize(20 * time.Millisecond)
	pt.addCacheSample(4 * time.Millisecond)
	pt.addPersistExecution(9 * time.Millisecond)
	pt.addQueueWait(30 * time.Millisecond)
	pt.addBudgetWait(6 * time.Millisecond)
	pt.addRateLimitCheck(500 * time.Microsecond)

	// Cloning isolates concurrent hedge lanes from mutating each other.
	cloned := pt.clone()
	cloned.addQueueWait(50 * time.Millisecond)

	uploadedAt := bodyRead.Add(210 * time.Millisecond)
	snap := pt.snapshot(&uploadedAt)
	require.NotNil(t, snap)
	require.NotNil(t, snap.ReadToWrittenMs)
	require.EqualValues(t, 210, *snap.ReadToWrittenMs)
	require.EqualValues(t, 1, *snap.PersistRequestMs)
	require.EqualValues(t, 8, *snap.PrepareEnvelopeMs)
	require.EqualValues(t, 15, *snap.InboundTransformMs)
	require.EqualValues(t, 5, *snap.OutboundTransformMs)
	require.EqualValues(t, 3, *snap.PassThroughAdaptMs)
	require.EqualValues(t, 20, *snap.ImageOptimizeMs)
	require.EqualValues(t, 4, *snap.CacheSampleMs)
	require.EqualValues(t, 9, *snap.PersistExecutionMs)
	require.EqualValues(t, 30, *snap.QueueWaitMs)
	require.EqualValues(t, 6, *snap.BudgetWaitMs)
	require.NotNil(t, snap.RateLimitCheckMs)
	require.EqualValues(t, 0, *snap.RateLimitCheckMs)
	// Cloned lane accumulated independently.
	require.EqualValues(t, 80, *cloned.snapshot(&uploadedAt).QueueWaitMs)
	// Nil uploadedAt omits read_to_written_ms.
	require.Nil(t, pt.snapshot(nil).ReadToWrittenMs)
}

func TestTransformProviderRequestHTTPToWSSkipsRedundantConversion(t *testing.T) {
	outboundWS, err := responses.NewOutboundTransformerWithConfig(&responses.Config{
		BaseURL:        "https://example.test/v1",
		APIKeyProvider: auth.NewStaticKeyProvider("test-key"),
		Transport:      responses.TransportWebSocket,
	})
	require.NoError(t, err)

	rawBody := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`)
	rawReq := &httpclient.Request{Method: http.MethodPost, Body: rawBody, Headers: http.Header{}}
	llmReq := &llm.Request{
		APIFormat:  llm.APIFormatOpenAIResponse,
		Model:      "gpt-6.3-astra",
		RawRequest: rawReq,
	}
	state := &PersistenceState{
		RawRequest:            rawReq,
		LlmRequest:            llmReq,
		OriginalRequestStream: new(true),
		Settings:              &RequestSettings{PassThrough: false},
	}
	p := &PersistentOutboundTransformer{
		wrapped: outboundWS,
		state:   state,
	}
	httpReq, err := p.transformProviderRequest(t.Context(), llmReq)
	require.NoError(t, err)
	require.True(t, p.preparedPassThrough)
	require.Equal(t, string(llm.APIFormatOpenAIResponseWebSocket), httpReq.APIFormat)
	require.Equal(t, rawBody, httpReq.Body)
}

func TestOptimizeRequestTransportDefersHTTPToWSImages(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 256, 256))
	for y := range 256 {
		for x := range 256 {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 40, A: 255})
		}
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	require.NoError(t, enc.Encode(&buf, img))
	body := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(buf.Bytes()) + `"}]}]}`)

	makeMW := func(mode string, percent int) pipeline.Middleware {
		payloadSvc := biz.NewRequestPayloadService(biz.RequestPayloadConfig{
			MaxInflightBodyMiB:                  64,
			ResponsesWSLargeHistoryMode:         mode,
			ResponsesWSLargeHistoryTrialPercent: percent,
		})
		state := &PersistenceState{
			Request:        &ent.Request{ID: 1, ProjectID: 1},
			RequestService: &biz.RequestService{PayloadService: payloadSvc},
			Settings:       &RequestSettings{},
			CurrentCandidate: &ChannelModelsCandidate{
				Channel: &biz.Channel{Channel: &ent.Channel{ID: 10}},
			},
			PhaseTiming: newRequestPhaseTiming(time.Now()),
		}
		return optimizeRequestTransport(&PersistentOutboundTransformer{state: state})
	}

	wsCtx := clientsession.WithID(shared.WithResponsesAPI(shared.WithSessionScope(t.Context(), "proj:1")), "sess-defer-1")

	// Enforce mode + HTTP-to-WS Responses defers image optimization until WS write.
	reqEnforce := &httpclient.Request{
		APIFormat: string(llm.APIFormatOpenAIResponseWebSocket),
		Body:      bytes.Clone(body),
		Headers:   http.Header{},
	}
	outEnforce, err := makeMW("trial", 100).OnOutboundRawRequest(wsCtx, reqEnforce)
	require.NoError(t, err)
	require.Equal(t, body, outEnforce.Body)
	require.Empty(t, outEnforce.Metadata[optimizationMetadataKey])

	// Default off mode preserves baseline immediate optimization and syncs state.RawProviderRequest
	// so downstream reply rules read StreamStart from the optimized request's TransportTrace.
	payloadOff := biz.NewRequestPayloadService(biz.RequestPayloadConfig{
		MaxInflightBodyMiB:          64,
		ResponsesWSLargeHistoryMode: "off",
	})
	reqOff := &httpclient.Request{
		APIFormat: string(llm.APIFormatOpenAIResponseWebSocket),
		Body:      bytes.Clone(body),
		Headers:   http.Header{},
	}
	stateOff := &PersistenceState{
		Request:            &ent.Request{ID: 1, ProjectID: 1},
		RequestService:     &biz.RequestService{PayloadService: payloadOff},
		Settings:           &RequestSettings{},
		RawProviderRequest: reqOff,
		CurrentCandidate: &ChannelModelsCandidate{
			Channel: &biz.Channel{Channel: &ent.Channel{ID: 10}},
		},
		PhaseTiming: newRequestPhaseTiming(time.Now()),
	}
	outOff, err := optimizeRequestTransport(&PersistentOutboundTransformer{state: stateOff}).OnOutboundRawRequest(wsCtx, reqOff)
	require.NoError(t, err)
	require.Less(t, len(outOff.Body), len(body))
	require.Same(t, outOff, stateOff.RawProviderRequest)

	// Non-Responses inbound routed to Responses WS candidate keeps immediate optimization.
	reqNonResp := &httpclient.Request{
		APIFormat: string(llm.APIFormatOpenAIResponseWebSocket),
		Body:      bytes.Clone(body),
		Headers:   http.Header{},
	}
	outNonResp, err := makeMW("trial", 100).OnOutboundRawRequest(t.Context(), reqNonResp)
	require.NoError(t, err)
	require.Less(t, len(outNonResp.Body), len(body))
}

func makeCompressibleDecodablePNG(t *testing.T, side int, seed byte) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, side, side))
	for y := range side {
		row := img.Pix[y*img.Stride : y*img.Stride+side*4]
		for x := range side {
			off := x * 4
			// Smooth striped pattern: large under png.NoCompression, shrinks dramatically under zlib.BestCompression.
			row[off] = uint8((x/8 + int(seed)*13) & 0xff)
			row[off+1] = uint8((y/8 + int(seed)*29) & 0xff)
			row[off+2] = uint8(((x/16)^(y/16))&0xff) + seed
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

func assertWireFramePNGsDecodable(t *testing.T, frame []byte) int {
	t.Helper()
	count := 0
	gjson.GetBytes(frame, "input").ForEach(func(_, item gjson.Result) bool {
		item.Get("content").ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").String() != "input_image" {
				return true
			}
			url := part.Get("image_url").String()
			require.True(t, strings.HasPrefix(url, "data:image/png;base64,"))
			raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(url, "data:image/png;base64,"))
			require.NoError(t, err)
			_, err = png.DecodeConfig(bytes.NewReader(raw))
			require.NoError(t, err)
			count++
			return true
		})
		return true
	})
	return count
}

func TestEndToEndRealPNGOptimizerDecoupledFromWSPrefixAcrossCacheExpiryAndBudgetExhaustion(t *testing.T) {
	// Build 4 distinct compressible decodable PNGs (~4.66 MB base64 each, total ~18.6 MB > real 16 MiB default limit).
	pngs := make([]string, 4)
	for i := range pngs {
		pngs[i] = makeCompressibleDecodablePNG(t, 1080, byte(i+1))
	}
	newDeltaPNG := makeCompressibleDecodablePNG(t, 512, 99)

	makeImgItem := func(idx int, url string) string {
		return `{"type":"message","role":"user","content":[{"type":"input_text","text":"shot-` + strconv.Itoa(idx) + `"},{"type":"input_image","image_url":"` + url + `"}]}`
	}
	historyImgs := makeImgItem(1, pngs[0]) + `,` + makeImgItem(2, pngs[1]) + `,` + makeImgItem(3, pngs[2]) + `,` + makeImgItem(4, pngs[3])

	turn1Out := []json.RawMessage{
		json.RawMessage(`{"id":"msg_o1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"seen all four"}]}`),
	}
	turn1Echo := `{ "type": "message", "role": "assistant", "content": [ { "type": "output_text", "text": "seen all four" } ], "id": "msg_o1" }`
	turn2Out := []json.RawMessage{
		json.RawMessage(`{"id":"msg_o2","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"turn2 ack"}]}`),
	}
	turn2Echo := `{ "type": "message", "role": "assistant", "content": [ { "type": "output_text", "text": "turn2 ack" } ], "id": "msg_o2" }`

	body1 := []byte(`{"model":"gpt-6.3-astra","input":[` + historyImgs + `]}`)
	require.Greater(t, len(body1), 16<<20)
	body2 := []byte(`{"model":"gpt-6.3-astra","input":[` + historyImgs + `,` + turn1Echo + `,{"type":"message","role":"user","content":[{"type":"input_text","text":"summarize"}]}]}`)
	body3 := []byte(`{"model":"gpt-6.3-astra","input":[` + historyImgs + `,` + turn1Echo + `,{"type":"message","role":"user","content":[{"type":"input_text","text":"summarize"}]},` + turn2Echo + `,` + makeImgItem(5, newDeltaPNG) + `]}`)

	// Start a real WS server recording exact wire frames.
	type wireFrame struct {
		bytes      int
		previousID string
		inputCount int
		raw        []byte
	}
	var handshakes atomic.Int32
	var mu sync.Mutex
	var frames []wireFrame
	frameAt := func(idx int) wireFrame {
		mu.Lock()
		defer mu.Unlock()
		return frames[idx]
	}
	outputs := [][]json.RawMessage{turn1Out, turn2Out, nil}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handshakes.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			mu.Lock()
			idx := len(frames)
			frames = append(frames, wireFrame{
				bytes:      len(msg),
				previousID: gjson.GetBytes(msg, "previous_response_id").String(),
				inputCount: len(gjson.GetBytes(msg, "input").Array()),
				raw:        bytes.Clone(msg),
			})
			mu.Unlock()
			var out []json.RawMessage
			if idx < len(outputs) {
				out = outputs[idx]
			}
			if out == nil {
				out = []json.RawMessage{}
			}
			for oi, item := range out {
				added, _ := json.Marshal(map[string]any{"type": "response.output_item.added", "output_index": oi, "item": item})
				_ = conn.WriteMessage(websocket.TextMessage, added)
				done, _ := json.Marshal(map[string]any{"type": "response.output_item.done", "output_index": oi, "item": item})
				_ = conn.WriteMessage(websocket.TextMessage, done)
			}
			completed, _ := json.Marshal(map[string]any{
				"type":     "response.completed",
				"response": map[string]any{"id": "resp_opt_" + strconv.Itoa(idx+1), "status": "completed", "output": out},
			})
			_ = conn.WriteMessage(websocket.TextMessage, completed)
		}
	}))
	defer srv.Close()

	// Real WebSocketExecutor with default 16 MiB maxRetainedInput.
	wsExec := responses.NewWebSocketExecutor(nil)
	defer wsExec.Close()

	payloadSvc := biz.NewRequestPayloadService(biz.RequestPayloadConfig{
		MaxInflightBodyMiB:                  64,
		ResponsesWSLargeHistoryMode:         "trial",
		ResponsesWSLargeHistoryTrialPercent: 100,
	})
	// Turn 1 uses reqService1; Turn 2 swaps to a fresh reqService2 (simulating 5m cache expiry / LRU eviction).
	reqService1 := &biz.RequestService{PayloadService: payloadSvc}
	reqService2 := &biz.RequestService{PayloadService: payloadSvc}

	// Install production bodyInspection context to verify OptimizeEphemeralRequestImages
	// never retains json.Encoder's pooled write buffer in request-scoped cache.
	baseCtx := biz.WithRequestBodyInspection(clientsession.WithID(shared.WithResponsesAPI(shared.WithSessionScope(t.Context(), "proj:opt")), "sess-opt-e2e"))
	headers := http.Header{"Session_id": {"sess-opt-e2e"}}
	channelSvc := &biz.ChannelService{}

	makeProductionChannel := func() *biz.Channel {
		return &biz.Channel{
			Channel: &ent.Channel{
				ID:       10,
				Settings: &objects.ChannelSettings{ResponsesTransportMode: objects.ResponsesTransportPreferWS},
			},
			HTTPClient: httpclient.NewHttpClient(),
		}
	}

	runTurn := func(reqSvc *biz.RequestService, rawBody []byte) (*httpclient.WebSocketTimings, *requestpayload.Optimization) {
		ch := makeProductionChannel()
		state := &PersistenceState{
			Request:        &ent.Request{ID: 1, ProjectID: 1},
			RequestExec:    &ent.RequestExecution{ID: 100, ChannelID: 10, Selection: &objects.RequestExecutionSelection{}},
			RequestService: reqSvc,
			ChannelService: channelSvc,
			Settings:       &RequestSettings{},
			CurrentCandidate: &ChannelModelsCandidate{
				Channel: ch,
				Models:  []biz.ChannelModelEntry{{RequestModel: "gpt-6.3-astra", ActualModel: "gpt-6.3-astra"}},
			},
			PhaseTiming: newRequestPhaseTiming(time.Now()),
		}
		outbound := &PersistentOutboundTransformer{state: state}
		mw := optimizeRequestTransport(outbound)
		req := &httpclient.Request{
			Method:    http.MethodPost,
			URL:       srv.URL,
			APIFormat: string(llm.APIFormatOpenAIResponseWebSocket),
			Body:      bytes.Clone(rawBody),
			Headers:   headers.Clone(),
		}
		outReq, err := mw.OnOutboundRawRequest(baseCtx, req)
		require.NoError(t, err)
		require.Equal(t, rawBody, outReq.Body)
		require.Empty(t, outReq.Metadata[optimizationMetadataKey])

		// Run real production attachExecutionTransport + configureWebSocket wiring!
		attachExecutionTransport(state, outReq)
		require.NoError(t, outbound.configureWebSocket(baseCtx, outReq, state.RequestExec))
		require.NotNil(t, outReq.ResponsesWebSocket)
		require.NotNil(t, outReq.ResponsesWebSocket.OptimizeBeforeWrite)
		require.NotNil(t, outReq.ResponsesWebSocket.OptimizeHTTPBody)

		stream, err := wsExec.DoStream(baseCtx, outReq)
		require.NoError(t, err)
		for stream.Next() {
		}
		require.NoError(t, stream.Err())
		require.NoError(t, stream.Close())

		state.ExecutionTransport.mu.Lock()
		optSnap := state.ExecutionTransport.optimization
		state.ExecutionTransport.mu.Unlock()
		return outReq.TransportTrace.Snapshot().WebSocket, optSnap
	}

	// Turn 1: Production configureWebSocket wires OptimizeEphemeralRequestImages on the >18.6 MB full WS frame
	// and shrinks it dramatically on the wire, while hybrid prefix evidence is built from pre-optimization raw input.
	ws1, stats1 := runTurn(reqService1, body1)
	require.Equal(t, "full", ws1.Payload)
	require.NotNil(t, stats1)
	require.Positive(t, stats1.OptimizedImages, "expected real PNG optimizer to compress PNGs on Turn 1")
	f0 := frameAt(0)
	require.Less(t, f0.bytes, len(body1), "real PNG recompression must shrink Turn 1 wire frame")
	require.Equal(t, 4, assertWireFramePNGsDecodable(t, f0.raw))

	// Turn 2: Client sends original raw >18.6 MB PNGs + Turn 1 echo + text.
	// Fresh reqService2 simulates full LRU cache eviction/expiry.
	// Prefix MUST still match, sending a tiny < 2 KiB delta without touching historical PNGs.
	ws2, stats2 := runTurn(reqService2, body2)
	require.Equal(t, int32(1), handshakes.Load())
	require.Equal(t, "reused", ws2.Connection)
	require.Equal(t, "delta", ws2.Payload)
	require.Equal(t, "hybrid", ws2.PrefixMode)
	require.Equal(t, "matched", ws2.PrefixOutcome)
	f1 := frameAt(1)
	require.Equal(t, "resp_opt_1", f1.previousID)
	require.Equal(t, 1, f1.inputCount)
	require.Less(t, f1.bytes, 2048)
	require.NotNil(t, stats2)
	require.Zero(t, stats2.ColdEncodes)
	require.Zero(t, stats2.OptimizedImages)

	// Turn 3: Client appends 1 brand-new compressible PNG on top of >18.6 MB history.
	// Prefix MUST still match (1 handshake total), sending ONLY the new PNG as delta,
	// and real OptimizeEphemeralRequestImages compresses ONLY that 1 new PNG on the wire!
	ws3, stats3 := runTurn(reqService2, body3)
	require.Equal(t, int32(1), handshakes.Load())
	require.Equal(t, "reused", ws3.Connection)
	require.Equal(t, "delta", ws3.Payload)
	f2 := frameAt(2)
	require.Equal(t, "resp_opt_2", f2.previousID)
	require.Equal(t, 1, f2.inputCount)
	require.NotNil(t, stats3)
	require.Equal(t, 1, stats3.OptimizedImages)
	require.Equal(t, 1, stats3.ColdEncodes)
	require.Less(t, f2.bytes, len(newDeltaPNG), "new delta PNG should be compressed on wire")
	require.Equal(t, 1, assertWireFramePNGsDecodable(t, f2.raw))

	// Deterministic multi-PNG partial optimization scenario within the real 64 MiB body cap:
	// 6 decodable PNGs (~20 MB total) via CachedImagesOnlyChannels verify that partial compression
	// (2 recompressed + 4 preserved on Turn 1) never breaks Turn 2's hybrid prefix match.
	t.Run("partial multi-PNG optimization via cached-only channel does not break next-turn WS prefix match", func(t *testing.T) {
		var manyItems []string
		for i := range 6 {
			manyItems = append(manyItems, makeImgItem(100+i, makeCompressibleDecodablePNG(t, 920, byte(20+i))))
		}
		manyJoined := strings.Join(manyItems, ",")
		b1 := []byte(`{"model":"gpt-6.3-astra","input":[` + manyJoined + `]}`)
		require.Greater(t, len(b1), 16<<20)
		require.Less(t, len(b1), 32<<20)
		b2 := []byte(`{"model":"gpt-6.3-astra","input":[` + manyJoined + `,` + turn1Echo + `,{"type":"message","role":"user","content":[{"type":"input_text","text":"after-budget-exhaust"}]}]}`)

		var bHandshakes atomic.Int32
		var bMu sync.Mutex
		var bFrames []wireFrame
		bFrameAt := func(idx int) wireFrame {
			bMu.Lock()
			defer bMu.Unlock()
			return bFrames[idx]
		}
		bOuts := [][]json.RawMessage{turn1Out, nil}
		bSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bHandshakes.Add(1)
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				_, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				bMu.Lock()
				idx := len(bFrames)
				bFrames = append(bFrames, wireFrame{
					bytes:      len(msg),
					previousID: gjson.GetBytes(msg, "previous_response_id").String(),
					inputCount: len(gjson.GetBytes(msg, "input").Array()),
					raw:        bytes.Clone(msg),
				})
				bMu.Unlock()
				out := bOuts[min(idx, len(bOuts)-1)]
				if out == nil {
					out = []json.RawMessage{}
				}
				for oi, item := range out {
					added, _ := json.Marshal(map[string]any{"type": "response.output_item.added", "output_index": oi, "item": item})
					_ = conn.WriteMessage(websocket.TextMessage, added)
					done, _ := json.Marshal(map[string]any{"type": "response.output_item.done", "output_index": oi, "item": item})
					_ = conn.WriteMessage(websocket.TextMessage, done)
				}
				completed, _ := json.Marshal(map[string]any{
					"type":     "response.completed",
					"response": map[string]any{"id": "resp_bud_" + strconv.Itoa(idx+1), "status": "completed", "output": out},
				})
				_ = conn.WriteMessage(websocket.TextMessage, completed)
			}
		}))
		defer bSrv.Close()

		bExec := responses.NewWebSocketExecutor(nil)
		defer bExec.Close()
		partialPayloadSvc := biz.NewRequestPayloadService(biz.RequestPayloadConfig{
			MaxInflightBodyMiB:                  64,
			ResponsesWSLargeHistoryMode:         "trial",
			ResponsesWSLargeHistoryTrialPercent: 100,
			CachedImagesOnlyChannels:            []int{11},
		})
		bReqSvc := &biz.RequestService{PayloadService: partialPayloadSvc}
		// Pre-warm exactly 2 of the 6 PNGs so channel 11 deterministically produces a real
		// partially-compressed wire frame (2 recompressed + 4 original PNGs) on Turn 1.
		warmBody := []byte(`{"model":"gpt-6.3-astra","input":[` + manyItems[0] + `,` + manyItems[1] + `]}`)
		_, warmStats := bReqSvc.OptimizeEphemeralRequestImages(t.Context(), 1, 10, warmBody)
		require.Equal(t, 2, warmStats.OptimizedImages)

		bCtx := biz.WithRequestBodyInspection(clientsession.WithID(shared.WithResponsesAPI(shared.WithSessionScope(t.Context(), "proj:budget")), "sess-budget-e2e"))
		bHeaders := http.Header{"Session_id": {"sess-budget-e2e"}}

		runPartialTurn := func(rawBody []byte) (*httpclient.WebSocketTimings, requestpayload.Optimization) {
			var st requestpayload.Optimization
			trace := new(httpclient.TransportTrace)
			req := &httpclient.Request{
				Method:         http.MethodPost,
				URL:            bSrv.URL,
				APIFormat:      string(llm.APIFormatOpenAIResponseWebSocket),
				Body:           bytes.Clone(rawBody),
				Headers:        bHeaders.Clone(),
				TransportTrace: trace,
				ResponsesWebSocket: &httpclient.ResponsesWebSocketPolicy{
					LargeHistoryMode: httpclient.ResponsesWSLargeHistoryEnforce,
					OptimizeBeforeWrite: func(optCtx context.Context, frame []byte) []byte {
						out, stats := bReqSvc.OptimizeEphemeralRequestImages(optCtx, 1, 11, frame)
						st = stats
						return out
					},
				},
			}
			stream, err := bExec.DoStream(bCtx, req)
			require.NoError(t, err)
			for stream.Next() {
			}
			require.NoError(t, stream.Err())
			require.NoError(t, stream.Close())
			return trace.Snapshot().WebSocket, st
		}

		// Turn 1: real partial compression (2 PNGs compressed, 4 preserved) written to wire.
		_, st1 := runPartialTurn(b1)
		require.Equal(t, 2, st1.OptimizedImages, "expected 2 cached PNGs compressed on wire")
		require.Equal(t, 4, st1.PreservedImages, "expected 4 uncached PNGs preserved on wire")
		bf0 := bFrameAt(0)
		require.Less(t, bf0.bytes, len(b1), "partially compressed wire frame must shrink vs original input")
		require.Equal(t, 6, assertWireFramePNGsDecodable(t, bf0.raw))

		// Turn 2: client resends all 6 original uncompressed PNGs; WS prefix still matches as delta!
		ws2b, st2 := runPartialTurn(b2)
		require.Equal(t, int32(1), bHandshakes.Load())
		require.Equal(t, "reused", ws2b.Connection)
		require.Equal(t, "delta", ws2b.Payload)
		require.Equal(t, "hybrid", ws2b.PrefixMode)
		require.Equal(t, "matched", ws2b.PrefixOutcome)
		bf1 := bFrameAt(1)
		require.Equal(t, "resp_bud_1", bf1.previousID)
		require.Less(t, bf1.bytes, 2048)
		require.Zero(t, st2.ColdEncodes)
	})

	// Real WS handshake failure falling back to HTTP via production configureWebSocket -> OptimizeHTTPBody!
	t.Run("WS handshake failure falls back to HTTP via production configureWebSocket OptimizeHTTPBody", func(t *testing.T) {
		var wsAttempts atomic.Int32
		wsRejectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wsAttempts.Add(1)
			http.Error(w, "upgrade rejected", http.StatusUpgradeRequired)
		}))
		defer wsRejectSrv.Close()

		var receivedBytes atomic.Int64
		httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body bytes.Buffer
			_, _ = body.ReadFrom(r.Body)
			receivedBytes.Store(int64(body.Len()))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_http_1","status":"completed","output":[]}`))
		}))
		defer httpSrv.Close()

		fallbackBody := []byte(`{"model":"gpt-6.3-astra","input":[` + makeImgItem(9, newDeltaPNG) + `]}`)
		ch := makeProductionChannel()
		state := &PersistenceState{
			Request:        &ent.Request{ID: 2, ProjectID: 1},
			RequestExec:    &ent.RequestExecution{ID: 200, ChannelID: 10, Selection: &objects.RequestExecutionSelection{}},
			RequestService: reqService1,
			ChannelService: channelSvc,
			Settings:       &RequestSettings{},
			CurrentCandidate: &ChannelModelsCandidate{
				Channel: ch,
				Models:  []biz.ChannelModelEntry{{RequestModel: "gpt-6.3-astra", ActualModel: "gpt-6.3-astra"}},
			},
			PhaseTiming: newRequestPhaseTiming(time.Now()),
		}
		outbound := &PersistentOutboundTransformer{state: state}
		req := &httpclient.Request{
			Method:      http.MethodPost,
			URL:         wsRejectSrv.URL,
			ContentType: "application/json",
			APIFormat:   string(llm.APIFormatOpenAIResponseWebSocket),
			Body:        bytes.Clone(fallbackBody),
			Headers:     http.Header{"Content-Type": {"application/json"}, "Content-Length": {strconv.Itoa(len(fallbackBody))}},
		}
		attachExecutionTransport(state, req)
		require.NoError(t, outbound.configureWebSocket(baseCtx, req, state.RequestExec))
		require.NotNil(t, req.ResponsesWebSocket.OptimizeHTTPBody)
		// Point HTTP fallback to httpSrv with HTTPReason empty so TransportExecutor tries WS first,
		// fails handshake (426), and downgrades to HTTP where OptimizeHTTPBody compresses the PNG.
		req.ResponsesWebSocket.HTTPDisabled = false
		req.ResponsesWebSocket.HTTPReason = ""
		req.ResponsesWebSocket.HTTPURL = httpSrv.URL

		transportExec := responses.NewTransportExecutor(ch.HTTPClient, wsExec, false)
		resp, err := transportExec.Do(baseCtx, req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, int32(1), wsAttempts.Load(), "expected real WS handshake attempt before HTTP fallback")
		require.Less(t, int(receivedBytes.Load()), len(fallbackBody))
		state.ExecutionTransport.mu.Lock()
		opt := state.ExecutionTransport.optimization
		state.ExecutionTransport.mu.Unlock()
		require.NotNil(t, opt)
		require.Equal(t, 1, opt.OptimizedImages)
	})
}

func TestResponsesContinuationCapturesRefusedSocketTimings(t *testing.T) {
	trace := new(httpclient.TransportTrace)
	trace.RecordWebSocket(httpclient.WebSocketTimings{
		Connection:   "reused",
		ConnectionID: "conn-yunyou-1",
		Generation:   42,
		IdleMs:       315000,
		AgeMs:        600000,
	})
	c := &responsesContinuation{
		complete: true,
		capture:  &responsesCompletion{trace: trace, restoredBytes: 2440000},
	}
	attempt := &shared.ResponsesAttempt{}
	attempt.SetOrigin(shared.ResponsesOrigin{ChannelID: 7, Format: string(llm.APIFormatOpenAIResponseWebSocket), Model: "gpt-6.3-astra", Generation: 42})
	ctx := shared.WithResponsesAttempt(t.Context(), attempt)

	p := &PersistentOutboundTransformer{
		state: &PersistenceState{
			ResponsesContinuation: c,
			CurrentCandidate: &ChannelModelsCandidate{
				Channel: &biz.Channel{Channel: &ent.Channel{ID: 7}},
			},
		},
	}
	prepared, err := p.PrepareContinuationRecovery(ctx)
	require.NoError(t, err)
	require.True(t, prepared)
	require.NotNil(t, c.recoveryOrigin)
	require.NotNil(t, c.refusedIdleMs)
	require.EqualValues(t, 315000, *c.refusedIdleMs)
	require.NotNil(t, c.refusedAgeMs)
	require.EqualValues(t, 600000, *c.refusedAgeMs)
	require.Equal(t, "reused", c.refusedConnection)
	require.Equal(t, "conn-yunyou-1", c.refusedConnectionID)
	require.EqualValues(t, 42, c.refusedGeneration)

	// Calling PrepareContinuationRecovery without ResponsesAttempt in context (e.g. channel refresh
	// refusal or missing snapshot) must never panic and must still capture refused timings.
	cNoAttempt := &responsesContinuation{
		complete: true,
		capture:  &responsesCompletion{trace: trace},
	}
	pNoAttempt := &PersistentOutboundTransformer{
		state: &PersistenceState{
			ResponsesContinuation: cNoAttempt,
			CurrentCandidate: &ChannelModelsCandidate{
				Channel: &biz.Channel{Channel: &ent.Channel{ID: 7}},
			},
		},
	}
	prepared, err = pNoAttempt.PrepareContinuationRecovery(t.Context())
	require.NoError(t, err)
	require.False(t, prepared)
	require.Equal(t, "conn-yunyou-1", cNoAttempt.refusedConnectionID)
}
