package responses

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestNativeMediaRoundTrip(t *testing.T) {
	const message = `{"type":"message","role":"user","content":[{"type":"input_text","text":"watch"},{"type":"input_audio","audio_url":"data:audio/wav;base64,YQ=="},{"type":"input_video_reference","execution":"client","video_id":"clip"}]}`
	const history = `{"type":"video_metadata_call","execution":"client","id":"v1","call_id":"m","video_id":"clip","status":"completed"},
 {"type":"video_metadata_call_output","execution":"client","call_id":"m","output":{"duration_seconds":12,"source_fps":30,"width":320,"height":200,"has_audio":true}},
 {"type":"video_read_call","execution":"client","id":"v2","call_id":"r","video_id":"clip","start_seconds":1,"end_seconds":3,"frames":{"fps":1,"size":{"width":320,"height":200}},"compression":0.05,"modalities":["frames","audio"]},
 {"type":"video_read_call_output","execution":"client","call_id":"r","output":{"frames":[{"timestamp_seconds":1.1234567890123456789,"image_url":"data:image/png;base64,Yg=="},{"timestamp_seconds":2,"image_url":"data:image/jpeg;base64,Yw=="}],"audio":{"start_seconds":1,"audio_url":"data:audio/mp4;base64,ZA=="}}}`
	const body = `{"model":"gpt-6.3-astra","tools":[{"type":"video_read","execution":"client"}],"input":[` + message + `,` + history + `]}`
	ctx := t.Context()
	out, err := NewOutboundTransformer("https://example.com", "test")
	require.NoError(t, err)
	in := NewInboundTransformer()
	req, err := in.TransformRequest(ctx, &httpclient.Request{Body: []byte(body)})
	require.NoError(t, err)
	require.True(t, req.ResponsesMedia.Audio)
	require.Equal(t, "client", req.ResponsesMedia.VideoExecution)
	require.NotEmpty(t, llm.UnsupportedRequestFeature(req, llm.APIFormatAnthropicMessage))
	wire, err := out.TransformRequest(ctx, req)
	require.NoError(t, err)
	require.JSONEq(t, gjson.Get(body, "input").Raw, gjson.GetBytes(wire.Body, "input").Raw)
	require.Contains(t, string(wire.Body), "1.1234567890123456789")
	require.Equal(t, "client", gjson.GetBytes(wire.Body, "tools.0.execution").Str)
	require.True(t, MatchesMedia(wire.Body, req.ResponsesMedia))
	for _, change := range [][2]string{{"clip", "different"}, {`"call_id":"m"`, `"call_id":"other"`}, {"YQ==", "Yg=="}, {"input_video_reference", "input_text"}} {
		require.False(t, MatchesMedia([]byte(strings.Replace(body, change[0], change[1], 1)), req.ResponsesMedia), change)
	}
	require.False(t, MatchesMedia([]byte(strings.Replace(body, `"tools"`, `"other"`, 1)), req.ResponsesMedia))
	_, err = in.TransformRequest(ctx, &httpclient.Request{Body: []byte(`{"model":"gpt-6.3-astra","input":"test","additional_tools":[{"type":"video_read","execution":"server"}]}`)})
	require.ErrorContains(t, err, "top-level tools")
	_, err = in.TransformRequest(ctx, &httpclient.Request{Body: []byte(`{"model":"gpt-6.3-astra","input":[{"role":"user","content":[{"type":"input_file","file_id":"file-axon-video-sample"}]}]}`)})
	require.ErrorContains(t, err, "input_video_reference")
	restored, err := RestoredRequest([]byte(body), 4)
	require.NoError(t, err)
	require.Equal(t, req.ResponsesMedia, restored.ResponsesMedia)
	for _, tc := range []struct{ old, next, field string }{
		{`"timestamp_seconds":2`, `"timestamp_seconds":1`, "timestamps"},
		{`"video_id":"clip"`, `"video_id":"other"`, "video_id"},
		{`"execution":"client"`, `"execution":"server"`, "execution"},
		{`"call_id":"m"`, `"call_id":"z"`, "call_id"},
		{"data:audio/wav;base64,YQ==", "https://example.invalid/private", "audio_url"},
		{`"end_seconds":3`, `"end_seconds":1`, "end_seconds"},
		{`"output":{"duration_seconds":12`, `"output":{"duration_seconds":-1`, "duration_seconds"},
	} {
		_, err := in.TransformRequest(ctx, &httpclient.Request{Body: []byte(strings.Replace(body, tc.old, tc.next, 1))})
		require.ErrorContains(t, err, tc.field)
	}
	_, err = in.TransformRequest(ctx, &httpclient.Request{Body: []byte(`{"model":"gpt-6.3-astra","input":[{"type":"function_call_output","call_id":"c","output":{}}]}`)})
	require.Error(t, err)
	compact := NewCompactInboundTransformer()
	for _, parent := range []string{"null", `""`, `"unverified"`} {
		_, err = compact.TransformRequest(ctx, &httpclient.Request{Body: []byte(`{"model":"gpt-6.3-astra","previous_response_id":` + parent + `,"input":[{"type":"video_read_call_output","execution":"client","call_id":"unknown","output":"failed"}]}`)})
		require.ErrorContains(t, err, "call_id")
	}
	c, err := compact.TransformRequest(ctx, &httpclient.Request{Body: []byte(`{"model":"gpt-6.3-astra","input":[` + message + `,` + history + `]}`)})
	require.NoError(t, err)
	cwire, err := out.TransformRequest(ctx, c)
	require.NoError(t, err)
	require.JSONEq(t, gjson.Get(body, "input").Raw, gjson.GetBytes(cwire.Body, "input").Raw)
	_, err = compact.TransformRequest(ctx, &httpclient.Request{Body: []byte(`{"model":"gpt-6.3-astra","input":[` + message + `,{"type":"video_metadata_call","execution":"client","video_id":"clip","call_id":"m"}]}`)})
	require.ErrorContains(t, err, "missing client video result")
}

