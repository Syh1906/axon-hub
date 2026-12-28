package responses

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestResponsesWebSocketLiteralRequestJSON(t *testing.T) {
	code := strings.Repeat("<&>", 4096)
	body := []byte(`{"type":"response.create","model":"m","stream_id":"lane","input":[{"role":"user","content":[{"type":"input_text","text":"` + code + `"}]}],"client_metadata":{"source":"<&>"}}`)
	httpBody, err := AdaptRequestBody(body, llm.APIFormatOpenAIResponseWebSocket, llm.APIFormatOpenAIResponse)
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(httpBody, "stream_id").Exists())
	require.True(t, bytes.Contains(httpBody, []byte(code)))
	require.Less(t, len(httpBody), len(body))

	// Conversion without pass-through serializes a typed input inside a raw extension envelope.
	ctx := t.Context()
	request, err := NewWebSocketInboundTransformer().TransformRequest(ctx, &httpclient.Request{Body: body})
	require.NoError(t, err)
	out, err := NewOutboundTransformerWithConfig(&Config{BaseURL: "https://example.invalid", Transport: TransportWebSocket, APIKeyProvider: auth.NewStaticKeyProvider("fixture")})
	require.NoError(t, err)
	t.Cleanup(out.Stop)
	wire, err := out.TransformRequest(ctx, request)
	require.NoError(t, err)
	require.True(t, bytes.Contains(wire.Body, []byte(code)))
	require.Equal(t, `"<&>"`, gjson.GetBytes(wire.Body, "client_metadata.source").Raw)
}

func TestResponsesWebSocketNestedCodeHistory(t *testing.T) {
	const input = `[{"type":"reasoning","summary":[{"type":"summary_text","text":"<&>"}]},{"type":"function_call","name":"run","call_id":"call","arguments":"{\"source\":\"<&>\"}"},{"type":"function_call_output","call_id":"call","output":"<&>"},{"type":"custom_tool_call","name":"edit","call_id":"edit","input":"<&>"}]`
	var payload Request
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m","input":`+input+`}`), &payload))
	body, err := marshalRequestPayload(payload, &llm.Request{})
	require.NoError(t, err)
	require.JSONEq(t, input, gjson.GetBytes(body, "input").Raw)
	require.Equal(t, 4, bytes.Count(body, []byte("<&>")))
}

func TestResponsesWebSocketInferredDeltaLiteralJSON(t *testing.T) {
	previous := json.RawMessage(`{"role":"user","content":"old"}`)
	answer, changed := NormalizeHistoryItem(json.RawMessage(`{"role":"assistant","status":"completed","content":"<answer>&"}`))
	require.True(t, changed)
	require.Equal(t, `"<answer>&"`, gjson.GetBytes(answer, "content").Raw)
	lease := &webSocketLease{reused: true, pooled: &pooledWebSocketConn{lastResponseID: "r1", lastInput: []json.RawMessage{previous, answer}}}
	const next = `{"role":"user","content":"<a>&<b>\\u003c"}`
	payload, err := buildWebSocketCreatePayload([]byte(`{"input":[` + string(previous) + `,` + string(answer) + `,` + next + `]}`))
	require.NoError(t, err)
	_, err = prepareWebSocketPayloadForLease(payload, lease, false)
	require.NoError(t, err)
	require.Equal(t, "r1", explicitPreviousResponseID(payload))
	require.Equal(t, `[`+next+`]`, string(payload["input"]))
}
