package orchestrator

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/clientsession"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestUpstreamAffinityScopeAndFallback(t *testing.T) {
	ctx := shared.WithSessionScope(t.Context(), "api_key:1:project:1")
	client := clientsession.WithID(ctx, "client")
	key := upstreamAffinity(ctx, 1, "root")
	require.NotEmpty(t, key)
	require.Equal(t, key, upstreamAffinity(client, 1, "root"))
	require.NotEqual(t, key, upstreamAffinity(client, 2, "root"))
	require.NotEqual(t, key, upstreamAffinity(shared.WithSessionScope(client, "api_key:2:project:1"), 1, "root"))
	require.Equal(t, upstreamAffinity(ctx, 1, "client"), upstreamAffinity(client, 1, ""))
	require.NotEmpty(t, upstreamAffinity(client, 1, ""))
	require.Empty(t, upstreamAffinity(t.Context(), 1, "root"))
	require.Empty(t, upstreamAffinity(contexts.WithAPIKey(client, &ent.APIKey{Type: apikey.TypeNoauth}), 1, "root"))
	lane := shared.NewResponsesLane("generated", shared.NewResponsesBudget(1024))
	defer lane.Close()
	noID := shared.WithResponsesLane(ctx, lane)
	require.Empty(t, upstreamAffinity(noID, 1, ""))
	require.Empty(t, upstreamAffinity(noID, 1, "late-key"))
}

func TestUpstreamAffinityAbsentOnHTTPParent(t *testing.T) {
	store := newResponsesSessionStore()
	ctx := shared.WithSessionScope(t.Context(), "api_key:1")
	first := new(shared.ResponsesAttempt)
	first.SetOrigin(shared.ResponsesOrigin{Format: string(llm.APIFormatOpenAIResponseWebSocket), Generation: 1})
	root := shared.WithResponsesAttempt(ctx, first)
	require.Empty(t, upstreamAffinity(root, 1, ""))
	store.record(root, []byte(`{"input":"start"}`), []byte(`{"id":"parent","output":[]}`))
	child := shared.WithResponsesAttempt(ctx, new(shared.ResponsesAttempt))
	_, _, _, err := store.prepareEnvelope(child, []byte(`{"previous_response_id":"parent","input":"next"}`), func(shared.ResponsesOrigin) bool { return true })
	require.NoError(t, err)
	require.Empty(t, upstreamAffinity(child, 1, "late-key"))
	require.NotEmpty(t, upstreamAffinity(ctx, 1, "late-key"))
}

