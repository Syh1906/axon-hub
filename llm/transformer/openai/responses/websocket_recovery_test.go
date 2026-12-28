package responses

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestWebSocketContinuationRejectionBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"nested code", `{"type":"error","status":400,"error":{"code":"previous_response_not_found"}}`, true},
		{"conflict", `{"type":"error","status":409,"error":{"code":"previous_response_not_found"}}`, true},
		{"consistent alias", `{"type":"error","status":409,"error":{"status_code":409,"code":"previous_response_not_found"}}`, true},
		{"conflicting alias", `{"type":"error","status":409,"status_code":400,"code":"previous_response_not_found"}`, false},
		{"duplicate conflict", `{"type":"error","status":409,"status":409,"code":"previous_response_not_found"}`, false},
		{"ordinary conflict", `{"type":"error","status":409,"code":"conflict"}`, false},
		{"not found", `{"type":"error","status":404,"code":"previous_response_not_found"}`, false},
		{"top level code", `{"type":"error","status":400,"code":"previous_response_not_found"}`, true},
		{"missing status", `{"type":"error","error":{"code":"previous_response_not_found"}}`, true},
		{"nested status", `{"type":"error","error":{"status":400,"code":"previous_response_not_found"}}`, true},
		{"status code alias", `{"type":"error","status_code":400,"code":"previous_response_not_found"}`, true},
		{"status code server failure", `{"type":"error","status_code":503,"code":"previous_response_not_found"}`, false},
		{"status code nested conflict", `{"type":"error","status":400,"error":{"status_code":503,"code":"previous_response_not_found"}}`, false},
		{"status code invalid", `{"type":"error","status_code":"400","code":"previous_response_not_found"}`, false},
		{"mixed null code", `{"type":"error","code":null,"error":{"code":"previous_response_not_found"}}`, false},
		{"conflicting nested status", `{"type":"error","status":400,"error":{"status":500,"code":"previous_response_not_found"}}`, false},
		{"conflicting top status", `{"type":"error","status":429,"error":{"status":400,"code":"previous_response_not_found"}}`, false},
		{"nested string status", `{"type":"error","error":{"status":"400","code":"previous_response_not_found"}}`, false},
		{"exponent status", `{"type":"error","status":4e2,"code":"previous_response_not_found"}`, false},
		{"conflicting code", `{"type":"error","status":400,"code":"other","error":{"code":"previous_response_not_found"}}`, false},
		{"conflicting nested code", `{"type":"error","status":400,"code":"previous_response_not_found","error":{"code":"other"}}`, false},
		{"duplicate status", `{"type":"error","status":400,"status":500,"code":"previous_response_not_found"}`, false},
		{"duplicate nested status", `{"type":"error","error":{"status":400,"status":500,"code":"previous_response_not_found"}}`, false},
		{"duplicate code", `{"type":"error","status":400,"code":"previous_response_not_found","code":"other"}`, false},
		{"duplicate nested code", `{"type":"error","status":400,"error":{"code":"previous_response_not_found","code":"other"}}`, false},
		{"duplicate error", `{"type":"error","status":400,"error":{"code":"previous_response_not_found"},"error":{"code":"other"}}`, false},
		{"response object", `{"type":"error","status":400,"code":"previous_response_not_found","response":{}}`, false},
		{"response null", `{"type":"error","status":400,"code":"previous_response_not_found","response":null}`, false},
		{"usage object", `{"type":"error","status":400,"code":"previous_response_not_found","usage":{}}`, false},
		{"usage null", `{"type":"error","status":400,"code":"previous_response_not_found","usage":null}`, false},
		{"response failed", `{"type":"response.failed","response":{"error":{"code":"previous_response_not_found"}}}`, false},
		{"wrong event type", `{"type":"response.created","status":400,"code":"previous_response_not_found"}`, false},
		{"missing event type", `{"status":400,"code":"previous_response_not_found"}`, false},
		{"wrong code", `{"type":"error","status":400,"code":"invalid_encrypted_content"}`, false},
		{"missing code", `{"type":"error","status":400,"error":{"type":"invalid_request_error"}}`, false},
		{"null code", `{"type":"error","status":400,"code":null}`, false},
		{"null status", `{"type":"error","status":null,"code":"previous_response_not_found"}`, false},
		{"zero status", `{"type":"error","status":0,"code":"previous_response_not_found"}`, false},
		{"string status", `{"type":"error","status":"400","code":"previous_response_not_found"}`, false},
		{"fractional status", `{"type":"error","status":400.5,"code":"previous_response_not_found"}`, false},
		{"unauthorized", `{"type":"error","status":401,"code":"previous_response_not_found"}`, false},
		{"forbidden", `{"type":"error","status":403,"code":"previous_response_not_found"}`, false},
		{"rate limited", `{"type":"error","status":429,"code":"previous_response_not_found"}`, false},
		{"server error", `{"type":"error","status":500,"code":"previous_response_not_found"}`, false},
		{"nested failure", `{"type":"error","error":{"status":500,"code":"previous_response_not_found"}}`, false},
		{"unavailable", `{"type":"error","status":503,"code":"previous_response_not_found"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, inspectWebSocketErrorFrame([]byte(tc.body)).decision(true, false) == "continuation_rejected")
		})
	}
}

func TestTopLevelWebSocketErrorRejectsAmbiguousEvidence(t *testing.T) {
	for _, code := range []string{"previous_response_not_found", "invalid_value"} {
		for _, tc := range []struct {
			name   string
			fields string
			status int
			unsafe bool
		}{
			{"valid 400", `"status":400`, 400, false},
			{"409 with server status", `"status":409,"error":{"status":503,"code":%q,"message":"original detail"}`, 503, true},
			{"409 with malformed status", `"status":409,"error":{"status":"bad","code":%q}`, 0, true},
			{"valid nested 400", `"error":{"status":400,"code":%q,"message":"original detail"}`, 400, false},
			{"string status", `"status":"400"`, 0, true},
			{"string conflicting nested", `"status":"500","error":{"status":400,"code":%q}`, 0, true},
			{"null status", `"status":null`, 0, true},
			{"out of range", `"status":600`, 0, true},
			{"duplicate status", `"status":400,"status":500`, 0, true},
			{"duplicate code", `"status":400,"code":"other"`, 0, true},
			{"duplicate error", `"status":400,"error":{"code":%q},"error":{"code":"other"}`, 0, true},
			{"conflicting code", `"status":400,"error":{"code":"other"}`, 0, true},
			{"conflicting status", `"status":400,"error":{"status":503,"code":%q,"message":"original detail"}`, 503, true},
			{"conflicting nested 400", `"status":429,"error":{"status":400,"code":%q,"message":"original detail"}`, 429, true},
			{"malformed with real server status", `"status":"400","error":{"status":502,"code":%q,"message":"original detail"}`, 502, true},
		} {
			t.Run(code+"/"+tc.name, func(t *testing.T) {
				fields := tc.fields
				if strings.Contains(fields, "%q") {
					fields = fmt.Sprintf(fields, code)
				}
				raw := []byte(fmt.Sprintf(`{"type":"error","code":%q,"message":"original detail",%s}`, code, fields))
				err := TopLevelWebSocketError([]*httpclient.StreamEvent{{Type: "error", Data: raw}})
				require.ErrorIs(t, err, ErrWebSocketErrorFrame)
				require.NotErrorIs(t, err, shared.ErrUpstreamContinuationRejected)
				if tc.unsafe {
					require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
					require.False(t, shared.IsResponsesRecoveryError(err))
				} else {
					require.NotErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
				}
				var wire *httpclient.Error
				if tc.status == 0 {
					require.False(t, errors.As(err, &wire), "untrusted evidence must not manufacture a releasable 400")
				} else {
					require.ErrorAs(t, err, &wire)
					require.Equal(t, tc.status, wire.StatusCode)
					require.Equal(t, "original detail", gjson.GetBytes(wire.Body, "error.message").Str)
				}
			})
		}
	}
	for _, raw := range []string{
		`{"type":"error","status":400,"code":"previous_response_not_found"`,
		`{"type":"error","status":400,"code":"invalid_value"} trailing`,
	} {
		err := TopLevelWebSocketError([]*httpclient.StreamEvent{{Type: "error", Data: []byte(raw)}})
		require.ErrorIs(t, err, ErrWebSocketErrorFrame)
		require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
		require.False(t, shared.IsResponsesRecoveryError(err))
	}
}

func TestWebSocketNullableErrorCodePreservesStatus(t *testing.T) {
	for _, status := range []int{400, 401, 429, 500, 503} {
		raw := fmt.Appendf(nil, `{"type":"error","status":%d,"error":{"type":"provider_error","code":null,"param":null,"message":"provider message"}}`, status)
		err := TopLevelWebSocketError([]*httpclient.StreamEvent{{Type: "error", Data: normalizeWebSocketEvent(raw)}})
		var wire *httpclient.Error
		require.ErrorAs(t, err, &wire)
		require.Equal(t, status, wire.StatusCode)
		require.Equal(t, "provider message", gjson.GetBytes(wire.Body, "error.message").Str)
		require.NotErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
		require.NotErrorIs(t, err, shared.ErrUpstreamContinuationRejected)
	}
}

func TestWebSocketPreservesOrdinaryErrorEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		unsafe bool
	}{
		{"nested error", `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"invalid_value","message":"original detail","param":"input"}}`, false},
		{"flattened and nested details", `{"type":"error","status":400,"code":"invalid_value","message":"flat detail","error":{"type":"invalid_request_error","message":"nested detail"}}`, false},
		{"duplicate status", `{"type":"error","status":400,"status":500,"code":"invalid_value"}`, true},
		{"malformed status", `{"type":"error","status":"500","error":{"status":400,"code":"invalid_value"}}`, true},
	} {
		for _, aggregate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/aggregate=%t", tc.name, aggregate), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer conn.Close()
					if _, _, err = conn.ReadMessage(); err != nil {
						return
					}
					_ = conn.WriteMessage(websocket.TextMessage, []byte(tc.body))
				}))
				t.Cleanup(server.Close)
				executor := NewWebSocketExecutor(nil)
				t.Cleanup(func() { require.NoError(t, executor.Close()) })
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				t.Cleanup(cancel)
				request := &httpclient.Request{URL: server.URL, Body: []byte(`{"input":"root"}`)}
				var err error
				if aggregate {
					_, err = executor.Do(ctx, request)
				} else {
					stream, startErr := executor.DoStream(ctx, request)
					require.NoError(t, startErr)
					require.True(t, stream.Next())
					if tc.unsafe {
						require.Equal(t, strings.Count(tc.body, `"status"`), strings.Count(string(stream.Current().Data), `"status"`), "normalization must not collapse conflicting evidence")
					} else {
						require.Equal(t, "invalid_value", gjson.GetBytes(stream.Current().Data, "code").Str)
					}
					err = TopLevelWebSocketError([]*httpclient.StreamEvent{stream.Current()})
					require.NoError(t, stream.Close())
				}
				require.ErrorIs(t, err, ErrWebSocketErrorFrame)
				if tc.unsafe {
					require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
				} else {
					require.NotErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
					var wire *httpclient.Error
					require.ErrorAs(t, err, &wire)
					require.Equal(t, 400, wire.StatusCode)
					require.Equal(t, "invalid_value", gjson.GetBytes(wire.Body, "error.code").Str)
					require.Equal(t, "invalid_request_error", gjson.GetBytes(wire.Body, "error.type").Str)
				}
			})
		}
	}
}

func TestAggregateStreamPreservesExecutionEvidenceOnProtocolErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fields  string
		started bool
		unsafe  bool
	}{
		{"pure rejection", "", false, false},
		{"response object", `,"response":{}`, false, true},
		{"response null", `,"response":null`, false, true},
		{"usage object", `,"usage":{"input_tokens":1}`, false, true},
		{"usage null", `,"usage":null`, false, true},
		{"prior response event", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []*httpclient.StreamEvent
			if tc.started {
				events = append(events, &httpclient.StreamEvent{Type: "response.created", Data: []byte(`{"type":"response.created","response":{"id":"started"}}`)})
			}
			events = append(events, &httpclient.StreamEvent{Type: "error", Data: []byte(`{"type":"error","status":400,"error":{"code":"previous_response_not_found"}` + tc.fields + `}`)})
			_, err := AggregateStream(t.Context(), streams.SliceStream(events))
			var wire *httpclient.Error
			require.ErrorAs(t, err, &wire)
			require.Equal(t, http.StatusBadRequest, wire.StatusCode)
			require.NotErrorIs(t, err, shared.ErrUpstreamContinuationRejected, "only the transport knows whether a delta was actually written")
			if tc.unsafe {
				require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			} else {
				require.NotErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
			}
		})
	}
}

func TestWebSocketSkipPrefixMatchSendsFullInputThenResumesDeltas(t *testing.T) {
	for _, independent := range []bool{false, true} {
		t.Run(fmt.Sprintf("independent=%t", independent), func(t *testing.T) {
			var connections, turns atomic.Int32
			frames := make(chan []byte, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				headers := http.Header{}
				if independent {
					headers.Set(IndependentRequestsHeader, "1")
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, headers)
				if err != nil {
					return
				}
				defer conn.Close()
				connections.Add(1)
				for {
					_, body, err := conn.ReadMessage()
					if err != nil {
						return
					}
					frames <- body
					response := fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","status":"completed","output":[]}}`, turns.Add(1))
					if conn.WriteMessage(websocket.TextMessage, []byte(response)) != nil {
						return
					}
				}
			}))
			t.Cleanup(server.Close)
			executor := NewWebSocketExecutor(nil)
			t.Cleanup(func() { require.NoError(t, executor.Close()) })
			ctx, cancel := context.WithTimeout(shared.WithSessionID(webSocketTestContext(), "skip-prefix"), 3*time.Second)
			t.Cleanup(cancel)
			for i, input := range []string{
				`[{"role":"user","content":"root"}]`,
				`[{"role":"user","content":"root"},{"role":"user","content":"next"}]`,
				`[{"role":"user","content":"root"},{"role":"user","content":"next"},{"role":"user","content":"last"}]`,
			} {
				policy := &httpclient.ResponsesWebSocketPolicy{SkipPrefixMatch: i == 1}
				_, err := executor.Do(ctx, &httpclient.Request{URL: server.URL, Body: []byte(`{"input":` + input + `}`), ResponsesWebSocket: policy})
				require.NoError(t, err)
				select {
				case frame := <-frames:
					if i == 2 {
						require.Equal(t, "r2", gjson.GetBytes(frame, "previous_response_id").Str)
						require.JSONEq(t, `[{"role":"user","content":"last"}]`, gjson.GetBytes(frame, "input").Raw)
					} else {
						require.False(t, gjson.GetBytes(frame, "previous_response_id").Exists())
						require.JSONEq(t, input, gjson.GetBytes(frame, "input").Raw)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			require.EqualValues(t, 3, turns.Load())
			if independent {
				require.EqualValues(t, 1, connections.Load())
			} else {
				require.EqualValues(t, 2, connections.Load())
			}
		})
	}
}

