package responses

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/internal/pkg/xtest"
	"github.com/looplj/axonhub/llm/streams"
)

func BenchmarkResponsesToolStream(b *testing.B) {
	events := toolStreamEvents()
	in, out := NewInboundTransformer(), new(OutboundTransformer)
	b.ReportAllocs()
	for b.Loop() {
		unified, err := out.TransformStream(b.Context(), nil, streams.SliceStream(events))
		if err != nil {
			b.Fatal(err)
		}
		wire, err := in.TransformStream(b.Context(), unified)
		if err != nil {
			b.Fatal(err)
		}
		var last *httpclient.StreamEvent
		for wire.Next() {
			last = wire.Current()
		}
		if err = wire.Err(); err != nil || last == nil || len(last.Data) < 1024*256 {
			b.Fatalf("incomplete tool stream: %v", err)
		}
		if err = wire.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func toolStreamEvents() []*httpclient.StreamEvent {
	events := []*httpclient.StreamEvent{{Data: []byte(`{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","name":"apply","id":"t","call_id":"edit","input":""}}`)}}
	delta := []byte(`{"type":"response.custom_tool_call_input.delta","output_index":0,"item_id":"t","delta":"` + strings.Repeat("a", 256) + `"}`)
	for range 1024 {
		events = append(events, &httpclient.StreamEvent{Data: delta})
	}
	events = append(events, &httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[]}}`)})
	return events
}

// Keep the same parser and events on both paths to isolate the cost of
// retaining a private copy of every event until the terminal arrives.
func BenchmarkResponsesEventBuffer(b *testing.B) {
	events := toolStreamEvents()
	for _, mode := range []string{"buffered", "incremental"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				source := streams.SliceStream(events)
				var body []byte
				var err error
				if mode == "buffered" {
					chunks := make([]*httpclient.StreamEvent, 0, 16)
					for source.Next() {
						ev := *source.Current()
						ev.Data = bytes.Clone(ev.Data)
						chunks = append(chunks, &ev)
					}
					body, _, err = AggregateStreamChunks(b.Context(), chunks)
				} else {
					body, err = AggregateStream(b.Context(), source)
				}
				if err != nil || len(body) < 1024*256 {
					b.Fatalf("unexpected result: %d bytes, %v", len(body), err)
				}
			}
		})
	}
}

func TestNativeToolAggregation(t *testing.T) {
	const message = `{"id":"m","type":"message","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"hello"}]}`
	const messageDone = `{"type":"response.output_item.done","output_index":0,"item":` + message + `}`
	const search = `{"type":"tool_search_call","id":"ts","call_id":"find","execution":"client","arguments":{"query":"mail"},"status":"completed"}`
	const custom = `{"type":"custom_tool_call","id":"ct","call_id":"edit","namespace":"editor","name":"apply","input":"patch\\n","encrypted_content":"blob","status":"completed"}`
	const opaque = `{"type":"future_call","id":"z","payload":{"n":1234567890123456789}}`
	for _, tt := range []struct {
		name     string
		events   []string
		terminal string
		want     string
	}{
		{"terminal", nil, "[" + search + "," + custom + "," + opaque + "]", "[" + search + "," + custom + "," + opaque + "]"},
		{"sparse message", []string{messageDone}, `[{"type":"message","id":"m","status":"completed"}]`, "[" + message + "]"},
		{"message phase", []string{messageDone}, "[]", "[" + message + "]"},
		{"explicit empty content", []string{messageDone}, `[{"type":"message","id":"m","content":[]}]`,
			`[{"id":"m","type":"message","role":"assistant","status":"completed","phase":"final_answer","content":[]}]`},
		{"explicit null content", []string{messageDone}, `[{"type":"message","id":"m","content":null}]`,
			`[{"id":"m","type":"message","role":"assistant","status":"completed","phase":"final_answer","content":null}]`},
		{"different message", []string{messageDone}, `[{"type":"message","id":"other"}]`, `[{"type":"message","id":"other"}]`},
		{"late function identity", []string{
			`{"type":"response.output_item.added","output_index":0,"item":{"id":"f","type":"function_call","call_id":"c","arguments":""}}`,
			`{"type":"response.function_call_arguments.done","output_index":0,"item_id":"f","name":"read","namespace":"fs","arguments":"{}"}`,
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"f","status":"completed"}}`,
		}, "[]", `[{"id":"f","type":"function_call","call_id":"c","name":"read","namespace":"fs","arguments":"{}","status":"completed"}]`},
		{"different indexes", []string{
			`{"type":"response.output_item.done","output_index":1,"item":` + custom + `}`,
		}, "[" + search + "]", "[" + search + "," + custom + "]"},
		{"done", []string{
			`{"type":"response.output_item.done","output_index":1,"item":` + custom + `}`,
			`{"type":"response.output_item.done","output_index":0,"item":` + search + `}`,
			`{"type":"response.output_item.done","output_index":0,"item":` + search + `}`,
		}, `[{"type":"tool_search_call","id":"ts","status":"completed"}]`, "[" + search + "," + custom + "]"},
		{"delta", []string{
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"f","call_id":"c","name":"read","namespace":"fs","arguments":"","encrypted_content":"blob","encrypted_function_args":[]}}`,
			`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{"}`,
			`{"type":"response.function_call_arguments.delta","item_id":"f","delta":"}"}`,
		}, "[]", `[{"type":"function_call","id":"f","call_id":"c","name":"read","namespace":"fs","arguments":"{}","status":"completed","encrypted_content":"blob","encrypted_function_args":[]}]`},
		{"explicit null", []string{
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"f","call_id":"c","name":"read","arguments":"{}","encrypted_function_args":["a"]}}`,
		}, `[{"id":"f","type":"function_call","encrypted_function_args":null}]`, `[{"id":"f","type":"function_call","call_id":"c","name":"read","arguments":"{}","encrypted_function_args":null}]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agg := NewStreamAggregation()
			for _, ev := range tt.events {
				agg.Add(t.Context(), &httpclient.StreamEvent{Data: []byte(ev)})
			}
			agg.Add(t.Context(), &httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":{"id":"r","status":"completed","output":` + tt.terminal + `}}`)})
			body, meta, err := agg.Result()
			require.NoError(t, err)
			require.True(t, meta.Completed)
			var resp struct {
				Output json.RawMessage `json:"output"`
			}
			require.NoError(t, json.Unmarshal(body, &resp))
			require.JSONEq(t, tt.want, string(resp.Output))
		})
	}
}

