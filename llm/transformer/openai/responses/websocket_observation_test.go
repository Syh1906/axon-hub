package responses

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestWebSocketEvidenceRequiresOneResponse(t *testing.T) {
	var results []httpclient.WebSocketObservation
	policy := &httpclient.ResponsesWebSocketPolicy{Observe: func(o httpclient.WebSocketObservation) { results = append(results, o) }}
	e := webSocketEvidence{policy: policy}
	e.event("response.created", []byte(`{"response":{"id":"a"}}`))
	e.event("response.output_text.delta", []byte(`{"response_id":"a","delta":"hello"}`))
	e.event("response.created", []byte(`{"response":{"id":"b"}}`))
	e.event("response.completed", []byte(`{"response":{"id":"b","status":"completed","output":[]}}`))
	require.Equal(t, "model_failed", results[0].Reason)
	reportWebSocketFailure(policy, "handshake", &httpclient.Error{StatusCode: 429, Headers: http.Header{"Retry-After": {"90"}}})
	require.Equal(t, "rate_limited", results[1].Reason)
	require.Equal(t, 90*time.Second, results[1].RetryAfter)
}

func TestWebSocketEvidenceRecognizesCompletedOutputKinds(t *testing.T) {
	for _, item := range []string{
		`{"type":"message","content":[{"type":"output_text","text":"answer"}]}`,
		`{"type":"message","content":[{"type":"refusal","refusal":"declined"}]}`,
		`{"type":"output_text","text":"answer"}`,
		`{"type":"function_call","name":"run","call_id":"call","arguments":"{}"}`,
		`{"type":"function_call","name":"run","call_id":"call"}`,
		`{"type":"custom_tool_call","name":"apply","call_id":"call","input":"patch"}`,
		`{"type":"custom_tool_call","name":"apply","call_id":"call","input":""}`,
		`{"type":"custom_tool_call","name":"apply","call_id":"call"}`,
		`{"type":"tool_search_call","execution":"client","call_id":"call","arguments":{"query":"mail"}}`,
		`{"type":"tool_search_call","execution":"server","arguments":{"query":"mail"}}`,
		`{"type":"video_metadata_call","execution":"client","call_id":"call","video_id":"video"}`,
		`{"type":"video_read_call","execution":"client","call_id":"call","video_id":"video","start_seconds":0,"end_seconds":1}`,
		`{"type":"reasoning","summary":[{"type":"summary_text","text":"thought"}]}`,
		`{"type":"reasoning","content":[{"type":"reasoning_text","text":"thought"}]}`,
		`{"type":"reasoning","reasoning_content":[{"type":"reasoning_text","text":"thought"}]}`,
		`{"type":"reasoning","encrypted_content":"opaque"}`,
		`{"type":"image_generation_call","result":"image"}`,
		`{"type":"compaction","encrypted_content":"opaque"}`,
		`{"type":"compaction_summary","encrypted_content":"opaque"}`,
		`{"type":"web_search_call","id":"search","action":{"type":"search","query":"mail"}}`,
	} {
		for _, itemDone := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/item_done=%t", item, itemDone), func(t *testing.T) {
				var results []httpclient.WebSocketObservation
				e := webSocketEvidence{policy: &httpclient.ResponsesWebSocketPolicy{Observe: func(o httpclient.WebSocketObservation) { results = append(results, o) }}}
				output := "[" + item + "]"
				if itemDone {
					e.event("response.output_item.done", []byte(`{"response_id":"r","item":`+item+`}`))
					output = "[]"
				}
				require.Empty(t, results, "output alone must not verify an unfinished response")
				e.event("response.completed", []byte(`{"response":{"id":"r","status":"completed","output":`+output+`}}`))
				require.Equal(t, []httpclient.WebSocketObservation{{Stage: "model", Reason: "verified"}}, results)
			})
		}
	}
}

