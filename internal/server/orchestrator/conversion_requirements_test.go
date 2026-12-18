package orchestrator

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func TestNativeToolsUseMappedModel(t *testing.T) {
	chat, responsesAPI := llm.APIFormatOpenAIChatCompletion.String(), llm.APIFormatOpenAIResponse.String()
	endpoints := []objects.ChannelEndpoint{{APIFormat: chat}, {APIFormat: responsesAPI}}
	req := &llm.Request{RequestType: llm.RequestTypeChat, APIFormat: llm.APIFormatOpenAIChatCompletion, Model: "alias", Tools: []llm.Tool{{Type: "function", Function: llm.Function{Name: "run"}}}}
	ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Endpoints: endpoints}}
	for _, model := range []string{"gpt-6.1-sol", "gpt-6.1-terra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra", "gpt-6.3-astra-2026-12-10", "gpt-6.2-sol-2026-12-10", "gpt-6.2-astra-2026-12-10"} {
		entries := []biz.ChannelModelEntry{{ActualModel: model}}
		got, _ := selectChannelAPIFormat(t.Context(), ch, entries, req, req.Model)
		require.Equal(t, responsesAPI, got, model)
		ch.Endpoints = endpoints[:1]
		require.Empty(t, populateAPIFormat(t.Context(), []*ChannelModelsCandidate{{Channel: ch, Models: entries}}, req))
		_, err := candidatesForMatchedModel(t.Context(), req, &ent.Model{}, []*resolvedAssociationCandidate{{channel: ch, models: entries}})
		require.ErrorContains(t, err, "tools")
		ch.Endpoints = endpoints
	}
	require.Equal(t, "alias", req.Model)
	req.Model = "gpt-6.3-astra"
	got, _ := selectChannelAPIFormat(t.Context(), ch, []biz.ChannelModelEntry{{ActualModel: "other"}}, req, req.Model)
	require.Equal(t, chat, got)
	req.Tools = nil
	require.Equal(t, chat, SelectAPIFormat(endpoints, req))
	req.Messages = []llm.Message{{Role: "tool"}}
	require.Empty(t, SelectAPIFormat(endpoints[:1], req))
}

func TestPersistentReasoningUsesActualModel(t *testing.T) {
	body := []byte(`{"model":"alias","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"tools":[{"type":"clock"}],"input":"go"}`)
	req, err := responses.NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: body})
	require.NoError(t, err)
	ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Endpoints: []objects.ChannelEndpoint{{APIFormat: "openai/responses"}}}}
	entries := []biz.ChannelModelEntry{{ActualModel: "gpt-6.2-astra"}, {ActualModel: "gpt-6.3-astra-2026-12-10"}}
	got := populateAPIFormat(t.Context(), []*ChannelModelsCandidate{{Channel: ch, Models: entries}}, req)
	require.Len(t, got, 1)
	require.Equal(t, entries[1:], got[0].Models)
	require.Equal(t, "alias", req.Model)
}

func TestAdditionalToolsFollowChannelPermissions(t *testing.T) {
	disabled := false
	ch := &biz.Channel{Channel: &ent.Channel{Settings: &objects.ChannelSettings{AllowWebSearchTool: &disabled, AllowImageGenerationTool: &disabled}}}
	for _, tc := range []struct{ tool, reason string }{
		{`{"type":"web_search_preview_2025_03_11"}`, "web_search_tool_not_allowed"},
		{`{"type":"namespace","name":"media","tools":[{"type":"image_generation"}]}`, "image_generation_tool_not_allowed"},
		{`{"type":"function","name":"web_search","parameters":{"example":{"type":"image_generation"}}}`, ""},
	} {
		body := []byte(`{"model":"test","input":[{"type":"additional_tools","tools":[` + tc.tool + `]}]}`)
		req, err := responses.NewCompactInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: body})
		require.NoError(t, err)
		req.ProviderExtensions = llm.CloneProviderExtensions(req.ProviderExtensions)
		require.Equal(t, tc.reason, channelProtocolRejection(ch, req, llm.APIFormatOpenAIResponseCompact))
	}
}