func TestUpstreamAffinityWebSocketHandshakeAndContinuation(t *testing.T) {
	const (
		header = "X-Provider-Affinity"
		scope  = "project:1:key:1"
		key    = "private-client-cache-key"
		root   = `{"model":"m","input":"root","prompt_cache_key":"` + key + `"}`
	)
	type frame struct {
		conn    *websocket.Conn
		headers http.Header
		body    []byte
	}
	frames := make(chan frame, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for turn := 1; ; turn++ {
			_, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			frames <- frame{conn: conn, headers: r.Header, body: body}
			completed := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%s_%d","status":"completed","output":[]}}`, r.Header.Get("Session_id"), turn)
			if conn.WriteMessage(websocket.TextMessage, []byte(completed)) != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	executor := responses.NewWebSocketExecutor(nil)
	t.Cleanup(func() { require.NoError(t, executor.Close()) })
	ctx, cancel := context.WithTimeout(shared.WithSessionScope(shared.WithResponsesWebSocket(t.Context()), scope), 5*time.Second)
	defer cancel()
	budget := shared.NewResponsesBudget(1 << 20)
	newLane := func(id string) *shared.ResponsesLane {
		lane := shared.NewResponsesLane(id, budget)
		t.Cleanup(lane.Close)
		return lane
	}
	override := &objects.ChannelSettings{HeaderOverrideOperations: []objects.OverrideOperation{{
		Op:        objects.OverrideOpSet,
		Path:      header,
		Value:     `{{.UpstreamAffinity}}`,
		Condition: `{{if .UpstreamAffinity}}true{{end}}`,
	}}}
	turn := func(lane *shared.ResponsesLane, clientID string, settings *objects.ChannelSettings, body string) frame {
		t.Helper()
		turnCtx := shared.WithResponsesAttempt(shared.WithResponsesLane(clientsession.WithID(ctx, clientID), lane), new(shared.ResponsesAttempt))
		ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: settings}}
		req := &llm.Request{Model: "m"}
		if cacheKey := gjson.Get(body, "prompt_cache_key"); cacheKey.Exists() {
			req.PromptCacheKey = &cacheKey.Str
		}
		outbound := &PersistentOutboundTransformer{state: &PersistenceState{
			CurrentCandidate: &ChannelModelsCandidate{Channel: ch},
			LlmRequest:       req,
		}}
		raw, err := applyOverrideRequestHeaders(outbound).OnOutboundRawRequest(turnCtx, httpclient.MergeInboundRequest(&httpclient.Request{
			URL: server.URL, Method: http.MethodPost, APIFormat: string(llm.APIFormatOpenAIResponseWebSocket), Body: []byte(body),
			Headers:        http.Header{"Session_id": {"client-session"}, "X-Session-Id": {"client-session"}},
			TransportTrace: new(httpclient.TransportTrace),
		}, &httpclient.Request{Headers: http.Header{"X-Provider-Affinity": {"inbound-value"}}}))
		require.NoError(t, err)
		_, err = executor.Do(turnCtx, raw)
		require.NoError(t, err)
		got := <-frames
		for _, name := range []string{"Session_id", "X-Session-Id"} {
			require.Equal(t, []string{lane.ID()}, got.headers.Values(name), name)
		}
		require.Equal(t, gjson.Get(body, "prompt_cache_key").Raw, gjson.GetBytes(got.body, "prompt_cache_key").Raw)
		require.Equal(t, raw.Headers.Values(header), got.headers.Values(header))
		ws := raw.TransportTrace.Snapshot().WebSocket
		require.NotNil(t, ws)
		require.Equal(t, responses.CacheKeyTag(turnCtx, got.headers.Get("Session_id")), ws.SessionTag)
		require.Equal(t, responses.CacheKeyTag(turnCtx, gjson.GetBytes(got.body, "prompt_cache_key").Str), ws.CacheKeyTag)
		return got
	}

	a, b := newLane("a"), newLane("b")
	first := turn(a, "client-a", override, root)
	affinity := first.headers.Get(header)
	require.NotEmpty(t, affinity)
	require.NotContains(t, affinity, key)
	require.NotContains(t, affinity, scope)
	second := turn(b, "client-b", override, root)
	require.NotSame(t, first.conn, second.conn)
	require.Equal(t, affinity, second.headers.Get(header))

	next := turn(a, "client-other", override, `{"model":"m","previous_response_id":"resp_a_1","input":"delta"}`)
	require.Same(t, first.conn, next.conn)
	require.Equal(t, "resp_a_1", gjson.GetBytes(next.body, "previous_response_id").Str)

	plain := turn(newLane("plain"), "client-plain", &objects.ChannelSettings{}, root)
	require.Equal(t, "inbound-value", plain.headers.Get(header))
	missing := turn(newLane("missing"), "", override, `{"model":"m","input":"no key"}`)
	require.NotContains(t, missing.headers, header)
}

