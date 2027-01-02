package responses

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestResponsesCacheTagsAndRawMismatch(t *testing.T) {
	ctx := shared.WithSessionID(shared.WithResponsesAPI(shared.WithSessionScope(t.Context(), "owner")), "pooled-session")
	srv := startLargeHistoryWSServer(t, false, nil, false)
	exec := NewWebSocketExecutor(nil)
	defer exec.Close()
	h := http.Header{"X-Session-Id": {"private-key"}}
	body := []byte(`{"input":[{"role":"user","content":"private-text"}],"prompt_cache_key":"private-\u006bey","tools":[{"name":"private-tool"}]}`)
	first := runWSTurn(t, ctx, exec, srv.server.URL, h, body, nil)
	require.Equal(t, "new", first.Connection)
	key, tools := HTTPResponseCacheTags(ctx, body)
	require.NotEmpty(t, key)
	require.Equal(t, key, first.CacheKeyTag)
	require.Equal(t, key, first.SessionTag)
	require.NotEmpty(t, tools)
	require.Equal(t, tools, first.ToolsTag)
	other, _ := HTTPResponseCacheTags(shared.WithSessionScope(ctx, "other"), body)
	require.NotEqual(t, key, other)

	changed := []byte(`{"input":[{"role":"user","content":"private-edit"},{"role":"user","content":"next"}],"prompt_cache_key":"private-key","tools":[]}`)
	second := runWSTurn(t, ctx, exec, srv.server.URL, h, changed, nil)
	require.Equal(t, "full", second.Payload)
	require.Equal(t, "history_changed", second.Reason)
	require.Empty(t, srv.turn(1).previousID)
	require.Equal(t, "earlier_turn", second.MismatchAt)
	require.Equal(t, "content", second.MismatchDetail)
	require.Equal(t, first.SessionTag, second.SessionTag)
	require.NotEqual(t, tools, second.ToolsTag)
	data, err := json.Marshal([]any{first, second})
	require.NoError(t, err)
	require.NotContains(t, string(data), "private-")

	duplicate, _ := HTTPResponseCacheTags(ctx, []byte(`{"prompt_cache_key":"a","prompt_cache_key":"b"}`))
	require.Equal(t, "unknown", duplicate)
	missing, absent := HTTPResponseCacheTags(ctx, []byte(`{"input":"test"}`))
	require.Empty(t, missing)
	require.Empty(t, absent)
}

func TestResponsesCacheTagsFollowPhysicalHandshake(t *testing.T) {
	ctx := shared.WithResponsesAPI(shared.WithSessionScope(t.Context(), "owner"))
	srv := startLargeHistoryWSServer(t, false, nil, false)
	exec := NewWebSocketExecutor(nil)
	defer exec.Close()
	first := runWSTurn(t, ctx, exec, srv.server.URL, http.Header{"Session_id": {"physical-session"}},
		[]byte(`{"input":[{"role":"user","content":"first"}],"prompt_cache_key":"key-1"}`), nil)
	require.NotEmpty(t, first.SessionTag)
	require.Equal(t, CacheKeyTag(ctx, "physical-session"), first.SessionTag)
	second := runWSTurn(t, shared.WithSessionID(ctx, "physical-session"), exec, srv.server.URL, nil,
		[]byte(`{"input":[{"role":"user","content":"first"},{"role":"user","content":"next"}],"prompt_cache_key":"key-2"}`), nil)
	require.Equal(t, int32(1), srv.handshakes.Load())
	require.Equal(t, "reused", second.Connection)
	require.Equal(t, first.SessionTag, second.SessionTag)
	require.Equal(t, CacheKeyTag(ctx, "key-2"), second.CacheKeyTag)

	unpooled := runWSTurn(t, ctx, exec, srv.server.URL, http.Header{"X-Session-Id": {"unpooled-session"}},
		[]byte(`{"input":"hello"}`), nil)
	require.Equal(t, "unpooled", unpooled.Connection)
	require.Equal(t, CacheKeyTag(ctx, "unpooled-session"), unpooled.SessionTag)
}

func TestResponsesCacheTagBoundaries(t *testing.T) {
	ctx := shared.WithSessionScope(t.Context(), "owner")
	require.NotEmpty(t, CacheDiagnosticScope(ctx))
	require.Empty(t, CacheDiagnosticScope(t.Context()))
	require.Empty(t, CacheKeyTag(ctx, ""))
	require.Equal(t, "conflict", handshakeSessionTag(ctx, http.Header{"Session_id": {"a", "b"}}))
	require.Equal(t, "conflict", handshakeSessionTag(ctx, http.Header{"Session_id": {"a"}, "X-Session-Id": {"b"}}))
	require.Equal(t, CacheKeyTag(ctx, "a"), handshakeSessionTag(ctx, http.Header{"Session_id": {"a", "a"}, "Session-Id": {"a"}}))
	limit := strings.Repeat("a", 4096)
	key, tools := HTTPResponseCacheTags(ctx, []byte(`{"prompt_cache_key":"`+strings.Repeat(`\u0061`, 4096)+`","tools":[],"tools":[{}]}`))
	require.NotEmpty(t, key)
	require.NotEqual(t, "unknown", key)
	require.Equal(t, CacheKeyTag(ctx, limit), key)
	require.Equal(t, "unknown", tools)
	long := limit + "a"
	key, _ = HTTPResponseCacheTags(ctx, []byte(`{"prompt_cache_key":"`+long+`"}`))
	require.Equal(t, "unknown", key)
	require.Equal(t, "unknown", CacheKeyTag(ctx, long))
	require.Equal(t, "unknown", handshakeSessionTag(ctx, http.Header{"Session_id": {long}}))
}

func TestResponsesPrefixEvidenceStaysWithFirstLease(t *testing.T) {
	payload := webSocketCreatePayload{"input": json.RawMessage(`[{"content":"first"}]`)}
	for _, hybrid := range []bool{false, true} {
		timing := new(httpclient.WebSocketTimings)
		previous := &pooledWebSocketConn{lastResponseID: "resp_a", lastInput: []json.RawMessage{json.RawMessage(`{"content":"first"}`)}}
		_, err := prepareWebSocketPayloadForLeaseWithTiming(payload, &webSocketLease{pooled: previous, reused: true}, false, timing, nil)
		require.ErrorIs(t, err, errWebSocketReconnectRequired)
		require.Equal(t, "no_new_input", timing.MismatchAt)

		replacement := &pooledWebSocketConn{lastResponseID: "resp_b", lastInput: []json.RawMessage{json.RawMessage(`{"content":"different"}`)}}
		if hybrid {
			replacement.lastEvidence, _ = buildHistoryEvidence(replacement.lastInput, 0, false)
			require.NotNil(t, replacement.lastEvidence)
			replacement.lastInput = nil
		}
		lease := &webSocketLease{pooled: replacement, reused: true, largeHistoryMode: httpclient.ResponsesWSLargeHistoryEnforce}
		_, err = prepareWebSocketPayloadForLeaseWithTiming(payload, lease, false, timing, nil)
		require.ErrorIs(t, err, errWebSocketReconnectRequired)
		require.Equal(t, "raw", timing.PrefixMode)
		require.Equal(t, "no_new_input", timing.MismatchAt)
		require.Equal(t, 1, *timing.MismatchIndex)
		require.Empty(t, timing.MismatchDetail)
	}
}
