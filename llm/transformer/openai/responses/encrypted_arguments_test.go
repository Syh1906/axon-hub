package responses

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestResponsesToolOutputConsistency(t *testing.T) {
	const fn = `{"type":"function_call","id":"f","call_id":"c","name":"read","arguments":"{}","status":"completed"}`
	const missing = `{"type":"custom_tool_call","id":"f","call_id":"c","name":"apply"}`
	const custom = `{"type":"custom_tool_call","id":"f","call_id":"c","name":"apply","input":""}`
	const search = `{"type":"tool_search_call","id":"ts","execution":"client","call_id":"s","arguments":{"q":1},"status":"completed"}`
	const added = `{"type":"response.output_item.added","output_index":0,"item":`
	const done = `{"type":"response.output_item.done","output_index":0,"item":`
	const fstart = `{"type":"function_call","id":"f","call_id":"c","name":"read","arguments":""}`
	const part = `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"f","delta":"{"}`
	const fend = `{"type":"response.function_call_arguments.done","output_index":0,"item_id":"f","arguments":"{}"}`
	const incomplete = `{"type":"function_call","id":"f","call_id":"c","name":"read","arguments":"{"}`
	const searchStart = `{"type":"tool_search_call","id":"ts","execution":"client","call_id":"s","arguments":{"q":1},"status":"in_progress"}`
	const otherFn = `{"type":"function_call","id":"g","call_id":"d","name":"read","arguments":"{}","status":"completed"}`
	const second = `{"type":"response.output_item.done","output_index":1,"item":` + otherFn + "}"
	const customDelta = `{"type":"response.custom_tool_call_input.delta","output_index":0,"item_id":"f","delta":"payload"}`
	for _, tc := range []struct {
		name              string
		events            []string
		terminal          string
		reject            bool
		wantPath, wantVal string
	}{
		{"normal", nil, fn, false, "0.arguments", "{}"},
		{"message_before_call", []string{done + `{"id":"m","type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}}`, second}, otherFn, false, "0.content.0.text", "hi"},
		{"late_terminal_name", []string{added + strings.Replace(fstart, `"name":"read",`, "", 1) + "}"}, fn, false, "0.name", "read"},
		{"custom_empty_done", []string{added + missing + "}", `{"type":"response.custom_tool_call_input.done","output_index":0,"item_id":"f","input":""}`}, "", false, "0.input", ""},
		{"added_function", []string{added + fn + "}"}, "", false, "0.arguments", "{}"},
		{"added_custom", []string{added + strings.Replace(custom, `"input":""`, `"input":"patch"`, 1) + "}"}, "", false, "0.input", "patch"},
		{"added_prefix", []string{added + strings.Replace(custom, `"input":""`, `"input":"part-"`, 1) + "}", customDelta}, "", false, "0.input", "part-payload"},
		{"added_search", []string{added + searchStart + "}"}, "", false, "0.status", "completed"},
		{"reverse_done", []string{second, done + fn + "}"}, "", false, "0.id", "f"},
		{"missing_index_zero", []string{second}, "", true, "", ""},
		{"terminal_repeats_second_only", []string{second}, otherFn, true, "", ""},
		{"missing_custom_done", []string{added + missing + "}", `{"type":"response.custom_tool_call_input.done","output_index":0,"item_id":"f"}`}, "", true, "", ""},
		{"different_call_same_index", []string{done + fn + "}", strings.Replace(second, `"output_index":1`, `"output_index":0`, 1)}, "", true, "", ""},
		{"late_identity", []string{added + strings.Replace(fstart, `"name":"read",`, "", 1) + "}", strings.Replace(fend, `"arguments":`, `"name":"read","arguments":`, 1)}, "", false, "0.name", "read"},
		{"missing_custom", []string{added + missing + "}"}, "", true, "", ""},
		{"valid_empty_custom", []string{added + custom + "}"}, "", false, "0.input", ""},
		{"bad_terminal_fn", nil, incomplete, true, "", ""},
		{"bad_terminal_custom", nil, missing, true, "", ""},
		{"bad_terminal_search", nil, `{"type":"tool_search_call","id":"ts","execution":"client","arguments":{}}`, true, "", ""},
		{"item_done_completes_prefix", []string{added + fstart + "}", part, done + fn + "}"}, "", false, "0.arguments", "{}"},
		{"partial_terminal_by_id", []string{done + fn + "}", second}, otherFn, false, "0.id", "f"},
		{"terminal_after_sparse_done", []string{added + fstart + "}", done + `{"type":"function_call","id":"f","status":"completed"}}`}, fn, false, "0.arguments", "{}"},
		{"terminal_completes_prefix", []string{added + fstart + "}", part}, fn, false, "0.arguments", "{}"},
		{"good_fn_done", []string{added + fstart + "}", part, fend}, "", false, "0.arguments", "{}"},
		{"custom_delta", []string{added + custom + "}", customDelta}, "", false, "0.input", "payload"},
		{"done_plus_marker", []string{added + fstart + "}", done + fn + "}"}, strings.TrimSuffix(fn, "}") + `,"encrypted_function_args":["field"],"encrypted_content":"sample"}`, false, "0.encrypted_content", "sample"},
		{"complete_search_twice", []string{done + search + "}", done + search + "}"}, "", false, "0.id", "ts"},
		{"crossed_identity", []string{added + custom + "}", strings.Replace(customDelta, `"item_id":"f"`, `"item_id":"OTHER"`, 1)}, "", true, "", ""},
		{"ambiguous", []string{added + custom + "}", strings.NewReplacer(`"output_index":0`, `"output_index":1`, `"id":"f"`, `"id":"g"`, `"call_id":"c"`, `"call_id":"d"`).Replace(added + custom + "}"), `{"type":"response.custom_tool_call_input.delta","delta":"payload"}`}, "", true, "", ""},
		{"incomplete_item", nil, `{"type":"function_call","id":"f","call_id":"c","name":"read","arguments":"{}","status":"incomplete"}`, false, "0.status", "incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"id":"r","model":"test","status":"completed","output":[` + tc.terminal + `]}`
			var h HistoryOutput
			var events []*httpclient.StreamEvent
			for _, ev := range tc.events {
				h.Observe(gjson.Get(ev, "type").String(), []byte(ev), func(int) bool { return true })
				events = append(events, &httpclient.StreamEvent{Data: []byte(ev)})
			}
			events = append(events, &httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":` + body + "}")})
			check := func(which string, ok bool, output gjson.Result) {
				if tc.reject {
					if ok {
						t.Errorf("%s accepted incomplete/conflicting call: %s", which, output.Raw)
					}
					return
				}
				v := output.Get(tc.wantPath)
				if !ok || !v.Exists() || v.String() != tc.wantVal {
					t.Errorf("%s want %s=%q, ok=%v got %s", which, tc.wantPath, tc.wantVal, ok, output.Raw)
				}
			}
			history, ok := h.Complete([]byte(body))
			if tc.name == "incomplete_item" {
				require.False(t, ok)
			} else {
				check("history", ok, gjson.GetBytes(history, "output"))
			}
			b, _, e := AggregateStreamChunks(t.Context(), events)
			check("aggregate", e == nil, gjson.GetBytes(b, "output"))
			out, in := additionalToolsOutbound(t), NewInboundTransformer()
			s, e := out.TransformStream(t.Context(), nil, streams.SliceStream(events))
			if e != nil {
				t.Fatal(e)
			}
			w, e := in.TransformStream(t.Context(), s)
			if e != nil {
				t.Fatal(e)
			}
			defer w.Close()
			var final gjson.Result
			var nDone int
			for w.Next() {
				ev := w.Current()
				if ev.Type == "response.completed" {
					if !tc.reject {
						require.Equal(t, "r", gjson.GetBytes(ev.Data, "response.id").String())
						require.Equal(t, "test", gjson.GetBytes(ev.Data, "response.model").String())
					}
					final = gjson.GetBytes(ev.Data, "response.output")
				}
				if ev.Type == "response.custom_tool_call_input.done" && !tc.reject {
					require.Equal(t, gjson.String, gjson.GetBytes(ev.Data, "input").Type)
				}
				if ev.Type == "response.output_item.done" {
					nDone++
				}
			}
			check("wire", final.Exists(), final)
			if tc.reject {
				require.ErrorIs(t, s.Err(), httpclient.ErrRequestMayHaveExecuted)
			} else {
				require.NoError(t, w.Err())
			}
			if tc.name == "complete_search_twice" && nDone != 1 {
				t.Errorf("stream emitted %d item.done events", nDone)
			}
			if len(tc.events) == 0 {
				x, e := out.TransformResponse(t.Context(), &httpclient.Response{Body: []byte(body)})
				if tc.reject {
					require.ErrorIs(t, e, httpclient.ErrRequestMayHaveExecuted)
					return
				}
				require.NoError(t, e)
				back, err := in.TransformResponse(t.Context(), x)
				require.NoError(t, err)
				check("JSON", true, gjson.GetBytes(back.Body, "output"))
			}
		})
	}
}

