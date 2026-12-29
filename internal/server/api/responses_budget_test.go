package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesMergedWarmupSharesBodyBudget(t *testing.T) {
	const m = httpclient.LargeBodyThreshold
	budget := httpclient.NewBodyBudget(2 * m)
	s := &responsesWebSocketSession{budget: shared.NewResponsesBudget(64 << 20)}
	defer s.releaseWarmup()
	raw := httptest.NewRequest(http.MethodGet, "/responses", nil)
	input := strings.Repeat("x", 700<<10)
	frame := func(envelope string) responsesFrame {
		f, err := parseResponsesFrame([]byte(envelope))
		require.Nil(t, err)
		var admissionErr error
		f.lease, admissionErr = budget.Admit(t.Context(), int64(len(envelope)))
		require.NoError(t, admissionErr)
		return f
	}
	w := frame(`{"type":"response.create","model":"m","generate":false,"input":"` + input + `"}`)
	_, warm, failure := s.prepareFrame(raw, w)
	w.lease.Release()
	require.Nil(t, failure)
	turn := `{"type":"response.create","previous_response_id":"` + warm.ID + `","input":"` + input + `"}`
	busy, err := budget.Admit(t.Context(), 2*m)
	require.NoError(t, err)
	defer busy.Release()
	f := frame(turn)
	_, _, failure = s.prepareFrame(raw, f)
	f.lease.Release()
	require.NotNil(t, failure)
	require.Equal(t, http.StatusServiceUnavailable, failure.StatusCode)
	require.Equal(t, warm.ID, s.warmupID)
	busy.Release()
	f = frame(turn)
	defer f.lease.Release()
	request, _, failure := s.prepareFrame(raw, f)
	require.Nil(t, failure)
	require.Greater(t, len(request.Body), m)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = budget.Admit(canceled, m)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, httpclient.ErrBodyBudget)
	s.releaseConsumedWarmup()
	f.lease.Release()
	available, err := budget.Admit(t.Context(), 2*m)
	require.NoError(t, err)
	available.Release()
}

func TestResponsesMergedWarmupRejectsOversizedInput(t *testing.T) {
	input := json.RawMessage(`"` + strings.Repeat("x", 40<<20) + `"`)
	s := responsesWebSocketSession{warmupPayload: map[string]json.RawMessage{"input": input}}
	for _, generate := range []bool{false, true} {
		merged, failure := s.mergeWarmup(map[string]json.RawMessage{"input": input}, nil, generate)
		require.Nil(t, merged)
		require.NotNil(t, failure)
		code := "websocket_context_limit_reached"
		if generate {
			code = "request_too_large"
		}
		require.Equal(t, code, gjson.GetBytes(failure.Body, "error.code").Str)
	}
	s.warmupPayload = map[string]json.RawMessage{"input": json.RawMessage(`["keep"]`), "tools": input}
	merged, failure := s.mergeWarmup(map[string]json.RawMessage{"input": input, "tools": json.RawMessage(`[]`)}, nil, true)
	require.Nil(t, failure)
	require.Equal(t, "keep", gjson.GetBytes(merged["input"], "0").Str)
	require.Equal(t, "user", gjson.GetBytes(merged["input"], "1.role").Str)
}

func TestResponsesMergedWarmupEmptyInput(t *testing.T) {
	for _, tc := range []struct{ first, next, want string }{
		{`[]`, `[{"role":"user","content":"next"}]`, `[{"role":"user","content":"next"}]`},
		{`null`, `[1]`, `[1]`},
		{`[1]`, `null`, `[1]`},
		{`[]`, `"next"`, `[{"type":"message","role":"user","content":"next"}]`},
		{`"first"`, `[]`, `[{"type":"message","role":"user","content":"first"}]`},
	} {
		session := responsesWebSocketSession{warmupPayload: map[string]json.RawMessage{"input": json.RawMessage(tc.first)}}
		next := json.RawMessage(tc.next)
		merged, failure := session.mergeWarmup(map[string]json.RawMessage{"input": next}, nil, true)
		require.Nil(t, failure)
		require.JSONEq(t, tc.want, string(merged["input"]))
		if tc.want == tc.next {
			require.Same(t, &next[0], &merged["input"][0])
		}
	}
}

