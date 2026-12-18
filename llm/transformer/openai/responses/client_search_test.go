package responses

import (
	"net/http"
	"strings"
	"testing"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestClientSearchBridge(t *testing.T) {
	ctx := t.Context()
	in := anthropic.NewInboundTransformer()
	out, err := NewOutboundTransformer("https://example.com", "test")
	require.NoError(t, err)
	const start = `{"model":"gpt-6.3-astra","max_tokens":1024,"tools":[
 {"name":"ToolSearch","input_schema":{"type":"object","properties":{"query":{"type":"string"}}}},
 {"name":"read","input_schema":{"type":"object"}},
 {"name":"mail","input_schema":{"type":"object"},"defer_loading":true},
 {"name":"calendar","input_schema":{"type":"object"},"defer_loading":true}],"messages":[{"role":"user","content":"find mail"}`
	const history = `,{"role":"assistant","content":[{"type":"tool_use","id":"s","name":"ToolSearch","input":{"query":"mail"}}]},
 {"role":"user","content":[{"type":"tool_result","tool_use_id":"s","content":[{"type":"tool_reference","tool_name":"mail"},{"type":"text","text":"found"},{"type":"tool_reference","tool_name":"mail"}]}]}`
	encode := func(body string, enabled bool) (*httpclient.Request, error) {
		req, err := in.TransformRequest(ctx, &httpclient.Request{Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(body)})
		require.NoError(t, err)
		req.TransformOptions.CodexToolSearch = enabled
		wire, err := out.TransformRequest(ctx, req)
		require.Len(t, req.Tools, 4)
		return wire, err
	}
	first, err := encode(start+`]}`, true)
	require.NoError(t, err)
	require.Equal(t, "client", gjson.GetBytes(first.Body, "tools.0.execution").Str)
	require.Equal(t, "tool_search", gjson.GetBytes(first.Body, "tools.0.type").Str)
	require.Len(t, gjson.GetBytes(first.Body, "tools").Array(), 2)
	second, err := encode(start+history+`,{"role":"assistant","content":[{"type":"tool_use","id":"m","name":"mail","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"m","content":"ok"}]}]}`, true)
	require.NoError(t, err)
	require.Equal(t, gjson.GetBytes(first.Body, "tools").Raw, gjson.GetBytes(second.Body, "tools").Raw)
	require.NotContains(t, string(second.Body), "calendar")
	items := gjson.GetBytes(second.Body, "input").Array()
	require.Len(t, items, 6)
	require.Equal(t, "mail", items[1].Get("arguments.query").Str)
	require.Equal(t, "s", items[2].Get("call_id").Str)
	require.Equal(t, "tool_search_output", items[2].Get("type").Str)
	require.Len(t, items[2].Get("tools").Array(), 1)
	require.Equal(t, "mail", items[2].Get("tools.0.name").Str)
	require.Contains(t, items[3].Raw, "found")
	require.Equal(t, "mail", items[4].Get("name").Str)
	require.Equal(t, "m", items[5].Get("call_id").Str)
	_, err = encode(start+strings.ReplaceAll(history, `"tool_name":"mail"`, `"tool_name":"private"`)+`]}`, true)
	require.ErrorContains(t, err, "tool_reference")
	_, err = encode(start+history+`]}`, false)
	require.ErrorContains(t, err, "tool_reference")
	forced, err := encode(start+`],"tool_choice":{"type":"tool","name":"mail"}}`, true)
	require.NoError(t, err)
	require.Equal(t, "mail", gjson.GetBytes(forced.Body, "tool_choice.name").Str)
	require.Len(t, gjson.GetBytes(forced.Body, "tools").Array(), 4)
	withHistory, err := encode(start+history+`],"tool_choice":{"type":"tool","name":"calendar"}}`, true)
	require.NoError(t, err)
	require.Equal(t, "calendar", gjson.GetBytes(withHistory.Body, "tool_choice.name").Str)
	require.JSONEq(t, `["tool_search","function","function"]`, gjson.GetBytes(withHistory.Body, "tools.#.type").Raw)
	require.Equal(t, "calendar", gjson.GetBytes(withHistory.Body, "tools.2.name").Str)
	require.False(t, gjson.GetBytes(withHistory.Body, "tools.2.defer_loading").Exists())
	require.Equal(t, "tool_search_output", gjson.GetBytes(withHistory.Body, "input.2.type").Str)
	require.Equal(t, "mail", gjson.GetBytes(withHistory.Body, "input.2.tools.0.name").Str)
	for _, content := range []string{`"content":[]`, `"is_error":true,"content":[{"type":"tool_reference","tool_name":"mail"},{"type":"text","text":"failed"}]`} {
		h := history[:strings.Index(history, `"content":[{"type":"tool_reference"`)] + content + `}]}]}`
		wire, err := encode(start+h, true)
		require.NoError(t, err)
		require.JSONEq(t, "[]", gjson.GetBytes(wire.Body, "input.2.tools").Raw)
		if strings.Contains(content, "failed") {
			require.Contains(t, string(wire.Body), "is_error=true")
		}
	}
	pyBody := strings.ReplaceAll(start+history+`,{"role":"assistant","content":[{"type":"tool_use","id":"m","name":"mail","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"m","content":"ok"}]}]}`, "mail", "python")
	py, err := encode(strings.Replace(pyBody, `"read"`, `"axon_client_python"`, 1), true)
	require.NoError(t, err)
	require.Equal(t, "axon_client_python_1", gjson.GetBytes(py.Body, "input.2.tools.0.name").Str)
	require.Equal(t, "axon_client_python_1", gjson.GetBytes(py.Body, "input.4.name").Str)
	pythonResult := `{"id":"rs","status":"completed","output":[{"type":"function_call","call_id":"mc","name":"axon_client_python_1","arguments":"{}"}]}`
	pythonMsg, err := out.TransformResponse(ctx, &httpclient.Response{Request: py, StatusCode: 200, Body: []byte(pythonResult)})
	require.NoError(t, err)
	require.Equal(t, "python", pythonMsg.Choices[0].Message.ToolCalls[0].Function.Name)

	ordered, err := encode(start+strings.Replace(history, `"query":"mail"}}]`, `"query":"mail"}},{"type":"text","text":"after-search"}]`, 1)+`]}`, true)
	require.NoError(t, err)
	require.Equal(t, "tool_search_call", gjson.GetBytes(ordered.Body, "input.1.type").Str)
	require.Equal(t, "after-search", gjson.GetBytes(ordered.Body, "input.2.content.0.text").Str)
	const item = `{"id":"ts","type":"tool_search_call","status":"completed","execution":"client","call_id":"s","arguments":{"query":"mail"}}`
	const result = `{"id":"resp","status":"completed","model":"gpt-6.3-astra","output":[` + item + `]}`
	const after = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"after"}]}`
	withText, err := out.TransformResponse(ctx, &httpclient.Response{Request: first, StatusCode: 200, Body: []byte(strings.Replace(result, item, item+","+after, 1))})
	require.NoError(t, err)
	withTextReply, err := in.TransformResponse(ctx, withText)
	require.NoError(t, err)
	require.JSONEq(t, `["tool_use","text"]`, gjson.GetBytes(withTextReply.Body, "content.#.type").Raw)
	const mixed = `{"id":"resp","status":"completed","model":"gpt-6.3-astra","output":[{"type":"reasoning","id":"re_a","summary":[]},` + item + `,{"id":"f","type":"function_call","status":"completed","call_id":"fi","name":"read","arguments":"{}"}]}`
	mixedMsg, err := out.TransformResponse(ctx, &httpclient.Response{Request: first, StatusCode: 200, Body: []byte(mixed)})
	require.NoError(t, err)
	mixedReply, err := in.TransformResponse(ctx, mixedMsg)
	require.NoError(t, err)
	require.JSONEq(t, `["ToolSearch","read"]`, gjson.GetBytes(mixedReply.Body, "content.#.name").Raw)
	msg, err := out.TransformResponse(ctx, &httpclient.Response{Request: first, StatusCode: 200, Body: []byte(result)})
	require.NoError(t, err)
	reply, err := in.TransformResponse(ctx, msg)
	require.NoError(t, err)
	require.Equal(t, "ToolSearch", gjson.GetBytes(reply.Body, "content.0.name").Str)
	require.Equal(t, "tool_use", gjson.GetBytes(reply.Body, "stop_reason").Str)
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"type":"response.created","response":{"id":"resp","model":"gpt-6.3-astra","output":[]}}`)},
		{Data: []byte(`{"type":"response.output_item.added","output_index":0,"item":{"type":"tool_search_call","id":"ts","execution":"client","status":"in_progress","call_id":"s"}}`)},
		{Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`)},
		{Data: []byte(`{"type":"response.completed","response":` + result + `}`)},
	}
	upstream, err := out.TransformStream(ctx, first, streams.SliceStream(events))
	require.NoError(t, err)
	downstream, err := in.TransformStream(ctx, upstream)
	require.NoError(t, err)
	chunks, err := streams.All(downstream)
	require.NoError(t, err)
	var types []string
	for _, chunk := range chunks {
		types = append(types, gjson.GetBytes(chunk.Data, "type").Str)
	}
	require.Equal(t, []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}, types)
	require.Equal(t, "s", gjson.GetBytes(chunks[1].Data, "content_block.id").Str)
	require.JSONEq(t, `{"query":"mail"}`, gjson.GetBytes(chunks[2].Data, "delta.partial_json").Str)
	require.Equal(t, "tool_use", gjson.GetBytes(chunks[4].Data, "delta.stop_reason").Str)
	secondItem := strings.NewReplacer(`"ts"`, `"ts2"`, `"s"`, `"s2"`).Replace(item)
	terminal := strings.Replace(result, item, item+","+secondItem, 1)
	events = append(events[:3], &httpclient.StreamEvent{Data: []byte(`{"type":"response.output_item.done","output_index":1,"item":` + secondItem + `}`)}, &httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":` + terminal + `}`)})
	upstream, err = out.TransformStream(ctx, first, streams.SliceStream(events))
	require.NoError(t, err)
	downstream, err = in.TransformStream(ctx, upstream)
	require.NoError(t, err)
	chunks, err = streams.All(downstream)
	require.NoError(t, err)
	require.Len(t, chunks, 9)
	require.Equal(t, "s2", gjson.GetBytes(chunks[4].Data, "content_block.id").Str)
	require.EqualValues(t, 1, gjson.GetBytes(chunks[4].Data, "index").Int())
	upstream, err = out.TransformStream(ctx, first, streams.SliceStream([]*httpclient.StreamEvent{{Data: []byte(`{"type":"response.completed","response":` + mixed + `}`)}}))
	require.NoError(t, err)
	downstream, err = in.TransformStream(ctx, upstream)
	require.NoError(t, err)
	chunks, err = streams.All(downstream)
	require.NoError(t, err)
	var names []string
	for _, chunk := range chunks {
		if name := gjson.GetBytes(chunk.Data, "content_block.name").Str; name != "" {
			names = append(names, name)
		}
	}
	require.Equal(t, []string{"ToolSearch", "read"}, names)
}
