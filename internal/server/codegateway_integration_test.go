package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/api"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/gql"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestInferenceProtectionPrecedesBusinessAuthentication(t *testing.T) {
	h := newCodexRouteHarness(t)
	h.requests.PayloadService.BodyBudget = httpclient.NewBodyBudget(1 << 20)
	auth := biz.NewAuthService(biz.AuthServiceParams{Ent: h.db, SystemService: h.system, APIKeyService: h.keys})
	server := &Server{Engine: gin.New(), Config: Config{RequestTimeout: 5 * time.Second, LLMRequestTimeout: 100 * time.Millisecond}}
	ip, err := middleware.NewIPAccessControlConfig(false, nil, "")
	require.NoError(t, err)
	SetupRoutes(server, Handlers{
		OpenAI: h.openAI, Gemini: new(api.GeminiHandlers), CodexCompatibility: api.NewCodexCompatibilityHandlers(h.system),
		Graphql: gql.NewGraphqlHandlers(gql.Dependencies{Ent: h.db, ChannelService: h.channels, RequestService: h.requests}),
	}, h.db, Services{SystemService: h.system, AuthService: auth, RequestService: h.requests}, ip)
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	for _, tc := range []struct {
		method, path        string
		status              int
		key, encoding, wire string
	}{
		{"POST", "/v1/chat/completions", 401, "bad", "", ""},
		{"POST", "/admin/playground/chat", 401, "", "", ""},
		{"POST", "/v1beta/models/m:generateContent", 401, "", "", ""},
		{"POST", "/codex/responses", 404, "", "", ""},
		{"DELETE", "/v1/videos/task", 400, h.key.Key, "gzip", "broken"},
		{"DELETE", "/doubao/v3/contents/generations/tasks/task", 400, h.key.Key, "gzip", "broken"},
		{"DELETE", "/v1/videos/task", 408, h.key.Key, "gzip", ""},
		{"DELETE", "/doubao/v3/contents/generations/tasks/task", 408, h.key.Key, "gzip", ""},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", httpServer.Listener.Addr().String(), time.Second)
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
			length := 100
			if tc.wire != "" {
				length = len(tc.wire)
			}
			headers := ""
			if tc.key != "" {
				headers += "Authorization: Bearer " + tc.key + "\r\n"
			}
			if tc.encoding != "" {
				headers += "Content-Encoding: " + tc.encoding + "\r\n"
			}
			_, err = fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: local\r\nContent-Length: %d\r\n%s\r\n%s", tc.method, tc.path, length, headers, tc.wire)
			require.NoError(t, err)
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			require.NoError(t, err)
			require.Equal(t, tc.status, response.StatusCode, string(body))
			if tc.wire == "" {
				require.True(t, response.Close)
			}
		})
	}
	require.Zero(t, h.db.Request.Query().CountX(h.ctx), "rejected authentication/upload reached model dispatch")
}