func TestResponsesMergedWarmupTransfersLargeReservation(t *testing.T) {
	c := newResponsesWebSocketCache(nil)
	l := cacheTestLane(c)
	defer c.detach(l)
	raw := httptest.NewRequest(http.MethodGet, "/responses", nil)
	input := strings.Repeat("<&>", 11<<20)
	frame := responsesFrame{raw: []byte(`{"type":"response.create","model":"m","generate":false,"input":[{"role":"user","content":"` + input + `"}]}`)}
	_, warm, failure := l.session.prepareFrame(raw, frame)
	require.Nil(t, failure)
	require.Greater(t, c.used.Load(), int64(32<<20))
	base := l.session.warmupPayload["input"]
	merged, failure := l.session.mergeWarmup(map[string]json.RawMessage{"input": json.RawMessage(`[ ]`)}, nil, true)
	require.Nil(t, failure)
	require.Same(t, &base[0], &merged["input"][0], "an empty delta should reuse the immutable array")
	turn := responsesFrame{raw: []byte(`{"type":"response.create","previous_response_id":"` + warm.ID + `","input":[ ]}`)}
	req, _, failure := l.session.prepareFrame(raw, turn)
	require.Nil(t, failure)
	require.Less(t, len(req.Body), len(input)+256)
	require.Equal(t, input, gjson.GetBytes(req.Body, "input.0.content").String())
	require.NotZero(t, c.used.Load(), "prepared warm-up remains retryable until the process result is known")
	l.session.releaseConsumedWarmup()
	require.Zero(t, c.used.Load())
}