func TestSparseAggregationKeepsLiteralCode(t *testing.T) {
	agg := NewStreamAggregation()
	for _, event := range []string{
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"m","role":"assistant","status":"completed","content":[{"type":"output_text","text":"<div>&</div>"}]}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"f","name":"run","call_id":"c","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"f","delta":"{\"html\":\"<div>&</div>\"}"}`,
		`{"type":"response.completed","response":{"id":"r","status":"completed","output":[{"id":"m","type":"message"},{"id":"f","type":"function_call"}]}}`,
	} {
		agg.Add(t.Context(), &httpclient.StreamEvent{Data: []byte(event)})
	}
	body, meta, err := agg.Result()
	require.NoError(t, err)
	require.True(t, meta.Completed)
	require.Equal(t, `"<div>&</div>"`, gjson.GetBytes(body, "output.0.content.0.text").Raw)
	require.Equal(t, `"{\"html\":\"<div>&</div>\"}"`, gjson.GetBytes(body, "output.1.arguments").Raw)
}

func TestSparseMessagePhaseAndRole(t *testing.T) {
	const added = `{"type":"response.output_item.added","output_index":0,"item":{"id":"m","type":"message","role":"assistant","phase":"commentary","content":[]}}`
	const done = `{"type":"response.output_item.done","output_index":0,"item":{"id":"m","type":"message","status":"completed","content":[{"type":"output_text","text":"hello"}]}}`
	const terminal = `{"status":"completed","output":[]}`
	var history HistoryOutput
	agg := NewStreamAggregation()
	for _, event := range []string{added, done} {
		agg.Add(t.Context(), &httpclient.StreamEvent{Data: []byte(event)})
		history.Observe(gjson.Get(event, "type").Str, []byte(event), func(int) bool { return true })
	}
	agg.Add(t.Context(), &httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":` + terminal + `}`)})
	body, _, err := agg.Result()
	require.NoError(t, err)
	replay, ok := history.Complete([]byte(terminal))
	require.True(t, ok)
	for _, result := range [][]byte{body, replay} {
		require.Equal(t, "commentary", gjson.GetBytes(result, "output.0.phase").Str)
		require.Equal(t, "assistant", gjson.GetBytes(result, "output.0.role").Str)
		require.Equal(t, "hello", gjson.GetBytes(result, "output.0.content.0.text").Str)
	}

	var late HistoryOutput
	retain := func(int) bool { return true }
	late.Observe("response.output_item.added", []byte(added), retain)
	late.Observe("response.output_item.done", []byte(`{"output_index":0,"item":{"id":"m","type":"message"}}`), retain)
	fromTerminal, ok := late.Complete([]byte(`{"status":"completed","output":[` + gjson.Get(done, "item").Raw + `]}`))
	require.True(t, ok)
	require.JSONEq(t, string(replay), string(fromTerminal))
}

func TestFunctionArgumentCompletion(t *testing.T) {
	for _, tt := range []struct {
		name, final string
		valid       bool
	}{
		{"equivalent", `{"b":2, "a":1}`, true},
		{"conflicting", `{"a":1,"b":3}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			encoded, err := json.Marshal(tt.final)
			require.NoError(t, err)
			agg := NewStreamAggregation()
			var history HistoryOutput
			for _, event := range []string{
				`{"type":"response.output_item.added","output_index":0,"item":{"id":"f","type":"function_call","call_id":"c","name":"read","arguments":""}}`,
				`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"f","delta":"{\"a\":1,\"b\":2}"}`,
				`{"type":"response.function_call_arguments.done","output_index":0,"item_id":"f","arguments":` + string(encoded) + `}`,
			} {
				agg.Add(t.Context(), &httpclient.StreamEvent{Data: []byte(event)})
				history.Observe(gjson.Get(event, "type").Str, []byte(event), func(int) bool { return true })
			}
			const terminal = `{"status":"completed","output":[]}`
			agg.Add(t.Context(), &httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":` + terminal + `}`)})
			body, _, err := agg.Result()
			replay, ok := history.Complete([]byte(terminal))
			if !tt.valid {
				require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
				require.False(t, ok)
				return
			}
			require.NoError(t, err)
			require.True(t, ok)
			for _, result := range [][]byte{body, replay} {
				require.JSONEq(t, tt.final, gjson.GetBytes(result, "output.0.arguments").Str)
			}
		})
	}
}

func TestHistoryOutputTextAndCallDeltas(t *testing.T) {
	var proof HistoryOutput
	retain := func(int) bool { return true }
	proof.Observe("response.output_item.added", []byte(`{"output_index":0,"item":{"id":"m","type":"message","role":"assistant","status":"in_progress","content":[]}}`), retain)
	proof.Observe("response.output_text.delta", []byte(`{"output_index":0,"item_id":"m","delta":"hello"}`), retain)
	proof.Observe("response.output_item.added", []byte(`{"output_index":1,"item":{"id":"f","type":"function_call","name":"read","call_id":"c","arguments":"","encrypted_function_args":[]}}`), retain)
	proof.Observe("response.function_call_arguments.delta", []byte(`{"output_index":1,"item_id":"f","delta":"{}"}`), retain)
	result, ok := proof.Complete([]byte(`{"status":"completed","output":[]}`))
	require.True(t, ok)
	require.JSONEq(t, `{"status":"completed","output":[{"type":"message","id":"m","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello"}]},{"id":"f","type":"function_call","name":"read","call_id":"c","arguments":"{}","encrypted_function_args":[]}]}`, string(result))
	sparse, ok := proof.Complete([]byte(`{"status":"completed","output":[{"id":"m","type":"message"}]}`))
	require.True(t, ok)
	require.JSONEq(t, string(result), string(sparse))
	_, ok = proof.Complete([]byte(`{"status":"completed","output":[{"id":"m","type":"message","content":null}]}`))
	require.False(t, ok)
}

func TestNativeToolHistoryOmittedFields(t *testing.T) {
	const added = `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"f","name":"read","call_id":"c","arguments":"","encrypted_function_args":[]}}`
	const delta = `{"type":"response.function_call_arguments.delta","item_id":"f","output_index":0,"delta":"{}"}`
	const done = `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"f","status":"completed"}}`
	const want = `{"type":"function_call","id":"f","name":"read","call_id":"c","arguments":"{}","encrypted_function_args":[],"status":"completed"}`
	var proof HistoryOutput
	for _, event := range []string{added, delta, done, done} {
		proof.Observe(gjson.Get(event, "type").String(), []byte(event), func(int) bool { return true })
	}
	repaired, ok := proof.Complete([]byte(`{"status":"completed","output":[]}`))
	require.True(t, ok)
	require.JSONEq(t, want, gjson.GetBytes(repaired, "output.0").Raw)
	var digest HistoryOutput
	digest.Observe("response.output_item.added", []byte(added), nil)
	require.False(t, digest.Covers(gjson.Parse(`[{"id":"f","type":"function_call","call_id":"c","name":"read","arguments":"{}"}]`)))
	require.True(t, digest.Covers(gjson.Parse("["+want+"]")))
}

