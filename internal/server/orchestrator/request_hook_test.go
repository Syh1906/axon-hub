package orchestrator

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func TestResponsesNativeToolRequestHookFailover(t *testing.T) {
	for _, pass := range []bool{false, true} {
		name := "rebuild"
		if pass {
			name = "pass-through"
		}
		t.Run(name, func(t *testing.T) {
			state := &PersistenceState{}
			for i, model := range []string{"primary", "backup"} {
				out, err := responses.NewOutboundTransformer("https://example.invalid", "fixture")
				require.NoError(t, err)
				ch := &ent.Channel{
					ID: i + 1, Name: model,
					Settings:  &objects.ChannelSettings{PassThroughBody: &pass},
					Endpoints: []objects.ChannelEndpoint{{APIFormat: string(llm.APIFormatOpenAIResponse)}},
				}
				state.ChannelModelsCandidates = append(state.ChannelModelsCandidates, &ChannelModelsCandidate{
					Channel:   &biz.Channel{Channel: ch, Outbound: out},
					APIFormat: string(llm.APIFormatOpenAIResponse),
					Models:    []biz.ChannelModelEntry{{RequestModel: "alias", ActualModel: model}},
				})
			}
			var requests, attempts int
			requestHook := pipeline.OnLlmRequest("edit-tools", func(_ context.Context, req *llm.Request) (*llm.Request, error) {
				requests++
				if !pass {
					req.Tools = req.Tools[:1]
					req.Tools[0].Function.Description = "masked"
					req.Tools[0].Function.Name = "docs__renamed"
					req.ToolChoice.NamedToolChoice.Function.Name = "docs__renamed"
				}
				return req, nil
			})
			attemptHook := pipeline.OnRawRequest("edit-wire", func(_ context.Context, req *httpclient.Request) (*httpclient.Request, error) {
				attempts++
				require.False(t, gjson.GetBytes(req.Body, "primary_only").Exists())
				var err error
				if pass {
					req.Body, err = sjson.DeleteBytes(req.Body, "tools.1")
					require.NoError(t, err)
					req.Body, err = sjson.SetBytes(req.Body, "tools.0.tools.0.description", "masked")
					require.NoError(t, err)
					req.Body, err = sjson.SetBytes(req.Body, "tools.0.tools.0.name", "renamed")
					require.NoError(t, err)
					req.Body, err = sjson.SetBytes(req.Body, "tool_choice.name", "renamed")
					require.NoError(t, err)
				}
				if attempts == 1 {
					req.Body, err = sjson.SetBytes(req.Body, "primary_only", true)
				}
				return req, err
			})
			state.PluginHooks = RequestHooks{Request: requestHook, Attempt: attemptHook}
			in, out := NewPersistentTransformers(state, responses.NewInboundTransformer(), requestHook)
			executor := &sequenceExecutor{steps: []executorStep{
				{err: &httpclient.Error{StatusCode: 503, Body: []byte(`{"error":{"message":"busy"}}`)}},
				{resp: &httpclient.Response{StatusCode: 200, Body: []byte(`{"id":"ok","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`)}},
			}}
			pipe := pipeline.NewFactory(executor).Pipeline(in, out,
				pipeline.WithRetry(1, 0, 0),
				pipeline.WithMiddlewares(requestHook, applyPassThroughRequestBody(out, nil), ApplyRequestHookAttempt(out, attemptHook)),
			)
			_, err := pipe.Process(t.Context(), &httpclient.Request{
				Method: http.MethodPost, Path: "/v1/responses",
				Headers: http.Header{"Content-Type": []string{"application/json"}},
				Body:    []byte(`{"model":"alias","input":"hello","tools":[{"type":"namespace","name":"docs","tools":[{"type":"function","name":"read","description":"remove-me","defer_loading":true}]},{"type":"function","name":"drop-me"}],"tool_choice":{"type":"function","namespace":"docs","name":"read"}}`),
			})
			require.NoError(t, err)
			require.Equal(t, 1, requests)
			require.Equal(t, 2, attempts)
			require.Len(t, executor.requests, 2)
			for i, req := range executor.requests {
				require.Equal(t, state.ChannelModelsCandidates[i].Models[0].ActualModel, gjson.GetBytes(req.Body, "model").String())
				require.Equal(t, "masked", gjson.GetBytes(req.Body, "tools.0.tools.0.description").String())
				require.NotContains(t, string(req.Body), "remove-me")
				require.NotContains(t, string(req.Body), "drop-me")
				require.Equal(t, "renamed", gjson.GetBytes(req.Body, "tools.0.tools.0.name").String())
				require.Equal(t, "renamed", gjson.GetBytes(req.Body, "tool_choice.name").String())
				require.Equal(t, i == 0, gjson.GetBytes(req.Body, "primary_only").Exists())
			}
		})
	}
}