func TestNativeToolsRequireLosslessProtocol(t *testing.T) {
	for _, test := range []struct{ body, feature string }{
		{`"input":"hi","tools":[{"type":"function","name":"run","defer_loading":true}]`, "defer_loading"},
		{`"input":[{"type":"function_call_output","namespace":"agent","name":"ide_context","call_id":"  ","output":"active"}]`, "standalone"},
		{`"input":[{"type":"function_call","name":"run","call_id":"c","arguments":"{}","encrypted_content":"opaque"}]`, "encrypted_content"},
		{`"input":[{"type":"function_call","name":"run","call_id":"c","arguments":"{}","encrypted_function_args":[]}]`, "encrypted_function_args"},
		{`"input":[{"type":"tool_search_call","execution":"client","call_id":"c","arguments":{"query":"q"}}]`, "tool_search_call"},
	} {
		req, err := responses.NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: []byte(`{"model":"test",` + test.body + `}`)})
		require.NoError(t, err)
		require.True(t, llm.HasConversionRequirements(req))
		require.Empty(t, SelectAPIFormat([]objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIChatCompletion.String()}}, req))
		require.ErrorContains(t, transformer.ValidateRequestConversion(req, llm.APIFormatOpenAIChatCompletion), test.feature)
		require.NoError(t, transformer.ValidateRequestConversion(req, llm.APIFormatOpenAIResponseWebSocket))
	}
}

func TestConversionRequirementsSelectCapableEndpoint(t *testing.T) {
	req, err := responses.NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: []byte(`{"model":"test","input":"hello","tools":[{"type":"file_search","vector_store_ids":["vs_test"]}]}`)})
	require.NoError(t, err)
	endpoints := []objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIChatCompletion.String()}, {APIFormat: llm.APIFormatOpenAIResponse.String()}}
	require.Equal(t, llm.APIFormatOpenAIResponse.String(), SelectAPIFormat(endpoints, req))
	require.Empty(t, SelectAPIFormat(endpoints[:1], req))
	ch := &biz.Channel{Channel: &ent.Channel{ID: 1, Endpoints: endpoints, Settings: &objects.ChannelSettings{ModelProtocols: []objects.ModelProtocol{
		{Model: "chat-only", APIFormats: []string{llm.APIFormatOpenAIChatCompletion.String()}}, {Model: "native", APIFormats: []string{llm.APIFormatOpenAIResponse.String()}},
	}}}}
	candidate := &ChannelModelsCandidate{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "chat-only"}, {ActualModel: "native"}}}
	selected := populateAPIFormat(t.Context(), []*ChannelModelsCandidate{candidate}, req)
	require.Len(t, selected, 1)
	require.Len(t, selected[0].Models, 1)
	require.Equal(t, "native", selected[0].Models[0].ActualModel)
	google := &llm.Request{RequestType: llm.RequestTypeChat, Tools: []llm.Tool{{Type: llm.ToolTypeGoogleCodeExecution}}}
	require.Empty(t, populateAPIFormat(t.Context(), []*ChannelModelsCandidate{{Channel: ch, Models: []biz.ChannelModelEntry{{ActualModel: "chat-only"}}}}, google))
	require.Equal(t, llm.APIFormatGeminiContents.String(), SelectAPIFormat(append(endpoints, objects.ChannelEndpoint{APIFormat: llm.APIFormatGeminiContents.String()}), google))
}