func TestWebSocketContinuationRejectionOwnsErrorBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err = conn.ReadMessage(); err != nil {
			return
		}
		if conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"parent","status":"completed","output":[]}}`)) != nil {
			return
		}
		if _, _, err = conn.ReadMessage(); err != nil {
			return
		}
		if conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":400,"code":"previous_response_not_found"}`)) != nil {
			return
		}
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(server.Close)
	executor := NewWebSocketExecutor(nil)
	t.Cleanup(func() { require.NoError(t, executor.Close()) })
	ctx, cancel := context.WithTimeout(shared.WithResponsesWebSocket(shared.WithSessionID(webSocketTestContext(), "independent-errors")), 3*time.Second)
	t.Cleanup(cancel)
	var previous *httpclient.Error
	for range 2 {
		_, err := executor.Do(ctx, &httpclient.Request{URL: server.URL, Body: []byte(`{"input":"root"}`)})
		require.NoError(t, err)
		_, err = executor.Do(ctx, &httpclient.Request{URL: server.URL, Body: []byte(`{"previous_response_id":"parent","input":"next"}`)})
		require.ErrorIs(t, err, shared.ErrUpstreamContinuationRejected)
		var wire *httpclient.Error
		require.ErrorAs(t, err, &wire)
		require.Equal(t, "previous_response_not_found", gjson.GetBytes(wire.Body, "error.code").Str)
		if previous != nil {
			require.NotSame(t, previous, wire)
		}
		previous = wire
		wire.Body[0] = '!'
	}
	var wire *httpclient.Error
	require.False(t, errors.As(shared.ErrUpstreamContinuationRejected, &wire), "the identity marker must not expose a shared mutable receipt")
}