func TestUpstreamAffinityOverrideContracts(t *testing.T) {
	const header = "X-Provider-Affinity"
	ctx := shared.WithSessionScope(t.Context(), "api_key:1:project:1")
	client := clientsession.WithID(ctx, "client")
	anonymous := contexts.WithAPIKey(client, &ent.APIKey{Type: apikey.TypeNoauth})
	apply := func(ctx context.Context, req *llm.Request, ops ...objects.OverrideOperation) http.Header {
		t.Helper()
		settings := &objects.ChannelSettings{HeaderOverrideOperations: ops}
		ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: settings}}
		outbound := &PersistentOutboundTransformer{state: &PersistenceState{
			CurrentCandidate: &ChannelModelsCandidate{Channel: ch}, LlmRequest: req,
		}}
		incoming := &httpclient.Request{Headers: http.Header{header: {"client-value"}, "Session_id": {"original"}}}
		raw := httpclient.MergeInboundRequest(&httpclient.Request{Headers: make(http.Header)}, incoming)
		got, err := applyOverrideRequestHeaders(outbound).OnOutboundRawRequest(ctx, raw)
		require.NoError(t, err)
		return got.Headers
	}
	set := objects.OverrideOperation{Op: objects.OverrideOpSet, Path: header, Value: `{{.UpstreamAffinity}}`}
	req := &llm.Request{Model: "m", Metadata: map[string]string{"UpstreamAffinity": "metadata"}}
	require.Nil(t, inboundCacheEvidence(anonymous, new("input")))
	for _, condition := range []string{"", `{{if .UpstreamAffinity}}true{{end}}`} {
		set.Condition = condition
		require.NotContains(t, apply(ctx, req, set), header)
		require.NotContains(t, apply(anonymous, req, set), header)
		require.Equal(t, []string{upstreamAffinity(client, 1, "client")}, apply(client, req, set).Values(header))
	}
	lane := shared.NewResponsesLane("condition", shared.NewResponsesBudget(1024))
	t.Cleanup(lane.Close)
	laneCtx := shared.WithResponsesLane(ctx, lane)
	set.Condition = `{{and (eq .Model "other") .UpstreamAffinity}}`
	require.NotContains(t, apply(laneCtx, req, set), header)
	set.Condition = ""
	require.Equal(t, upstreamAffinity(ctx, 1, "root"), apply(laneCtx, &llm.Request{PromptCacheKey: new("root")}, set).Get(header))

	defaultRule := objects.OverrideOperation{Op: objects.OverrideOpSet, Path: header, Value: "default"}
	miss := set
	miss.Condition = `{{eq .Model "other"}}`
	require.Equal(t, "default", apply(client, req, defaultRule, miss).Get(header))
	require.Equal(t, "default", apply(ctx, req, defaultRule, set).Get(header))
	match := set
	match.Condition = `{{eq .Model "m"}}`
	want := upstreamAffinity(client, 1, "client")
	require.Equal(t, want, apply(client, req, match, miss).Get(header))

	conditional := set
	other := &llm.Request{Model: "gpt-4.1"}
	for _, value := range []string{
		`{{if eq .Model "gpt-5.4"}}{{.UpstreamAffinity}}{{end}}`,
		`{{with and (eq .Model "gpt-5.4") .}}{{.UpstreamAffinity}}{{end}}`,
		`{{with . | and (eq .Model "gpt-5.4")}}{{.UpstreamAffinity}}{{end}}`,
	} {
		conditional.Value = value
		require.NotContains(t, apply(client, other, conditional), header, value)
		require.Equal(t, []string{"default"}, apply(client, other, defaultRule, conditional).Values(header), value)
		require.Equal(t, []string{want}, apply(client, &llm.Request{Model: "gpt-5.4"}, conditional).Values(header), value)
	}
	conditional.Value = `{{if eq .Model "gpt-5.4"}}{{.Metadata.UpstreamAffinity}}{{end}}`
	require.Equal(t, []string{""}, apply(client, other, conditional).Values(header))
	for _, value := range []string{`{{with .}}{{.UpstreamAffinity}}{{end}}`, `{{$r := .}}{{$r.UpstreamAffinity}}`, `{{($).UpstreamAffinity}}`, `{{define "hint"}}{{.UpstreamAffinity}}{{end}}{{template "hint" .}}`} {
		rule := set
		rule.Value = value
		require.Equal(t, want, apply(client, req, rule).Get(header))
		rule.Path, rule.Condition = "Session_id", `{{if .UpstreamAffinity}}true{{end}}`
		require.Equal(t, "original", apply(client, req, rule).Get("Session_id"))
	}
	for _, value := range []string{`{{with or .Metadata .}}{{.UpstreamAffinity}}{{end}}`, `{{with and (eq .Model "m") .}}{{.UpstreamAffinity}}{{end}}`} {
		dynamic := set
		dynamic.Value = value
		noMetadata := &llm.Request{Model: "m"}
		require.Equal(t, want, apply(client, noMetadata, dynamic).Get(header))
		for _, condition := range []string{"", `{{if .UpstreamAffinity}}true{{end}}`} {
			dynamic.Condition = condition
			require.NotContains(t, apply(anonymous, noMetadata, dynamic), header)
			require.NotContains(t, apply(ctx, noMetadata, dynamic), header)
			require.Equal(t, []string{"default"}, apply(ctx, noMetadata, defaultRule, dynamic).Values(header))
			copyDefault := objects.OverrideOperation{Op: objects.OverrideOpCopy, From: "Session_id", To: header}
			require.Equal(t, []string{"original"}, apply(ctx, noMetadata, copyDefault, dynamic).Values(header))
		}
	}
	short := set
	short.Value = `{{printf "%.16s" .UpstreamAffinity}}`
	copyToTemp := objects.OverrideOperation{Op: objects.OverrideOpCopy, From: header, To: "X-Temp"}
	rename := objects.OverrideOperation{Op: objects.OverrideOpRename, From: "x-temp", To: "Session_id"}
	protectedChain := apply(client, req, short, copyToTemp, rename)
	require.Equal(t, want[:16], protectedChain.Get("X-Temp"))
	require.Equal(t, []string{"original"}, protectedChain.Values("Session_id"))
	ordinary := apply(client, req, short, defaultRule, copyToTemp, rename)
	require.Equal(t, []string{"original", "default"}, ordinary.Values("Session_id"))

	for _, alias := range []string{"Session_id", "Session-Id", "X-Session-Id"} {
		protected := set
		protected.Path = alias
		h := apply(client, req, protected, set,
			objects.OverrideOperation{Op: objects.OverrideOpCopy, From: header, To: alias},
			objects.OverrideOperation{Op: objects.OverrideOpRename, From: header, To: alias})
		require.Equal(t, []string{"original"}, h.Values("Session_id"))
		require.NotContains(t, h, "Session-Id")
		require.NotContains(t, h, "X-Session-Id")
		require.NotEmpty(t, h.Get(header))
	}
	for _, tc := range []struct{ value, want string }{
		{`{{.Metadata.UpstreamAffinity}}`, "metadata"},
		{`{{.Model}}.UpstreamAffinity`, "m.UpstreamAffinity"},
		{`{{if .UpstreamAffinity}}yes{{else}}no{{end}}`, "no"},
		{`{"model":{{toJSON .Model}},"hint":{{toJSON .UpstreamAffinity}}}`, `{"model":"m","hint":""}`},
	} {
		set.Value = tc.value
		require.Equal(t, tc.want, apply(ctx, req, set).Get(header), tc.value)
	}
}