func TestConversionRequirementsPreserveNativeControls(t *testing.T) {
	endpoints := []objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIChatCompletion.String()}, {APIFormat: llm.APIFormatAnthropicMessage.String()}, {APIFormat: llm.APIFormatOpenAIResponse.String()}}
	req := &llm.Request{RequestType: llm.RequestTypeChat, APIFormat: llm.APIFormatOpenAIChatCompletion, TransformerMetadata: map[string]any{"anthropic_container": "container_1"}}
	require.Equal(t, llm.APIFormatAnthropicMessage.String(), SelectAPIFormat(endpoints, req))
	state, err := responses.NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: []byte(`{"model":"test","input":"hello","conversation":"conv_1"}`)})
	require.NoError(t, err)
	require.Equal(t, llm.APIFormatOpenAIResponse.String(), SelectAPIFormat(endpoints, state))
	require.Empty(t, SelectAPIFormat(endpoints[:2], state))
	req.TransformerMetadata = map[string]any{"anthropic_native_tools": []any{map[string]any{"index": 0, "tool": map[string]any{"type": "code_execution_20250825", "name": "code_execution"}}}}
	require.Equal(t, llm.APIFormatAnthropicMessage.String(), SelectAPIFormat(endpoints, req))
	result, err := responses.NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: []byte(`{"model":"test","input":[{"type":"custom_tool_call_output","call_id":"c1","output":"ok"}]}`)})
	require.NoError(t, err)
	require.Equal(t, llm.APIFormatOpenAIResponse.String(), SelectAPIFormat(endpoints, result))
	require.Empty(t, SelectAPIFormat(endpoints[:2], result))
}

func TestConversionGuardUsesFinalProviderProtocol(t *testing.T) {
	out := &mockTransformer{apiFormat: llm.APIFormatOpenAIResponse, requestAPIFormat: llm.APIFormatOpenAIChatCompletion}
	ch := &biz.Channel{Channel: &ent.Channel{Name: "synthetic"}, Outbound: out}
	processor := &PersistentOutboundTransformer{wrapped: out, state: &PersistenceState{ChannelModelsCandidates: []*ChannelModelsCandidate{{Channel: ch, Models: []biz.ChannelModelEntry{{RequestModel: "model", ActualModel: "model"}}, APIFormat: llm.APIFormatOpenAIResponse.String()}}}}
	req := &llm.Request{ProviderExtensions: &llm.ProviderExtensions{OpenAIResponses: &llm.OpenAIResponsesProviderExtensions{Request: &llm.OpenAIResponsesRequestExtensions{RawTools: []llm.OpenAIResponsesRawFragment{{Type: "file_search", Raw: json.RawMessage(`{"type":"file_search"}`)}}}}}}
	_, err := processor.TransformRequest(t.Context(), req)
	require.ErrorIs(t, err, transformer.ErrUnsupportedConversion)
	require.ErrorContains(t, err, "file_search")
}

func TestConversionRequirementsSelectJSONModeEndpoint(t *testing.T) {
	req := &llm.Request{RequestType: llm.RequestTypeChat, ResponseFormat: &llm.ResponseFormat{Type: "json_object"}}
	endpoints := []objects.ChannelEndpoint{{APIFormat: llm.APIFormatAnthropicMessage.String()}, {APIFormat: llm.APIFormatOllamaChat.String()}, {APIFormat: llm.APIFormatOpenAIResponse.String()}}
	require.Equal(t, llm.APIFormatOpenAIResponse.String(), SelectAPIFormat(endpoints, req))
	require.Empty(t, SelectAPIFormat(endpoints[:2], req))
}

func TestConversionRequirementsPreserveResponsesTransportPreference(t *testing.T) {
	req, err := responses.NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: []byte(`{"model":"test","input":"hello","conversation":"conv_1"}`)})
	require.NoError(t, err)
	for _, format := range []llm.APIFormat{llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponseWebSocket} {
		t.Run(format.String(), func(t *testing.T) {
			req.APIFormat = format
			endpoints := []objects.ChannelEndpoint{{APIFormat: compatibleResponsesAPIFormat(format)}, {APIFormat: format.String()}}
			require.Equal(t, format.String(), SelectAPIFormat(endpoints, req))
			require.Equal(t, format.String(), selectForcedAPIFormat(endpoints, req))
			require.Equal(t, endpoints[0].APIFormat, SelectAPIFormat(endpoints[:1], req))
		})
	}
}