func TestSparseTerminalKeepsEarlierMessage(t *testing.T) {
	const message = `{"id":"m","type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}`
	const call = `{"id":"f","type":"function_call","name":"read","call_id":"c","arguments":"{}"}`
	var h HistoryOutput
	for i, raw := range []string{message, call} {
		h.Observe("response.output_item.done", []byte(`{"output_index":`+strconv.Itoa(i)+`,"item":`+raw+`}`), func(int) bool { return true })
	}
	body, ok := h.Complete([]byte(`{"output":[` + call + `]}`))
	require.True(t, ok)
	require.JSONEq(t, `{"output":[`+message+","+call+`]}`, string(body))
	body, ok = h.Complete([]byte(`{"output":[{"type":"message","id":"m"},` + call + `]}`))
	require.True(t, ok)
	require.JSONEq(t, `{"output":[`+message+","+call+`]}`, string(body))
	_, ok = h.Complete([]byte(`{"output":[{"type":"message","id":"m","content":[]},` + call + `]}`))
	require.False(t, ok)
}

func TestNativeToolIncompleteReconstruction(t *testing.T) {
	for _, evt := range []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","id":"f","call_id":"c","name":"apply"}}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"f","call_id":"c","name":"read","arguments":"{}"}}`,
	} {
		_, _, err := AggregateStreamChunks(t.Context(), []*httpclient.StreamEvent{
			{Data: []byte(evt)}, {Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[]}}`)},
		})
		require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
	}
	for _, extra := range []string{
		`{"type":"response.function_call_arguments.done","output_index":0,"item_id":"f","name":"other","arguments":"{}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"f","call_id":"c","name":"read"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"f","delta":"{"}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"another","delta":"{}"}`,
	} {
		_, _, err := AggregateStreamChunks(t.Context(), []*httpclient.StreamEvent{
			{Data: []byte(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","name":"read","id":"f","call_id":"c","arguments":""}}`)},
			{Data: []byte(extra)},
			{Data: []byte(`{"type":"response.completed","response":{"id":"r","status":"completed","output":[]}}`)},
		})
		require.ErrorIs(t, err, httpclient.ErrRequestMayHaveExecuted)
	}
}

func TestAggregateStreamChunks(t *testing.T) {
	tests := []struct {
		name      string
		chunks    []*httpclient.StreamEvent
		assertErr assert.ErrorAssertionFunc
	}{
		{
			name:   "empty chunks",
			chunks: []*httpclient.StreamEvent{},
			assertErr: func(t assert.TestingT, err error, args ...any) bool {
				return assert.ErrorContains(t, err, "empty stream chunks")
			},
		},
		{
			name:   "nil chunks",
			chunks: nil,
			assertErr: func(t assert.TestingT, err error, args ...any) bool {
				return assert.ErrorContains(t, err, "empty stream chunks")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := AggregateStreamChunks(t.Context(), tt.chunks)
			tt.assertErr(t, err)
		})
	}
}

func TestAggregateStreamChunks_CancelledFallbackUsesCanonicalStatus(t *testing.T) {
	resultBytes, _, err := AggregateStreamChunks(t.Context(), []*httpclient.StreamEvent{
		{Type: "response.cancelled", Data: []byte(`{"type":"response.cancelled","response":{"id":"resp_canceled","object":"response","created_at":1700000000,"model":"gpt-5","output":[]}}`)},
	})
	require.NoError(t, err)

	var body Response
	require.NoError(t, json.Unmarshal(resultBytes, &body))
	require.NotNil(t, body.Status)
	require.Equal(t, "canceled", *body.Status)
}

func TestAggregateStreamChunks_TerminalUsageIsExplicitFinal(t *testing.T) {
	for _, terminal := range []string{"response.completed", "response.failed", "response.incomplete", "response.cancelled"} {
		t.Run(terminal, func(t *testing.T) {
			for _, usage := range []struct {
				name   string
				input  int64
				output int64
			}{
				{name: "nonzero", input: 12, output: 34},
				{name: "zero"},
			} {
				t.Run(usage.name, func(t *testing.T) {
					_, meta, err := AggregateStreamChunks(t.Context(), []*httpclient.StreamEvent{{
						Type: terminal,
						Data: []byte(`{"type":"` + terminal + `","response":{"id":"resp","status":"failed","usage":{"input_tokens":` + strconv.FormatInt(usage.input, 10) + `,"output_tokens":` + strconv.FormatInt(usage.output, 10) + `,"total_tokens":` + strconv.FormatInt(usage.input+usage.output, 10) + `}}}`),
					}})
					require.NoError(t, err)
					require.Equal(t, llm.AccountingEvidenceExplicitFinal, meta.AccountingEvidence)
					require.Equal(t, usage.input+usage.output, meta.Usage.TotalTokens)
				})
			}
		})
	}
}

func TestAggregateContinuationFailureDoesNotPromoteIntermediateUsage(t *testing.T) {
	for _, terminal := range []string{"response.failed", "response.completed", "response.done"} {
		for _, usage := range []struct {
			name       string
			fields     string
			final      bool
			finalTotal int64
		}{
			{"missing", "", false, 0},
			{"null", `,"usage":null`, false, 0},
			{"authoritative zero", `,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}`, true, 0},
			{"authoritative nonzero", `,"usage":{"input_tokens":20,"output_tokens":3,"total_tokens":23}`, true, 23},
		} {
			t.Run(terminal+"/"+usage.name, func(t *testing.T) {
				aggregation := NewStreamAggregation()
				for _, data := range []string{
					`{"type":"response.created","response":{"id":"refused","model":"fixture","usage":{"input_tokens":10,"output_tokens":1,"total_tokens":11}}}`,
					`{"type":"response.in_progress","response":{"id":"refused","usage":{"input_tokens":12,"output_tokens":2,"total_tokens":14}}}`,
					`{"type":"` + terminal + `","response":{"id":"refused","status":"failed","error":{"code":"previous_response_not_found","message":"context missing"},"output":[]` + usage.fields + `}}`,
				} {
					aggregation.Add(t.Context(), &httpclient.StreamEvent{Data: []byte(data)})
				}
				body, meta, err := aggregation.Result()
				require.NoError(t, err)
				require.Equal(t, "failed", meta.Status)
				require.False(t, meta.Completed)
				require.NotNil(t, meta.Usage)
				require.Equal(t, "previous_response_not_found", gjson.GetBytes(body, "error.code").Str)
				if usage.final {
					require.Equal(t, llm.AccountingEvidenceExplicitFinal, meta.AccountingEvidence)
					require.Equal(t, usage.finalTotal, meta.Usage.TotalTokens)
					require.Equal(t, usage.finalTotal, gjson.GetBytes(body, "usage.total_tokens").Int())
				} else {
					require.Equal(t, llm.AccountingEvidenceUnavailable, meta.AccountingEvidence)
					require.Equal(t, int64(14), meta.Usage.TotalTokens, "retain intermediate counters for diagnosis")
					require.False(t, gjson.GetBytes(body, "usage").Exists(), "non-streaming clients must not receive intermediate counters as a final receipt")
					response, err := new(OutboundTransformer).TransformResponse(t.Context(), &httpclient.Response{StatusCode: 200, Body: body})
					require.NoError(t, err)
					require.Nil(t, response.Usage, "conversion must not reintroduce a chargeable receipt")
				}
			})
		}
	}
}

func TestAggregateFailedResponsePreservesErrorStatus(t *testing.T) {
	for _, terminal := range []string{"response.failed", "response.completed", "response.done"} {
		for _, tc := range []struct {
			name   string
			top    string
			nested string
			status int64
		}{
			{"statusless continuation", "", "", 400},
			{"top unauthorized", `,"status":401`, "", 401},
			{"top rate limit alias", `,"status_code":429`, "", 429},
			{"top service unavailable", `,"status":503`, "", 503},
			{"nested unauthorized", "", `,"status":401`, 401},
			{"nested rate limit alias", "", `,"status_code":429`, 429},
			{"nested service unavailable", "", `,"status":503`, 503},
			{"same alias status", `,"status":429,"status_code":429`, `,"status":429,"status_code":429`, 429},
			{"top conflicts with nested", `,"status":400`, `,"status_code":503`, 503},
			{"alias conflicts with nested", `,"status_code":401`, `,"status":400`, 401},
			{"malformed nested status", "", `,"status":"503"`, 502},
			{"malformed nested alias", "", `,"status_code":"401"`, 502},
			{"malformed top status", `,"status":"503"`, "", 502},
			{"malformed top alias", `,"status_code":"401"`, "", 502},
			{"malformed mixed with 400", `,"status":"503"`, `,"status_code":400`, 502},
			{"malformed mixed with real failure", `,"status":"400"`, `,"status_code":503`, 503},
			{"null nested status", "", `,"status":null`, 502},
			{"true 502", "", `,"status_code":502`, 502},
		} {
			t.Run(terminal+"/"+tc.name, func(t *testing.T) {
				aggregation := NewStreamAggregation()
				for _, data := range []string{
					`{"type":"response.created","response":{"id":"refused","model":"fixture"}}`,
					fmt.Sprintf(`{"type":%q%s,"response":{"id":"refused","status":"failed","error":{"type":"invalid_request_error","code":"previous_response_not_found","message":"original detail"%s},"output":[]}}`, terminal, tc.top, tc.nested),
				} {
					aggregation.Add(t.Context(), &httpclient.StreamEvent{Data: []byte(data)})
				}
				body, meta, err := aggregation.Result()
				require.NoError(t, err)
				require.Equal(t, "failed", meta.Status, "malformed error status must not discard the terminal")
				if tc.name == "statusless continuation" {
					require.False(t, gjson.GetBytes(body, "error.status").Exists(), "an absent upstream status must remain absent")
				} else {
					require.Equal(t, tc.status, gjson.GetBytes(body, "error.status").Int())
				}
				require.Equal(t, "previous_response_not_found", gjson.GetBytes(body, "error.code").Str)
				require.Equal(t, "original detail", gjson.GetBytes(body, "error.message").Str)
				response, err := new(OutboundTransformer).TransformResponse(t.Context(), &httpclient.Response{StatusCode: 200, Body: body})
				require.NoError(t, err)
				require.NotNil(t, response.Error)
				require.Equal(t, int(tc.status), response.Error.StatusCode, "downstream classification must retain the aggregate status")
			})
		}
	}
}

func TestAggregateStreamChunks_MissingTerminalUsageIsUnavailable(t *testing.T) {
	body, meta, err := AggregateStreamChunks(t.Context(), []*httpclient.StreamEvent{
		{Type: "response.in_progress", Data: []byte(`{"type":"response.in_progress","response":{"id":"resp","usage":{"input_tokens":12,"output_tokens":34,"total_tokens":46}}}`)},
		{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"resp","status":"completed"}}`)},
	})
	require.NoError(t, err)
	require.Equal(t, llm.AccountingEvidenceUnavailable, meta.AccountingEvidence)
	require.NotNil(t, meta.Usage)
	require.Equal(t, int64(46), gjson.GetBytes(body, "usage.total_tokens").Int(), "ordinary success keeps its existing usage contract")
}

func TestAggregateStreamChunks_CompletedEventPreservesResponseSnapshot(t *testing.T) {
	tests := []struct {
		name   string
		fields string
		status string
	}{
		{"no status", "", "completed"},
		{"empty status", `,"status":""`, "completed"},
		{"stale in-progress status", `,"status":"in_progress"`, "completed"},
		{"completed", `,"status":"completed"`, "completed"},
		{"incomplete", `,"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}`, "incomplete"},
		{"content filter", `,"status":"incomplete","incomplete_details":{"reason":"content_filter"}`, "incomplete"},
		{"failed", `,"status":"failed","error":{"type":"server_error","code":"provider_error","message":"provider failed"}`, "failed"},
		{"canceled", `,"status":"canceled"`, "canceled"},
		{"canceled", `,"status":"canceled"`, "canceled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snapshot := `{"id":"resp_terminal","model":"gpt-5","created_at":1700000001,"previous_response_id":"resp_previous","output":[],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}` + tt.fields + `}`
			body, meta, err := AggregateStreamChunks(t.Context(), []*httpclient.StreamEvent{
				{Type: "response.completed", Data: []byte(`{"type":"response.completed","response":` + snapshot + `}`)},
			})
			require.NoError(t, err)
			var expected, actual Response
			require.NoError(t, json.Unmarshal([]byte(snapshot), &expected))
			require.NoError(t, json.Unmarshal(body, &actual))
			require.NotNil(t, actual.Status)
			require.Equal(t, tt.status, *actual.Status)
			require.Equal(t, expected.ID, actual.ID)
			require.Equal(t, expected.Model, actual.Model)
			require.Equal(t, expected.CreatedAt, actual.CreatedAt)
			require.Equal(t, expected.PreviousResponseID, actual.PreviousResponseID)
			require.Equal(t, expected.Error, actual.Error)
			require.Equal(t, expected.IncompleteDetails, actual.IncompleteDetails)
			require.Equal(t, expected.Usage, actual.Usage)
			require.Equal(t, expected.ID, meta.ID)
			require.Equal(t, expected.Usage.ToUsage(), meta.Usage)
		})
	}
}

func TestAggregateStreamChunks_CancelledSnapshotPreservesStatus(t *testing.T) {
	resultBytes, _, err := AggregateStreamChunks(t.Context(), []*httpclient.StreamEvent{
		{Type: "response.created", Data: []byte(`{"type":"response.created","response":{"id":"resp_canceled","object":"response","created_at":1700000000,"model":"gpt-5","status":"in_progress","output":[]}}`)},
		{Type: "response.cancelled", Data: []byte(`{"type":"response.cancelled","response":{"id":"resp_canceled","object":"response","created_at":1700000001,"model":"gpt-5-codex","status":"canceled","output":[]}}`)},
	})
	require.NoError(t, err)

	var body Response
	require.NoError(t, json.Unmarshal(resultBytes, &body))
	require.Equal(t, "resp_canceled", body.ID)
	require.Equal(t, "gpt-5-codex", body.Model)
	require.Equal(t, int64(1700000001), body.CreatedAt)
	require.NotNil(t, body.Status)
	require.Equal(t, "canceled", *body.Status)
}

func TestAggregateStreamChunks_WithTestData(t *testing.T) {
	tests := []struct {
		name             string
		streamFile       string
		expectedFile     string
		expectedMetaID   string
		expectedHasUsage bool
	}{
		{
			name:             "tool stream with text and multiple function calls",
			streamFile:       "tool-2.stream.jsonl",
			expectedFile:     "tool-2.response.json",
			expectedMetaID:   "resp_020592949fb9ce090069355e9a54788196911d78a6360a88f2",
			expectedHasUsage: true,
		},
		{
			name:             "custom tool call stream",
			streamFile:       "custom_tool.stream.jsonl",
			expectedFile:     "custom_tool.stream.response.json",
			expectedMetaID:   "resp_custom_tool_stream_001",
			expectedHasUsage: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Load the stream test data
			chunks, err := xtest.LoadStreamChunks(t, tt.streamFile)
			require.NoError(t, err)
			require.NotEmpty(t, chunks)

			// Aggregate the chunks
			resultBytes, meta, err := AggregateStreamChunks(t.Context(), chunks)
			require.NoError(t, err)
			require.NotNil(t, resultBytes)

			// Parse the actual result
			var actual Response

			err = json.Unmarshal(resultBytes, &actual)
			require.NoError(t, err)

			// Load expected response
			var expected Response

			err = xtest.LoadTestData(t, tt.expectedFile, &expected)
			require.NoError(t, err)

			// Compare using xtest.Equal with cmp.Diff output on mismatch
			if !xtest.Equal(expected, actual) {
				t.Fatalf("response mismatch:\n%s", cmp.Diff(expected, actual))
			}

			// Verify meta
			require.Equal(t, tt.expectedMetaID, meta.ID)

			if tt.expectedHasUsage {
				require.NotNil(t, meta.Usage)
			}
		})
	}
}

func TestAggregateStreamChunks_BasicEvents(t *testing.T) {
	// Create basic stream events for a simple text response
	chunks := []*httpclient.StreamEvent{
		{
			Type: "response.created",
			Data: []byte(`{
				"type": "response.created",
				"sequence_number": 0,
				"response": {
					"id": "resp_test_123",
					"object": "response",
					"created_at": 1700000000,
					"model": "gpt-4o",
					"status": "in_progress",
					"output": []
				}
			}`),
		},
		{
			Type: "response.output_item.added",
			Data: []byte(`{
				"type": "response.output_item.added",
				"sequence_number": 1,
				"output_index": 0,
				"item": {
					"id": "msg_test_456",
					"type": "message",
					"status": "in_progress",
					"role": "assistant"
				}
			}`),
		},
		{
			Type: "response.content_part.added",
			Data: []byte(`{
				"type": "response.content_part.added",
				"sequence_number": 2,
				"item_id": "msg_test_456",
				"output_index": 0,
				"content_index": 0,
				"part": {
					"type": "output_text",
					"text": ""
				}
			}`),
		},
		{
			Type: "response.output_text.delta",
			Data: []byte(`{
				"type": "response.output_text.delta",
				"sequence_number": 3,
				"item_id": "msg_test_456",
				"output_index": 0,
				"content_index": 0,
				"delta": "Hello"
			}`),
		},
		{
			Type: "response.output_text.delta",
			Data: []byte(`{
				"type": "response.output_text.delta",
				"sequence_number": 4,
				"item_id": "msg_test_456",
				"output_index": 0,
				"content_index": 0,
				"delta": " World!"
			}`),
		},
		{
			Type: "response.output_text.done",
			Data: []byte(`{
				"type": "response.output_text.done",
				"sequence_number": 5,
				"item_id": "msg_test_456",
				"output_index": 0,
				"content_index": 0,
				"text": "Hello World!"
			}`),
		},
		{
			Type: "response.output_item.done",
			Data: []byte(`{
				"type": "response.output_item.done",
				"sequence_number": 6,
				"output_index": 0,
				"item": {
					"id": "msg_test_456",
					"type": "message",
					"status": "completed",
					"role": "assistant"
				}
			}`),
		},
		{
			Type: "response.completed",
			Data: []byte(`{
				"type": "response.completed",
				"sequence_number": 7,
				"response": {
					"id": "resp_test_123",
					"object": "response",
					"created_at": 1700000000,
					"model": "gpt-4o",
					"status": "completed",
					"output": [],
					"usage": {
						"input_tokens": 10,
						"output_tokens": 5,
						"total_tokens": 15
					}
				}
			}`),
		},
	}

	// Aggregate the chunks
	resultBytes, meta, err := AggregateStreamChunks(t.Context(), chunks)
	require.NoError(t, err)
	require.NotNil(t, resultBytes)

	// Parse the result
	var resp Response

	err = json.Unmarshal(resultBytes, &resp)
	require.NoError(t, err)

	// Verify response
	require.Equal(t, "response", resp.Object)
	require.Equal(t, "resp_test_123", resp.ID)
	require.Equal(t, "gpt-4o", resp.Model)
	require.NotNil(t, resp.Status)
	require.Equal(t, "completed", *resp.Status)

	// Verify output items
	require.Len(t, resp.Output, 1)
	output := resp.Output[0]
	require.Equal(t, "message", output.Type)
	require.Equal(t, "assistant", output.Role)
	require.NotEmpty(t, output.GetContentItems())
	require.Equal(t, "Hello World!", output.GetContentItems()[0].Text)

	// Verify usage
	require.NotNil(t, resp.Usage)
	require.Equal(t, int64(10), resp.Usage.InputTokens)
	require.Equal(t, int64(5), resp.Usage.OutputTokens)
	require.Equal(t, int64(15), resp.Usage.TotalTokens)

	// Verify meta
	require.Equal(t, "resp_test_123", meta.ID)
	require.NotNil(t, meta.Usage)
	require.Equal(t, int64(10), meta.Usage.PromptTokens)
	require.Equal(t, int64(5), meta.Usage.CompletionTokens)
}

func TestAggregateStreamChunks_PreservesAnnotationsFromFinalOutputItem(t *testing.T) {
	chunks := []*httpclient.StreamEvent{
		{
			Type: "response.created",
			Data: []byte(`{
				"type": "response.created",
				"sequence_number": 0,
				"response": {
					"id": "resp_annotations_123",
					"object": "response",
					"created_at": 1700000000,
					"model": "gpt-4o-search-preview",
					"status": "in_progress",
					"output": []
				}
			}`),
		},
		{
			Type: "response.output_item.added",
			Data: []byte(`{
				"type": "response.output_item.added",
				"sequence_number": 1,
				"output_index": 0,
				"item": {
					"id": "msg_annotations_456",
					"type": "message",
					"status": "in_progress",
					"role": "assistant"
				}
			}`),
		},
		{
			Type: "response.content_part.added",
			Data: []byte(`{
				"type": "response.content_part.added",
				"sequence_number": 2,
				"item_id": "msg_annotations_456",
				"output_index": 0,
				"content_index": 0,
				"part": {
					"type": "output_text",
					"text": ""
				}
			}`),
		},
		{
			Type: "response.output_text.delta",
			Data: []byte(`{
				"type": "response.output_text.delta",
				"sequence_number": 3,
				"item_id": "msg_annotations_456",
				"output_index": 0,
				"content_index": 0,
				"delta": "Search result"
			}`),
		},
		{
			Type: "response.output_text.done",
			Data: []byte(`{
				"type": "response.output_text.done",
				"sequence_number": 4,
				"item_id": "msg_annotations_456",
				"output_index": 0,
				"content_index": 0,
				"text": "Search result"
			}`),
		},
		{
			Type: "response.output_item.done",
			Data: []byte(`{
				"type": "response.output_item.done",
				"sequence_number": 5,
				"output_index": 0,
				"item": {
					"id": "msg_annotations_456",
					"type": "message",
					"status": "completed",
					"role": "assistant",
					"content": [
						{
							"type": "output_text",
							"text": "Search result",
							"annotations": [
								{
									"type": "url_citation",
									"start_index": 0,
									"end_index": 6,
									"url_citation": {
										"url": "https://example.com/result",
										"title": "Example Result"
									}
								}
							]
						}
					]
				}
			}`),
		},
		{
			Type: "response.completed",
			Data: []byte(`{
				"type": "response.completed",
				"sequence_number": 6,
				"response": {
					"id": "resp_annotations_123",
					"object": "response",
					"created_at": 1700000000,
					"model": "gpt-4o-search-preview",
					"status": "completed",
					"output": []
				}
			}`),
		},
	}

	resultBytes, _, err := AggregateStreamChunks(t.Context(), chunks)
	require.NoError(t, err)

	var resp Response
	err = json.Unmarshal(resultBytes, &resp)
	require.NoError(t, err)
	require.Len(t, resp.Output, 1)

	contentItems := resp.Output[0].GetContentItems()
	require.Len(t, contentItems, 1)
	require.Equal(t, "Search result", contentItems[0].Text)
	require.Len(t, contentItems[0].Annotations, 1)
	require.Equal(t, "url_citation", contentItems[0].Annotations[0].Type)
	require.NotNil(t, contentItems[0].Annotations[0].StartIndex)
	require.NotNil(t, contentItems[0].Annotations[0].EndIndex)
	require.Equal(t, int64(0), *contentItems[0].Annotations[0].StartIndex)
	require.Equal(t, int64(6), *contentItems[0].Annotations[0].EndIndex)
	require.NotNil(t, contentItems[0].Annotations[0].URLCitation)
	require.Equal(t, "https://example.com/result", contentItems[0].Annotations[0].URLCitation.URL)
	require.Equal(t, "Example Result", contentItems[0].Annotations[0].URLCitation.Title)
}

func TestAggregateStreamChunks_PreservesEarlierAnnotationsWhenFinalItemOmitsThem(t *testing.T) {
	chunks := []*httpclient.StreamEvent{
		{
			Type: "response.created",
			Data: []byte(`{
				"type": "response.created",
				"sequence_number": 0,
				"response": {
					"id": "resp_annotations_preserved_123",
					"object": "response",
					"created_at": 1700000000,
					"model": "gpt-4o-search-preview",
					"status": "in_progress",
					"output": []
				}
			}`),
		},
		{
			Type: "response.output_item.added",
			Data: []byte(`{
				"type": "response.output_item.added",
				"sequence_number": 1,
				"output_index": 0,
				"item": {
					"id": "msg_annotations_preserved_456",
					"type": "message",
					"status": "in_progress",
					"role": "assistant"
				}
			}`),
		},
		{
			Type: "response.content_part.added",
			Data: []byte(`{
				"type": "response.content_part.added",
				"sequence_number": 2,
				"item_id": "msg_annotations_preserved_456",
				"output_index": 0,
				"content_index": 0,
				"part": {
					"type": "output_text",
					"text": "",
					"annotations": [
						{
							"type": "url_citation",
							"start_index": 0,
							"end_index": 6,
							"url_citation": {
								"url": "https://example.com/earlier",
								"title": "Earlier Result"
							}
						}
					]
				}
			}`),
		},
		{
			Type: "response.output_text.delta",
			Data: []byte(`{
				"type": "response.output_text.delta",
				"sequence_number": 3,
				"item_id": "msg_annotations_preserved_456",
				"output_index": 0,
				"content_index": 0,
				"delta": "Search result"
			}`),
		},
		{
			Type: "response.output_text.done",
			Data: []byte(`{
				"type": "response.output_text.done",
				"sequence_number": 4,
				"item_id": "msg_annotations_preserved_456",
				"output_index": 0,
				"content_index": 0,
				"text": "Search result"
			}`),
		},
		{
			Type: "response.output_item.done",
			Data: []byte(`{
				"type": "response.output_item.done",
				"sequence_number": 5,
				"output_index": 0,
				"item": {
					"id": "msg_annotations_preserved_456",
					"type": "message",
					"status": "completed",
					"role": "assistant",
					"content": [
						{
							"type": "output_text",
							"text": "Search result"
						}
					]
				}
			}`),
		},
		{
			Type: "response.completed",
			Data: []byte(`{
				"type": "response.completed",
				"sequence_number": 6,
				"response": {
					"id": "resp_annotations_preserved_123",
					"object": "response",
					"created_at": 1700000000,
					"model": "gpt-4o-search-preview",
					"status": "completed",
					"output": []
				}
			}`),
		},
	}

	resultBytes, _, err := AggregateStreamChunks(t.Context(), chunks)
	require.NoError(t, err)

	var resp Response
	err = json.Unmarshal(resultBytes, &resp)
	require.NoError(t, err)
	require.Len(t, resp.Output, 1)

	contentItems := resp.Output[0].GetContentItems()
	require.Len(t, contentItems, 1)
	require.Equal(t, "Search result", contentItems[0].Text)
	require.Len(t, contentItems[0].Annotations, 1)
	require.Equal(t, "url_citation", contentItems[0].Annotations[0].Type)
	require.NotNil(t, contentItems[0].Annotations[0].StartIndex)
	require.NotNil(t, contentItems[0].Annotations[0].EndIndex)
	require.Equal(t, int64(0), *contentItems[0].Annotations[0].StartIndex)
	require.Equal(t, int64(6), *contentItems[0].Annotations[0].EndIndex)
	require.NotNil(t, contentItems[0].Annotations[0].URLCitation)
	require.Equal(t, "https://example.com/earlier", contentItems[0].Annotations[0].URLCitation.URL)
	require.Equal(t, "Earlier Result", contentItems[0].Annotations[0].URLCitation.Title)
}

func TestAggregateStreamChunks_PreservesPreviousResponseID(t *testing.T) {
	chunks := []*httpclient.StreamEvent{
		{
			Type: "response.created",
			Data: []byte(`{
				"type": "response.created",
				"sequence_number": 0,
				"response": {
					"id": "resp_test_prev",
					"object": "response",
					"created_at": 1700000000,
					"model": "gpt-5.4",
					"status": "in_progress",
					"previous_response_id": "resp_prev_123",
					"output": []
				}
			}`),
		},
		{
			Type: "response.completed",
			Data: []byte(`{
				"type": "response.completed",
				"sequence_number": 1,
				"response": {
					"id": "resp_test_prev",
					"object": "response",
					"created_at": 1700000000,
					"model": "gpt-5.4",
					"status": "completed",
					"previous_response_id": "resp_prev_123",
					"output": []
				}
			}`),
		},
	}

	resultBytes, _, err := AggregateStreamChunks(t.Context(), chunks)
	require.NoError(t, err)

	var resp Response

	err = json.Unmarshal(resultBytes, &resp)
	require.NoError(t, err)
	require.NotNil(t, resp.PreviousResponseID)
	require.Equal(t, "resp_prev_123", *resp.PreviousResponseID)
}

func TestAggregateStreamChunks_SkipsInvalidJSON(t *testing.T) {
	chunks := []*httpclient.StreamEvent{
		{
			Type: "response.created",
			Data: []byte(`{
				"type": "response.created",
				"sequence_number": 0,
				"response": {
					"id": "resp_test",
					"object": "response",
					"created_at": 1700000000,
					"model": "gpt-4o",
					"status": "in_progress"
				}
			}`),
		},
		{
			Type: "invalid",
			Data: []byte(`{invalid json}`), // Should be skipped
		},
		{
			Type: "response.completed",
			Data: []byte(`{
				"type": "response.completed",
				"sequence_number": 1,
				"response": {
					"id": "resp_test",
					"status": "completed"
				}
			}`),
		},
	}

	resultBytes, _, err := AggregateStreamChunks(t.Context(), chunks)
	require.NoError(t, err)
	require.NotNil(t, resultBytes)

	var resp Response

	err = json.Unmarshal(resultBytes, &resp)
	require.NoError(t, err)
	require.Equal(t, "completed", *resp.Status)
}

func TestAggregateStreamChunks_SkipsDONEMarker(t *testing.T) {
	chunks := []*httpclient.StreamEvent{
		{
			Type: "response.created",
			Data: []byte(`{
				"type": "response.created",
				"sequence_number": 0,
				"response": {
					"id": "resp_test",
					"object": "response",
					"model": "gpt-4o",
					"status": "in_progress"
				}
			}`),
		},
		{
			Type: "",
			Data: []byte(`[DONE]`), // Should be skipped
		},
		{
			Type: "response.completed",
			Data: []byte(`{
				"type": "response.completed",
				"sequence_number": 1,
				"response": {
					"id": "resp_test",
					"status": "completed"
				}
			}`),
		},
	}

	resultBytes, _, err := AggregateStreamChunks(t.Context(), chunks)
	require.NoError(t, err)
	require.NotNil(t, resultBytes)

	var resp Response

	err = json.Unmarshal(resultBytes, &resp)
	require.NoError(t, err)
	require.Equal(t, "resp_test", resp.ID)
}

func TestAggregateStreamChunks_ReasoningSummaryMultipleParts(t *testing.T) {
	chunks := []*httpclient.StreamEvent{
		{
			Type: "response.created",
			Data: []byte(`{
				"type": "response.created",
				"sequence_number": 0,
				"response": {
					"id": "resp_test_reasoning_multi_summary",
					"object": "response",
					"created_at": 1700000000,
					"model": "gpt-5",
					"status": "in_progress",
					"output": []
				}
			}`),
		},
		{
			Type: "response.output_item.added",
			Data: []byte(`{
				"type": "response.output_item.added",
				"sequence_number": 1,
				"output_index": 0,
				"item": {
					"id": "rs_test_multi_001",
					"type": "reasoning",
					"status": "in_progress",
					"summary": []
				}
			}`),
		},
		{
			Type: "response.reasoning_summary_part.done",
			Data: []byte(`{
				"type": "response.reasoning_summary_part.done",
				"sequence_number": 2,
				"item_id": "rs_test_multi_001",
				"output_index": 0,
				"summary_index": 0,
				"part": {
					"type": "summary_text",
					"text": "**Analyzing output logic**"
				}
			}`),
		},
		{
			Type: "response.reasoning_summary_part.added",
			Data: []byte(`{
				"type": "response.reasoning_summary_part.added",
				"sequence_number": 3,
				"item_id": "rs_test_multi_001",
				"output_index": 0,
				"summary_index": 1,
				"part": {
					"type": "summary_text",
					"text": ""
				}
			}`),
		},
		{
			Type: "response.output_item.done",
			Data: []byte(`{
				"type": "response.output_item.done",
				"sequence_number": 4,
				"output_index": 0,
				"item": {
					"id": "rs_test_multi_001",
					"type": "reasoning",
					"status": "completed",
					"summary": []
				}
			}`),
		},
		{
			Type: "response.completed",
			Data: []byte(`{
				"type": "response.completed",
				"sequence_number": 5,
				"response": {
					"id": "resp_test_reasoning_multi_summary",
					"object": "response",
					"created_at": 1700000000,
					"model": "gpt-5",
					"status": "completed",
					"output": []
				}
			}`),
		},
	}

	resultBytes, _, err := AggregateStreamChunks(t.Context(), chunks)
	require.NoError(t, err)
	require.NotNil(t, resultBytes)

	var resp Response

	err = json.Unmarshal(resultBytes, &resp)
	require.NoError(t, err)

	require.Len(t, resp.Output, 1)
	require.Equal(t, "reasoning", resp.Output[0].Type)
	require.Len(t, resp.Output[0].Summary, 2)
	require.Equal(t, "summary_text", resp.Output[0].Summary[0].Type)
	require.Equal(t, "**Analyzing output logic**", resp.Output[0].Summary[0].Text)
	require.Equal(t, "summary_text", resp.Output[0].Summary[1].Type)
	require.Equal(t, "", resp.Output[0].Summary[1].Text)
}

// TestAggregateStreamChunks_ReasoningText verifies that reasoning_text delta and
// done events are reconstructed as the official reasoning item content array.
func TestAggregateStreamChunks_ReasoningText(t *testing.T) {
	chunks := []*httpclient.StreamEvent{
		{Type: "response.created", Data: []byte(`{"type":"response.created","sequence_number":0,"response":{"id":"resp_reasoning_text","object":"response","created_at":1700000000,"model":"deepseek-v4-flash","status":"in_progress","output":[]}}`)},
		{Type: "response.output_item.added", Data: []byte(`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"rs_text","type":"reasoning","status":"in_progress","summary":[],"content":[]}}`)},
		{Type: "response.reasoning_text.delta", Data: []byte(`{"type":"response.reasoning_text.delta","sequence_number":2,"item_id":"rs_text","output_index":0,"content_index":0,"delta":"first"}`)},
		{Type: "response.reasoning_text.delta", Data: []byte(`{"type":"response.reasoning_text.delta","sequence_number":3,"item_id":"rs_text","output_index":0,"content_index":0,"delta":" second"}`)},
		{Type: "response.reasoning_text.done", Data: []byte(`{"type":"response.reasoning_text.done","sequence_number":4,"item_id":"rs_text","output_index":0,"content_index":0,"text":"first second"}`)},
		{Type: "response.output_item.done", Data: []byte(`{"type":"response.output_item.done","sequence_number":5,"output_index":0,"item":{"id":"rs_text","type":"reasoning","status":"completed","summary":[]}}`)},
		{Type: "response.completed", Data: []byte(`{"type":"response.completed","sequence_number":6,"response":{"id":"resp_reasoning_text","object":"response","created_at":1700000000,"model":"deepseek-v4-flash","status":"completed","output":[]}}`)},
	}

	resultBytes, _, err := AggregateStreamChunks(t.Context(), chunks)
	require.NoError(t, err)

	var response Response
	require.NoError(t, json.Unmarshal(resultBytes, &response))
	require.Len(t, response.Output, 1)
	require.Equal(t, "reasoning", response.Output[0].Type)
	require.NotNil(t, response.Output[0].Content)
	require.Len(t, response.Output[0].Content.Items, 1)
	require.Equal(t, "reasoning_text", response.Output[0].Content.Items[0].Type)
	require.NotNil(t, response.Output[0].Content.Items[0].Text)
	require.Equal(t, "first second", *response.Output[0].Content.Items[0].Text)
}

// TestAggregateStreamChunks_ReasoningTextRejectsInvalidContentIndex verifies that
// provider-controlled indexes cannot panic or expand content storage without bounds.
func TestAggregateStreamChunks_ReasoningTextRejectsInvalidContentIndex(t *testing.T) {
	tests := []struct {
		name  string
		event *httpclient.StreamEvent
	}{
		{
			name:  "negative delta index",
			event: &httpclient.StreamEvent{Type: "response.reasoning_text.delta", Data: []byte(`{"type":"response.reasoning_text.delta","sequence_number":2,"item_id":"rs_text","output_index":0,"content_index":-1,"delta":"ignored"}`)},
		},
		{
			name:  "negative done index",
			event: &httpclient.StreamEvent{Type: "response.reasoning_text.done", Data: []byte(`{"type":"response.reasoning_text.done","sequence_number":2,"item_id":"rs_text","output_index":0,"content_index":-1,"text":"ignored"}`)},
		},
		{
			name:  "oversized delta index",
			event: &httpclient.StreamEvent{Type: "response.reasoning_text.delta", Data: []byte(`{"type":"response.reasoning_text.delta","sequence_number":2,"item_id":"rs_text","output_index":0,"content_index":1024,"delta":"ignored"}`)},
		},
		{
			name:  "oversized done index",
			event: &httpclient.StreamEvent{Type: "response.reasoning_text.done", Data: []byte(`{"type":"response.reasoning_text.done","sequence_number":2,"item_id":"rs_text","output_index":0,"content_index":1024,"text":"ignored"}`)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chunks := []*httpclient.StreamEvent{
				{Type: "response.created", Data: []byte(`{"type":"response.created","sequence_number":0,"response":{"id":"resp_reasoning_text","object":"response","created_at":1700000000,"model":"deepseek-v4-flash","status":"in_progress","output":[]}}`)},
				{Type: "response.output_item.added", Data: []byte(`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"rs_text","type":"reasoning","status":"in_progress","summary":[],"content":[]}}`)},
				tt.event,
				{Type: "response.completed", Data: []byte(`{"type":"response.completed","sequence_number":3,"response":{"id":"resp_reasoning_text","object":"response","created_at":1700000000,"model":"deepseek-v4-flash","status":"completed","output":[]}}`)},
			}

			resultBytes, _, err := AggregateStreamChunks(t.Context(), chunks)
			require.NoError(t, err)

			var response Response
			require.NoError(t, json.Unmarshal(resultBytes, &response))
			require.Len(t, response.Output, 1)
			require.Nil(t, response.Output[0].Content)
		})
	}
}

func TestAggregateStreamChunks_ImageGenerationCall(t *testing.T) {
	chunks := []*httpclient.StreamEvent{
		{
			Type: "response.created",
			Data: []byte(`{
				"type": "response.created",
				"sequence_number": 0,
				"response": {
					"id": "resp_img_gen_001",
					"object": "response",
					"created_at": 1760000000,
					"model": "gpt-image-2",
					"status": "in_progress",
					"output": []
				}
			}`),
		},
		{
			Type: "response.output_item.added",
			Data: []byte(`{
				"type": "response.output_item.added",
				"sequence_number": 1,
				"output_index": 0,
				"item": {
					"id": "img_call_001",
					"type": "image_generation_call",
					"status": "in_progress",
					"call_id": "call_abc"
				}
			}`),
		},
		{
			Type: "response.output_item.done",
			Data: []byte(`{
				"type": "response.output_item.done",
				"sequence_number": 2,
				"output_index": 0,
				"item": {
					"id": "img_call_001",
					"type": "image_generation_call",
					"status": "completed",
					"call_id": "call_abc",
					"result": "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
				}
			}`),
		},
		{
			Type: "response.completed",
			Data: []byte(`{
				"type": "response.completed",
				"sequence_number": 3,
				"response": {
					"id": "resp_img_gen_001",
					"object": "response",
					"created_at": 1760000000,
					"model": "gpt-image-2",
					"status": "completed",
					"output": []
				}
			}`),
		},
	}

	resultBytes, _, err := AggregateStreamChunks(t.Context(), chunks)
	require.NoError(t, err)
	require.NotNil(t, resultBytes)

	var resp Response

	err = json.Unmarshal(resultBytes, &resp)
	require.NoError(t, err)

	require.Equal(t, "resp_img_gen_001", resp.ID)
	require.Len(t, resp.Output, 1)
	require.Equal(t, "image_generation_call", resp.Output[0].Type)
	require.Equal(t, "completed", *resp.Output[0].Status)
	require.Equal(t, "call_abc", resp.Output[0].CallID)
	require.NotNil(t, resp.Output[0].Result)
	require.Equal(t, "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==", *resp.Output[0].Result)
}
