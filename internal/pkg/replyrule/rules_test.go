package replyrule

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEffectiveScopeAndPriority(t *testing.T) {
	config := func(name string) Config {
		cfg, err := Parse([]byte(`{"mode":"custom","rules":[{"name":"` + name + `","enabled":true,"stage":"received","priority":10,"conditions":[{"field":"status","match":"regex","value":"^4[0-9]{2}$"},{"field":"header","path":"X-Test","match":"exact","value":"upstream"}],"actions":[{"kind":"log"},{"kind":"error","status":503,"message":"unavailable"}]}]}`))
		require.NoError(t, err)
		return cfg
	}
	global, channel := config("global"), config("channel")
	sample := Sample{Stage: Received, Status: 403, Headers: http.Header{"X-Test": {"upstream"}}}
	require.Equal(t, "channel", Effective(global, channel).Evaluate(sample).Rule)
	channel.Rules[0].Priority = 11
	require.Equal(t, "global", Effective(global, channel).Evaluate(sample).Rule)
	channel.Mode = "inherit"
	require.Equal(t, "global", Effective(global, channel).Evaluate(sample).Rule)
	channel.Mode = "off"
	require.Empty(t, Effective(global, channel).Evaluate(sample).Matched)
	channel.Mode = "custom"
	global.Mode = "off"
	require.Equal(t, "channel", Effective(global, channel).Evaluate(sample).Rule)
	sample.Status = 200
	require.Empty(t, Effective(global, channel).Evaluate(sample).Matched)
	channel.Rules[0].Any = true
	require.Equal(t, "channel", Effective(global, channel).Evaluate(sample).Rule)
}

func TestResponsesSnapshotsOnlyContainVisibleText(t *testing.T) {
	for _, data := range []string{
		`{"type":"response.output_text.delta","delta":"visible"}`,
		`{"type":"response.output_text.done","text":"visible"}`,
		`{"type":"response.content_part.done","part":{"type":"output_text","text":"visible"}}`,
		`{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"visible"}]}}`,
		`{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"visible"}]},{"type":"function_call","arguments":"private"}]}}`,
	} {
		parts := EventTextParts([]byte(data))
		require.Len(t, parts, 1)
		require.Equal(t, "visible", parts[0].Text)
	}
}

func TestReplyPreviewClientRecordAndStreaming(t *testing.T) {
	cfg, err := Parse([]byte(`{"mode":"custom","rules":[{"name":"notice","enabled":true,"stage":"first","normalize":true,"prefixes":["image This service"],"conditions":[{"field":"text","match":"contains","value":"https://antigravity.google.com/appeal"}],"actions":[{"kind":"error","status":502,"message":"unavailable"}]}]}`))
	require.NoError(t, err)
	for _, body := range []string{
		`{"message":{"role":"assistant","content":[{"type":"text","text":"\nimage\u00a0This service\nhttps://antigravity.google.com/appeal"}]}}`,
		`[{"candidates":[{"content":{"parts":[{"text":"image This "}]}}]},{"candidates":[{"content":{"parts":[{"text":"service https://antigravity.google.com/appeal"}]}}]}]`,
	} {
		require.Equal(t, "notice", Preview(cfg, Sample{Stage: First, Body: json.RawMessage(body)}).Rule)
	}
	require.Empty(t, Preview(cfg, Sample{Stage: First, Text: "Read https://antigravity.google.com/appeal"}).Matched)
}