func TestUpstreamAffinityWebSocketFallbackPreservesHeaders(t *testing.T) {
	requests := make(chan http.Header, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Clone()
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"fallback","status":"completed","output":[]}`))
	}))
	t.Cleanup(server.Close)
	client := httpclient.NewHttpClientWithClient(server.Client())
	t.Cleanup(client.CloseIdleConnections)
	ws := responses.NewWebSocketExecutor(client)
	t.Cleanup(func() { require.NoError(t, ws.Close()) })
	transport := responses.NewTransportExecutor(client, ws, false)
	lane := shared.NewResponsesLane("fallback", shared.NewResponsesBudget(1024))
	t.Cleanup(lane.Close)
	ctx := shared.WithResponsesWebSocket(shared.WithResponsesLane(clientsession.WithID(shared.WithSessionScope(t.Context(), "project:1:key:1"), "client"), lane))
	settings := &objects.ChannelSettings{HeaderOverrideOperations: []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: "X-Provider-Affinity", Value: `{{.UpstreamAffinity}}`, Condition: `{{if .UpstreamAffinity}}true{{end}}`}}}
	outbound := &PersistentOutboundTransformer{state: &PersistenceState{
		CurrentCandidate: &ChannelModelsCandidate{Channel: &biz.Channel{Channel: &ent.Channel{ID: 1, Settings: settings}}},
		LlmRequest:       &llm.Request{Model: "m", PromptCacheKey: new(string)},
	}}
	raw, err := applyOverrideRequestHeaders(outbound).OnOutboundRawRequest(ctx, &httpclient.Request{
		URL: server.URL, Method: http.MethodPost, Body: []byte(`{"model":"m","input":"x"}`),
		Headers:            http.Header{"Session_id": {"client-session"}, "X-Session-Id": {"client-session"}},
		ResponsesWebSocket: &httpclient.ResponsesWebSocketPolicy{HTTPURL: server.URL},
	})
	require.NoError(t, err)
	_, err = transport.Do(ctx, raw)
	require.NoError(t, err)
	require.Len(t, requests, 2)
	handshake, got := <-requests, <-requests
	require.Equal(t, lane.ID(), handshake.Get("Session_id"))
	require.NotEmpty(t, got.Get("X-Provider-Affinity"))
	require.Equal(t, handshake.Get("X-Provider-Affinity"), got.Get("X-Provider-Affinity"))
	require.Equal(t, "client-session", got.Get("Session_id"))
	require.Equal(t, "client-session", got.Get("X-Session-Id"))
}