func TestWebSocketEvidenceRecognizesSparseCompletedStreams(t *testing.T) {
	for _, tc := range []struct{ typ, body string }{
		{"response.output_text.delta", `{"delta":"answer"}`},
		{"response.refusal.delta", `{"delta":"declined"}`},
		{"response.reasoning_text.delta", `{"delta":"thought"}`},
		{"response.reasoning_summary_text.delta", `{"delta":"thought"}`},
		{"response.function_call_arguments.delta", `{"delta":"{}"}`},
		{"response.custom_tool_call_input.delta", `{"delta":"patch"}`},
		{"response.output_text.done", `{"text":"answer"}`},
		{"response.refusal.done", `{"refusal":"declined"}`},
		{"response.reasoning_text.done", `{"text":"thought"}`},
		{"response.reasoning_summary_text.done", `{"text":"thought"}`},
		{"response.function_call_arguments.done", `{"arguments":"{}"}`},
		{"response.custom_tool_call_input.done", `{"input":"patch"}`},
		{"response.content_part.done", `{"part":{"type":"output_text","text":"answer"}}`},
		{"response.reasoning_summary_part.done", `{"part":{"type":"summary_text","text":"thought"}}`},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			var results []httpclient.WebSocketObservation
			e := webSocketEvidence{policy: &httpclient.ResponsesWebSocketPolicy{Observe: func(o httpclient.WebSocketObservation) { results = append(results, o) }}}
			e.event("response.created", []byte(`{"response":{"id":"r"}}`))
			e.event(tc.typ, []byte(tc.body))
			require.Empty(t, results)
			e.event("response.done", []byte(`{"response":{"id":"r","status":"completed","output":[]}}`))
			require.Equal(t, []httpclient.WebSocketObservation{{Stage: "model", Reason: "verified"}}, results)
		})
	}
}

func TestWebSocketEvidenceRequiresCompletedResponse(t *testing.T) {
	for _, status := range []string{"in_progress", "incomplete", "cancelled", "failed", ""} {
		var results []httpclient.WebSocketObservation
		e := webSocketEvidence{policy: &httpclient.ResponsesWebSocketPolicy{Probe: true, Observe: func(o httpclient.WebSocketObservation) { results = append(results, o) }}}
		e.event("response.created", []byte(`{"response":{"id":"r"}}`))
		e.event("response.custom_tool_call_input.delta", []byte(`{"response_id":"r","delta":"patch"}`))
		e.event("response.completed", []byte(`{"response":{"id":"r","status":"`+status+`","output":[{"type":"reasoning","encrypted_content":"opaque"}]}}`))
		require.Len(t, results, 1)
		require.NotEqual(t, "verified", results[0].Reason)
	}
}

func TestWebSocketEvidenceRejectsShellAndUnfinishedOutput(t *testing.T) {
	for _, output := range []string{
		`[]`,
		`[{"type":"message","content":[]}]`,
		`[{"type":"message","content":[{"type":"output_text","text":""}]}]`,
		`[{"type":"message","status":"in_progress","content":[{"type":"output_text","text":"partial"}]}]`,
		`[{"type":"function_call","name":"run"}]`,
		`[{"type":"function_call","call_id":"call","arguments":"{}"}]`,
		`[{"type":"custom_tool_call","name":"apply"}]`,
		`[{"type":"tool_search_call","execution":"client","call_id":"call"}]`,
		`[{"type":"reasoning","summary":[],"encrypted_content":""}]`,
		`[{"type":"reasoning","status":"incomplete","encrypted_content":"partial"}]`,
		`[{"type":"image_generation_call","status":"in_progress","result":"partial"}]`,
		`[{"type":"web_search_call","id":"search","status":"completed"}]`,
		`[{"type":"unknown","text":"not a supported output"}]`,
	} {
		t.Run(output, func(t *testing.T) {
			for _, itemDone := range []bool{false, true} {
				var results []httpclient.WebSocketObservation
				e := webSocketEvidence{policy: &httpclient.ResponsesWebSocketPolicy{Observe: func(o httpclient.WebSocketObservation) { results = append(results, o) }}}
				if itemDone && output != "[]" {
					e.event("response.output_item.done", []byte(`{"response_id":"r","item":`+output[1:len(output)-1]+`}`))
				}
				e.event("response.completed", []byte(`{"response":{"id":"r","status":"completed","usage":{"output_tokens":42},"output":`+output+`}}`))
				require.Equal(t, []httpclient.WebSocketObservation{{Stage: "model", Reason: "empty_output"}}, results)
			}
		})
	}
}