func TestResponsesRecoveryClassificationPreservesRealUpstreamStatus(t *testing.T) {
	for _, status := range []int{0, 400, 401, 403, 404, 409, 429, 500, 502, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			wire := &httpclient.Error{StatusCode: status, Body: []byte(`{"error":{"code":"previous_response_not_found"}}`)}
			want := status == 0 || status == 400
			require.Equal(t, want, shared.IsResponsesRecoveryError(wire))
			require.Equal(t, want, shared.IsResponsesRecoveryError(&llm.ResponseError{StatusCode: status, Detail: llm.ErrorDetail{Code: "previous_response_not_found"}, Cause: wire}))
			require.Equal(t, want, shared.IsResponsesRecoveryError(&llm.ResponseError{StatusCode: status, Detail: llm.ErrorDetail{Code: "previous_response_not_found"}, RawUpstream: wire}))
			require.Equal(t, want, shared.IsResponsesRecoveryError(&llm.ResponseError{StatusCode: status, Detail: llm.ErrorDetail{Code: "previous_response_not_found"}}))
		})
	}
	for _, suppressStatusText := range []bool{false, true} {
		err := &llm.ResponseError{StatusCode: http.StatusBadGateway, SuppressStatusText: suppressStatusText, Detail: llm.ErrorDetail{Code: "previous_response_not_found"}}
		require.False(t, shared.IsResponsesRecoveryError(err), "an explicit 502 must not be guessed to be a statusless terminal")
	}
}