func TestPluginOverloadedStopsRetries(t *testing.T) {
	state := &PersistenceState{
		CurrentCandidate:        &ChannelModelsCandidate{Channel: &biz.Channel{Channel: &ent.Channel{ID: 1}}},
		CurrentCandidateIndex:   0,
		ChannelModelsCandidates: []*ChannelModelsCandidate{{}, {}},
	}
	outbound := &PersistentOutboundTransformer{state: state}
	require.True(t, outbound.HasMoreChannels())
	state.PluginOverloaded = true
	require.False(t, outbound.HasMoreChannels())

	err := NewPluginOverloadedError(&llm.ResponseError{
		StatusCode: http.StatusTooManyRequests,
		Detail:     llm.ErrorDetail{Code: "plugin_overloaded", Type: "rate_limit_error", Message: "plugin demo is at capacity; please retry shortly"},
	})
	require.False(t, outbound.CanRetry(err))
	var response *llm.ResponseError
	require.ErrorAs(t, err, &response)
	require.Equal(t, http.StatusTooManyRequests, response.StatusCode)
}

func TestRequestHookModelChangeReachesAPIKeyCheck(t *testing.T) {
	state := &PersistenceState{APIKey: &ent.APIKey{
		Name: "limited",
		Profiles: &objects.APIKeyProfiles{
			ActiveProfile: "default",
			Profiles: []objects.APIKeyProfile{{
				Name:     "default",
				ModelIDs: []string{"gpt-4"},
			}},
		},
	}}
	inbound := &PersistentInboundTransformer{state: state}
	request := &llm.Request{Model: "gpt-4"}
	rewritten, err := (&modelRewritingHook{}).OnInboundLlmRequest(context.Background(), request)
	require.NoError(t, err)
	_, err = checkApiKeyModelAccess(inbound).OnInboundLlmRequest(context.Background(), rewritten)
	require.ErrorIs(t, err, biz.ErrInvalidModel)

	openAI := openai.NewInboundTransformer().TransformError(context.Background(), err)
	require.Equal(t, http.StatusUnprocessableEntity, openAI.StatusCode)
	anthropicError := anthropic.NewInboundTransformer().TransformError(context.Background(), err)
	require.Equal(t, http.StatusUnprocessableEntity, anthropicError.StatusCode)
}