func TestWebSocketEvidenceRejectsConflictingResponseIDs(t *testing.T) {
	for _, events := range [][]struct{ typ, body string }{
		{{"response.created", `{"response":{"id":"a"}}`}, {"response.custom_tool_call_input.delta", `{"response_id":"b","delta":"patch"}`}},
		{{"response.created", `{"response":{"id":"a"}}`}, {"response.output_item.done", `{"response_id":"b","item":{"type":"reasoning","encrypted_content":"opaque"}}`}},
		{{"response.output_text.delta", `{"response_id":"b","delta":"answer"}`}},
		{{"response.output_text.delta", `{"response_id":"a","delta":"answer"}`}, {"response.reasoning_text.delta", `{"response_id":"b","delta":"thought"}`}},
		{{"response.output_text.delta", `{"response_id":"a","delta":"answer"}`}, {"response.in_progress", `{"response":{"id":"b"}}`}},
		{{"response.created", `{"response":{"id":"a"}}`}, {"response.created", `{"response":{"id":"b"}}`}, {"response.created", `{"response":{"id":"a"}}`}},
	} {
		var results []httpclient.WebSocketObservation
		e := webSocketEvidence{policy: &httpclient.ResponsesWebSocketPolicy{Observe: func(o httpclient.WebSocketObservation) { results = append(results, o) }}}
		for _, event := range events {
			e.event(event.typ, []byte(event.body))
		}
		e.event("response.completed", []byte(`{"response":{"id":"a","status":"completed","output":[{"type":"reasoning","encrypted_content":"opaque"}]}}`))
		require.Equal(t, []httpclient.WebSocketObservation{{Stage: "model", Reason: "model_failed"}}, results)
	}
}

func TestWebSocketEvidenceRejectsInvalidCompletionIdentityAndStatus(t *testing.T) {
	for _, body := range []string{
		`{"response":{"status":"completed","output":[]}}`,
		`{"response":{"id":null,"status":"completed","output":[]}}`,
		`{"response":{"id":42,"status":"completed","output":[]}}`,
		`{"response":{"id":true,"status":"completed","output":[]}}`,
		`{"response":{"id":{},"status":"completed","output":[]}}`,
		`{"response":{"id":[],"status":"completed","output":[]}}`,
		`{"response":{"id":"","status":"completed","output":[]}}`,
		`{"response":{"id":" r ","status":"completed","output":[]}}`,
		`{"response_id":42,"response":{"id":"r","status":"completed","output":[]}}`,
		`{"response":{"id":"r","status":"in_progress","output":[]}}`,
		`{"response":{"id":"r","status":"queued","output":[]}}`,
		`{"response":{"id":"r","status":"unknown","output":[]}}`,
		`{"response":{"id":"r","status":"","output":[]}}`,
		`{"response":{"id":"r","output":[]}}`,
	} {
		for _, typ := range []string{"response.completed", "response.done"} {
			for _, probe := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/probe=%t", typ, body, probe), func(t *testing.T) {
					var results []httpclient.WebSocketObservation
					e := webSocketEvidence{policy: &httpclient.ResponsesWebSocketPolicy{Probe: probe, Observe: func(o httpclient.WebSocketObservation) { results = append(results, o) }}}
					e.event("response.created", []byte(`{"response":{"id":"r"}}`))
					e.event("response.output_text.delta", []byte(`{"response_id":"r","delta":"real output"}`))
					e.event(typ, []byte(body))
					require.Equal(t, []httpclient.WebSocketObservation{{Stage: "model", Reason: "model_failed"}}, results)
				})
			}
		}
	}
}