func TestResponsesNamespaceFunctionEdit(t *testing.T) {
	raw := `{"model":"test","input":"hello","tools":[{"type":"tool_search","execution":"client"},{"type":"namespace","name":"docs","description":"scope","defer_loading":true,"tools":[{"type":"function","name":"read","description":"orig","parameters":{"type":"object"}},{"type":"custom","name":"patch","format":{"type":"text"}}]}]}`
	req, err := NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: []byte(raw)})
	if err != nil {
		t.Fatal(err)
	}
	out := additionalToolsOutbound(t)
	for _, edit := range []bool{false, true} {
		if edit {
			req.Tools[0].Function.Description = "masked"
		}
		wire, err := out.TransformRequest(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		tools := gjson.GetBytes(wire.Body, "tools")
		if !tools.Get("1.defer_loading").Bool() || tools.Get("0.type").String() != "tool_search" || tools.Get("1.tools.1.name").String() != "patch" || edit && tools.Get("1.tools.0.description").String() != "masked" {
			t.Errorf("edit=%v tools=%s", edit, tools.Raw)
		}
	}
}

func TestResponsesRejectInvalidInputShapes(t *testing.T) {
	for _, feature := range []string{`{"type":"function_call_output","call_id":"a","output":{"bad":true}}`, `{"type":"tool_search_call","execution":"client","call_id":"c","arguments":[]}`} {
		_, err := NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: []byte(`{"model":"test","input":[` + feature + `]}`)})
		if err == nil {
			t.Errorf("accepted %s", feature)
		}
	}
}