func TestWebSocketFailureObservationAtCancellation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		seen  bool
	}{
		{"client canceled", context.Canceled, false},
		{"first event timeout", pipeline.ErrStreamFirstEventTimeout, false},
		{"after metadata", pipeline.ErrStreamFirstEventTimeout, true},
		{"aggregation timeout", pipeline.ErrNonStreamResponseTimeout, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				if tc.seen {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r"}}`))
				}
				_, _, _ = conn.ReadMessage()
			}))
			defer server.Close()
			executor := NewWebSocketExecutor(nil)
			defer executor.Close()
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			var evidence *httpclient.WebSocketFailure
			policy := &httpclient.ResponsesWebSocketPolicy{ObserveFailure: func(f *httpclient.WebSocketFailure) { evidence = f }}
			stream, err := executor.DoStream(ctx, &httpclient.Request{URL: server.URL, Body: []byte(`{"input":"hello"}`), ResponsesWebSocket: policy})
			require.NoError(t, err)
			if tc.seen {
				require.True(t, stream.Next())
			}
			cancel(tc.cause)
			require.False(t, stream.Next())
			require.NoError(t, stream.Close())
			if tc.cause == context.Canceled {
				require.Nil(t, evidence)
				return
			}
			require.NotNil(t, evidence)
			require.ErrorIs(t, stream.Err(), httpclient.ErrRequestMayHaveExecuted)
			require.ErrorIs(t, stream.Err(), tc.cause)
			require.Equal(t, tc.seen, evidence.SeenEvent)
			require.Equal(t, "response_timeout", evidence.Reason)
			if tc.seen {
				require.Equal(t, "streaming", evidence.Phase)
			} else {
				require.Equal(t, "awaiting_event", evidence.Phase)
			}
		})
	}
}