func TestWebSocketEvidenceSeparatesBusinessFailuresFromTransportHealth(t *testing.T) {
	for _, tc := range []struct {
		name   string
		typ    string
		body   string
		reason string
		status int
	}{
		{"continuation rejection", "error", `{"status":400,"error":{"code":"previous_response_not_found"}}`, "", 400},
		{"statusless continuation rejection", "error", `{"code":"previous_response_not_found"}`, "", 0},
		{"failed continuation terminal", "response.failed", `{"response":{"error":{"code":"previous_response_not_found"}}}`, "", 0},
		{"ambiguous continuation terminal", "response.failed", `{"response":{"error":{"code":"other"},"error":{"code":"previous_response_not_found"}}}`, "", 0},
		{"ambiguous code with server failure", "response.failed", `{"status":503,"response":{"error":{"code":"other","code":"previous_response_not_found"}}}`, "model_failed", 503},
		{"business bad request", "error", `{"status":400,"error":{"code":"invalid_encrypted_content"}}`, "", 400},
		{"statusless invalid request", "error", `{"error":{"type":"invalid_request_error","code":"invalid_value"}}`, "", 0},
		{"statusless encrypted content", "error", `{"code":"invalid_encrypted_content"}`, "", 0},
		{"statusless context limit", "error", `{"error":{"code":"context_length_exceeded"}}`, "", 0},
		{"failed client request", "response.failed", `{"response":{"error":{"type":"invalid_request_error","code":"invalid_value"}}}`, "", 0},
		{"other client status", "error", `{"status":422,"error":{"code":"invalid_value"}}`, "", 422},
		{"rate limit", "error", `{"status":429,"error":{"code":"rate_limit_exceeded"}}`, "rate_limited", 429},
		{"statusless rate limit", "response.failed", `{"response":{"error":{"code":"rate_limit_exceeded"}}}`, "rate_limited", 0},
		{"statusless auth failure", "error", `{"error":{"code":"invalid_api_key"}}`, "auth_error", 0},
		{"unauthorized", "error", `{"status":401,"error":{"type":"invalid_request_error","code":"invalid_api_key"}}`, "auth_error", 401},
		{"forbidden", "error", `{"status":403,"error":{"code":"permission_denied"}}`, "auth_error", 403},
		{"failed rate limit", "response.failed", `{"response":{"error":{"status":429,"code":"rate_limit_exceeded"}}}`, "rate_limited", 429},
		{"nested auth status", "error", `{"error":{"status":401,"code":"previous_response_not_found"}}`, "auth_error", 401},
		{"nested rate status", "error", `{"error":{"status":429,"code":"previous_response_not_found"}}`, "rate_limited", 429},
		{"nested server status", "error", `{"error":{"status":503,"code":"previous_response_not_found"}}`, "model_failed", 503},
		{"server alias", "error", `{"status_code":503,"error":{"code":"previous_response_not_found"}}`, "model_failed", 503},
		{"alias conflict", "error", `{"status":400,"error":{"status_code":503,"code":"previous_response_not_found"}}`, "model_failed", 503},
		{"alias rate limit", "response.failed", `{"response":{"error":{"status_code":429,"code":"previous_response_not_found"}}}`, "rate_limited", 429},
		{"conflicting status", "error", `{"status":400,"error":{"status":503,"code":"previous_response_not_found"}}`, "model_failed", 503},
		{"409 conflicting server status", "error", `{"status":409,"error":{"status":503,"code":"previous_response_not_found"}}`, "model_failed", 503},
		{"409 conflicting server alias", "error", `{"status":409,"error":{"status_code":503,"code":"previous_response_not_found"}}`, "model_failed", 503},
		{"409 conflicting malformed status", "error", `{"status":409,"error":{"status":"503","code":"previous_response_not_found"}}`, "model_failed", 409},
		{"malformed status", "error", `{"error":{"status":"400","code":"previous_response_not_found"}}`, "model_failed", 0},
		{"server error", "error", `{"status":500,"error":{"type":"invalid_request_error"}}`, "model_failed", 500},
		{"service unavailable", "error", `{"status":503,"error":{"code":"unavailable"}}`, "model_failed", 503},
		{"unknown protocol failure", "error", `{"code":"unknown_failure"}`, "model_failed", 0},
		{"unknown failed terminal", "response.failed", `{"response":{"error":{"code":"server_error"}}}`, "model_failed", 0},
		{"output limit", "response.incomplete", `{"response":{"incomplete_details":{"reason":"max_output_tokens"}}}`, "", 0},
		{"content filter", "response.incomplete", `{"response":{"incomplete_details":{"reason":"content_filter"}}}`, "", 0},
		{"cancelled", "response.cancelled", `{"response":{"status":"cancelled"}}`, "", 0},
		{"canceled", "response.canceled", `{"response":{"status":"canceled"}}`, "", 0},
	} {
		for _, probe := range []bool{false, true} {
			mode := "traffic"
			if probe {
				mode = "probe"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				var observations []httpclient.WebSocketObservation
				policy := &httpclient.ResponsesWebSocketPolicy{Probe: probe, Observe: func(o httpclient.WebSocketObservation) {
					observations = append(observations, o)
				}}
				evidence := webSocketEvidence{policy: policy}
				evidence.event("response.completed", []byte(`{"response":{"id":"healthy","status":"completed","output":[{"type":"function_call","name":"run","call_id":"call"}]}}`))
				require.Equal(t, "verified", observations[0].Reason)
				evidence.event(tc.typ, []byte(tc.body))
				if probe {
					require.Len(t, observations, 2)
					require.Equal(t, "model_failed", observations[1].Reason)
					require.Equal(t, tc.status, observations[1].Status)
				} else if tc.reason == "" {
					require.Len(t, observations, 1, "business outcomes must leave an already verified route untouched")
				} else {
					require.Len(t, observations, 2)
					require.Equal(t, tc.reason, observations[1].Reason)
					require.Equal(t, tc.status, observations[1].Status)
				}
			})
		}
	}
}