func TestResponsesWarmupLocal413RetainsOriginalIDAndReservations(t *testing.T) {
	const m = httpclient.LargeBodyThreshold
	var upgrades, writes atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrades.Add(1)
		conn, err := new(websocket.Upgrader).Upgrade(w, r, http.Header{responses.MaxMessageBytesHeader: {"1638400"}})
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				return
			}
			writes.Add(1)
			items := gjson.GetBytes(payload, "input").Array()
			if len(items) != 2 || len(items[0].Get("content").Str) != 1100<<10 || items[1].Get("content").Str != "small" {
				t.Error("warmup retry changed or duplicated the original input")
				return
			}
			if conn.WriteJSON(gin.H{"type": "response.completed", "response": gin.H{"id": "real_parent", "status": "completed", "output": []any{}}}) != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	client := httpclient.NewHttpClientWithClient(upstream.Client())
	defer client.CloseIdleConnections()
	executor := responses.NewWebSocketExecutor(client)
	defer executor.Close()
	budget := httpclient.NewBodyBudget(3 * m)
	cache := newResponsesWebSocketCache(nil)
	checks := make(chan struct {
		retained int64
		bodyFree bool
	}, 3)
	process := func(ctx context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		if gjson.GetBytes(request.Body, "input").Str == "budget-check" {
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			room, err := budget.Admit(canceled, 3*m)
			room.Release()
			checks <- struct {
				retained int64
				bodyFree bool
			}{retained: cache.used.Load(), bodyFree: err == nil}
			return orchestrator.ChatCompletionResult{ChatCompletion: &httpclient.Response{Body: []byte(`{"id":"check","status":"completed","output":[]}`)}}, nil
		}
		request.URL, request.Auth = upstream.URL, nil
		ctx = shared.WithSessionScope(ctx, "warmup-limit")
		response, err := executor.Do(ctx, request)
		return orchestrator.ChatCompletionResult{ChatCompletion: response}, err
	}
	finished := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		c, _ := gin.CreateTestContext(w)
		c.Request = r.WithContext(budget.WithContext(r.Context()))
		serveResponsesWebSocket(c, cache, 0, process, responses.NewWebSocketInboundTransformer().TransformError)
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	warmup, err := json.Marshal(gin.H{"type": "response.create", "model": "m", "generate": false, "input": strings.Repeat("w", 1100<<10)})
	require.NoError(t, err)
	warm := responsesIntegrationTurn(t, conn, string(warmup))
	id := gjson.GetBytes(warm, "response.id").Str
	require.NotEmpty(t, id)
	oversize, err := json.Marshal(gin.H{"type": "response.create", "model": "m", "previous_response_id": id, "input": strings.Repeat("x", 700<<10)})
	require.NoError(t, err)
	for range 2 {
		rejected := responsesIntegrationTurn(t, conn, string(oversize))
		require.EqualValues(t, http.StatusRequestEntityTooLarge, gjson.GetBytes(rejected, "status").Int(), string(rejected))
		require.Equal(t, "websocket_message_too_large", gjson.GetBytes(rejected, "error.code").Str)
		responsesIntegrationTurn(t, conn, `{"type":"response.create","input":"budget-check"}`)
		check := <-checks
		require.Positive(t, check.retained)
		require.False(t, check.bodyFree, "the original warmup must keep its body reservation after each local 413")
	}
	require.EqualValues(t, 1, upgrades.Load())
	require.Zero(t, writes.Load(), "neither local rejection may send a business frame")
	small, err := json.Marshal(gin.H{"type": "response.create", "model": "m", "previous_response_id": id, "input": "small"})
	require.NoError(t, err)
	result := responsesIntegrationTurn(t, conn, string(small))
	require.Equal(t, "real_parent", gjson.GetBytes(result, "response.id").Str, string(result))
	responsesIntegrationTurn(t, conn, `{"type":"response.create","input":"budget-check"}`)
	check := <-checks
	require.Zero(t, check.retained)
	require.True(t, check.bodyFree, "successful consumption must release all warmup and turn body credit")
	require.EqualValues(t, 1, writes.Load())
	require.EqualValues(t, 1, upgrades.Load())
	consumed := responsesIntegrationTurn(t, conn, string(small))
	require.Equal(t, "previous_response_not_found", gjson.GetBytes(consumed, "error.code").Str, string(consumed))
	require.EqualValues(t, 1, writes.Load(), "consumed warmup must not be expanded again")
	require.NoError(t, conn.Close())
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("warmup connection did not release")
	}
	require.Zero(t, cache.used.Load())
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	room, err := budget.Admit(canceled, 3*m)
	require.NoError(t, err)
	room.Release()
}