func TestNativeToolSearchRoundTrip(t *testing.T) {
	const search = `{"type":"tool_search_call","id":"ts","call_id":"c","execution":"client","arguments":{"query":"mail"},"status":"completed"}`
	const custom = `{"type":"custom_tool_call","id":"ct","call_id":"edit","namespace":"editor","name":"apply","input":"a\nb","encrypted_content":"blob","status":"completed"}`
	const message = `{"type":"message","id":"msg","status":"completed","role":"assistant","content":[{"type":"output_text","text":"mail","annotations":[]}]}`
	const server = `{"type":"tool_search_output","id":"out","call_id":null,"execution":"server","tools":[],"status":"completed"}`
	out, in := additionalToolsOutbound(t), NewInboundTransformer()
	for _, tc := range []struct {
		output string
		client bool
	}{
		{"[" + server + "]", false},
		{"[" + message + "," + search + "," + custom + "]", true},
		{"[" + custom + "," + search + "," + message + "]", true},
		{"[" + search + "]", true},
		{"[" + custom + "," + search + "," + server + "]", true},
	} {
		body := `{"id":"r","model":"test","status":"completed","output":` + tc.output + `}`
		unified, err := out.TransformResponse(t.Context(), &httpclient.Response{Body: []byte(body)})
		require.NoError(t, err)
		require.Equal(t, tc.client, unified.HasResponsesClientCall())
		data, err := json.Marshal(unified)
		require.NoError(t, err)
		var saved llm.Response
		require.NoError(t, json.Unmarshal(data, &saved))
		wire, err := in.TransformResponse(t.Context(), &saved)
		require.NoError(t, err)
		require.JSONEq(t, tc.output, gjson.GetBytes(wire.Body, "output").Raw)
		chunks := []*httpclient.StreamEvent{{Data: []byte(`{"type":"response.completed","response":` + body + `}`)}}
		stream, err := out.TransformStream(t.Context(), nil, streams.SliceStream(chunks))
		require.NoError(t, err)
		events, err := in.TransformStream(t.Context(), stream)
		require.NoError(t, err)
		got, err := streams.All(events)
		require.NoError(t, err)
		require.JSONEq(t, tc.output, gjson.GetBytes(got[len(got)-1].Data, "response.output").Raw)
	}
}