func TestNativeMediaStream(t *testing.T) {
	const item = `{"type":"video_read_call","id":"vr","call_id":"c","video_id":"clip","execution":"client","start_seconds":0,"end_seconds":1,"frames":{"fps":1},"status":"completed"}`
	const terminal = `{"id":"resp","status":"completed","model":"gpt-6.3-astra","output":[` + item + `]}`
	out, err := NewOutboundTransformer("https://example.invalid", "test")
	require.NoError(t, err)
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"type":"response.created","response":{"id":"resp","model":"gpt-6.3-astra","output":[]}}`)},
		{Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`)},
		{Data: []byte(`{"type":"response.completed","response":` + terminal + `}`)},
	}
	up, err := out.TransformStream(t.Context(), &httpclient.Request{}, streams.SliceStream(events))
	require.NoError(t, err)
	down, err := NewInboundTransformer().TransformStream(t.Context(), up)
	require.NoError(t, err)
	chunks, err := streams.All(down)
	require.NoError(t, err)
	done, complete := 0, 0
	for _, chunk := range chunks {
		switch gjson.GetBytes(chunk.Data, "type").Str {
		case "response.output_item.done":
			done++
			require.JSONEq(t, item, gjson.GetBytes(chunk.Data, "item").Raw)
		case "response.completed":
			complete++
			require.JSONEq(t, item, gjson.GetBytes(chunk.Data, "response.output.0").Raw)
		}
	}
	require.Equal(t, 1, done)
	require.Equal(t, 1, complete)
}

func TestHostedMediaAndUsage(t *testing.T) {
	const body = `{"model":"gpt-6.3-astra","tools":[{"type":"video_read","execution":"server"}],"input":[{"type":"message","role":"user","content":[{"type":"input_audio","file_id":"file-a"},{"type":"input_video_reference","execution":"server","file_id":"file-v"}]}]}`
	ctx := t.Context()
	req, err := NewInboundTransformer().TransformRequest(ctx, &httpclient.Request{Body: []byte(body)})
	require.NoError(t, err)
	require.Equal(t, []string{"file-a", "file-v"}, req.ResponsesMedia.Files)
	out, err := NewOutboundTransformer("https://example.com", "test")
	require.NoError(t, err)
	wire, err := out.TransformRequest(ctx, req)
	require.NoError(t, err)
	require.JSONEq(t, gjson.Get(body, "input").Raw, gjson.GetBytes(wire.Body, "input").Raw)
	var usage Usage
	require.NoError(t, json.Unmarshal([]byte(`{"input_tokens":50,"input_tokens_details":{"cached_tokens":20,"audio_tokens":15,"image_tokens":10},"output_tokens":5,"total_tokens":55}`), &usage))
	require.Equal(t, &usage, ConvertLLMUsageToResponsesUsage(usage.ToUsage()))
}

func TestNativeMediaDeltaRange(t *testing.T) {
	parent := []json.RawMessage{json.RawMessage(`{"type":"video_read_call","execution":"client","video_id":"clip","call_id":"f","start_seconds":1,"end_seconds":3}`)}
	const valid = `{"input":[{"type":"video_read_call_output","execution":"client","call_id":"f","output":{"frames":[{"timestamp_seconds":1,"image_url":"data:image/png;base64,YQ=="}],"audio":{"start_seconds":1,"audio_url":"data:audio/mp4;base64,ZA=="}}}]}`
	require.NoError(t, ValidateVideoDelta(parent, []byte(valid)))
	for _, field := range []string{"timestamp_seconds", "start_seconds"} {
		require.Error(t, ValidateVideoDelta(parent, []byte(strings.Replace(valid, field+`":1`, field+`":3`, 1))))
	}
}
