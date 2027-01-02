package responses

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestHistoryMismatchDetail(t *testing.T) {
	for _, tc := range []struct{ field, want string }{
		{"type", "type"}, {"role", "role"}, {"id", "id"}, {"call_id", "call_id"}, {"name", "name"},
		{"arguments", "tool_arguments"}, {"input", "tool_input"}, {"output", "tool_output"}, {"content", "content"}, {"status", "status"},
	} {
		previous := json.RawMessage(`{"` + tc.field + `":"secret"}`)
		current := json.RawMessage(`{"` + tc.field + `":"changed"}`)
		require.Equal(t, tc.want, historyMismatchDetail(previous, current))
	}
	for _, tc := range []struct{ previous, current, want string }{
		{`{"id":null}`, `{}`, "id"},
		{`{"id":"a","content":"a"}`, `{"content":"b","id":"b"}`, "id"},
		{`{"input":{"a":1,"b":2},"status":"a"}`, `{"input":{"b":2,"a":1},"status":"b"}`, "status"},
		{`{"output":9007199254740992}`, `{"output":9007199254740993}`, "tool_output"},
		{`{"private-key":"secret"}`, `{}`, "other"},
		{`{"input":{"a":1,"\u0061":2}}`, `{}`, "ambiguous"},
		{`{}`, `{"content":1,"content":2}`, "ambiguous"},
		{`{}`, `{} {}`, "ambiguous"},
		{`{}`, `{"content":"` + strings.Repeat("a", webSocketHybridInlineItemLimit) + `"}`, "digest_only"},
	} {
		require.Equal(t, tc.want, historyMismatchDetail(json.RawMessage(tc.previous), json.RawMessage(tc.current)))
	}
	require.Equal(t, "digest_only", historyMismatchDetail(nil, json.RawMessage(`{"content":"secret"}`)))
}

func TestHybridHistoryTopLevelString(t *testing.T) {
	largeA := json.RawMessage(`"` + strings.Repeat("a", webSocketHybridInlineItemLimit) + `"`)
	largeB := json.RawMessage(`"` + strings.Repeat("b", webSocketHybridInlineItemLimit) + `"`)
	item, ok := buildHistoryItem(largeA)
	require.True(t, ok)
	require.Equal(t, len(largeA), item.bytes)
	require.True(t, matchHistoryItem(item, largeA))
	require.False(t, matchHistoryItem(item, largeB))
}

func TestHybridHistoryCrossesInlineThreshold(t *testing.T) {
	const skeleton = `{"id":"a","content":""}`
	text := strings.Repeat("x", webSocketHybridInlineItemLimit-len(skeleton))
	compact := json.RawMessage(`{"id":"a","content":"` + text + `"}`)
	formatted := json.RawMessage(`{"id":"a", "content":"` + text + `"}`)
	inline, ok := buildHistoryItem(compact)
	require.True(t, ok)
	require.True(t, matchHistoryItem(inline, formatted))
	require.False(t, matchHistoryItem(inline, json.RawMessage(`{"content":"`+text+`", "id":"a"}`)))
	require.False(t, matchHistoryItem(inline, json.RawMessage(`{"id":"\u0061","content":"`+text+`"}`)))
	digest, ok := buildHistoryItem(formatted)
	require.True(t, ok)
	require.True(t, matchHistoryItem(digest, compact))
	require.False(t, matchHistoryItem(digest, json.RawMessage(`{"content":"`+text+`","id":"a"}`)))
}

func TestHybridHistoryStrictDigestPrefix(t *testing.T) {
	padding := strings.Repeat("x", webSocketHybridInlineItemLimit)
	compact := `{"input":"` + padding + `\\","meta":{"n":12}}`
	formatted := strings.Replace(compact, `,"meta":{"n":12}`, ",\r\n\t\"meta\" : { \"n\" : 12 }", 1)
	next := json.RawMessage(`{"role":"user","content":"next"}`)
	for _, prev := range []string{compact, formatted} {
		evidence, lost := buildHistoryEvidence([]json.RawMessage{json.RawMessage(prev)}, webSocketDigestItemMemoryBytes, false)
		require.Empty(t, lost)
		require.NotNil(t, evidence)
		for _, current := range []string{compact, formatted} {
			suffix, matched, _, _ := matchHistoryEvidence(evidence, []json.RawMessage{json.RawMessage(current), next})
			require.True(t, matched)
			require.Equal(t, []json.RawMessage{next}, suffix)
		}
		for _, invalid := range []string{
			strings.Replace(compact, `"n":12`, `"n":1,"\u006e":12`, 1),
			strings.Replace(compact, `12`, `1 2`, 1),
			strings.Replace(compact, `x`, "\xff", 1),
			compact + ` {}`,
		} {
			bad := json.RawMessage(invalid)
			_, matched, _, _ := matchHistoryEvidence(evidence, []json.RawMessage{bad, next})
			require.False(t, matched)
			_, lost = buildHistoryEvidence([]json.RawMessage{bad}, 0, false)
			require.Equal(t, "history_ambiguous", lost)
			_, lost = appendHistoryEvidence(evidence, []json.RawMessage{bad}, 1, 0, false)
			require.Equal(t, "history_ambiguous", lost)
		}
	}
}