func TestPassThroughKeepsClientBodyAndNotifiesHooks(t *testing.T) {
	var got []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"mapped","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(server.Close)
	provider, err := openai.NewOutboundTransformer(server.URL, "test-key")
	require.NoError(t, err)
	enabled := true
	state := &PersistenceState{
		ChannelModelsCandidates: []*ChannelModelsCandidate{{
			Channel: &biz.Channel{Channel: &ent.Channel{
				ID:       4,
				Name:     "pass",
				Settings: &objects.ChannelSettings{PassThroughBody: &enabled},
			}, Outbound: provider},
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
			Models:    []biz.ChannelModelEntry{{RequestModel: "gpt-4", ActualModel: "upstream-model"}},
		}},
	}
	hooks := &recordingHooks{}
	registered, err := hooks.Middleware(context.Background())
	require.NoError(t, err)
	hookMiddleware := registered.Request
	inbound, outbound := NewPersistentTransformers(state, openai.NewInboundTransformer(), hookMiddleware)
	pipe := pipeline.NewFactory(httpclient.NewHttpClient()).Pipeline(
		inbound,
		outbound,
		pipeline.WithMiddlewares(
			hookMiddleware,
			applyPassThroughRequestBody(outbound, hooks),
		),
	)
	clientBody := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"hi"}],"temperature":0.7}`)
	_, err = pipe.Process(context.Background(), &httpclient.Request{
		Method:  http.MethodPost,
		Path:    "/v1/chat/completions",
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    clientBody,
	})
	require.NoError(t, err)
	require.Equal(t, "upstream-model", gjson.GetBytes(got, "model").String())
	require.Equal(t, 0.7, gjson.GetBytes(got, "temperature").Float())
	require.Equal(t, "hi", gjson.GetBytes(got, "messages.0.content").String())
	require.Equal(t, []int{4}, hooks.channels)
}

func TestChannelOverrideWinsOverRequestHook(t *testing.T) {
	var got []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"gpt-4","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(server.Close)
	provider, err := openai.NewOutboundTransformer(server.URL, "test-key")
	require.NoError(t, err)
	state := &PersistenceState{
		ChannelModelsCandidates: []*ChannelModelsCandidate{{
			Channel: &biz.Channel{Channel: &ent.Channel{
				ID:   5,
				Name: "override",
				Settings: &objects.ChannelSettings{PassThroughBody: lo.ToPtr(true), BodyOverrideOperations: []objects.OverrideOperation{{
					Op: objects.OverrideOpSet, Path: "user", Value: "channel",
				}}},
			}, Outbound: provider},
			APIFormat: string(llm.APIFormatOpenAIChatCompletion),
			Models:    []biz.ChannelModelEntry{{RequestModel: "gpt-4", ActualModel: "provider-model"}},
		}},
	}
	hooks := &recordingHooks{}
	registered, err := hooks.Middleware(context.Background())
	require.NoError(t, err)
	hookMiddleware := registered.Request
	inbound, outbound := NewPersistentTransformers(state, openai.NewInboundTransformer(), hookMiddleware)
	pipe := pipeline.NewFactory(httpclient.NewHttpClient()).Pipeline(
		inbound,
		outbound,
		pipeline.WithMiddlewares(hookMiddleware, applyPassThroughRequestBody(outbound, hooks), ApplyRequestHookAttempt(outbound, &wireHookForTest{t: t}), applyOverrideRequestBody(outbound)),
	)
	_, err = pipe.Process(context.Background(), &httpclient.Request{
		Method:  http.MethodPost,
		Path:    "/v1/chat/completions",
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"hi"}],"vendor":"preserved"}`),
	})
	require.NoError(t, err)
	require.Equal(t, "channel", gjson.GetBytes(got, "user").String())
	require.True(t, gjson.GetBytes(got, "plugin_value").Bool())
	require.Equal(t, "provider-model", gjson.GetBytes(got, "model").String())
}

type hookProvider struct {
	request    pipeline.Middleware
	middleware pipeline.Middleware
}

func (p hookProvider) Middleware(context.Context) (RequestHooks, error) {
	return RequestHooks{Request: p.request, Attempt: p.middleware}, nil
}
func (hookProvider) PassThroughApplied(context.Context, int) {}

type modelRewritingHook struct{ pipeline.DummyMiddleware }

func (modelRewritingHook) Name() string { return "plugin-request-hooks" }

func (modelRewritingHook) OnInboundLlmRequest(_ context.Context, request *llm.Request) (*llm.Request, error) {
	request.Model = "secret-model"
	return request, nil
}

type recordingOutbound struct{}

type recordingHooks struct {
	channels []int
}

func (h *recordingHooks) Middleware(context.Context) (RequestHooks, error) {
	return RequestHooks{Request: &recordingHookMiddleware{}}, nil
}

func (h *recordingHooks) PassThroughApplied(_ context.Context, channelID int) {
	h.channels = append(h.channels, channelID)
}

type recordingHookMiddleware struct{ pipeline.DummyMiddleware }

func (recordingHookMiddleware) Name() string { return "plugin-request-hooks" }
func (recordingHookMiddleware) OnOutboundRawRequest(_ context.Context, request *httpclient.Request) (*httpclient.Request, error) {
	return request, nil
}