func TestWebSocketEvidenceEmbeddedTerminalsMatchDedicatedEvents(t *testing.T) {
	for _, tc := range []struct {
		status string
		error  string
		reason string
		code   int
	}{
		{"incomplete", "", "", 0},
		{"cancelled", "", "", 0},
		{"canceled", "", "", 0},
		{"failed", `,"error":{"code":"previous_response_not_found"}`, "", 0},
		{"failed", `,"error":{"type":"invalid_request_error"}`, "", 0},
		{"failed", `,"error":{"code":"server_error","status":503}`, "model_failed", 503},
		{"failed", `,"error":{"code":"rate_limit_exceeded","status":429}`, "rate_limited", 429},
	} {
		for _, eventType := range []string{"response." + tc.status, "response.completed", "response.done"} {
			for _, probe := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/%s/probe=%t", eventType, tc.status, tc.reason, probe), func(t *testing.T) {
					var results []httpclient.WebSocketObservation
					evidence := webSocketEvidence{policy: &httpclient.ResponsesWebSocketPolicy{Probe: probe, Observe: func(o httpclient.WebSocketObservation) { results = append(results, o) }}}
					evidence.event(eventType, []byte(`{"response":{"id":"r","status":"`+tc.status+`","output":[]`+tc.error+`}}`))
					if !probe && tc.reason == "" {
						require.Empty(t, results)
						return
					}
					require.Len(t, results, 1)
					reason := tc.reason
					if probe {
						reason = "model_failed"
					}
					require.Equal(t, reason, results[0].Reason)
					require.Equal(t, tc.code, results[0].Status)
				})
			}
		}
	}
}

func TestWebSocketHandshakeBudgetUsesSavedHTTPAddress(t *testing.T) {
	var handshakes, posts atomic.Int32
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handshakes.Add(1); <-r.Context().Done() }))
	defer ws.Close()
	httpEndpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/custom/responses", r.URL.Path)
		posts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"one\",\"status\":\"completed\",\"output\":[]}}\n\n"))
	}))
	defer httpEndpoint.Close()
	cli := httpclient.NewHttpClientWithClient(ws.Client())
	e := NewTransportExecutor(cli, NewWebSocketExecutor(cli), false)
	ctx := shared.WithResponsesWebSocket(t.Context())
	req := &httpclient.Request{Method: "POST", URL: ws.URL, Body: []byte(`{"model":"test","input":"hello"}`), ResponsesWebSocket: &httpclient.ResponsesWebSocketPolicy{HandshakeTimeout: 100 * time.Millisecond, HTTPURL: httpEndpoint.URL + "/custom/responses"}}
	start := time.Now()
	st, err := e.DoStream(ctx, req)
	require.NoError(t, err)
	for st.Next() {
	}
	require.NoError(t, st.Err())
	require.NoError(t, st.Close())
	require.Less(t, time.Since(start), 3*time.Second)
	require.EqualValues(t, 1, handshakes.Load())
	require.EqualValues(t, 1, posts.Load())
}