func TestWebSocketHandshakeCancellationIsNotFailure(t *testing.T) {
	var observation *httpclient.WebSocketFailure
	policy := &httpclient.ResponsesWebSocketPolicy{ObserveFailure: func(f *httpclient.WebSocketFailure) { observation = f }}
	observeWebSocketClose(policy, &webSocketHandshakeError{cause: context.Canceled}, "not_sent")
	require.Nil(t, observation)
	observeWebSocketClose(policy, &webSocketHandshakeError{cause: context.DeadlineExceeded}, "not_sent")
	require.NotNil(t, observation)
	require.Equal(t, "handshake_failed", observation.Reason)
}

func TestWebSocketHandshakeConflictDoesNotRecover(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"error":{"code":"previous_response_not_found"}}`)
	}))
	defer server.Close()
	executor := NewWebSocketExecutor(nil)
	defer executor.Close()
	var captured *httpclient.WebSocketFailure
	policy := &httpclient.ResponsesWebSocketPolicy{ObserveFailure: func(f *httpclient.WebSocketFailure) { captured = f }}
	_, err := executor.DoStream(t.Context(), &httpclient.Request{URL: server.URL, Body: []byte(`{"input":"root"}`), ResponsesWebSocket: policy})
	require.ErrorIs(t, err, httpclient.ErrRequestNotSent)
	require.False(t, canFallbackWebSocket(t.Context(), err, policy))
	require.False(t, shared.IsResponsesRecoveryError(err))
	require.NotErrorIs(t, err, shared.ErrUpstreamContinuationRejected)
	require.NotNil(t, captured)
	require.Equal(t, "not_sent", captured.Phase)
	require.Equal(t, "handshake_failed", captured.Reason)
	require.Zero(t, captured.Status)
}

func TestWebSocketContinuationRejectionTransport(t *testing.T) {
	const rejection = `{"type":"error","status":400,"error":{"code":"previous_response_not_found","type":"invalid_request_error"}}`
	for _, aggregate := range []bool{false, true} {
		mode := "stream"
		if aggregate {
			mode = "aggregate"
		}
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				frames    []string
				matched   bool
				full      bool
				rejected  bool
				terminal  bool
				nilPolicy bool
				status    int
			}{
				{name: "explicit delta", frames: []string{rejection}, rejected: true, status: 400},
				{name: "nested conflict matched prefix", frames: []string{`{"type":"error","error":{"status_code":409,"code":"previous_response_not_found"}}`}, matched: true, rejected: true, status: 409},
				{name: "conflict full", frames: []string{`{"type":"error","status":409,"code":"previous_response_not_found"}`}, full: true, status: 409},
				{name: "explicit delta without policy", frames: []string{rejection}, rejected: true, nilPolicy: true, status: 400},
				{name: "matched prefix", frames: []string{rejection}, matched: true, rejected: true, status: 400},
				{name: "missing status", frames: []string{`{"type":"error","code":"previous_response_not_found"}`}, rejected: true, status: 400},
				{name: "nested 400", frames: []string{`{"type":"error","error":{"status":400,"code":"previous_response_not_found"}}`}, rejected: true, status: 400},
				{name: "nested 401", frames: []string{`{"type":"error","error":{"status":401,"code":"previous_response_not_found"}}`}, status: 401},
				{name: "nested 429", frames: []string{`{"type":"error","error":{"status":429,"code":"previous_response_not_found"}}`}, status: 429},
				{name: "nested 503", frames: []string{`{"type":"error","error":{"status":503,"code":"previous_response_not_found"}}`}, status: 503},
				{name: "alias 503", frames: []string{`{"type":"error","status_code":503,"error":{"code":"previous_response_not_found"}}`}, status: 503},
				{name: "alias conflict", frames: []string{`{"type":"error","status":400,"status_code":503,"error":{"code":"previous_response_not_found"}}`}, status: 503},
				{name: "conflicting status", frames: []string{`{"type":"error","status":400,"error":{"status":503,"code":"previous_response_not_found"}}`}, status: 503},
				{name: "conflicting nested 400", frames: []string{`{"type":"error","status":429,"error":{"status":400,"code":"previous_response_not_found"}}`}, status: 429},
				{name: "nested malformed status", frames: []string{`{"type":"error","error":{"status":"400","code":"previous_response_not_found"}}`}},
				{name: "duplicate status", frames: []string{`{"type":"error","status":400,"status":500,"code":"previous_response_not_found"}`}},
				{name: "duplicate nested code", frames: []string{`{"type":"error","status":400,"error":{"code":"previous_response_not_found","code":"other"}}`}},
				{name: "duplicate error", frames: []string{`{"type":"error","status":400,"error":{"code":"previous_response_not_found"},"error":{"code":"other"}}`}},
				{name: "not an incremental request", frames: []string{rejection}, full: true, status: 400},
				{name: "after created", frames: []string{`{"type":"response.created","response":{"id":"maybe-executed"}}`, rejection}, status: 400},
				{name: "after content", frames: []string{`{"type":"response.output_text.delta","delta":"answer"}`, rejection}, status: 400},
				{name: "response object", frames: []string{`{"type":"error","status":400,"code":"previous_response_not_found","response":{}}`}, status: 400},
				{name: "response null", frames: []string{`{"type":"error","status":400,"code":"previous_response_not_found","response":null}`}, status: 400},
				{name: "usage object", frames: []string{`{"type":"error","status":400,"code":"previous_response_not_found","usage":{"input_tokens":1}}`}, status: 400},
				{name: "usage null", frames: []string{`{"type":"error","status":400,"code":"previous_response_not_found","usage":null}`}, status: 400},
				{name: "null status", frames: []string{`{"type":"error","status":null,"code":"previous_response_not_found"}`}},
				{name: "server error", frames: []string{`{"type":"error","status":500,"code":"previous_response_not_found"}`}, status: 500},
				{name: "rate limit", frames: []string{`{"type":"error","status":429,"code":"previous_response_not_found"}`}, status: 429},
				{name: "authentication", frames: []string{`{"type":"error","status":401,"code":"previous_response_not_found"}`}, status: 401},
				{name: "response failed is a terminal payload", frames: []string{`{"type":"response.failed","response":{"id":"failed","status":"failed","output":[],"error":{"code":"previous_response_not_found"}}}`}, terminal: true},
				{name: "disconnect after write"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var connections atomic.Int32
					written := make(chan []byte, 1)
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						conn, err := (&websocket.Upgrader{}).Upgrade(w, r, http.Header{IndependentRequestsHeader: {"1"}})
						if err != nil {
							return
						}
						defer conn.Close()
						connections.Add(1)
						if _, _, err = conn.ReadMessage(); err != nil {
							return
						}
						if err = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"parent","status":"completed","output":[]}}`)); err != nil {
							return
						}
						_, body, err := conn.ReadMessage()
						if err != nil {
							return
						}
						written <- body
						for _, frame := range tc.frames {
							if conn.WriteMessage(websocket.TextMessage, []byte(frame)) != nil {
								return
							}
						}
						if len(tc.frames) != 0 {
							_, _, _ = conn.ReadMessage()
						}
					}))
					t.Cleanup(server.Close)
					executor := NewWebSocketExecutor(nil)
					t.Cleanup(func() { require.NoError(t, executor.Close()) })
					ctx, cancel := context.WithTimeout(shared.WithSessionID(webSocketTestContext(), "continuation"), 3*time.Second)
					t.Cleanup(cancel)
					if !tc.matched && !tc.full {
						ctx = shared.WithResponsesWebSocket(ctx)
					}
					_, err := executor.Do(ctx, &httpclient.Request{URL: server.URL, Body: []byte(`{"input":[{"role":"user","content":"root"}]}`)})
					require.NoError(t, err)
					body := `{"previous_response_id":"parent","input":[{"role":"user","content":"next"}]}`
					if tc.matched || tc.full {
						body = `{"input":[{"role":"user","content":"root"},{"role":"user","content":"next"}]}`
					}
					policy := &httpclient.ResponsesWebSocketPolicy{SkipPrefixMatch: tc.full}
					request := &httpclient.Request{URL: server.URL, Body: []byte(body), ResponsesWebSocket: policy}
					if tc.nilPolicy {
						request.ResponsesWebSocket = nil
					}
					if aggregate {
						var response *httpclient.Response
						response, err = executor.Do(ctx, request)
						if tc.terminal {
							require.NoError(t, err)
							require.Equal(t, http.StatusOK, response.StatusCode)
							require.Equal(t, "failed", gjson.GetBytes(response.Body, "status").Str)
							require.Equal(t, "previous_response_not_found", gjson.GetBytes(response.Body, "error.code").Str)
						}
					} else {
						stream, startErr := executor.DoStream(ctx, request)
						require.NoError(t, startErr)
						for stream.Next() {
							if tc.terminal {
								require.Equal(t, "response.failed", stream.Current().Type)
							}
						}
						err = stream.Err()
						require.NoError(t, stream.Close())
					}
					if tc.rejected {
						require.ErrorIs(t, err, shared.ErrUpstreamContinuationRejected)
						require.True(t, shared.IsResponsesRecoveryError(err))
						require.NotErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
					} else if tc.terminal {
						require.NoError(t, err)
					} else {
						require.Error(t, err)
						require.NotErrorIs(t, err, shared.ErrUpstreamContinuationRejected)
						require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
					}
					if len(tc.frames) > 0 && !tc.terminal {
						require.ErrorIs(t, err, ErrWebSocketErrorFrame)
						if !tc.rejected {
							require.True(t, pipeline.IsUpstreamError(err), "errors after stream pre-read must still obey upstream detail hiding")
						}
					}
					if tc.status == 0 && len(tc.frames) > 0 && !tc.terminal {
						require.False(t, shared.IsResponsesRecoveryError(err), "ambiguous frames must not receive history-miss exemptions")
					}
					if tc.status != 0 {
						var wire *httpclient.Error
						require.ErrorAs(t, err, &wire)
						require.Equal(t, tc.status, wire.StatusCode)
						if tc.status != http.StatusBadRequest && !tc.rejected {
							require.NotErrorIs(t, err, shared.ErrResponsesContinuationUnavailable)
							require.False(t, shared.IsResponsesRecoveryError(err), "explicit upstream failures must retain their health classification")
						}
					}
					select {
					case frame := <-written:
						require.Equal(t, !tc.full, gjson.GetBytes(frame, "previous_response_id").Exists())
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
					require.Equal(t, body, string(request.Body), "prefix compression must not replace the recoverable full input")
					require.EqualValues(t, 1, connections.Load(), "the transport must not retry in place")
					executor.mu.Lock()
					remaining := len(executor.pool)
					executor.mu.Unlock()
					require.Zero(t, remaining, "the rejected or ambiguous connection must be evicted")
				})
			}
		})
	}
}