func TestInferenceProtectionPrecedesIPAndCORS(t *testing.T) {
	h := newCodexRouteHarness(t)
	require.NoError(t, h.system.SetSecretKey(h.ctx, "integration-test-secret"))
	auth := biz.NewAuthService(biz.AuthServiceParams{Ent: h.db, SystemService: h.system, APIKeyService: h.keys})
	server := &Server{Engine: gin.New(), Config: Config{
		RequestTimeout: 5 * time.Second, LLMRequestTimeout: 5 * time.Second,
		CORS: CORS{Enabled: true, AllowedOrigins: []string{"https://allowed.example"}, AllowedMethods: []string{"GET", "POST", "DELETE", "OPTIONS"}, AllowedHeaders: []string{"Authorization", "Content-Type"}},
	}}
	ip, err := middleware.NewIPAccessControlConfig(true, []string{"192.0.2.1"}, "")
	require.NoError(t, err)
	SetupRoutes(server, Handlers{
		OpenAI: h.openAI, Gemini: new(api.GeminiHandlers), CodexCompatibility: api.NewCodexCompatibilityHandlers(h.system),
		Graphql: gql.NewGraphqlHandlers(gql.Dependencies{Ent: h.db, ChannelService: h.channels, RequestService: h.requests}),
	}, h.db, Services{SystemService: h.system, AuthService: auth, RequestService: h.requests}, ip)
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	for _, policy := range []struct {
		name, redirect, origin string
		ipEnabled              bool
		status                 int
	}{
		{"ip404", "", "https://denied.example", true, http.StatusNotFound},
		{"ipRedirect", "https://blocked.example/", "https://denied.example", true, http.StatusFound},
		{"cors403", "", "https://denied.example", false, http.StatusForbidden},
		{"businessAuth", "", "https://allowed.example", false, http.StatusUnauthorized},
	} {
		require.NoError(t, ip.Apply(policy.ipEnabled, []string{"192.0.2.1"}, policy.redirect))
		for _, route := range []struct {
			method, path string
			business     int
		}{
			{"POST", "/v1/chat/completions", 401},
			{"POST", "/admin/playground/chat", 401},
			{"POST", "/v1beta/models/m:generateContent", 401},
			{"POST", "/gemini/v1beta/models/m:generateContent", 401},
			{"POST", "/codex/responses", 404},
			{"POST", "/codex/images/generations", 404},
			{"DELETE", "/v1/videos/task", 401},
			{"DELETE", "/doubao/v3/contents/generations/tasks/task", 401},
		} {
			t.Run(policy.name+route.method+route.path, func(t *testing.T) {
				conn, err := net.DialTimeout("tcp", httpServer.Listener.Addr().String(), time.Second)
				require.NoError(t, err)
				defer conn.Close()
				// No DATA is sent. Every refusal must beat the five-second body
				// budget rather than waiting for an upload that has stopped.
				require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
				_, err = fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: local\r\nOrigin: %s\r\nAuthorization: Bearer invalid\r\nContent-Length: 100\r\n\r\n", route.method, route.path, policy.origin)
				require.NoError(t, err)
				response, err := http.ReadResponse(bufio.NewReader(conn), nil)
				require.NoError(t, err)
				body, err := io.ReadAll(response.Body)
				response.Body.Close()
				require.NoError(t, err)
				want := policy.status
				if policy.name == "businessAuth" {
					want = route.business
				}
				require.Equal(t, want, response.StatusCode, string(body))
				require.True(t, response.Close, "unread refusal must close HTTP/1 framing")
				if policy.ipEnabled {
					require.Equal(t, policy.redirect, response.Header.Get("Location"))
					require.Empty(t, response.Header.Get("Access-Control-Allow-Origin"), "IP denial must precede CORS")
				} else if policy.name == "businessAuth" {
					require.Equal(t, "https://allowed.example", response.Header.Get("Access-Control-Allow-Origin"))
				}
			})
		}
	}
	for _, path := range []string{"/v1/chat/completions", "/v1/files", "/v1beta/cachedContents", "/admin/graphql", "/v1/responses"} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, httpServer.URL+path, nil)
		require.NoError(t, err)
		request.Header.Set("Origin", "https://allowed.example")
		request.Header.Set("Access-Control-Request-Method", "POST")
		response, err := httpServer.Client().Do(request)
		require.NoError(t, err)
		response.Body.Close()
		require.Equal(t, http.StatusNoContent, response.StatusCode, path)
		require.Equal(t, "https://allowed.example", response.Header.Get("Access-Control-Allow-Origin"))
	}
	for _, path := range []string{"/v1/files", "/v1beta/cachedContents", "/admin/graphql"} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+path, strings.NewReader("complete"))
		require.NoError(t, err)
		request.Header.Set("Origin", "https://denied.example")
		response, err := httpServer.Client().Do(request)
		require.NoError(t, err)
		response.Body.Close()
		require.Equal(t, http.StatusForbidden, response.StatusCode, path)
	}
	require.Zero(t, h.db.Request.Query().CountX(h.ctx), "front-door refusals reached execution")
}