func TestWebSocketHybridHistoryStructuralWhitespace(t *testing.T) {
	ctx := shared.WithResponsesAPI(shared.WithSessionScope(t.Context(), "scope-whitespace"))
	call := `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"search","arguments":"{\"query\": \"a b\",\"data\":\"` + strings.Repeat("x", 96<<10) + `\"}","n":9007199254740992}`
	output := `{"type":"function_call_output","call_id":"call_1","output":"found"}`
	formatted := strings.Replace(call, `,"arguments":`, `, "arguments" : `, 1)
	body1 := []byte(`{"model":"gpt-6.3-astra","input":[` + call + `,` + output + `]}`)
	prefix := formatted + `,` + output
	for _, tc := range []struct {
		name    string
		prefix  string
		outcome string
	}{
		{"formatting", prefix, "matched"},
		{"shadow", prefix, "shadow_matched"},
		{"whitespace in tool JSON", strings.Replace(prefix, `\": `, `\":`, 1), "mismatch"},
		{"whitespace in query", strings.Replace(prefix, `a b`, `ab`, 1), "mismatch"},
		{"duplicate key", strings.Replace(prefix, `"id":`, `"id":"fc_1","id":`, 1), "mismatch"},
		{"integer precision", strings.Replace(prefix, `9007199254740992`, `9007199254740993`, 1), "mismatch"},
		{"number spelling", strings.Replace(prefix, `9007199254740992`, `9007199254740992.0`, 1), "mismatch"},
		{"content", strings.Replace(prefix, `found`, `lost`, 1), "mismatch"},
		{"item ID", strings.Replace(prefix, `fc_1`, `fc_2`, 1), "mismatch"},
		{"call ID", strings.ReplaceAll(prefix, `call_1`, `call_2`), "mismatch"},
		{"key order", strings.Replace(prefix, `"type":"function_call","id":"fc_1"`, `"id":"fc_1","type":"function_call"`, 1), "mismatch"},
		{"item order", output + `,` + formatted, "mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := startLargeHistoryWSServer(t, false, nil, false)
			exec := NewWebSocketExecutor(nil)
			exec.maxRetainedInput = 80 << 10
			defer exec.Close()
			headers := http.Header{"Session_id": {"sess-whitespace"}}
			policy := &httpclient.ResponsesWebSocketPolicy{LargeHistoryMode: httpclient.ResponsesWSLargeHistoryEnforce}
			if tc.outcome == "shadow_matched" {
				policy.LargeHistoryMode = httpclient.ResponsesWSLargeHistoryShadow
			}
			body2 := []byte(`{"model":"gpt-6.3-astra","input":[` + tc.prefix + `,{"role":"user","content":"next"}]}`)
			runWSTurn(t, ctx, exec, srv.server.URL, headers, body1, policy)
			ws := runWSTurn(t, ctx, exec, srv.server.URL, headers, body2, policy)
			require.Equal(t, tc.outcome, ws.PrefixOutcome)
			wire := srv.turn(1)
			if tc.outcome == "matched" {
				require.Equal(t, "delta", ws.Payload)
				require.Equal(t, "resp_turn_1", wire.previousID)
				require.Equal(t, 1, wire.inputCount)
				require.Equal(t, "next", gjson.GetBytes(wire.raw, "input.0.content").String())
			} else {
				require.Equal(t, "full", ws.Payload)
				require.Empty(t, wire.previousID)
				require.Equal(t, 3, wire.inputCount)
			}
		})
	}
}