func (recordingHookMiddleware) OnInboundLlmRequest(_ context.Context, request *llm.Request) (*llm.Request, error) {
	request.Model = "mapped"
	request.Temperature = lo.ToPtr(0.2)
	request.User = lo.ToPtr("plugin")
	return request, nil
}

type wireHookForTest struct {
	pipeline.DummyMiddleware

	t *testing.T
}

func (h *wireHookForTest) OnOutboundRawRequest(ctx context.Context, req *httpclient.Request) (*httpclient.Request, error) {
	require.Equal(h.t, "preserved", gjson.GetBytes(req.Body, "vendor").String())
	require.Equal(h.t, "provider-model", gjson.GetBytes(req.Body, "model").String())
	var obj map[string]any
	require.NoError(h.t, json.Unmarshal(req.Body, &obj))
	obj["user"] = "wire-plugin"
	obj["plugin_value"] = true
	copy := *req
	body, err := json.Marshal(obj)
	require.NoError(h.t, err)
	copy.Body = body
	return &copy, nil
}

func TestOutboundResolvesAPIFormatBeforeRawMiddleware(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		wire, candidate, fallback, want llm.APIFormat
	}{
		{"wire wins", llm.APIFormatAnthropicMessage, llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIChatCompletion, llm.APIFormatAnthropicMessage},
		{"candidate fallback", "", llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIChatCompletion, llm.APIFormatOpenAIResponse},
		{"transformer fallback", "", "", llm.APIFormatOpenAIChatCompletion, llm.APIFormatOpenAIChatCompletion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &mockTransformer{apiFormat: tc.fallback, requestAPIFormat: tc.wire}
			state := &PersistenceState{ChannelModelsCandidates: []*ChannelModelsCandidate{{
				Channel:   &biz.Channel{Channel: &ent.Channel{ID: 1, Name: "test"}, Outbound: provider},
				APIFormat: string(tc.candidate), modelAPIFormats: []string{string(tc.candidate)},
				Models: []biz.ChannelModelEntry{{RequestModel: "model", ActualModel: "model"}},
			}}}
			outbound := &PersistentOutboundTransformer{state: state}
			request, err := outbound.TransformRequest(context.Background(), &llm.Request{Model: "model"})
			require.NoError(t, err)
			require.Equal(t, string(tc.want), request.APIFormat)
		})
	}
}

// Exercise the real Process ordering so moving the hook past access checks fails.
func TestProcessRequestHookModelAccessAndCleanup(t *testing.T) {
	ctx, client, _ := newUpstreamModelPersistenceTest(t)
	channelService, requestService, systemService, usageLogService := setupTestServices(t, client)
	ctx = contexts.WithAPIKey(ctx, &ent.APIKey{Profiles: &objects.APIKeyProfiles{
		ActiveProfile: "limited", Profiles: []objects.APIKeyProfile{{Name: "limited", ModelIDs: []string{"gpt-4"}}},
	}})
	executor := &sequenceExecutor{}
	requestHook := &processCleanupHook{Middleware: &modelRewritingHook{}}
	attemptHook := &processCleanupHook{Middleware: &pipeline.DummyMiddleware{}}
	processor := &ChatCompletionOrchestrator{
		Inbound: openai.NewInboundTransformer(), RequestService: requestService, ChannelService: channelService,
		SystemService: systemService, UsageLogService: usageLogService,
		PipelineFactory: pipeline.NewFactory(executor),
		Plugins:         PluginIntegration{Hooks: hookProvider{request: requestHook, middleware: attemptHook}},
	}
	_, err := processor.Process(ctx, buildTestRequest("gpt-4", "Hello", false))
	require.ErrorIs(t, err, biz.ErrInvalidModel)
	require.Empty(t, executor.requests)
	require.Equal(t, 1, requestHook.ends)
	require.Equal(t, 1, attemptHook.ends, "attempt middleware must be cleaned up even before its request callback")
}

type processCleanupHook struct {
	pipeline.Middleware

	ends int
}

func (h *processCleanupHook) OnProcessEnd() { h.ends++ }