func TestNativeToolStreamMissingItemStatus(t *testing.T) {
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"a","call_id":"first","name":"read","arguments":""}}`)},
		{Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"a","call_id":"first","name":"read","arguments":"{}"}}`)},
		{Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[]}}`)},
	}
	unified, err := new(OutboundTransformer).TransformStream(t.Context(), nil, streams.SliceStream(events))
	require.NoError(t, err)
	wire, err := NewInboundTransformer().TransformStream(t.Context(), unified)
	require.NoError(t, err)
	chunks, err := streams.All(wire)
	require.NoError(t, err)
	require.Equal(t, "{}", gjson.GetBytes(chunks[len(chunks)-1].Data, "response.output.0.arguments").String())
}

func TestNativeToolStreamRejectsUnfinishedCall(t *testing.T) {
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"a","call_id":"first","name":"read","arguments":""}}`)},
		{Data: []byte(`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{"}`)},
		{Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[]}}`)},
	}
	stream, err := new(OutboundTransformer).TransformStream(t.Context(), nil, streams.SliceStream(events))
	require.NoError(t, err)
	for stream.Next() {
		require.NotSame(t, llm.DoneResponse, stream.Current())
	}
	require.ErrorIs(t, stream.Err(), httpclient.ErrRequestMayHaveExecuted)
}

func TestNativeToolStreamMatchesIndexOnlyDeltas(t *testing.T) {
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"a","call_id":"first","name":"read","arguments":""}}`)},
		{Data: []byte(`{"type":"response.output_item.added","output_index":1,"item":{"type":"custom_tool_call","id":"b","call_id":"second","namespace":"editor","name":"apply","input":""}}`)},
		{Data: []byte(`{"type":"response.custom_tool_call_input.delta","output_index":1,"delta":"line\n"}`)},
		{Data: []byte(`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{}"}`)},
		{Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[]}}`)},
	}
	unified, err := new(OutboundTransformer).TransformStream(t.Context(), nil, streams.SliceStream(events))
	require.NoError(t, err)
	wire, err := NewInboundTransformer().TransformStream(t.Context(), unified)
	require.NoError(t, err)
	chunks, err := streams.All(wire)
	require.NoError(t, err)
	final := gjson.GetBytes(chunks[len(chunks)-1].Data, "response.output")
	require.Equal(t, "{}", final.Get("0.arguments").String())
	require.Equal(t, "line\n", final.Get("1.input").String())
}

func TestNativeToolSearchSavedRequest(t *testing.T) {
	const input = `[{"type":"tool_search_call","id":"ts","call_id":"c","execution":"client","arguments":{"query":"mail"}},{"type":"tool_search_output","call_id":"c","execution":"client","tools":[{"type":"function","name":"read","defer_loading":true}],"status":"completed"}]`
	req, err := NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: []byte(`{"model":"test","input":` + input + `}`)})
	require.NoError(t, err)
	data, err := json.Marshal(req)
	require.NoError(t, err)
	var saved llm.Request
	require.NoError(t, json.Unmarshal(data, &saved))
	wire, err := additionalToolsOutbound(t).TransformRequest(t.Context(), &saved)
	require.NoError(t, err)
	require.JSONEq(t, input, gjson.GetBytes(wire.Body, "input").Raw)
}

func TestNativeNamespaceEdits(t *testing.T) {
	req, err := NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: []byte(`{"model":"test","input":"hi","tools":[{"type":"namespace","name":"team","tools":[{"type":"function","name":"read","description":"old","parameters":{"type":"object"},"defer_loading":true}]}]}`)})
	require.NoError(t, err)
	req.Tools[0].Function.Description = "changed"
	req.Tools[0].DeferLoading = lo.ToPtr(false)
	wire, err := additionalToolsOutbound(t).TransformRequest(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "changed", gjson.GetBytes(wire.Body, "tools.0.tools.0.description").String())
	require.Equal(t, "false", gjson.GetBytes(wire.Body, "tools.0.tools.0.defer_loading").Raw)
}

func TestNativeToolSearchRejectsInvalidHistory(t *testing.T) {
	for _, tc := range []struct{ item, field string }{
		{`{"type":"additional_tools","tools":{}}`, "tools"},
		{`{"type":"tool_search_call","execution":"other","arguments":{}}`, "execution"},
		{`{"type":"tool_search_call","execution":"client","call_id":"c","arguments":"{}"}`, "arguments"},
		{`{"type":"tool_search_call","execution":"client","arguments":{}}`, "call_id"},
		{`{"type":"tool_search_output","execution":"server","tools":{}}`, "tools"},
	} {
		body := []byte(`{"model":"test","input":[` + tc.item + `]}`)
		_, err := NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: body})
		require.ErrorContains(t, err, "input[0]."+tc.field)
	}
}

func TestNativeAdditionalToolsKeepChoice(t *testing.T) {
	for _, body := range []string{
		`{"model":"test","additional_tools":[{"type":"function","name":"read"}],"tool_choice":"required","input":"go"}`,
		`{"model":"test","input":[{"type":"additional_tools","tools":[{"type":"function","name":"read"}]}],"tool_choice":"required"}`,
	} {
		req, err := NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: []byte(body)})
		require.NoError(t, err)
		wire, err := additionalToolsOutbound(t).TransformRequest(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, "required", gjson.GetBytes(wire.Body, "tool_choice").String())
	}
}

func TestNativeToolsRequest(t *testing.T) {
	for _, deferLoading := range []string{"true", "false"} {
		body := `{"model":"test","additional_tools":[{"type":"tool_search","execution":"client"}],"tools":[{"type":"function","name":"read","defer_loading":` + deferLoading + `,"parameters":{"type":"object","properties":{}}}],"input":[
			{"type":"configuration_update","reasoning":{"effort":"high"}},
			{"type":"tool_search_call","id":"s","execution":"server","call_id":null,"arguments":{"query":"math"}},
			{"type":"tool_search_output","execution":"server","call_id":null,"tools":[],"status":"completed"},
			{"type":"custom_tool_call","id":"ct","call_id":"call","namespace":"editor","name":"apply","input":"a\nb","encrypted_content":"data"},
			{"type":"custom_tool_call_output","id":"out","call_id":"call","output":[{"type":"input_text","text":"ok"}]}]}`
		req, err := NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: []byte(body)})
		require.NoError(t, err)
		wire, err := additionalToolsOutbound(t).TransformRequest(t.Context(), req)
		require.NoError(t, err)
		require.JSONEq(t, gjson.Get(body, "additional_tools").Raw, gjson.GetBytes(wire.Body, "additional_tools").Raw)
		require.JSONEq(t, gjson.Get(body, "tools").Raw, gjson.GetBytes(wire.Body, "tools").Raw)
		require.JSONEq(t, gjson.Get(body, "input").Raw, gjson.GetBytes(wire.Body, "input").Raw)
	}
}

func TestEncryptedFunctionArgsRoundTrip(t *testing.T) {
	for _, marker := range []string{"", "null", "[]", `["message"]`} {
		t.Run("marker="+marker, func(t *testing.T) {
			item := map[string]any{
				"type": "function_call", "id": "fc_test", "call_id": "call_test",
				"namespace": "collaboration", "name": "send_message", "status": "completed",
				"arguments": `{"target":"worker","message":"synthetic task"}`, "encrypted_content": "sealed",
			}
			if marker != "" {
				item["encrypted_function_args"] = json.RawMessage(marker)
			}
			response := map[string]any{"id": "resp_test", "object": "response", "created_at": 1700000000,
				"model": "test", "status": "completed", "output": []any{item}}
			outbound, err := NewOutboundTransformer("https://example.invalid/v1", "unused")
			require.NoError(t, err)
			inbound := NewInboundTransformer()
			marshal := func(value any) []byte {
				body, err := json.Marshal(value)
				require.NoError(t, err)
				return body
			}
			check := func(t *testing.T, body []byte, path string) {
				t.Helper()
				require.Equal(t, "function_call", gjson.GetBytes(body, path+".type").String())
				require.Equal(t, marker, gjson.GetBytes(body, path+".encrypted_function_args").Raw)
				require.Equal(t, "sealed", gjson.GetBytes(body, path+".encrypted_content").String())
				require.Equal(t, "fc_test", gjson.GetBytes(body, path+".id").String())
			}
			t.Run("nonstream", func(t *testing.T) {
				unified, err := outbound.TransformResponse(t.Context(), &httpclient.Response{StatusCode: 200,
					Body: marshal(response), Request: &httpclient.Request{}})
				require.NoError(t, err)
				// Exercise metadata after JSON persistence as well as live conversion.
				var restored llm.Response
				require.NoError(t, json.Unmarshal(marshal(unified), &restored))
				wire, err := inbound.TransformResponse(t.Context(), &restored)
				require.NoError(t, err)
				check(t, wire.Body, "output.0")
			})
			for _, reasoning := range []bool{false, true} {
				name := "history"
				if reasoning {
					name += "_with_reasoning"
				}
				t.Run(name, func(t *testing.T) {
					input := []any{item, map[string]any{"type": "function_call_output", "call_id": "call_test", "output": "ok"}}
					index := "0"
					if reasoning {
						input = append([]any{map[string]any{"id": "rs_test", "type": "reasoning", "encrypted_content": "gAAAA_fixture", "summary": []any{}}}, input...)
						index = "1"
					}
					unified, err := inbound.TransformRequest(t.Context(), &httpclient.Request{
						Body: marshal(map[string]any{"model": "test", "input": input})})
					require.NoError(t, err)
					wire, err := outbound.TransformRequest(t.Context(), unified)
					require.NoError(t, err)
					check(t, wire.Body, "input."+index)
				})
			}
			for _, streamCase := range []struct {
				name           string
				late           bool
				omitDoneStatus bool
			}{
				{"stream", false, false},
				{"stream_marker_at_done", true, false},
				{"stream_marker_at_done_without_status", true, true},
			} {
				t.Run(streamCase.name, func(t *testing.T) {
					added := map[string]any{}
					doneItem := map[string]any{}
					for k, v := range item {
						added[k] = v
						doneItem[k] = v
					}
					added["status"], added["arguments"] = "in_progress", ""
					if streamCase.late {
						delete(added, "encrypted_function_args")
					}
					if streamCase.omitDoneStatus {
						delete(doneItem, "status")
					}
					event := func(kind string, fields map[string]any) *httpclient.StreamEvent {
						fields["type"] = kind
						return &httpclient.StreamEvent{Type: kind, Data: marshal(fields)}
					}
					events := []*httpclient.StreamEvent{
						event("response.created", map[string]any{"response": map[string]any{"id": "resp_test", "created_at": 1700000000, "model": "test", "status": "in_progress", "output": []any{}}}),
						event("response.output_item.added", map[string]any{"output_index": 0, "item": added}),
						event("response.function_call_arguments.delta", map[string]any{"item_id": "fc_test", "output_index": 0, "delta": item["arguments"]}),
						event("response.output_item.done", map[string]any{"output_index": 0, "item": doneItem}),
						event("response.completed", map[string]any{"response": response}),
					}
					unified, err := outbound.TransformStream(t.Context(), nil, streams.SliceStream(events))
					require.NoError(t, err)
					wire, err := inbound.TransformStream(t.Context(), unified)
					require.NoError(t, err)
					actual, err := streams.All(wire)
					require.NoError(t, err)
					var done, completed int
					for _, ev := range actual {
						switch ev.Type {
						case "response.output_item.done":
							check(t, ev.Data, "item")
							// The final marker must not cause the function arguments to repeat.
							require.Equal(t, item["arguments"], gjson.GetBytes(ev.Data, "item.arguments").String())
							done++
						case "response.completed":
							check(t, ev.Data, "response.output.0")
							completed++
						}
					}
					require.Equal(t, 1, done)
					require.Equal(t, 1, completed)
					aggregated, _, err := AggregateStreamChunks(t.Context(), actual)
					require.NoError(t, err)
					check(t, aggregated, "output.0")
				})
			}
		})
	}
}

func TestEncryptedFunctionArgsMetadataOwnership(t *testing.T) {
	args := []string{"message"}
	tc := llm.ToolCall{TransformerMetadata: encryptedFunctionArgsMetadata(&args)}
	args[0] = "changed"
	require.Equal(t, []string{"message"}, *encryptedFunctionArgs(tc))
	copy := encryptedFunctionArgs(tc)
	(*copy)[0] = "another change"
	require.Equal(t, []string{"message"}, *encryptedFunctionArgs(tc))
	retainEncryptedFunctionArgs(&tc, lo.ToPtr([]string{}))
	retainEncryptedFunctionArgs(&tc, nil)
	require.Equal(t, []string{}, *encryptedFunctionArgs(tc), "missing later metadata does not erase explicit plaintext")
}

func TestInvalidEncryptedContentStatus(t *testing.T) {
	err := &llm.ResponseError{Detail: llm.ErrorDetail{Code: "invalid_encrypted_content", Type: "invalid_request_error", Message: "Invalid encrypted content."}}
	wire := NewInboundTransformer().TransformError(t.Context(), err)
	require.Equal(t, http.StatusBadRequest, wire.StatusCode)
	require.Equal(t, "invalid_encrypted_content", gjson.GetBytes(wire.Body, "error.code").String())
	require.Zero(t, err.StatusCode, "classification must not mutate the original failure")
}

func TestEncryptedFunctionArgsWithoutStatusDoesNotCompleteFailedTool(t *testing.T) {
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"type":"response.created","response":{"id":"resp_test","model":"test","status":"in_progress"}}`)},
		{Data: []byte(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_test","call_id":"call_test","namespace":"collaboration","name":"send_message","arguments":""}}`)},
		{Data: []byte(`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_test","delta":"{\"message\":\"text\"}"}`)},
		{Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_test","call_id":"call_test","encrypted_function_args":[]}}`)},
		{Data: []byte(`{"type":"response.failed","response":{"id":"resp_test","status":"failed","error":{"code":"server_error","message":"generation failed"}}}`)},
	}
	unified, err := new(OutboundTransformer).TransformStream(t.Context(), nil, streams.SliceStream(events))
	require.NoError(t, err)
	wire, err := NewInboundTransformer().TransformStream(t.Context(), unified)
	require.NoError(t, err)
	actual, err := streams.All(wire)
	require.NoError(t, err)
	var failures int
	for _, event := range actual {
		require.NotEqual(t, "response.function_call_arguments.done", event.Type)
		require.NotEqual(t, "response.output_item.done", event.Type)
		if event.Type == "response.failed" {
			failures++
		}
	}
	require.Equal(t, 1, failures)
}