// Exercise the public catalog and the management queries used by CodeGateway
// against the same request, recorded by a real generation through a local upstream.
func TestCodeGatewayReadOnlyIntegration(t *testing.T) {
	h := newCodexRouteHarness(t)
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"modelVersion":"model-b","usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`)
	}))
	defer upstream.Close()

	source := h.db.Channel.Create().SetType(channel.TypeGemini).SetName("integration channel").
		SetBaseURL(upstream.URL).SetCredentials(objects.ChannelCredentials{APIKey: "fixture"}).
		SetDefaultTestModel("model-b").SetSupportedModels([]string{"publisher/model-a", "model-b"}).SaveX(h.ctx)
	ch, err := h.channels.GetChannel(h.ctx, source.ID)
	require.NoError(t, err)
	h.channels.SetEnabledChannelsForTest([]*biz.Channel{ch})
	h.registerModels(t, ch, "chat")
	require.NoError(t, h.system.SetSecretKey(h.ctx, "integration-test-secret"))
	models := h.openAI.ModelService
	gemini := api.NewGeminiHandlers(api.GeminiHandlersParams{
		ModelService: models, ChannelService: h.channels, SystemService: h.system, RequestService: h.requests,
		DefaultSelector: orchestrator.NewDefaultSelector(h.channels, models, h.system), UsageLogService: h.usage,
		PromptService: h.prompts, PromptProtectionRuleService: h.protect, HttpClient: httpclient.NewHttpClient(),
		LiveStreamRegistry: biz.NewLiveStreamRegistry(), ChannelLimiterManager: orchestrator.NewChannelLimiterManager(),
	})
	auth := biz.NewAuthService(biz.AuthServiceParams{Ent: h.db, SystemService: h.system, APIKeyService: h.keys})
	server := &Server{Engine: gin.New(), Config: Config{RequestTimeout: 5 * time.Second, LLMRequestTimeout: 5 * time.Second}}
	ip, err := middleware.NewIPAccessControlConfig(false, nil, "")
	require.NoError(t, err)
	SetupRoutes(server, Handlers{
		OpenAI: h.openAI, Gemini: gemini, CodexCompatibility: api.NewCodexCompatibilityHandlers(h.system),
		Graphql: gql.NewGraphqlHandlers(gql.Dependencies{Ent: h.db, ChannelService: h.channels, RequestService: h.requests}),
	}, h.db, Services{SystemService: h.system, AuthService: auth, RequestService: h.requests}, ip)
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()

	makeKey := func(name string, permissions ...string) string {
		return h.db.APIKey.Create().SetProjectID(h.key.ProjectID).SetUserID(h.key.UserID).
			SetType(apikey.TypeServiceAccount).SetKey("ah-" + name).SetName(name).SetScopes(permissions).
			SetProfiles(&objects.APIKeyProfiles{ActiveProfile: "limited", Profiles: []objects.APIKeyProfile{{Name: "limited", ModelIDs: []string{"model-b"}}}}).SaveX(h.ctx).Key
	}
	reader := makeKey("requests", "read_requests")
	operator := makeKey("operations", "read_requests", "read_channels")
	catalog := makeKey("catalog", "read_channels")
	writer := makeKey("inference", "write_requests", "read_channels")

	call := func(method, path, key, body string, status int, headers ...http.Header) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, httpServer.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		if len(headers) > 0 {
			req.Header = headers[0]
		}
		if strings.HasPrefix(path, "/v1beta/") || strings.HasPrefix(path, "/gemini/") {
			req.Header.Set("X-Goog-Api-Key", key)
		} else {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpServer.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, status, resp.StatusCode, "%s %s: %s", method, path, data)
		return string(data)
	}
	for _, prefix := range []string{"/v1beta", "/gemini/v1beta"} {
		redirect := httptest.NewRecorder()
		server.ServeHTTP(redirect, httptest.NewRequest(http.MethodGet, prefix+"/models/?pageSize=2", nil))
		require.Equal(t, http.StatusMovedPermanently, redirect.Code)
		require.Equal(t, prefix+"/models?pageSize=2", redirect.Header().Get("Location"))

		for key, count := range map[string]int{h.key.Key: 2, operator: 1} {
			list := gjson.Get(call("GET", prefix+"/models", key, "", 200), "models").Array()
			require.Len(t, list, count)
			discovery := gjson.Get(call("GET", prefix+"/v1/models", key, "", 200), "data").Array()
			require.Len(t, discovery, count)
			for i, row := range discovery {
				require.Equal(t, list[i].Get("baseModelId").String(), row.Get("id").String())
			}
			for _, item := range list {
				detail := call("GET", prefix+"/"+item.Get("name").String(), key, "", 200)
				require.JSONEq(t, item.Raw, detail)
			}
		}
		hidden := call("GET", prefix+"/models/publisher/model-a", operator, "", 404)
		require.Equal(t, "NOT_FOUND", gjson.Get(hidden, "error.status").String())
		require.JSONEq(t, hidden, call("GET", prefix+"/models/missing", operator, "", 404))
	}
	call("GET", "/v1beta/models/model-b", reader, "", 403)
	call("GET", "/v1beta/v1/models", reader, "", 403)
	body := `{"contents":[{"parts":[{"text":"ping"}]}]}`
	call("POST", "/v1beta/models/model-b:generateContent", reader, body, 403)
	call("POST", "/v1/chat/completions", operator, `{"model":"model-b","messages":[{"role":"user","content":"ping"}]}`, 403)
	call("GET", "/v1/responses", reader, "", 403)
	require.Zero(t, upstreamCalls.Load())
	require.Zero(t, h.db.Request.Query().CountX(h.ctx))
	result := call("POST", "/v1beta/models/model-b:generateContent", writer, body, 200)
	require.Equal(t, "ok", gjson.Get(result, "candidates.0.content.parts.0.text").String())
	require.EqualValues(t, 1, upstreamCalls.Load())

	own := h.db.Request.Query().OnlyX(h.ctx)
	attempt := h.db.RequestExecution.Query().OnlyX(h.ctx)
	otherProject := h.db.Project.Create().SetName("second project").SaveX(h.ctx)
	other := h.db.Request.Create().SetProjectID(otherProject.ID).SetModelID("other").SetStatus("completed").SetRequestBody([]byte("{}")).SaveX(h.ctx)
	otherAttempt := h.db.RequestExecution.Create().SetProjectID(otherProject.ID).SetRequestID(other.ID).
		SetModelID("other").SetStatus("completed").SetRequestBody([]byte("{}")).SaveX(h.ctx)

	query := func(key, operation string) string {
		t.Helper()
		data, err := json.Marshal(map[string]string{"query": operation})
		require.NoError(t, err)
		return call("POST", "/admin/graphql", key, string(data), 200)
	}
	const fields = "id createdAt modelID status format stream externalID clientStatusCode metricsLatencyMs metricsFirstTokenLatencyMs"
	const channelFields = " channel { id name }"
	const page = "totalCount pageInfo { endCursor hasNextPage }"
	const listQuery = "{ requests(first:20, orderBy:{field:CREATED_AT,direction:DESC}) { " + page + " edges { node { " + fields + "%s } } } }"
	checkCompleted := func(record gjson.Result, id string, latencyMs *int64) {
		t.Helper()
		require.Equal(t, id, record.Get("id").String())
		require.Equal(t, "completed", record.Get("status").String())
		require.NotNil(t, latencyMs)
		latency := record.Get("metricsLatencyMs")
		require.Equal(t, gjson.Number, latency.Type)
		require.Equal(t, *latencyMs, latency.Int())
	}
	for _, key := range []string{reader, operator} {
		channelSelection := ""
		if key == operator {
			channelSelection = channelFields
		}
		list := query(key, fmt.Sprintf(listQuery, channelSelection))
		require.False(t, gjson.Get(list, "errors").Exists(), list)
		require.EqualValues(t, 1, gjson.Get(list, "data.requests.totalCount").Int())
		id := fmt.Sprintf("gid://axonhub/Request/%d", own.ID)
		checkCompleted(gjson.Get(list, "data.requests.edges.0.node"), id, own.MetricsLatencyMs)
		detail := query(key, fmt.Sprintf(`{ node(id:%q) { ... on Request { %s executions(first:20,orderBy:{field:CREATED_AT,direction:DESC}) { %s edges { node { id createdAt modelID status format responseStatusCode metricsLatencyMs metricsFirstTokenLatencyMs %s } } } } } }`, id, fields+channelSelection, page, channelSelection))
		require.False(t, gjson.Get(detail, "errors").Exists(), detail)
		checkCompleted(gjson.Get(detail, "data.node"), id, own.MetricsLatencyMs)
		require.EqualValues(t, 1, gjson.Get(detail, "data.node.executions.totalCount").Int())
		entry := gjson.Get(detail, "data.node.executions.edges.0.node")
		checkCompleted(entry, fmt.Sprintf("gid://axonhub/RequestExecution/%d", attempt.ID), attempt.MetricsLatencyMs)
		if key == operator {
			require.Equal(t, source.Name, entry.Get("channel.name").String())
		}
	}
	empty := query(reader, `{ requests(first:20, where:{modelID:"other"}) { totalCount edges { node { id } } } }`)
	require.JSONEq(t, `{"data":{"requests":{"totalCount":0,"edges":[]}}}`, empty)
	for _, id := range []string{fmt.Sprintf("gid://axonhub/Request/%d", other.ID), fmt.Sprintf("gid://axonhub/RequestExecution/%d", otherAttempt.ID)} {
		result := query(reader, fmt.Sprintf(`{ node(id:%q) { id } }`, id))
		require.False(t, gjson.Get(result, "data.node.id").Exists(), result)
	}
	require.Equal(t, "FORBIDDEN", gjson.Get(query(reader, fmt.Sprintf(listQuery, channelFields)), "errors.0.extensions.code").String())
	require.Equal(t, "FORBIDDEN", gjson.Get(query(catalog, fmt.Sprintf(listQuery, "")), "errors.0.extensions.code").String())
	call("POST", "/admin/graphql", reader, `{"query":"{ requests(first:1) { totalCount } }"}`, 403, http.Header{"X-Project-Id": {fmt.Sprintf("gid://axonhub/Project/%d", otherProject.ID)}})
	mutation := query(reader, fmt.Sprintf(`mutation { deleteChannel(id:"gid://axonhub/Channel/%d") }`, source.ID))
	require.Contains(t, gjson.Get(mutation, "errors.0.message").String(), "read-only")
	require.Equal(t, source.Name, h.db.Channel.GetX(h.ctx, source.ID).Name)
}