func TestResponsesWarmupNonLocalFailureAndPanicReleaseReservations(t *testing.T) {
	for _, panicProcess := range []bool{false, true} {
		name := "non_local_error"
		if panicProcess {
			name = "panic"
		}
		t.Run(name, func(t *testing.T) {
			budget := httpclient.NewBodyBudget(2 * httpclient.LargeBodyThreshold)
			cache := newResponsesWebSocketCache(nil)
			finished := make(chan struct{})
			var calls atomic.Int32
			forwardedParent := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(finished)
				c, _ := gin.CreateTestContext(w)
				c.Request = r.WithContext(budget.WithContext(r.Context()))
				serveResponsesWebSocket(c, cache, 0, func(_ context.Context, request *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
					if calls.Add(1) > 1 {
						forwardedParent <- gjson.GetBytes(request.Body, "previous_response_id").Str
					}
					if panicProcess {
						panic("test processing panic")
					}
					return orchestrator.ChatCompletionResult{}, errors.Join(httpclient.ErrRequestNotSent, &httpclient.Error{StatusCode: http.StatusBadGateway})
				}, responses.NewWebSocketInboundTransformer().TransformError)
			}))
			t.Cleanup(server.Close)
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			warmup, err := json.Marshal(gin.H{"type": "response.create", "model": "m", "generate": false, "input": strings.Repeat("w", 1100<<10)})
			require.NoError(t, err)
			warm := responsesIntegrationTurn(t, conn, string(warmup))
			id := gjson.GetBytes(warm, "response.id").Str
			turn, err := json.Marshal(gin.H{"type": "response.create", "model": "m", "previous_response_id": id, "input": "small"})
			require.NoError(t, err)
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, turn))
			_, failure, err := conn.ReadMessage()
			if panicProcess {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.EqualValues(t, http.StatusBadGateway, gjson.GetBytes(failure, "status").Int())
				// Non-local errors still consume the warmup before the next turn.
				responsesIntegrationTurn(t, conn, string(turn))
				require.Equal(t, id, <-forwardedParent, "consumed warmup IDs must no longer expand into full input")
				require.Eventually(t, func() bool { return cache.used.Load() == 0 }, time.Second, time.Millisecond)
			}
			require.NoError(t, conn.Close())
			select {
			case <-finished:
			case <-time.After(3 * time.Second):
				t.Fatal("failed warmup connection did not finish")
			}
			require.Zero(t, cache.used.Load())
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			room, err := budget.Admit(canceled, 2*httpclient.LargeBodyThreshold)
			require.NoError(t, err)
			room.Release()
		})
	}
}

func TestResponsesAdapterBudgetsQueue128MiB(t *testing.T) {
	// Given
	d := newResponsesWebSocketDispatcher(context.Background(), func() {}, nil, nil, nil, 0, nil, nil, newResponsesWebSocketCache(nil))
	// When
	accepted := d.reserve(128 << 20)
	// Then
	require.True(t, accepted)
	require.False(t, d.reserve(1))
	d.queueBudget.Replace(128<<20, 0)
	<-d.pending
	require.True(t, d.reserve(128<<20))
	require.Equal(t, 128<<20, responsesWebSocketMaxMessageSize)
}

func BenchmarkResponsesQueueRouting(b *testing.B) {
	frame := []byte(`{"type":"response.create","stream_id":"lane","input":"` + strings.Repeat("x", 2<<20) + `"}`)
	b.ReportAllocs()
	b.SetBytes(int64(len(frame)))
	for b.Loop() {
		f, err := parseResponsesFrame(frame)
		if err != nil || f.streamID != "lane" {
			b.Fatal("invalid routing")
		}
	}
}

func TestResponsesAdapterBudgetsWarmupSharesConnection64MiB(t *testing.T) {
	// Given
	budget := shared.NewResponsesBudget(64 << 20)
	require.True(t, budget.Replace(0, (64<<20)-64))
	session := &responsesWebSocketSession{budget: budget}
	frame := []byte(`{"type":"response.create","generate":false,"model":"gpt-5","input":"this warmup exceeds the remaining retained byte budget of the connection"}`)
	// When
	parsed, parseErr := parseResponsesFrame(frame)
	require.Nil(t, parseErr)
	_, _, err := session.prepareFrame(httptest.NewRequest(http.MethodGet, "/responses", nil), parsed)
	// Then
	require.NotNil(t, err)
	require.Empty(t, session.warmupID)
}

func TestResponsesAdapterBudgetsTranscriptOverflowDropsEligibility(t *testing.T) {
	// Given
	budget := shared.NewResponsesBudget(64 << 20)
	lane := shared.NewResponsesLane("lane", budget)
	budget.Replace(0, (64<<20)-2)
	// When
	lane.Remember(shared.ResponsesRecord{ID: "successful_id", Snapshot: shared.NewResponsesSnapshot(nil, []json.RawMessage{json.RawMessage(`{"canary":true}`)}, nil)})
	// Then
	require.Equal(t, "successful_id", lane.Record().ID)
	require.Nil(t, lane.Record().Snapshot)
	lane.Close()
}
